package daemon

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/stream"
)

func boundaryWait(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", desc)
}

// A done that is still settling the cursor must not let the next typed request
// lose its pointer watch or its thinking state. Holding cursorMu parks the
// completion after it publishes ready; the old code only went idle after it.
func TestWarmTypedBeginDuringTaskCompletionKeepsWatchAndThinking(t *testing.T) {
	cfg := config.Default()
	cfg.Provider = "openai"
	cfg.StopOnMouseMove = false
	d, p, _, _ := setupFastDirect(t, cfg)

	var activeWatch atomic.Int32
	d.watchFastPointers = func(ctx context.Context) (<-chan struct{}, int, int) {
		activeWatch.Add(1)
		go func() {
			<-ctx.Done()
			activeWatch.Add(-1)
		}()
		return make(chan struct{}, 1), 1, 0
	}
	if rep := d.handle(ipc.Request{Cmd: "live"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	boundaryWait(t, "warm idle session", func() bool {
		st := d.snapshot()
		return st.StreamConnected && st.State == "idle"
	})
	if rep := d.handle(ipc.Request{Cmd: "ask", Text: "first"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	boundaryWait(t, "first task watching", func() bool { return activeWatch.Load() == 1 && d.snapshot().State == "thinking" })

	d.cursorMu.Lock()
	unlocked := false
	defer func() {
		if !unlocked {
			d.cursorMu.Unlock()
		}
	}()
	s := p.list()[0]
	d.direct.mu.Lock()
	onEvent := d.direct.current.loop.OnEvent
	d.direct.mu.Unlock()
	go onEvent(agent.Event{Kind: "done"})
	boundaryWait(t, "completion published", func() bool {
		d.direct.mu.Lock()
		defer d.direct.mu.Unlock()
		return d.direct.current.ready
	})

	// The completion is parked in settleDrive. Ready is public, so a warm
	// typed request may reuse the session now.
	if rep := d.handle(ipc.Request{Cmd: "ask", Text: "second"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	if n := len(p.list()); n != 1 {
		t.Fatalf("typed request opened session %d instead of reusing the warm one", n)
	}
	if activeWatch.Load() != 1 || d.snapshot().State != "thinking" {
		t.Fatalf("after warm begin: watch=%d state=%q", activeWatch.Load(), d.snapshot().State)
	}
	d.cursorMu.Unlock()
	unlocked = true
	time.Sleep(50 * time.Millisecond) // let the parked completion finish
	if activeWatch.Load() != 1 || d.snapshot().State != "thinking" {
		t.Fatalf("completion undid the new task: watch=%d state=%q", activeWatch.Load(), d.snapshot().State)
	}

	s.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "d2", Args: []byte("{}")}
	boundaryWait(t, "second task idle and unwatched", func() bool { return activeWatch.Load() == 0 && d.snapshot().State == "idle" })
}
