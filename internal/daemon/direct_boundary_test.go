package daemon

import (
	"context"
	"sync"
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

	var watchMu sync.Mutex
	var watches []context.Context
	d.watchFastPointers = func(ctx context.Context) (<-chan struct{}, int, int) {
		watchMu.Lock()
		watches = append(watches, ctx)
		watchMu.Unlock()
		return make(chan struct{}, 1), 1, 0
	}
	watchSnapshot := func() (total, active int, list []context.Context) {
		watchMu.Lock()
		defer watchMu.Unlock()
		list = append([]context.Context(nil), watches...)
		for _, ctx := range list {
			if ctx.Err() == nil {
				active++
			}
		}
		return len(list), active, list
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
	boundaryWait(t, "first task watching", func() bool {
		total, active, _ := watchSnapshot()
		return total == 1 && active == 1 && d.snapshot().State == "thinking"
	})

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
	total, active, list := watchSnapshot()
	if total != 2 || active != 1 || list[0].Err() == nil || list[1].Err() != nil || d.snapshot().State != "thinking" {
		t.Fatalf("after warm begin: total=%d active=%d state=%q", total, active, d.snapshot().State)
	}
	d.cursorMu.Unlock()
	unlocked = true
	time.Sleep(50 * time.Millisecond) // let the parked completion finish
	total, active, list = watchSnapshot()
	if total != 2 || active != 1 || list[0].Err() == nil || list[1].Err() != nil || d.snapshot().State != "thinking" {
		t.Fatalf("completion undid the new task: total=%d active=%d state=%q", total, active, d.snapshot().State)
	}

	s.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "d2", Args: []byte("{}")}
	boundaryWait(t, "second task idle and unwatched", func() bool {
		total, active, list := watchSnapshot()
		return total == 2 && active == 0 && list[0].Err() != nil && list[1].Err() != nil && d.snapshot().State == "idle"
	})
}
