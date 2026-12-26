// Package grounding finds visible labels locally from the captured desktop.
package grounding

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/ribeck18/omadive/internal/screen"
)

var (
	ErrUnavailable = errors.New("local OCR unavailable (requires tesseract and tesseract-data-eng)")
	ErrNotFound    = errors.New("could not verify the visible label")
	ErrAmbiguous   = errors.New("multiple matches for the visible label")
)

// Locate returns the center of a unique visible label on the shot's 0..1000
// grid. Do not fall back to model coordinates on failure. The caller must
// check the desktop is still current before acting on the result.
func Locate(ctx context.Context, shot *screen.Shot, label string) (nx, ny float64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if shot == nil {
		return 0, 0, ErrNotFound
	}
	return LocateIn(ctx, shot, label, image.Rect(0, 0, shot.Width, shot.Height))
}

// LocateIn limits recognition to a region in image pixels. Coordinates
// returned to the caller remain normalized across the entire monitor.
func LocateIn(ctx context.Context, shot *screen.Shot, label string, area image.Rectangle) (nx, ny float64, err error) {
	return locate(ctx, shot, label, area, area)
}

// A label found this close to the expected point is the intended one, even if
// the same text appears elsewhere. The region is small enough to read quickly.
const nearX, nearY = 360, 130

// LocateNear searches only around an expected point. A miss says nothing
// about the rest of the region, so the caller should then try LocateIn.
func LocateNear(ctx context.Context, shot *screen.Shot, label string, area image.Rectangle, nx, ny float64) (float64, float64, error) {
	if shot == nil {
		return 0, 0, ErrNotFound
	}
	x, y := int(nx*float64(shot.Width)/1000), int(ny*float64(shot.Height)/1000)
	return locate(ctx, shot, label, area, image.Rect(x-nearX, y-nearY, x+nearX, y+nearY).Intersect(area))
}

// locate searches area. Text cut off where area ends inside whole is ignored,
// so "Send later" can't be mistaken for "Send" at the edge.
func locate(ctx context.Context, shot *screen.Shot, label string, whole, area image.Rectangle) (nx, ny float64, err error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	label = normalize(label)
	if shot == nil || label == "" || len(label) > 96 {
		return 0, 0, ErrNotFound
	}
	gray := luminance(shot)
	if gray == nil {
		return 0, 0, ErrNotFound
	}
	area, whole = area.Intersect(gray.Bounds()), whole.Intersect(gray.Bounds())
	if area.Empty() {
		return 0, 0, ErrNotFound
	}
	gray = &image.Gray{
		Pix: gray.Pix[gray.PixOffset(area.Min.X, area.Min.Y):], Stride: gray.Stride, Rect: area.Sub(area.Min),
	}
	boxes := inside(candidates(gray, utf8.RuneCountInString(label)), whole.Sub(area.Min), area.Sub(area.Min))
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if len(boxes) == 0 {
		return 0, 0, ErrNotFound
	}
	boxes, duplicates := distinct(gray, boxes)
	rows, err := recognize(ctx, gray, boxes, 32)
	if err != nil {
		return 0, 0, err
	}
	rect, err := match(rows, boxes, label)
	if err != nil {
		return 0, 0, err
	}
	if duplicates[rect] {
		return 0, 0, ErrAmbiguous
	}
	rect = rect.Add(area.Min)
	return float64(rect.Min.X+rect.Max.X) * 500 / float64(shot.Width), float64(rect.Min.Y+rect.Max.Y) * 500 / float64(shot.Height), nil
}

// inside drops boxes near an edge of area that isn't also an edge of whole.
func inside(boxes []image.Rectangle, whole, area image.Rectangle) []image.Rectangle {
	const margin = 24 // wider than the gap between two words of a label
	keep := area
	if area.Min.X > whole.Min.X {
		keep.Min.X += margin
	}
	if area.Min.Y > whole.Min.Y {
		keep.Min.Y += 2
	}
	if area.Max.X < whole.Max.X {
		keep.Max.X -= margin
	}
	if area.Max.Y < whole.Max.Y {
		keep.Max.Y -= 2
	}
	out := boxes[:0]
	for _, b := range boxes {
		if b.Inset(1).In(keep) { // candidates are padded by one pixel
			out = append(out, b)
		}
	}
	return out
}

func decode(shot *screen.Shot) image.Image {
	if p := shot.Pixels; p != nil {
		if p.Rect != image.Rect(0, 0, shot.Width, shot.Height) {
			return nil
		}
		return p
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(shot.JPEG))
	if err != nil || cfg.Width != shot.Width || cfg.Height != shot.Height || int64(cfg.Width)*int64(cfg.Height) > 34_000_000 {
		return nil
	}
	img, err := jpeg.Decode(bytes.NewReader(shot.JPEG))
	if err != nil {
		return nil
	}
	return img
}

