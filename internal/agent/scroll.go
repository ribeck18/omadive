package agent

import (
	"image"
	"time"

	"github.com/ribeck18/omadive/internal/screen"
)

// Wheel events go to whatever is under the pointer, which may be a toolbar
// left over from the last click. Without a position, use the middle of the
// focused window.
func (r *streamRun) aimScroll(a Action, shot *screen.Shot) Action {
	latest := r.Screen.Latest()
	if a.X != nil && a.Y != nil || shot == nil || latest == nil || latest.Monitor != shot.Monitor {
		return a
	}
	w, err := r.window()
	if err != nil || w == nil {
		return a
	}
	lw, lh := shot.Monitor.LogicalSize()
	if lw <= 0 || lh <= 0 {
		return a
	}
	x := (float64(w.At[0]) + float64(w.Size[0])/2 - float64(shot.Monitor.X)) * 1000 / lw
	y := (float64(w.At[1]) + float64(w.Size[1])/2 - float64(shot.Monitor.Y)) * 1000 / lh
	if validPoint(&x, &y) {
		a.X, a.Y = &x, &y
	}
	return a
}

const (
	scrollWait = 600 * time.Millisecond
	// The drawn pointer changes a few thumbnail cells by itself. Scrolled
	// content changes many more.
	scrollCells = 12
)

// checkedScroll reports when the page did not move, so the model can try
// another position instead of assuming success. Reaching the end of a page
// looks the same, so this is a result and not an error.
func (r *streamRun) checkedScroll(j *streamJob, a Action) (string, error) {
	before := r.Screen.Latest()
	var ignore []image.Rectangle
	around := func(x, y float64) {
		p := image.Pt(int(x), int(y))
		ignore = append(ignore, image.Rect(-48, -48, 48, 48).Add(p))
	}
	if r.Hands.Pointer != nil {
		if x, y, err := r.Hands.Pointer.CursorPos(); err == nil {
			around(x, y)
		}
	}
	if x, y, ok := PointerTarget(a, j.shot); ok {
		around(x, y)
	}
	out, err := r.Hands.Exec(j.ctx, a, j.shot)
	if err != nil || before == nil {
		return out, err
	}
	for start := time.Now(); time.Since(start) < scrollWait && j.ctx.Err() == nil; sleepCtx(j.ctx, 25*time.Millisecond) {
		r.Screen.Kick()
		now := r.Screen.Latest()
		if now != nil && now != before && now.Monitor == before.Monitor && screen.ChangedCells(before, now, ignore...) >= scrollCells {
			j.timing.Targeting = "moved"
			return out, nil
		}
	}
	j.timing.Targeting = "unmoved"
	return "Scrolled, but nothing on screen moved. The page may already be at its end, or the pointer may be over an area that doesn't scroll. Try x,y over the main content or a key such as Page_Down.", nil
}
