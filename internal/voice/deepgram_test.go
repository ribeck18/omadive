package voice

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestBuildDeepgramURL(t *testing.T) {
	u, err := buildDeepgramURL(deepgramConfig{
		Model:    "nova-3",
		Language: "en",
		Keyterms: []string{"Omadive", "git", "Omadive", "  "},
	})
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(u)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Scheme != "wss" || parsed.Host != "api.deepgram.com" || parsed.Path != "/v1/listen" {
		t.Fatalf("unexpected url: %s", u)
	}
	q := parsed.Query()
	for k, want := range map[string]string{
		"model":           "nova-3",
		"language":        "en",
		"encoding":        "linear16",
		"sample_rate":     "16000",
		"channels":        "1",
		"interim_results": "true",
		"smart_format":    "true",
		"punctuate":       "true",
	} {
		if got := q.Get(k); got != want {
			t.Errorf("param %s = %q, want %q", k, got, want)
		}
	}
	kts := q["keyterm"]
	if len(kts) != 2 || kts[0] != "Omadive" || kts[1] != "git" {
		t.Fatalf("keyterms = %q, want [Omadive git]", kts)
	}

	// Nova-2 must not send keyterm (Deepgram returns HTTP 400).
	u2, err := buildDeepgramURL(deepgramConfig{
		Model:    "nova-2",
		Language: "en",
		Keyterms: []string{"Omadive"},
	})
	if err != nil {
		t.Fatal(err)
	}
	p2, _ := url.Parse(u2)
	if len(p2.Query()["keyterm"]) != 0 {
		t.Fatalf("nova-2 should not include keyterm: %s", u2)
	}
}

func TestFloat32ToPCM16(t *testing.T) {
	b := float32ToPCM16([]float32{-1.5, -1, 0, 0.5, 1, 2})
	if len(b) != 12 {
		t.Fatalf("len %d", len(b))
	}
	want := []int16{-32767, -32767, 0, 16384, 32767, 32767}
	for i, w := range want {
		got := int16(binary.LittleEndian.Uint16(b[i*2:]))
		if got != w {
			t.Errorf("sample %d: got %d, want %d", i, got, w)
		}
	}
}

