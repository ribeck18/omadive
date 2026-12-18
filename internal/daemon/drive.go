package daemon

import (
	"log"
	"math"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/ipc"
)

// Drive mode visuals: the agent's pointer glides instead of teleporting, the
// overlay draws it as the fairy, and the real cursor is hidden meanwhile.

// glidePointer is the agent's Pointer. Long moves ease out over a short
// glide so the fairy cursor and the real one travel together.
type glidePointer struct {
	d       *Daemon
	h       *hypr.Client
	gliding atomic.Bool
}

func (g *glidePointer) CursorPos() (float64, float64, error) { return g.h.CursorPos() }

func (g *glidePointer) MoveCursor(x, y float64) error {
	g.d.beginDrive()
	fx, fy, err := g.h.CursorPos()
	dist := math.Hypot(x-fx, y-fy)
	maxMs := g.d.cfg.CursorGlideMs
	if err != nil || maxMs <= 0 || dist < 6 {
		g.d.publishCursor(x, y, 0)
		return g.h.MoveCursor(x, y)
	}
	// Short hops are quicker: ~0.1 ms per px, between 45 ms and the cap.
	ms := int(math.Min(float64(maxMs), math.Max(45, dist*0.1)))
	g.d.publishCursor(x, y, ms)
	g.gliding.Store(true)
	defer g.gliding.Store(false)
	const frame = 8 * time.Millisecond
	steps := max(1, ms/int(frame/time.Millisecond))
	t0 := time.Now()
	for i := 1; i < steps; i++ {
		t := float64(i) / float64(steps)
		e := 1 - math.Pow(1-t, 3) // ease-out cubic
		if err := g.h.MoveCursor(fx+(x-fx)*e, fy+(y-fy)*e); err != nil {
			break
		}
		if wait := time.Duration(i)*frame - time.Since(t0); wait > 0 {
			time.Sleep(wait)
		}
	}
	return g.h.MoveCursor(x, y)
}

func (d *Daemon) publishCursor(x, y float64, ms int) {
	d.server.Publish(ipc.Event{Type: "cursor", X: &x, Y: &y, Ms: ms})
}

// cursorMarker records that Omadive hid the cursor, so a crash mid-task can be
// repaired on the next start.
func cursorMarker() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "omadive", "cursor-hidden")
}

// beginDrive hides the real cursor once per task, when the overlay is
// there to draw the fairy in its place.
func (d *Daemon) beginDrive() {
	if !d.cfg.HideCursor || !d.cfg.PillEnabled || d.server.Subscribers() == 0 {
		return
	}
	if !d.cursorHidden.CompareAndSwap(false, true) {
		return
	}
	_ = os.WriteFile(cursorMarker(), nil, 0o600)
	if err := d.hypr.Eval(`hl.config({cursor={invisible=true}})`); err != nil {
		log.Printf("hide cursor: %v", err)
	}
}

// endDrive shows the real cursor again.
func (d *Daemon) endDrive() {
	if !d.cursorHidden.CompareAndSwap(true, false) {
		return
	}
	d.showCursor()
}

func (d *Daemon) showCursor() {
	if err := d.hypr.Eval(`hl.config({cursor={invisible=false}})`); err != nil {
		log.Printf("show cursor: %v", err)
	}
	_ = os.Remove(cursorMarker())
}

// repairCursor undoes a hidden cursor left behind by a crashed daemon.
func (d *Daemon) repairCursor() {
	if _, err := os.Stat(cursorMarker()); err == nil {
		log.Printf("restoring the cursor hidden by a previous run")
		d.showCursor()
	}
}
