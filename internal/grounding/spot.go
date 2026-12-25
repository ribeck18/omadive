package grounding

import (
	"bytes"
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

// WindowChange counts 32x32 logical-pixel tiles inside area (in image pixels)
// that changed noticeably between before and after, ignoring any pixels inside
// exclude rectangles (such as Omadive's own draw annotations or drag bounds).
// It reuses images already decoded by Spot.
func (s *Spot) WindowChange(before, after *screen.Shot, area image.Rectangle, exclude ...image.Rectangle) (changedTiles int, tileFrac float64, ok bool) {
	if before == nil || after == nil || before.Monitor != after.Monitor ||
		before.Width <= 0 || before.Height <= 0 ||
		before.Width != after.Width || before.Height != after.Height {
		return 0, 0, false
	}
	lw, lh := before.Monitor.LogicalSize()
	if !(lw > 0 && lh > 0) {
		return 0, 0, false
	}
	bounds := image.Rect(0, 0, before.Width, before.Height)
	area = area.Intersect(bounds)
	if area.Empty() {
		return 0, 0, false
	}
	a := s.decode(before)
	if a == nil || a.Bounds() != bounds {
		return 0, 0, false
	}
	if before.Pixels == nil && after.Pixels == nil && len(before.JPEG) > 0 && bytes.Equal(before.JPEG, after.JPEG) {
		return 0, 0, true
	}
	if before.Pixels != nil && after.Pixels != nil && before.Pixels == after.Pixels {
		return 0, 0, true
	}
	b := s.decode(after)
	if b == nil || b.Bounds() != bounds {
		return 0, 0, false
	}
	w, h := float64(before.Width), float64(before.Height)
	tileW := max(1, int(math.Round(32*w/lw)))
	tileH := max(1, int(math.Round(32*h/lh)))
	stepX := max(1, int(math.Round(2*w/lw)))
	stepY := max(1, int(math.Round(2*h/lh)))

	excluded := func(x, y int) bool {
		pt := image.Pt(x, y)
		for _, r := range exclude {
			if pt.In(r) {
				return true
			}
		}
		return false
	}

	var totalTiles int
	for ty := area.Min.Y; ty < area.Max.Y; ty += tileH {
		yEnd := min(ty+tileH, area.Max.Y)
		for tx := area.Min.X; tx < area.Max.X; tx += tileW {
			xEnd := min(tx+tileW, area.Max.X)
			totalTiles++
			var sampled, hits int
			changed := false
			for y := ty; y < yEnd && !changed; y += stepY {
				for x := tx; x < xEnd; x += stepX {
					if excluded(x, y) {
						continue
					}
					sampled++
					if _, d := pixelDiff(a, b, x, y); d > 12 {
						hits++
						if hits >= 2 {
							changed = true
							break
						}
					}
				}
			}
			if changed || (sampled > 0 && sampled <= 8 && hits >= 1) {
				changedTiles++
			}
		}
	}
	if totalTiles == 0 {
		return 0, 0, false
	}
	return changedTiles, float64(changedTiles) / float64(totalTiles), true
}
