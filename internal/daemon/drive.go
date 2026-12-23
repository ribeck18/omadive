package daemon

import (
	"log"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/ipc"
)

// Drive mode visuals: the agent's pointer glides instead of teleporting, the
// overlay draws it as the companion's pointer, and the real cursor is hidden meanwhile.

// glidePointer is the agent's Pointer. Long moves ease out over a short
// glide so the drawn cursor and the real one travel together.
type glidePointer struct {
	d *Daemon
	h *hypr.Client

	mu     sync.Mutex
	flight flight // what the overlay is drawing, in global logical coordinates
}

// flight mirrors the overlay's animation closely enough to time a press.
type flight struct {
	fromX, fromY, toX, toY float64
	start                  time.Time
	length                 time.Duration
}

func (f flight) at(now time.Time) (float64, float64) {
	t := 1.0
	if f.length > 0 {
		t = min(1, max(0, float64(now.Sub(f.start))/float64(f.length)))
	}
	e := t * t * t * (t*(6*t-15) + 10) // minimum jerk, as in Pill.qml
	return f.fromX + (f.toX-f.fromX)*e, f.fromY + (f.toY-f.fromY)*e
}

const (
	// Far enough that the drawn pointer and its glow can't cover the pixels
	// compared around a target before the press.
	standoff   = 90
	approachMs = 180
	landingMs  = 90
	maxFlight  = 350
)

func flightMs(dist float64, least int) int {
	return int(min(maxFlight, max(float64(least), 90+0.17*dist)))
}

// drawing reports whether an overlay is there to animate anything.
func (d *Daemon) drawing() bool {
	d.mu.Lock()
	on := d.cfg.PillEnabled
	d.mu.Unlock()
	return on && d.server.Subscribers() > 0
}

// position returns where the pointer is drawn now. Between tasks that is the
// companion's corner of the screen.
func (g *glidePointer) position(now time.Time) (float64, float64) {
	g.d.cursorMu.Lock()
	driving := g.d.driving
	g.d.cursorMu.Unlock()
	if driving && !g.flight.start.IsZero() {
		return g.flight.at(now)
	}
	if m, err := g.h.FocusedMonitor(); err == nil {
		if boxes := g.d.companionOn(m); len(boxes) > 0 {
			b := boxes[0]
			return float64(b.Min.X+b.Max.X) / 2, float64(b.Min.Y+b.Max.Y) / 2
		}
	}
	return g.flight.toX, g.flight.toY
}

