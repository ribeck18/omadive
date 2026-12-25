package grounding

import (
	"image"
	"math"
	"sync"

	"github.com/ribeck18/omadive/internal/screen"
)

// Spot compares one point across the captures of a single click. It decodes
// each capture once, since a click compares the same frame several times.
type Spot struct {
	nx, ny float64

	mu     sync.Mutex
	frames map[*screen.Shot]func() image.Image
}

func NewSpot(nx, ny float64) *Spot {
	return &Spot{nx: nx, ny: ny, frames: map[*screen.Shot]func() image.Image{}}
}

// Decode prepares a shot for later comparisons. It is safe to call from
// another goroutine, and a comparison waits for a decode under way.
func (s *Spot) Decode(shot *screen.Shot) { s.decode(shot) }

func (s *Spot) decode(shot *screen.Shot) image.Image {
	s.mu.Lock()
	get := s.frames[shot]
	if get == nil {
		get = sync.OnceValue(func() image.Image { return decode(shot) })
		s.frames[shot] = get
	}
	s.mu.Unlock()
	return get()
}

// Unchanged is exactly the package's Unchanged at this point.
func (s *Spot) Unchanged(before, after *screen.Shot) bool {
	return unchanged(before, after, s.nx, s.ny, s.decode)
}

// Similar is the package's Similar at this point.
func (s *Spot) Similar(before, after *screen.Shot) bool {
	return similar(before, after, s.nx, s.ny, s.decode)
}

// CoreUnchanged reports whether an icon-sized area at the point is identical,
// ignoring the surroundings that Unchanged also covers. A flat area proves
// nothing about what is there, so it never counts. This alone is not enough
// to click: it only tells a change beside a control from one in it.
func (s *Spot) CoreUnchanged(before, after *screen.Shot) bool {
	if before == nil || after == nil || before.Monitor != after.Monitor ||
		before.Width <= 0 || before.Height <= 0 ||
		before.Width != after.Width || before.Height != after.Height ||
		!(s.nx >= 0 && s.nx <= 1000 && s.ny >= 0 && s.ny <= 1000) {
		return false
	}
	lw, lh := before.Monitor.LogicalSize()
	if !(lw > 0 && lh > 0) {
		return false
	}
	a, b := s.decode(before), s.decode(after)
	bounds := image.Rect(0, 0, before.Width, before.Height)
	if a == nil || b == nil || a.Bounds() != bounds || b.Bounds() != bounds {
		return false
	}
	w, h := float64(before.Width), float64(before.Height)
	center := image.Pt(min(int(s.nx*w/1000), before.Width-1), min(int(s.ny*h/1000), before.Height-1))
	dx, dy := int(math.Ceil(16*w/lw)), int(math.Ceil(10*h/lh))
	core := image.Rect(-dx, -dy, dx+1, dy+1).Add(center)
	if !core.In(bounds) || !patchEqual(a, b, core) {
		return false
	}
	const minContrast = 48 << 8 // of 16-bit channels
	low, high := uint32(math.MaxUint32), uint32(0)
	for y := core.Min.Y; y < core.Max.Y; y++ {
		for x := core.Min.X; x < core.Max.X; x++ {
			r, g, bl, _ := a.At(x, y).RGBA()
			l := (299*r + 587*g + 114*bl) / 1000
			low, high = min(low, l), max(high, l)
		}
	}
	return high-low >= minContrast
}
