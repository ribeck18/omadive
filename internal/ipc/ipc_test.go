package ipc

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

// QML uses these exact keys and must see zero values when sharing stops.
func TestStreamStatusWireFormat(t *testing.T) {
	for _, s := range []Status{
		{Provider: "openai", AlwaysLive: true, StreamConnected: true, StreamFPS: 4.5},
		{Provider: "openai", StreamConnected: true},
		{Provider: "openrouter", STT: "inworld", AlwaysLive: true, AlwaysOn: true, StreamConnected: true, StreamFPS: 3.5},
		{Provider: "openrouter", STT: "local", AlwaysLive: false, AlwaysOn: false},
	} {
		data, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(data, &got); err != nil {
			t.Fatal(err)
		}
		if got["provider"] != s.Provider || got["always_live"] != s.AlwaysLive ||
			got["always_on"] != s.AlwaysOn ||
			got["stream_connected"] != s.StreamConnected || got["stream_fps"] != s.StreamFPS {
			t.Errorf("unexpected stream status %s", data)
		}
		if s.STT != "" && got["stt"] != s.STT {
			t.Errorf("unexpected stt in %s", data)
		}
		if _, hasUsage := got["usage"]; hasUsage {
			t.Errorf("unexpected usage in %s", data)
		}
	}
}

func TestCallAndSubscribe(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "c.sock")
	t.Setenv("OMADIVE_SOCKET", sock)
	srv, err := Listen(sock, func(r Request) Reply {
		if r.Cmd == "ping" {
			return Reply{OK: true, Version: "test"}
		}
		return Reply{OK: false, Error: "unknown"}
	}, func() Status { return Status{State: "idle"} })
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rep, err := Call(ctx, Request{Cmd: "ping"})
	if err != nil || rep.Version != "test" {
		t.Fatalf("ping: %v %+v", err, rep)
	}
	if _, err := Call(ctx, Request{Cmd: "nope"}); err == nil {
		t.Fatal("expected error")
	}

	got := make(chan Event, 4)
	sctx, scancel := context.WithCancel(ctx)
	go Subscribe(sctx, func(e Event) { got <- e })
	first := <-got
	if first.Type != "status" || first.Status.State != "idle" {
		t.Fatalf("first event %+v", first)
	}
	time.Sleep(50 * time.Millisecond)
	srv.Publish(Event{Type: "reply", Text: "hi"})
	select {
	case e := <-got:
		if e.Text != "hi" {
			t.Fatalf("got %+v", e)
		}
	case <-time.After(time.Second):
		t.Fatal("no event")
	}
	scancel()

	if _, err := Listen(sock, nil, nil); err == nil {
		t.Fatal("second listen should fail while running")
	}
}