func TestDeepgramStreamLivePartialsAndFinalize(t *testing.T) {
	var (
		gotAuth  string
		gotModel string
		gotBytes int
		gotFin   bool
		gotClose bool
		serverMu sync.Mutex
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverMu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotModel = r.URL.Query().Get("model")
		serverMu.Unlock()

		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()

		sendJSON := func(v any) {
			b, _ := json.Marshal(v)
			_ = c.Write(r.Context(), websocket.MessageText, b)
		}
		msg := func(text string, isFinal, fromFin bool) map[string]any {
			return map[string]any{
				"type":          "Results",
				"is_final":      isFinal,
				"from_finalize": fromFin,
				"channel": map[string]any{
					"alternatives": []map[string]any{{"transcript": text}},
				},
			}
		}

		frames := 0
		for {
			typ, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				serverMu.Lock()
				gotBytes += len(data)
				serverMu.Unlock()
				frames++
				switch frames {
				case 1:
					sendJSON(msg("open google", false, false))
				case 2:
					sendJSON(msg("Open Google Chrome", true, false))
				case 3:
					sendJSON(msg("and search", false, false))
				}
				continue
			}
			var ctrl struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(data, &ctrl)
			switch ctrl.Type {
			case "Finalize":
				serverMu.Lock()
				gotFin = true
				serverMu.Unlock()
				sendJSON(msg("and search for cats.", true, true))
			case "CloseStream":
				serverMu.Lock()
				gotClose = true
				serverMu.Unlock()
				sendJSON(map[string]any{"type": "Metadata", "duration": 1.5})
				c.Close(websocket.StatusNormalClosure, "done")
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	var (
		partMu   sync.Mutex
		partials []string
	)
	preRoll := make([]float32, 400)
	chunk1 := make([]float32, 800)
	chunk2 := make([]float32, 800)

	st := newDeepgramStream(context.Background(), deepgramConfig{
		URL:      wsURL,
		APIKey:   "test-key-123",
		Model:    "nova-3",
		Language: "en",
	}, preRoll, 400, func(raw string) {
		partMu.Lock()
		partials = append(partials, raw)
		partMu.Unlock()
	})
	st.Send(chunk1)
	time.Sleep(40 * time.Millisecond)
	st.Send(chunk2)
	time.Sleep(40 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	got, err := st.Finish(ctx)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	want := "Open Google Chrome and search for cats."
	if got != want {
		t.Fatalf("final = %q, want %q", got, want)
	}

	serverMu.Lock()
	defer serverMu.Unlock()
	if gotAuth != "Token test-key-123" {
		t.Errorf("auth header = %q", gotAuth)
	}
	if gotModel != "nova-3" {
		t.Errorf("model = %q", gotModel)
	}
	if gotBytes != (len(preRoll)+len(chunk1)+len(chunk2))*2 {
		t.Errorf("sent bytes = %d, want %d", gotBytes, (len(preRoll)+len(chunk1)+len(chunk2))*2)
	}
	if !gotFin || !gotClose {
		t.Errorf("expected Finalize and CloseStream, got fin=%v close=%v", gotFin, gotClose)
	}

	partMu.Lock()
	defer partMu.Unlock()
	if len(partials) < 2 {
		t.Fatalf("expected live partials, got %q", partials)
	}
	if partials[0] != "open google" {
		t.Errorf("first partial = %q", partials[0])
	}
}

func TestDeepgramStreamAuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Invalid credentials", http.StatusUnauthorized)
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	st := newDeepgramStream(context.Background(), deepgramConfig{
		URL:    wsURL,
		APIKey: "bad-key",
	}, make([]float32, 400), 400, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := st.Finish(ctx)
	if err == nil || !strings.Contains(err.Error(), "rejected the API key") {
		t.Fatalf("expected auth error, got %v", err)
	}
}

func TestDeepgramStreamCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			if _, _, err := c.Read(r.Context()); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	st := newDeepgramStream(context.Background(), deepgramConfig{
		URL:    wsURL,
		APIKey: "k",
	}, make([]float32, 800), 800, nil)
	st.Send(make([]float32, 800))
	st.Cancel()
	select {
	case <-st.done:
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not shut down after Cancel")
	}
}

func TestNewDeepgramRequiresAPIKey(t *testing.T) {
	_, err := New(Config{
		ModelsDir:   t.TempDir(),
		STTProvider: "deepgram",
	})
	if err == nil || !strings.Contains(err.Error(), "no API key") {
		t.Fatalf("expected missing API key error, got %v", err)
	}
}

func TestNewUnknownSTTProvider(t *testing.T) {
	_, err := New(Config{
		ModelsDir:   t.TempDir(),
		STTProvider: "bogus",
	})
	if err == nil || !strings.Contains(err.Error(), "unknown stt_provider") {
		t.Fatalf("expected unknown stt_provider error, got %v", err)
	}
}

func TestDeepgramEngineLiveWiring(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		send := func(v any) {
			b, _ := json.Marshal(v)
			_ = c.Write(r.Context(), websocket.MessageText, b)
		}
		res := func(text string, isFinal bool) map[string]any {
			return map[string]any{
				"type":     "Results",
				"is_final": isFinal,
				"channel":  map[string]any{"alternatives": []map[string]any{{"transcript": text}}},
			}
		}
		chunks := 0
		for {
			typ, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				chunks++
				if chunks == 2 {
					send(res("do a git", false))
				}
				continue
			}
			var ctrl struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(data, &ctrl)
			if ctrl.Type == "Finalize" {
				send(res("Do a git pull.", true))
			} else if ctrl.Type == "CloseStream" {
				send(map[string]any{"type": "Metadata"})
				c.Close(websocket.StatusNormalClosure, "done")
				return
			}
		}
	}))
	defer srv.Close()

	sctx, scancel := context.WithCancel(context.Background())
	e := &Engine{
		cfg:         Config{STTProvider: "deepgram"},
		useDeepgram: true,
		dgCfg: deepgramConfig{
			URL:      "ws" + strings.TrimPrefix(srv.URL, "http"),
			APIKey:   "k",
			Model:    "nova-3",
			Language: "en",
		},
		streamCtx:    sctx,
		streamCancel: scancel,
		ring:         newRing(ringSeconds * sampleRate),
		events:       make(chan Event, 64),
		partStop:     make(chan struct{}),
	}
	e.proc = newProcessor(e)
	defer e.Close()

	if got := e.Provider(); got != "deepgram (nova-3)" {
		t.Fatalf("Provider() = %q", got)
	}

	// Include speech buffered before VAD starts and stream each new chunk.
	e.ring.Write(make([]float32, chunkSamples*5))
	st := e.startDeepgramStream(0, e.ring.Pos(), e.ListenGen())
	defer st.Cancel()
	for range 4 {
		e.ring.Write(make([]float32, chunkSamples))
		st.SendFromRing(e.ring, e.ring.Pos())
	}
	select {
	case ev := <-e.events:
		if ev.Type != Partial || ev.Text != "do a git" {
			t.Fatalf("partial before finalization = %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no live partial before finalization")
	}
	got, err := st.Finish(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got != "Do a git pull." {
		t.Fatalf("final = %q, want %q", got, "Do a git pull.")
	}

}

func TestEmitPartialWithoutDelayOrAddressing(t *testing.T) {
	e := &Engine{events: make(chan Event, 16)}
	gen := e.partGen.Load()
	lgen := e.ListenGen()
	e.emitPartial(" ", gen, lgen)
	e.emitPartial("Stop", gen, lgen)
	e.emitPartial("Stop", gen, lgen)
	e.emitPartial("Omadive scroll down", gen, lgen)
	e.emitPartial("just talking here", gen, lgen)
	e.newUtterance()
	e.emitPartial("stale text ignored", gen, lgen)
	for _, want := range []string{"Stop", "Omadive scroll down", "just talking here"} {
		select {
		case ev := <-e.events:
			if ev.Type != Partial || ev.Text != want || ev.Value != 0 {
				t.Fatalf("partial = %+v, want %q", ev, want)
			}
		default:
			t.Fatalf("missing %q", want)
		}
	}
	if len(e.events) != 0 {
		t.Fatalf("unexpected event %+v", <-e.events)
	}
}