// fly animates the drawn pointer, stopping short of the target if asked, and
// returns the time until it arrives. The overlay redirects a flight smoothly.
func (g *glidePointer) fly(x, y, short float64, least int) time.Duration {
	if !g.d.drawing() {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	fx, fy := g.position(now)
	dist := math.Hypot(x-fx, y-fy)
	if short > 0 {
		if dist <= short {
			return 0
		}
		k := (dist - short) / dist
		x, y, dist = fx+(x-fx)*k, fy+(y-fy)*k, dist-short
	}
	ms := flightMs(dist, least)
	if dist < 2 {
		ms = 0
	}
	g.d.cursorMu.Lock()
	g.d.driving = true
	g.d.cursorMu.Unlock()
	g.flight = flight{fromX: fx, fromY: fy, toX: x, toY: y, start: now, length: time.Duration(ms) * time.Millisecond}
	g.d.publishCursor(x, y, ms)
	return g.flight.length
}

// Approach heads for a likely target while its exact position is looked up.
func (g *glidePointer) Approach(x, y float64) {
	g.d.beginDrive()
	g.fly(x, y, standoff, approachMs)
}

func (g *glidePointer) CursorPos() (float64, float64, error) { return g.h.CursorPos() }

// A verified click needs to inspect the actual hovered control before the
// companion is drawn over it. grim excludes the real hardware pointer.
func (g *glidePointer) MoveUnpublished(x, y float64) error {
	g.d.beginDrive()
	return g.h.MoveCursor(x, y)
}

func (g *glidePointer) ShowPosition(x, y float64) time.Duration {
	return g.fly(x, y, 0, landingMs)
}

func (g *glidePointer) MoveCursor(x, y float64) error {
	g.d.beginDrive()
	g.d.mu.Lock()
	fast, maxMs := g.d.cfg.Direct() && g.d.cfg.FastCursor, g.d.cfg.CursorGlideMs
	g.d.mu.Unlock()
	if fast {
		// Warp exactly once. Publish queues to subscribers without waiting for
		// the overlay to render, preserving move order even during a drag.
		if err := g.h.MoveCursor(x, y); err != nil {
			return err
		}
		g.fly(x, y, 0, landingMs)
		return nil
	}
	fx, fy, err := g.h.CursorPos()
	dist := math.Hypot(x-fx, y-fy)
	if err != nil || maxMs <= 0 || dist < 6 {
		g.d.publishCursor(x, y, 0)
		return g.h.MoveCursor(x, y)
	}
	// Short hops are quicker: ~0.1 ms per px, between 45 ms and the cap.
	ms := int(math.Min(float64(maxMs), math.Max(45, dist*0.1)))
	g.d.publishCursor(x, y, ms)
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
// there to draw the companion's pointer in its place.
func (d *Daemon) beginDrive() {
	d.mu.Lock()
	hide := d.cfg.HideCursor && d.cfg.PillEnabled
	d.mu.Unlock()
	d.cursorMu.Lock()
	d.stopSettling()
	d.cursorMu.Unlock()
	if !hide || d.server.Subscribers() == 0 {
		return
	}
	d.cursorMu.Lock()
	defer d.cursorMu.Unlock()
	if d.cursorHidden {
		return
	}
	if err := os.WriteFile(cursorMarker(), nil, 0o600); err != nil {
		log.Printf("cursor recovery marker: %v", err)
		return
	}
	d.cursorHidden = true
	if err := d.hypr.Eval(`hl.config({cursor={invisible=true}})`); err != nil {
		log.Printf("hide cursor: %v", err)
	}
}

// lingerTime matches lingerMs in Pill.qml.
const lingerTime = 1500 * time.Millisecond

// settleDrive ends a drive that finished normally. The overlay's pointer waits
// a moment before it goes home, so the real cursor stays hidden until then
// instead of appearing on top of it. Touching the mouse shows it at once.
func (d *Daemon) settleDrive() {
	d.cursorMu.Lock()
	defer d.cursorMu.Unlock()
	if d.settling != nil {
		return
	}
	if !d.cursorHidden {
		d.finishDrive()
		return
	}
	x, y, err := d.hypr.CursorPos()
	if err != nil {
		d.finishDrive()
		return
	}
	stop := make(chan struct{})
	d.settling = stop
	go func() {
		tick := time.NewTicker(30 * time.Millisecond)
		defer tick.Stop()
		for start := time.Now(); time.Since(start) < lingerTime; {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			if nx, ny, err := d.hypr.CursorPos(); err != nil || math.Hypot(nx-x, ny-y) > 1 {
				break
			}
		}
		d.cursorMu.Lock()
		defer d.cursorMu.Unlock()
		if d.settling == stop { // no newer drive took over
			d.finishDrive()
		}
	}()
}

// stopSettling needs cursorMu.
func (d *Daemon) stopSettling() {
	if d.settling != nil {
		close(d.settling)
		d.settling = nil
	}
}

// endDrive shows the real cursor again.
func (d *Daemon) endDrive() {
	d.cursorMu.Lock()
	defer d.cursorMu.Unlock()
	d.finishDrive()
}

// finishDrive needs cursorMu.
func (d *Daemon) finishDrive() {
	d.stopSettling()
	d.driving = false
	if !d.cursorHidden {
		return
	}
	d.cursorHidden = !d.showCursor()
}

func (d *Daemon) showCursor() bool {
	if err := d.hypr.Eval(`hl.config({cursor={invisible=false}})`); err != nil {
		log.Printf("show cursor: %v", err)
		return false // keep the marker for repair on the next start
	}
	_ = os.Remove(cursorMarker())
	return true
}

// repairCursor undoes a hidden cursor left behind by a crashed daemon.
func (d *Daemon) repairCursor() {
	if _, err := os.Stat(cursorMarker()); err == nil {
		log.Printf("restoring the cursor hidden by a previous run")
		d.showCursor()
	}
}

// warpSlack is how close (logical px) the cursor must be to a warp target.
const warpSlack = 3

// atWarpTarget reports whether the cursor sits where Hyprland puts it when it
// warps on a focus or workspace change: the middle of the focused window, or
// of the focused monitor when there is no window. A hand on the mouse almost
// never lands there to the pixel. With follow_mouse, a real move that changes
// focus leaves the cursor wherever the user put it, so it still counts, which
// is why this does not simply forgive any move near a focus event.
func (d *Daemon) atWarpTarget() bool {
	x, y, err := d.hypr.CursorPos()
	if err != nil {
		return false
	}
	w, _ := d.hypr.ActiveWindow()
	var m *hypr.Monitor
	if fm, err := d.hypr.FocusedMonitor(); err == nil {
		m = &fm
	}
	return nearWarpTarget(x, y, w, m)
}

func nearWarpTarget(x, y float64, w *hypr.Window, m *hypr.Monitor) bool {
	near := func(cx, cy float64) bool { return math.Abs(x-cx) <= warpSlack && math.Abs(y-cy) <= warpSlack }
	if w != nil && w.Size[0] > 0 && w.Size[1] > 0 &&
		near(float64(w.At[0])+float64(w.Size[0])/2, float64(w.At[1])+float64(w.Size[1])/2) {
		return true
	}
	if m != nil {
		lw, lh := m.LogicalSize()
		if near(float64(m.X)+lw/2, float64(m.Y)+lh/2) {
			return true
		}
	}
	return false
}
