package stream

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestStreamProviderSelection(t *testing.T) {
	for _, name := range []string{"gemini", "openai", "openrouter"} {
		if p, err := NewProvider(name); err != nil || p == nil {
			t.Fatalf("%s: %v, %v", name, p, err)
		}
	}
	if _, err := NewProvider("unknown"); err == nil {
		t.Fatal("unknown provider should be rejected")
	}
	if err := Validate(t.Context(), "openrouter", SessionConfig{}); err == nil {
		t.Fatal("OpenRouter Validate without API key should fail")
	}
}

func TestDialNeverRedirectsOrLeaksKey(t *testing.T) {
	const key = "a/secret+value"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			t.Error("followed a redirect on an authenticated websocket")
			return
		}
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
	}))
	endpoint := srv.URL + "/?key=" + url.QueryEscape(key)
	check := func() string {
		t.Helper()
		_, err := dial(t.Context(), endpoint, nil)
		if err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatalf("expected a sanitized dial error, got %v", err)
		}
		return err.Error()
	}
	defer srv.Close()
	if got := check(); !strings.Contains(got, "307") {
		t.Fatalf("expected HTTP status in %q", got)
	}
	srv.Close()
	check() // transport error from net/http normally embeds the URL
}

func testSocket(t *testing.T, ctx context.Context) (*socket, *websocket.Conn) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		accepted <- conn
	}))
	t.Cleanup(srv.Close)
	s, err := dial(ctx, srv.URL, http.Header{"Authorization": {"Bearer fake-secret"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	peer := <-accepted
	t.Cleanup(func() { peer.CloseNow() })
	return s, peer
}

func TestSocketCancelUnblocksRead(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, _ := testSocket(t, ctx)
	s.run(func([]byte) error { return nil })
	cancel()
	select {
	case _, ok := <-s.Events():
		if ok {
			t.Fatal("cancelling locally should close events without an error")
		}
	case <-time.After(time.Second):
		t.Fatal("session remained blocked after cancellation")
	}
	if err := s.send(t.Context(), "stale"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected a cancelled send, got %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("repeated close: %v", err)
	}
}

func TestSocketCancelClosesWhileReaderIsBusy(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, peer := testSocket(t, ctx)
	busy := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	s.run(func([]byte) error {
		close(busy)
		<-release
		return nil
	})
	timeout, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if err := wsjson.Write(timeout, peer, "hello"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-busy:
	case <-timeout.Done():
		t.Fatal("reader did not start")
	}
	cancel()
	if _, _, err := peer.Read(timeout); err == nil || timeout.Err() != nil {
		t.Fatalf("connection remained open while reader was busy: %v", err)
	}
}

func TestSocketCancelUnblocksBackpressure(t *testing.T) {
	s, _ := testSocket(t, t.Context())
	if !s.emit(Event{Kind: EventError, Err: errors.New("echo of fake-secret")}) {
		t.Fatal("prematurely closed")
	}
	if got := <-s.Events(); got.Err == nil || strings.Contains(got.Err.Error(), "fake-secret") {
		t.Fatalf("unsanitized error: %v", got.Err)
	}
	for range cap(s.events) {
		s.emit(Event{Kind: EventTurnEnd})
	}
	done := make(chan bool, 1)
	go func() { done <- s.emit(Event{Kind: EventTurnEnd}) }()
	s.Close()
	select {
	case sent := <-done:
		if sent {
			t.Fatal("sent a stale event after close")
		}
	case <-time.After(time.Second):
		t.Fatal("shutdown left an event writer blocked")
	}
}

func TestSocketConcurrentMediaAndToolMessages(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s, peer := testSocket(t, ctx)
	peer.SetReadLimit(1 << 20)
	s.run(func(b []byte) error {
		var msg struct{ Text string }
		if err := json.Unmarshal(b, &msg); err != nil {
			return err
		}
		s.emit(Event{Kind: EventTranscript, Text: msg.Text})
		return nil
	})
	const count = 8
	inputs := map[string]string{
		"audio":  strings.Repeat("a", 640),
		"image":  strings.Repeat("i", 120<<10),
		"result": "ok",
	}
	var writers sync.WaitGroup
	t.Cleanup(writers.Wait)
	for kind, value := range inputs {
		writers.Go(func() {
			for range count {
				if err := s.send(ctx, map[string]string{kind: value}); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	if err := wsjson.Write(ctx, peer, map[string]string{"text": "stop"}); err != nil {
		t.Fatal(err)
	}
	received := make(map[string]int)
	for range count * len(inputs) {
		var m map[string]string
		if err := wsjson.Read(ctx, peer, &m); err != nil {
			t.Fatal(err)
		}
		if len(m) != 1 {
			t.Fatalf("bad message length %d", len(m))
		}
		for kind, value := range m {
			if value != inputs[kind] {
				t.Fatalf("corrupted %q message", kind)
			}
			received[kind]++
		}
	}
	writers.Wait()
	for kind := range inputs {
		if received[kind] != count {
			t.Fatalf("received %d %q messages", received[kind], kind)
		}
	}
	select {
	case e := <-s.Events():
		if e.Kind != EventTranscript || e.Text != "stop" {
			t.Fatalf("unexpected event: %+v", e)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
