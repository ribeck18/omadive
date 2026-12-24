package daemon

import (
	"context"
	"log"
	"time"

	"github.com/ribeck18/omadive/internal/stream"
)

// Chromium can start, quit or restart with its debug port while a session is
// open. A refused localhost connection costs next to nothing.
const devToolsPoll = 3 * time.Second

func (d *Daemon) devToolsUp(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	return d.hands != nil && d.hands.Browser != nil && d.hands.Browser.Available(ctx)
}

// watchDevTools keeps the offered tools in step with the browser. A decision
// already in flight keeps the tools it started with. Fast-loop sessions keep
// a stable plain-command prompt and no JSON tools, so CDP toggles never churn
// them.
func (r *directRun) watchDevTools(ctx context.Context, s stream.Session, up bool) {
	if r.fastLoop || isFastSession(s) {
		return
	}
	tools, ok := s.(stream.ToolUpdater)
	if !ok {
		return
	}
	pollDevTools(ctx, up, r.d.devToolsUp, func(up bool) {
		log.Printf("browser DevTools available=%t", up)
		_ = tools.UpdateTools(ctx, stream.DesktopTools(r.d.cfg.Provider, up)) // only fails once ctx has ended
		r.directController.setDevTools(up)
	})
}

// pollDevTools reports changes until ctx ends. One missed answer can be a
// busy browser, so only two in a row count as gone.
func pollDevTools(ctx context.Context, up bool, probe func(context.Context) bool, changed func(bool)) {
	t := time.NewTicker(devToolsPoll)
	defer t.Stop()
	misses := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		found := probe(ctx)
		if ctx.Err() != nil {
			return
		}
		if found {
			misses = 0
		} else {
			misses++
		}
		if found == up || !found && misses < 2 {
			continue
		}
		up = found
		changed(up)
	}
}

func (c *directController) setDevTools(up bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.devTools == up {
		return
	}
	c.devTools = up
	if c.fastLoop {
		return
	}
	c.rebuildPrompt()
}
