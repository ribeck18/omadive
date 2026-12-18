package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/llm"
)

func TestProviderPins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "providers.json")
	p := LoadPins(path)
	if !p.Observe("m", "amazon-bedrock") {
		t.Fatal("first provider not pinned")
	}
	if p.Observe("m", "amazon-bedrock") {
		t.Fatal("same provider reported as a change")
	}
	// A one-off fallback doesn't move the pin; the same other provider
	// serving three calls in a row does.
	p.Observe("m", "google-vertex")
	p.Observe("m", "amazon-bedrock")
	p.Observe("m", "google-vertex")
	p.Observe("m", "google-vertex")
	if got := p.Get("m"); got != "amazon-bedrock" {
		t.Fatalf("pin moved early to %q", got)
	}
	if !p.Observe("m", "google-vertex") || p.Get("m") != "google-vertex" {
		t.Fatalf("pin didn't move: %q", p.Get("m"))
	}
	if got := LoadPins(path).Get("m"); got != "google-vertex" {
		t.Fatalf("saved pin %q", got)
	}
}

// TestCompletePinsFirstProvider: the first call goes out unpinned, every
// later one asks for the provider that served it.
func TestCompletePinsFirstProvider(t *testing.T) {
	var mu sync.Mutex
	var orders [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/providers" {
			w.Write([]byte(`{"data":[{"name":"Moonshot AI","slug":"moonshotai"}]}`))
			return
		}
		var req llm.Request
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		var o []string
		if req.Provider != nil {
			o = req.Provider.Order
		}
		orders = append(orders, o)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(`data: {"provider":"Moonshot AI","choices":[{"delta":{"content":"ok"}}]}` + "\n\ndata: [DONE]\n\n"))
	}))
	defer srv.Close()
	ag := &Agent{LLM: llm.New(srv.URL, "k"), Settings: Settings{Model: "m", ProviderSort: "latency"}}
	msgs := []llm.Message{{Role: "user", Content: "hi"}}
	if _, err := ag.complete(context.Background(), "m", false, msgs, nil, llm.Handler{}, 10); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for ag.pins().Get("m") == "" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := ag.complete(context.Background(), "m", false, msgs, nil, llm.Handler{}, 10); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	o0, o1 := orders[0], orders[1]
	mu.Unlock()
	if len(o0) != 0 || strings.Join(o1, ",") != "moonshotai" {
		t.Fatalf("orders %q %q", o0, o1)
	}

	// An explicit provider_order wins over pins.
	ag.Settings.ProviderOrder = []string{"anthropic"}
	if _, err := ag.complete(context.Background(), "m", false, msgs, nil, llm.Handler{}, 10); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(orders[2], ",") != "anthropic" {
		t.Fatalf("explicit order ignored: %q", orders[2])
	}
}
