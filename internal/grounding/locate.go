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

// Unchanged rechecks the target returned by Locate against a fresh capture
// made with the same settings. Compare the pixels around the label, allowing
// independent screen updates such as a clock ticking elsewhere.
func Unchanged(before, after *screen.Shot, nx, ny float64) bool {
	if before == nil || after == nil || before.Monitor != after.Monitor ||
		before.Width != after.Width || before.Height != after.Height ||
		!(nx >= 0 && nx <= 1000 && ny >= 0 && ny <= 1000) {
		return false
	}
	lw, lh := before.Monitor.LogicalSize()
	if !(lw > 0 && lh > 0) {
		return false
	}
	a := decode(before)
	if a == nil {
		return false
	}
	if len(before.JPEG) > 0 && bytes.Equal(before.JPEG, after.JPEG) {
		return true
	}
	b := decode(after)
	if b == nil {
		return false
	}
	w, h := float64(before.Width), float64(before.Height)
	center := image.Pt(int(nx*w/1000), int(ny*h/1000))
	dx, dy := int(math.Ceil(32*w/lw)), int(math.Ceil(14*h/lh))
	patch := image.Rect(-dx, -dy, dx+1, dy+1).Add(center).Intersect(a.Bounds())
	for y := patch.Min.Y; y < patch.Max.Y; y++ {
		for x := patch.Min.X; x < patch.Max.X; x++ {
			if a.At(x, y) != b.At(x, y) {
				return false
			}
		}
	}
	return !patch.Empty()
}

func normalize(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}