func luminance(shot *screen.Shot) *image.Gray {
	switch img := decode(shot).(type) {
	case *image.Gray:
		return img
	case *image.RGBA:
		gray := image.NewGray(img.Rect)
		for y := range img.Rect.Dy() {
			src, dst := img.Pix[y*img.Stride:], gray.Pix[y*gray.Stride:(y+1)*gray.Stride]
			for x := range dst {
				p := src[x*4 : x*4+3 : x*4+3]
				dst[x] = byte((299*uint32(p[0]) + 587*uint32(p[1]) + 114*uint32(p[2])) / 1000)
			}
		}
		return gray
	case *image.YCbCr:
		return &image.Gray{Pix: img.Y, Stride: img.YStride, Rect: img.Rect}
	}
	return nil
}

// Unchanged rechecks the target returned by Locate or a point-first click
// against a fresh capture made with the same settings. Compare the pixels
// around the spot, allowing independent screen updates such as a clock ticking
// elsewhere.
func Unchanged(before, after *screen.Shot, nx, ny float64) bool {
	return unchanged(before, after, nx, ny, decode)
}

// Similar compares the target patch like Unchanged, but tolerates tiny
// compression/quantization noise (up to 2 levels per channel) and a narrow
// blinking text caret (1-2 logical pixels wide plus JPEG ringing) while
// rejecting shifted labels, changed icons, popups, and whole-control shade
// shifts. Use Unchanged for irreversible buttons and icons.
func Similar(before, after *screen.Shot, nx, ny float64) bool {
	return similar(before, after, nx, ny, decode)
}

func unchanged(before, after *screen.Shot, nx, ny float64, decode func(*screen.Shot) image.Image) bool {
	return comparePatch(before, after, nx, ny, decode, func(a, b image.Image, patch image.Rectangle, _ float64) bool {
		return patchEqual(a, b, patch)
	})
}

func similar(before, after *screen.Shot, nx, ny float64, decode func(*screen.Shot) image.Image) bool {
	return comparePatch(before, after, nx, ny, decode, patchSimilar)
}

func comparePatch(before, after *screen.Shot, nx, ny float64, decode func(*screen.Shot) image.Image, match func(a, b image.Image, patch image.Rectangle, lw float64) bool) bool {
	if before == nil || after == nil || before.Monitor != after.Monitor ||
		before.Width <= 0 || before.Height <= 0 ||
		before.Width != after.Width || before.Height != after.Height ||
		!(nx >= 0 && nx <= 1000 && ny >= 0 && ny <= 1000) {
		return false
	}
	lw, lh := before.Monitor.LogicalSize()
	if !(lw > 0 && lh > 0) {
		return false
	}
	bounds := image.Rect(0, 0, before.Width, before.Height)
	w, h := float64(before.Width), float64(before.Height)
	center := image.Pt(min(int(nx*w/1000), before.Width-1), min(int(ny*h/1000), before.Height-1))
	dx, dy := int(math.Ceil(32*w/lw)), int(math.Ceil(14*h/lh))
	patch := image.Rect(-dx, -dy, dx+1, dy+1).Add(center).Intersect(bounds)
	if patch.Empty() {
		return false
	}
	a := decode(before)
	if a == nil || a.Bounds() != bounds {
		return false
	}
	if before.Pixels == nil && after.Pixels == nil && len(before.JPEG) > 0 && bytes.Equal(before.JPEG, after.JPEG) {
		return true
	}
	if before.Pixels != nil && after.Pixels != nil && before.Pixels == after.Pixels {
		return true
	}
	b := decode(after)
	if b == nil || b.Bounds() != bounds {
		return false
	}
	return match(a, b, patch, lw)
}

func absDiffU8(a, b uint8) int {
	if a > b {
		return int(a - b)
	}
	return int(b - a)
}

func pixelDiff(a, b image.Image, x, y int) (luma, maxCh int) {
	if ia, ok := a.(*image.YCbCr); ok {
		if ib, ok := b.(*image.YCbCr); ok {
			dy := absDiffU8(ia.Y[ia.YOffset(x, y)], ib.Y[ib.YOffset(x, y)])
			ac, bc := ia.COffset(x, y), ib.COffset(x, y)
			dc := max(absDiffU8(ia.Cb[ac], ib.Cb[bc]), absDiffU8(ia.Cr[ac], ib.Cr[bc]))
			return dy, max(dy, dc)
		}
	}
	if ia, ok := a.(*image.RGBA); ok {
		if ib, ok := b.(*image.RGBA); ok {
			ai, bi := ia.PixOffset(x, y), ib.PixOffset(x, y)
			d := max(
				absDiffU8(ia.Pix[ai], ib.Pix[bi]),
				absDiffU8(ia.Pix[ai+1], ib.Pix[bi+1]),
				absDiffU8(ia.Pix[ai+2], ib.Pix[bi+2]),
				absDiffU8(ia.Pix[ai+3], ib.Pix[bi+3]),
			)
			return d, d
		}
	}
	if ia, ok := a.(*image.Gray); ok {
		if ib, ok := b.(*image.Gray); ok {
			d := absDiffU8(ia.Pix[ia.PixOffset(x, y)], ib.Pix[ib.PixOffset(x, y)])
			return d, d
		}
	}
	r1, g1, b1, a1 := a.At(x, y).RGBA()
	r2, g2, b2, a2 := b.At(x, y).RGBA()
	d := max(
		absDiffU8(uint8(r1>>8), uint8(r2>>8)),
		absDiffU8(uint8(g1>>8), uint8(g2>>8)),
		absDiffU8(uint8(b1>>8), uint8(b2>>8)),
		absDiffU8(uint8(a1>>8), uint8(a2>>8)),
	)
	return d, d
}

