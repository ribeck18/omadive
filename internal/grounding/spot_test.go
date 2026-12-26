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

func TestSpotSimilar(t *testing.T) {
	scene := func(mut func(*image.RGBA)) *screen.Shot {
		return makeSceneShot(t, 1280, 720, func(img *image.RGBA) {
			draw.Draw(img, image.Rect(560, 320, 720, 400), image.NewUniform(color.Gray{230}), image.Point{}, draw.Src)
			draw.Draw(img, image.Rect(636, 357, 644, 363), image.Black, image.Point{}, draw.Src)
			if mut != nil {
				mut(img)
			}
		})
	}
	base := scene(nil)
	// 1x8 image px on 1280x720 with 2560x1440 logical = 2x16 logical px caret.
	caret := scene(func(img *image.RGBA) {
		draw.Draw(img, image.Rect(630, 356, 631, 364), image.Black, image.Point{}, draw.Src)
	})
	tinyNoise := scene(func(img *image.RGBA) {
		for y := 320; y < 400; y++ {
			for x := 560; x < 720; x++ {
				off := img.PixOffset(x, y)
				delta := 1
				if ((x/8)+(y/8))%2 == 1 {
					delta = -1
				}
				for c := range 3 {
					v := max(0, min(255, int(img.Pix[off+c])+delta))
					img.Pix[off+c] = uint8(v)
				}
			}
		}
	})
	shade4 := scene(func(img *image.RGBA) {
		draw.Draw(img, image.Rect(560, 320, 720, 400), image.NewUniform(color.Gray{234}), image.Point{}, draw.Src)
		draw.Draw(img, image.Rect(636, 357, 644, 363), image.Black, image.Point{}, draw.Src)
	})
	movedGlyph := scene(func(img *image.RGBA) {
		draw.Draw(img, image.Rect(560, 320, 720, 400), image.NewUniform(color.Gray{230}), image.Point{}, draw.Src)
		draw.Draw(img, image.Rect(639, 357, 647, 363), image.Black, image.Point{}, draw.Src)
	})
	popup := scene(func(img *image.RGBA) {
		draw.Draw(img, image.Rect(610, 340, 670, 380), image.NewUniform(color.RGBA{30, 30, 30, 255}), image.Point{}, draw.Src)
	})
	chroma := scene(func(img *image.RGBA) {
		draw.Draw(img, image.Rect(632, 354, 648, 366), image.NewUniform(color.RGBA{220, 60, 30, 255}), image.Point{}, draw.Src)
	})
	corrupt := *base
	corrupt.JPEG = base.JPEG[:len(base.JPEG)/2]

	for _, tc := range []struct {
		name           string
		before, after  *screen.Shot
		exact, similar bool
	}{
		{"same", base, base, true, true},
		{"caret", base, caret, false, true},
		{"tiny noise", base, tinyNoise, false, true},
		{"whole-area shade+4", base, shade4, false, false},
		{"moved glyph", base, movedGlyph, false, false},
		{"popup", base, popup, false, false},
		{"chroma change", base, chroma, false, false},
		{"corrupt", &corrupt, &corrupt, false, false},
		{"nil", base, nil, false, false},
	} {
		s := NewSpot(500, 500)
		if got := s.Unchanged(tc.before, tc.after); got != tc.exact {
			t.Errorf("%s: Unchanged = %t, want %t", tc.name, got, tc.exact)
		}
		if got := s.Similar(tc.before, tc.after); got != tc.similar || got != Similar(tc.before, tc.after, 500, 500) {
			t.Errorf("%s: Similar = %t, want %t", tc.name, got, tc.similar)
		}
	}
}

func TestSpotWindowChange(t *testing.T) {
	base := makeSceneShot(t, 1280, 720, nil)
	local := makeSceneShot(t, 1280, 720, func(img *image.RGBA) {
		draw.Draw(img, image.Rect(200, 200, 240, 240), image.Black, image.Point{}, draw.Src)
	})
	// 400x40 logical px = 200x20 img px centered on (640, 360).
	field := makeSceneShot(t, 1280, 720, func(img *image.RGBA) {
		draw.Draw(img, image.Rect(540, 350, 740, 370), image.Black, image.Point{}, draw.Src)
	})
	// 128x224 logical px = 64x112 img px centered on (640, 360).
	menu := makeSceneShot(t, 1280, 720, func(img *image.RGBA) {
		draw.Draw(img, image.Rect(608, 304, 672, 416), image.Black, image.Point{}, draw.Src)
	})
	broad := makeSceneShot(t, 1280, 720, func(img *image.RGBA) {
		draw.Draw(img, image.Rect(100, 100, 1180, 620), image.Black, image.Point{}, draw.Src)
	})
	area := image.Rect(0, 0, 1280, 720)
	s := NewSpot(500, 500)

	diff, ok := s.WindowChange(base, base, area)
	if !ok || diff.ChangedTiles != 0 || diff.TileFrac != 0 || diff.TargetHeight != 0 {
		t.Fatalf("identical: %+v ok=%t", diff, ok)
	}
	diff, ok = s.WindowChange(base, local, area)
	if !ok || diff.ChangedTiles == 0 || diff.ChangedTiles > 16 || diff.TileFrac > 0.02 || diff.TargetHeight != 0 {
		t.Fatalf("local elsewhere: %+v ok=%t", diff, ok)
	}
	// Excluding the local change (with 8px JPEG block margin) drops tiles to 0.
	diff, ok = s.WindowChange(base, local, area, image.Rect(192, 192, 248, 248))
	if !ok || diff.ChangedTiles != 0 || diff.TileFrac != 0 {
		t.Fatalf("excluded local: %+v ok=%t", diff, ok)
	}
	diff, ok = s.WindowChange(base, field, area)
	if !ok || diff.TargetHeight > 56 || diff.TargetWidth < 380 {
		t.Fatalf("400x40 field: %+v ok=%t", diff, ok)
	}
	diff, ok = s.WindowChange(base, menu, area)
	if !ok || diff.TargetHeight < 200 {
		t.Fatalf("128x224 menu: %+v ok=%t", diff, ok)
	}
	diff, ok = s.WindowChange(base, broad, area)
	if !ok || diff.ChangedTiles < 500 || diff.TileFrac < 0.5 || diff.TargetHeight < 900 {
		t.Fatalf("broad: %+v ok=%t", diff, ok)
	}
}
