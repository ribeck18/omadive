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

// WindowDiff summarizes pixel changes between two captures inside a window
// outside excluded regions (such as Omadive's own draw or drag bounds).
type WindowDiff struct {
	ChangedTiles int     // changed 32x32 logical-px tiles outside exclude
	TileFrac     float64 // ChangedTiles / total tiles in area
	TargetWidth  float64 // logical width of connected changed area touching the click patch
	TargetHeight float64 // logical height of connected changed area touching the click patch
}

// WindowChange measures broad window change (in 32x32 logical-pixel tiles) and
// the logical bounding size of the connected changed area touching the click
// patch, ignoring pixels inside exclude rectangles (in image coordinates).
// It reuses images already decoded by Spot.
func (s *Spot) WindowChange(before, after *screen.Shot, area image.Rectangle, exclude ...image.Rectangle) (WindowDiff, bool) {
	if before == nil || after == nil || before.Monitor != after.Monitor ||
		before.Width <= 0 || before.Height <= 0 ||
		before.Width != after.Width || before.Height != after.Height ||
		!(s.nx >= 0 && s.nx <= 1000 && s.ny >= 0 && s.ny <= 1000) {
		return WindowDiff{}, false
	}
	lw, lh := before.Monitor.LogicalSize()
	if !(lw > 0 && lh > 0) {
		return WindowDiff{}, false
	}
	bounds := image.Rect(0, 0, before.Width, before.Height)
	area = area.Intersect(bounds)
	if area.Empty() {
		return WindowDiff{}, false
	}
	a := s.decode(before)
	if a == nil || a.Bounds() != bounds {
		return WindowDiff{}, false
	}
	if before.Pixels == nil && after.Pixels == nil && len(before.JPEG) > 0 && bytes.Equal(before.JPEG, after.JPEG) {
		return WindowDiff{}, true
	}
	if before.Pixels != nil && after.Pixels != nil && before.Pixels == after.Pixels {
		return WindowDiff{}, true
	}
	b := s.decode(after)
	if b == nil || b.Bounds() != bounds {
		return WindowDiff{}, false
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

	var totalTiles, changedTiles int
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
		return WindowDiff{}, false
	}

	// Measure the connected changed area touching the click patch on a 12x12
	// logical-pixel cell grid (8-connected so thin borders and item rows inside
	// a menu stay linked), using exact changed pixel coordinates for the span.
	// Use luma first so 4:2:0 JPEG chroma MCU subsampling (16x16 image pixels)
	// does not inflate a 40px-tall control highlight into a false popup; fall
	// back to full channel diff when only subtle shading or chroma changed.
	center := image.Pt(min(int(s.nx*w/1000), before.Width-1), min(int(s.ny*h/1000), before.Height-1))
	dx, dy := int(math.Ceil(32*w/lw)), int(math.Ceil(14*h/lh))
	patch := image.Rect(-dx, -dy, dx+1, dy+1).Add(center).Intersect(area)
	var tw, th float64
	for _, pass := range []struct {
		lumaOnly bool
		thr      int
	}{{true, 16}, {false, 32}, {false, 6}} {
		if tw, th = targetComponentSize(a, b, area, patch, lw, lh, stepX, stepY, excluded, pass.lumaOnly, pass.thr); tw > 0 || th > 0 {
			break
		}
	}
	return WindowDiff{
		ChangedTiles: changedTiles,
		TileFrac:     float64(changedTiles) / float64(totalTiles),
		TargetWidth:  tw,
		TargetHeight: th,
	}, true
}

func targetComponentSize(a, b image.Image, area, patch image.Rectangle, lw, lh float64, stepX, stepY int, excluded func(int, int) bool, lumaOnly bool, threshold int) (widthLg, heightLg float64) {
	if patch.Empty() {
		return 0, 0
	}
	w, h := float64(a.Bounds().Dx()), float64(a.Bounds().Dy())
	cellW := max(1, int(math.Round(12*w/lw)))
	cellH := max(1, int(math.Round(12*h/lh)))
	cols := (area.Dx() + cellW - 1) / cellW
	rows := (area.Dy() + cellH - 1) / cellH
	visited := make([]byte, cols*rows) // 0=unseen, 1=unchanged, 2=changed

	type cellBounds struct {
		minX, minY, maxX, maxY int
		changed                bool
	}
	inspect := func(cx, cy int) cellBounds {
		x0 := area.Min.X + cx*cellW
		y0 := area.Min.Y + cy*cellH
		x1 := min(x0+cellW, area.Max.X)
		y1 := min(y0+cellH, area.Max.Y)
		cb := cellBounds{minX: x1, minY: y1, maxX: x0 - 1, maxY: y0 - 1}
		for y := y0; y < y1; y += stepY {
			for x := x0; x < x1; x += stepX {
				if excluded(x, y) {
					continue
				}
				ly, d := pixelDiff(a, b, x, y)
				if lumaOnly {
					d = ly
				}
				if d > threshold {
					cb.changed = true
					cb.minX = min(cb.minX, x)
					cb.minY = min(cb.minY, y)
					cb.maxX = max(cb.maxX, x)
					cb.maxY = max(cb.maxY, y)
				}
			}
		}
		return cb
	}

	type pt struct{ x, y int }
	var queue []pt
	compMinX, compMinY := area.Max.X, area.Max.Y
	compMaxX, compMaxY := area.Min.X-1, area.Min.Y-1

	visit := func(cx, cy int) {
		idx := cy*cols + cx
		if visited[idx] != 0 {
			return
		}
		cb := inspect(cx, cy)
		if !cb.changed {
			visited[idx] = 1
			return
		}
		visited[idx] = 2
		compMinX = min(compMinX, cb.minX)
		compMinY = min(compMinY, cb.minY)
		compMaxX = max(compMaxX, cb.maxX)
		compMaxY = max(compMaxY, cb.maxY)
		queue = append(queue, pt{cx, cy})
	}

	cMinX := max(0, (patch.Min.X-area.Min.X)/cellW)
	cMaxX := min(cols-1, (patch.Max.X-1-area.Min.X)/cellW)
	cMinY := max(0, (patch.Min.Y-area.Min.Y)/cellH)
	cMaxY := min(rows-1, (patch.Max.Y-1-area.Min.Y)/cellH)
	for cy := cMinY; cy <= cMaxY; cy++ {
		for cx := cMinX; cx <= cMaxX; cx++ {
			visit(cx, cy)
		}
	}
	if len(queue) == 0 {
		return 0, 0
	}
	for head := 0; head < len(queue); head++ {
		cur := queue[head]
		for dy := -1; dy <= 1; dy++ {
			ny := cur.y + dy
			if ny < 0 || ny >= rows {
				continue
			}
			for dx := -1; dx <= 1; dx++ {
				nx := cur.x + dx
				if nx < 0 || nx >= cols || (dx == 0 && dy == 0) {
					continue
				}
				visit(nx, ny)
			}
		}
	}
	return float64(compMaxX-compMinX+1) * lw / w, float64(compMaxY-compMinY+1) * lh / h
}
