package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/cdp"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/stream"
)

func TestDevToolsPollIgnoresOneMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		answers := []bool{false, true, true, false, true, false, false, false, true}
		var changes []bool
		done := make(chan struct{})
		go func() {
			defer close(done)
			pollDevTools(ctx, false, func(context.Context) bool {
				a := answers[0]
				if answers = answers[1:]; len(answers) == 0 {
					answers = []bool{true}
				}
				return a
			}, func(up bool) { changes = append(changes, up) })
		}()
		time.Sleep(12 * devToolsPoll)
		cancel()
		<-done
		if !slices.Equal(changes, []bool{true, false, true}) {
			t.Fatal(changes)
		}
	})
}

type toolSession struct {
	testSession
	tools chan []stream.ToolDecl
}

func (s *toolSession) UpdateTools(_ context.Context, tools []stream.ToolDecl) error {
	s.tools <- tools
	return nil
}

func TestDevToolsUpdateToolsAndPrompt(t *testing.T) {
	t.Parallel() // waits for one real poll
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("{}")) }))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	port, _ := strconv.Atoi(u.Port())
	cfg := config.Default()
	cfg.Provider = "openai"
	d := &Daemon{cfg: cfg, hands: &agent.Hands{}}
	if d.devToolsUp(t.Context()) {
		t.Fatal("no browser client")
	}
	d.hands.Browser = cdp.New(port)
	if !d.devToolsUp(t.Context()) {
		t.Fatal("endpoint not detected")
	}

	c := &directController{d: d, render: func(up bool) string { return stream.DesktopPrompt("", "", "", up) }}
	c.setDevTools(true)
	if !c.devTools || !strings.Contains(c.prompt, "DevTools") {
		t.Fatal("prompt lacks DevTools")
	}
	c.setDevTools(false)
	if c.devTools || c.prompt == "" || strings.Contains(c.prompt, "DevTools") {
		t.Fatal("prompt still offers DevTools")
	}

	// The real poll interval, once.
	ctx, cancel := context.WithTimeout(t.Context(), 3*devToolsPoll)
	defer cancel()
	s := &toolSession{tools: make(chan []stream.ToolDecl, 1)}
	r := &directRun{directController: c}
	done := make(chan struct{})
	go func() { defer close(done); r.watchDevTools(ctx, s, false) }()
	select {
	case tools := <-s.tools:
		if len(tools) != len(stream.DesktopTools("openai", true)) {
			t.Fatal(tools)
		}
	case <-ctx.Done():
		t.Fatal("browser start not noticed")
	}
	cancel()
	<-done
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.devTools {
		t.Fatal("controller not updated")
	}
}
