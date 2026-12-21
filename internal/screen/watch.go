package screen

import (
	"context"
	"image"
	"sync"
	"time"
)

// Thumbnail size for Changed: one cell per 10x10 pixels of a 1280x800 shot,
// fine enough that a few typed characters show up.
const ThumbW, ThumbH = 128, 80

// Thumbnail box-averages img into a ThumbW x ThumbH grayscale image.
func Thumbnail(img *image.RGBA) []byte {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	out := make([]byte, ThumbW*ThumbH)
	if w == 0 || h == 0 {
		return out
	}
	if w*h < 128*1024 {
		thumbnailRows(img, out, 0, ThumbH)
		return out
	}
	var wg sync.WaitGroup
	for y := 0; y < ThumbH; y += ThumbH / 4 {
		wg.Go(func() { thumbnailRows(img, out, y, y+ThumbH/4) })
	}
	wg.Wait()
	return out
}

func thumbnailRows(img *image.RGBA, out []byte, start, end int) {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	for ty := start; ty < end; ty++ {
		y0, y1 := ty*h/ThumbH, max((ty+1)*h/ThumbH, ty*h/ThumbH+1)
		for tx := 0; tx < ThumbW; tx++ {
			x0, x1 := tx*w/ThumbW, max((tx+1)*w/ThumbW, tx*w/ThumbW+1)
			var sum uint32
			for y := y0; y < y1; y++ {
				row := img.Pix[y*img.Stride+x0*4 : y*img.Stride+x1*4]
				for len(row) >= 4 {
					sum += (299*uint32(row[0]) + 587*uint32(row[1]) + 114*uint32(row[2])) / 1000
					row = row[4:]
				}
			}
			out[ty*ThumbW+tx] = byte(sum / uint32((y1-y0)*(x1-x0)))
		}
	}
}

// ChangedCells counts thumbnail cells whose brightness differs by more than
// a little between a and b. The outermost ring of cells (Omadive's drive-mode
// glow lives there) and the ignore rectangles (global logical coordinates,
// e.g. the companion, which animates) are skipped. Shots without thumbnails
// fall back to the hash.
func ChangedCells(a, b *Shot, ignore ...image.Rectangle) int {
	if a == nil || b == nil {
		return ThumbW * ThumbH
	}
	if len(a.Thumb) != len(b.Thumb) || len(a.Thumb) == 0 {
		return Distance(a.Hash, b.Hash) * 64
	}
	var skip []image.Rectangle // in thumbnail cells
	if lw, lh := b.Monitor.LogicalSize(); lw > 0 && lh > 0 {
		for _, r := range ignore {
			cx := func(x int) int { return int(float64(x-b.Monitor.X) * ThumbW / lw) }
			cy := func(y int) int { return int(float64(y-b.Monitor.Y) * ThumbH / lh) }
			skip = append(skip, image.Rect(cx(r.Min.X)-1, cy(r.Min.Y)-1, cx(r.Max.X)+1, cy(r.Max.Y)+1))
		}
	}
	n := 0
	for y := 1; y < ThumbH-1; y++ {
	cells:
		for x := 1; x < ThumbW-1; x++ {
			for _, r := range skip {
				if image.Pt(x, y).In(r) {
					continue cells
				}
			}
			i := y*ThumbW + x
			d := int(a.Thumb[i]) - int(b.Thumb[i])
			if d > 6 || d < -6 {
				n++
			}
		}
	}
	return n
}

// Changed reports whether the screen visibly changed between a and b.
func Changed(a, b *Shot, ignore ...image.Rectangle) bool { return ChangedCells(a, b, ignore...) >= 2 }

// Watcher keeps a fresh view of the screen during a live session: it
// captures on an interval, or at once when kicked, and wakes anyone waiting
// for the next frame. Whether a frame changed is for the caller (Changed).
type Watcher struct {
	shoot func(ctx context.Context) (*Shot, error)
	every time.Duration

	mu      sync.Mutex
	latest  *Shot
	waiters []chan struct{}
	kick    chan struct{}
}

// NewWatcher captures with shoot every interval once Run is called.
func NewWatcher(shoot func(ctx context.Context) (*Shot, error), every time.Duration) *Watcher {
	if every <= 0 {
		every = 200 * time.Millisecond
	}
	return &Watcher{shoot: shoot, every: every, kick: make(chan struct{}, 1)}
}

// Seed installs a frame captured elsewhere (e.g. while the user was talking).
func (w *Watcher) Seed(s *Shot) {
	if s != nil {
		w.publish(s)
	}
}

// Run captures until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	for ctx.Err() == nil {
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		s, err := w.shoot(cctx)
		cancel()
		if err == nil && s != nil {
			w.publish(s)
		}
		t := time.NewTimer(w.every)
		select {
		case <-ctx.Done():
		case <-t.C:
		case <-w.kick:
		}
		t.Stop()
	}
}

// Kick asks for a capture now (e.g. right after actions ran).
func (w *Watcher) Kick() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

func (w *Watcher) publish(s *Shot) {
	w.mu.Lock()
	if prev := w.latest; prev != nil && s.StartedAt.Before(prev.StartedAt) {
		w.mu.Unlock()
		return
	}
	w.latest = s
	ws := w.waiters
	w.waiters = nil
	w.mu.Unlock()
	for _, c := range ws {
		close(c)
	}
}

// Latest is the newest frame (nil before the first capture).
func (w *Watcher) Latest() *Shot {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.latest
}

// Next returns a channel closed when the next frame arrives.
func (w *Watcher) Next() <-chan struct{} {
	c := make(chan struct{})
	w.mu.Lock()
	w.waiters = append(w.waiters, c)
	w.mu.Unlock()
	return c
}

// After waits until a frame that started after t exists, and returns it.
func (w *Watcher) After(ctx context.Context, t time.Time) (*Shot, error) {
	for {
		next := w.Next()
		if s := w.Latest(); s != nil && !s.StartedAt.Before(t) {
			return s, nil
		}
		w.Kick()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-next:
		}
	}
}
