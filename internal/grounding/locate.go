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
	area = area.Intersect(gray.Bounds())
	if area.Empty() {
		return 0, 0, ErrNotFound
	}
	gray = &image.Gray{
		Pix: gray.Pix[gray.PixOffset(area.Min.X, area.Min.Y):], Stride: gray.Stride, Rect: area.Sub(area.Min),
	}
	boxes := candidates(gray, utf8.RuneCountInString(label))
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	if len(boxes) == 0 {
		return 0, 0, ErrNotFound
	}
	boxes, duplicates := distinct(gray, boxes)
	rows, err := recognize(ctx, gray, boxes)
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

func decode(shot *screen.Shot) image.Image {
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
	if bytes.Equal(before.JPEG, after.JPEG) {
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
