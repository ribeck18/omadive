package grounding

import (
	"image"
	"image/color"
	"image/draw"
	"testing"

	"github.com/ribeck18/omadive/internal/screen"
)

func TestSpot(t *testing.T) {
	// The point is (640, 360): the core spans 632..648 by 355..365.
	scene := func(rects ...image.Rectangle) *screen.Shot {
		return makeSceneShot(t, 1280, 720, func(img *image.RGBA) {
			draw.Draw(img, image.Rect(560, 320, 720, 400), image.NewUniform(color.Gray{230}), image.Point{}, draw.Src)
			for _, r := range rects {
				draw.Draw(img, r, image.Black, image.Point{}, draw.Src)
			}
		})
	}
	glyph := image.Rect(636, 357, 644, 363)
	base := scene(glyph)
	corrupt := *base
	corrupt.JPEG = base.JPEG[:len(base.JPEG)/2]
	for _, tc := range []struct {
		name             string
		before, after    *screen.Shot
		unchanged, inner bool
	}{
		{"same", base, base, true, true},
		{"elsewhere", base, scene(glyph, image.Rect(100, 600, 200, 650)), true, true},
		{"beside", base, scene(glyph, image.Rect(570, 330, 630, 390)), false, true},
		{"moved glyph", base, scene(glyph.Add(image.Pt(3, 0))), false, false},
		{"gone glyph", base, scene(), false, false},
		{"flat", scene(), scene(), true, false},
		{"corrupt", &corrupt, &corrupt, false, false},
		{"nil", base, nil, false, false},
	} {
		s := NewSpot(500, 500)
		for range 2 { // the second round uses the decoded images
			if got := s.Unchanged(tc.before, tc.after); got != tc.unchanged || got != Unchanged(tc.before, tc.after, 500, 500) {
				t.Errorf("%s: unchanged = %t", tc.name, got)
			}
			if got := s.CoreUnchanged(tc.before, tc.after); got != tc.inner {
				t.Errorf("%s: core unchanged = %t", tc.name, got)
			}
		}
	}
	if NewSpot(0, 0).CoreUnchanged(base, base) {
		t.Error("a core cut off by the screen edge must not count")
	}
}