func patchSimilar(a, b image.Image, patch image.Rectangle, lw float64) bool {
	if patch.Empty() {
		return false
	}
	if patchEqual(a, b, patch) {
		return true
	}
	n := patch.Dx() * patch.Dy()
	var maxD, sumY, gt2, gt8, gt24 int
	minX8, maxX8 := patch.Max.X, patch.Min.X-1
	minX24, maxX24 := patch.Max.X, patch.Min.X-1

	for y := patch.Min.Y; y < patch.Max.Y; y++ {
		for x := patch.Min.X; x < patch.Max.X; x++ {
			dy, d := pixelDiff(a, b, x, y)
			sumY += dy
			if d > maxD {
				maxD = d
			}
			if d > 2 {
				gt2++
			}
			if d > 8 {
				gt8++
				minX8 = min(minX8, x)
				maxX8 = max(maxX8, x)
			}
			if d > 24 {
				gt24++
				minX24 = min(minX24, x)
				maxX24 = max(maxX24, x)
			}
		}
	}

	// Tiny quantization/compression noise without a uniform shade shift.
	if maxD <= 2 || (maxD <= 6 && gt2*100 <= n*25 && sumY <= n*2) {
		return true
	}

	// Narrow vertical blinking caret (1-2 logical pixels wide) plus its JPEG
	// 8x8 ringing halo. Shifted labels, changed glyphs, checkboxes, and popups
	// either span wider horizontally or alter a larger share of the patch.
	w := float64(a.Bounds().Dx())
	spanLg := func(mn, mx int) float64 {
		if mx < mn {
			return 0
		}
		return float64(mx-mn+1) * lw / w
	}
	if gt24 > 0 {
		return gt24*100 <= n*5 && gt8*100 <= n*15 && spanLg(minX24, maxX24) <= 6.0
	}
	return gt8 > 0 && gt8*100 <= n*5 && spanLg(minX8, maxX8) <= 6.0
}

func patchEqual(a, b image.Image, patch image.Rectangle) bool {
	if patch.Empty() {
		return false
	}
	switch ia := a.(type) {
	case *image.YCbCr:
		if ib, ok := b.(*image.YCbCr); ok && ia.SubsampleRatio == ib.SubsampleRatio {
			pw := patch.Dx()
			prevAC := -1
			for y := patch.Min.Y; y < patch.Max.Y; y++ {
				ay, by := ia.YOffset(patch.Min.X, y), ib.YOffset(patch.Min.X, y)
				if !bytes.Equal(ia.Y[ay:ay+pw], ib.Y[by:by+pw]) {
					return false
				}
				ac0 := ia.COffset(patch.Min.X, y)
				if ac0 == prevAC {
					continue
				}
				prevAC = ac0
				cw := ia.COffset(patch.Max.X-1, y) - ac0 + 1
				bc0 := ib.COffset(patch.Min.X, y)
				if !bytes.Equal(ia.Cb[ac0:ac0+cw], ib.Cb[bc0:bc0+cw]) ||
					!bytes.Equal(ia.Cr[ac0:ac0+cw], ib.Cr[bc0:bc0+cw]) {
					return false
				}
			}
			return true
		}
	case *image.RGBA:
		if ib, ok := b.(*image.RGBA); ok {
			pw4 := patch.Dx() * 4
			for y := patch.Min.Y; y < patch.Max.Y; y++ {
				ai, bi := ia.PixOffset(patch.Min.X, y), ib.PixOffset(patch.Min.X, y)
				if !bytes.Equal(ia.Pix[ai:ai+pw4], ib.Pix[bi:bi+pw4]) {
					return false
				}
			}
			return true
		}
	case *image.Gray:
		if ib, ok := b.(*image.Gray); ok {
			pw := patch.Dx()
			for y := patch.Min.Y; y < patch.Max.Y; y++ {
				ai, bi := ia.PixOffset(patch.Min.X, y), ib.PixOffset(patch.Min.X, y)
				if !bytes.Equal(ia.Pix[ai:ai+pw], ib.Pix[bi:bi+pw]) {
					return false
				}
			}
			return true
		}
	}
	for y := patch.Min.Y; y < patch.Max.Y; y++ {
		for x := patch.Min.X; x < patch.Max.X; x++ {
			r1, g1, b1, a1 := a.At(x, y).RGBA()
			r2, g2, b2, a2 := b.At(x, y).RGBA()
			if r1 != r2 || g1 != g2 || b1 != b2 || a1 != a2 {
				return false
			}
		}
	}
	return true
}

func normalize(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}
