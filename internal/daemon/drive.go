package daemon

import (
	"context"
	"image"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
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

// flight estimates the remaining distance when a move is redirected.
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

func pointerSpeedScale(speed string) float64 {
	switch speed {
	case "instant":
		return 0
	case "fast":
		return 0.5
	case "slow":
		return 1.8
	default:
		return 1
	}
}

// Once verification finishes, shorten the remaining trip instead of
// starting another full glide. Keep input independent of the animation.
func flightMsFor(dist float64, speed string, landing bool) int {
	if dist < 2 {
		return 0
	}
	ms := min(120, 35+0.07*dist)
	if landing {
		ms = min(48, 18+0.024*dist)
	}
	return int(math.Round(ms * pointerSpeedScale(speed)))
}

func glideMsFor(dist float64, maxMs int, speed string) int {
	if maxMs <= 0 || dist < 6 {
		return 0
	}
	scale := pointerSpeedScale(speed)
	if scale == 0 {
		return 0
	}
	scaledMax := max(1, int(math.Round(float64(maxMs)*scale)))
	scaledMin := max(1, int(math.Round(45*scale)))
	return int(math.Min(float64(scaledMax), math.Max(float64(scaledMin), dist*0.1*scale)))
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

// fly redirects the overlay, leaving clearance for upcoming captures.
func (g *glidePointer) fly(x, y, short float64, landing bool) {
	if !g.d.drawing() {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.d.mu.Lock()
	speed := g.d.cfg.PointerSpeedName()
	g.d.mu.Unlock()
	if short > 0 && speed == "instant" {
		return // only publish the final position
	}
	now := time.Now()
	fx, fy := g.position(now)
	dist := math.Hypot(x-fx, y-fy)
	if short > 0 {
		if dist <= short {
			return
		}
		// Don't hide the real pointer for a skipped approach.
		g.d.beginDrive()
		k := (dist - short) / dist
		x, y, dist = fx+(x-fx)*k, fy+(y-fy)*k, dist-short
	}
	ms := flightMsFor(dist, speed, landing)
	g.d.cursorMu.Lock()
	g.d.driving = true
	g.d.cursorMu.Unlock()
	g.flight = flight{fromX: fx, fromY: fy, toX: x, toY: y, start: time.Now(), length: time.Duration(ms) * time.Millisecond}
	g.d.publishCursor(x, y, ms)
}

// Approach heads for a likely target while its exact position is looked up.
func (g *glidePointer) Approach(x, y, clearance float64) {
	g.fly(x, y, clearance, false)
}

func (g *glidePointer) CursorPos() (float64, float64, error) { return g.h.CursorPos() }

// A verified click needs to inspect the actual hovered control before the
// companion is drawn over it. grim excludes the real hardware pointer.
func (g *glidePointer) MoveUnpublished(x, y float64) error {
	g.d.beginDrive()
	return g.h.MoveCursor(x, y)
}

// ShowPosition animates the drawn pointer onto the target without blocking
// checked clicks on the overlay animation.
func (g *glidePointer) ShowPosition(x, y float64) time.Duration {
	g.fly(x, y, 0, true)
	return 0
}

func (g *glidePointer) MoveCursor(x, y float64) error {
	return g.MoveCursorContext(context.Background(), x, y)
}

func (g *glidePointer) MoveCursorContext(ctx context.Context, x, y float64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	g.d.beginDrive()
	g.d.mu.Lock()
	fast, maxMs, speed := g.d.cfg.Direct() && g.d.cfg.FastCursor, g.d.cfg.CursorGlideMs, g.d.cfg.PointerSpeedName()
	g.d.mu.Unlock()
	if fast || speed == "instant" {
		// Warp exactly once. Publish queues to subscribers without waiting for
		// the overlay to render, preserving move order even during a drag.
		if err := context.Cause(ctx); err != nil {
			return err
		}
		if err := g.h.MoveCursor(x, y); err != nil {
			return err
		}
		g.fly(x, y, 0, false)
		return nil
	}
	fx, fy, err := g.h.CursorPos()
	if cerr := context.Cause(ctx); cerr != nil {
		return cerr
	}
	dist := math.Hypot(x-fx, y-fy)
	ms := glideMsFor(dist, maxMs, speed)
	if err != nil || ms <= 0 {
		if cerr := context.Cause(ctx); cerr != nil {
			return cerr
		}
		g.d.publishCursor(x, y, 0)
		return g.h.MoveCursor(x, y)
	}
	g.d.publishCursor(x, y, ms)
	const frame = 8 * time.Millisecond
	steps := max(1, ms/int(frame/time.Millisecond))
	t0 := time.Now()
	timer := time.NewTimer(0)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	for i := 1; i < steps; i++ {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		t := float64(i) / float64(steps)
		e := 1 - math.Pow(1-t, 3) // ease-out cubic
		if err := g.h.MoveCursor(fx+(x-fx)*e, fy+(y-fy)*e); err != nil {
			break
		}
		if wait := time.Duration(i)*frame - time.Since(t0); wait > 0 {
			timer.Reset(wait)
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-timer.C:
			}
		}
	}
	if err := context.Cause(ctx); err != nil {
		return err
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
	if d.hypr == nil {
		return false
	}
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

// companionOn returns where the floating companion sits on m: it animates
// while listening, which must not count as the screen changing.
func (d *Daemon) companionOn(m hypr.Monitor) []image.Rectangle {
	d.mu.Lock()
	enabled, pos := d.cfg.PillEnabled, d.cfg.PillPosition
	d.mu.Unlock()
	if !enabled {
		return nil
	}
	lw, lh := m.LogicalSize()
	const bw, bh = 220, 112 // Pill.qml boxW/boxH
	x := m.X + int(lw-bw)/2
	y := m.Y + int(lh) - bh
	if strings.HasPrefix(pos, "top") {
		y = m.Y
	}
	switch {
	case strings.HasSuffix(pos, "left"):
		x = m.X
	case strings.HasSuffix(pos, "right"):
		x = m.X + int(lw) - bw
	}
	return []image.Rectangle{image.Rect(x, y, x+bw, y+bh)}
}
