package grounding

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"os/exec"
	"strings"
	"testing"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
)

func TestMatch(t *testing.T) {
	word := func(row int, conf, text string) string {
		return fmt.Sprintf("5\t1\t1\t1\t1\t1\t12\t%d\t40\t20\t%s\t%s\n", row*slot+10, conf, text)
	}
	// An icon misread as one tall character that spans both slots.
	tall := fmt.Sprintf("5\t1\t1\t1\t1\t1\t12\t%d\t9\t55\t40\t[\n", slot-20)
	text := word(0, "91", "New") + word(0, "94", "message") + word(1, "90", "Send") + word(1, "95", "later")
	boxes := []image.Rectangle{image.Rect(39, 16, 59, 32), image.Rect(7, 44, 23, 57)}
	for _, c := range []struct {
		label, data string
		err         error
	}{
		{"   NEW  message ", text, nil},
		{"New", text, ErrNotFound},
		{"Send", text, ErrNotFound},
		{"Compose", word(0, "12", "Compose"), ErrNotFound},
		{"Compose", word(0, "NaN", "Compose"), ErrNotFound},
		{"Compose", word(0, "41", "Compose"), nil},
		{"Compose", word(0, "95", "Compose") + tall, ErrNotFound},
		{"Compose", word(0, "95", "Composer"), ErrNotFound},
		{"Send", strings.Replace(word(0, "99", "Send"), "\t40\t", "\t16\t", 1), ErrNotFound},
		{"Compose", word(0, "99", "Compose") + word(1, "91", "COMPOSE"), ErrAmbiguous},
		{"Compose", word(0, "99", "Compose") + word(1, "30", "Compose"), ErrAmbiguous},
		{"Compose", word(0, "99", "Compose") + word(2, "90", "Compose"), ErrNotFound},
	} {
		rows := make([]row, len(boxes))
		var got image.Rectangle
		err := parseWords([]byte(c.data), rows)
		if err == nil {
			got, err = match(rows, boxes, normalize(c.label))
		}
		if !errors.Is(err, c.err) || err == nil && got != boxes[0] {
			t.Errorf("%q: %v %v, want %v", c.label, got, err, c.err)
		}
	}
}

func TestTallShapeOnlyAffectsItsOwnSlots(t *testing.T) {
	line := func(y, h int, text string) string {
		return fmt.Sprintf("5\t1\t1\t1\t1\t1\t12\t%d\t40\t%d\t95\t%s\n", y, h, text)
	}
	rows := make([]row, 4)
	data := line(10, 20, "Issues") + line(2*slot-10, 55, "[") + line(3*slot+10, 20, "Code")
	if err := parseWords([]byte(data), rows); err != nil {
		t.Fatal(err)
	}
	if rows[0].cut || !rows[1].cut || !rows[2].cut || rows[3].cut {
		t.Fatalf("%+v", rows)
	}
	box := image.Rect(0, 0, 20, 16)
	if _, err := match(rows, []image.Rectangle{box, box, box, box}, "issues"); err != nil {
		t.Fatal(err)
	}
}

func TestUnchanged(t *testing.T) {
	// A duplicate elsewhere must not hide movement under the pointer.
	capture := func(offset int, update bool) *screen.Shot {
		img := image.NewRGBA(image.Rect(0, 0, 640, 360))
		draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)
		label := image.Rect(140, 84, 180, 96)
		draw.Draw(img, label.Add(image.Pt(offset, 0)), image.Black, image.Point{}, draw.Src)
		draw.Draw(img, label.Add(image.Pt(320, 180)), image.Black, image.Point{}, draw.Src)
		if update {
			draw.Draw(img, image.Rect(540, 15, 610, 30), image.NewUniform(color.RGBA{R: 120, A: 255}), image.Point{}, draw.Src)
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 94}); err != nil {
			t.Fatal(err)
		}
		return &screen.Shot{JPEG: buf.Bytes(), Width: 640, Height: 360, Monitor: hypr.Monitor{Name: "A", Width: 1280, Height: 720, X: -640, Scale: 2}}
	}
	before, updated, moved := capture(0, false), capture(0, true), capture(1, true)
	if !Unchanged(before, before, 250, 250) || !Unchanged(before, updated, 250, 250) || !Unchanged(before, moved, 750, 750) {
		t.Fatal("unrelated update rejected")
	}
	if Unchanged(before, moved, 250, 250) || Unchanged(before, nil, 250, 250) || Unchanged(before, updated, math.NaN(), 250) {
		t.Fatal("moved or invalid target accepted")
	}
	for _, edit := range []func(*screen.Shot){
		func(s *screen.Shot) { s.Width++ },
		func(s *screen.Shot) { s.Monitor.Name = "B" },
		func(s *screen.Shot) { s.Monitor.Scale = 1 },
		func(s *screen.Shot) { s.Monitor.Transform = 1 },
		func(s *screen.Shot) { s.JPEG = s.JPEG[:32] },
	} {
		changed := *before
		edit(&changed)
		if Unchanged(before, &changed, 250, 250) {
			t.Fatal("incompatible shot accepted")
		}
	}
}

func TestInvalidShotAndCancelledLookup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := Locate(ctx, nil, "Compose"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for _, s := range []*screen.Shot{nil, {}, {JPEG: []byte("nope")}} {
		if _, _, err := Locate(t.Context(), s, "Compose"); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	}
}

func TestBottomRightBorder(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, 32, 16))
	for y := 5; y < 16; y++ {
		for x := 4; x < 32; x += 3 {
			img.Pix[y*img.Stride+x] = 255
		}
	}
	rects := candidates(img, 4)
	if len(rects) == 0 {
		t.Fatal("no candidates")
	}
	_ = atlas(img, rects)
}

func TestDistinctRetainsAmbiguity(t *testing.T) {
	img := image.NewGray(image.Rect(0, 0, 80, 80))
	a, b, c := image.Rect(1, 1, 30, 14), image.Rect(20, 20, 49, 33), image.Rect(10, 40, 39, 53)
	img.SetGray(12, 42, color.Gray{Y: 1})
	boxes, duplicates := distinct(img, []image.Rectangle{a, b, c})
	if len(boxes) != 2 || boxes[0] != a || boxes[1] != c || !duplicates[a] || duplicates[c] {
		t.Fatalf("distinct returned %v, duplicate markers %v", boxes, duplicates)
	}
}

func TestLocateSynthetic(t *testing.T) {
	for _, bin := range []string{"magick", "tesseract"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("requires %s", bin)
		}
	}
	if langs, err := exec.Command("tesseract", "--list-langs").Output(); err != nil || !bytes.Contains(langs, []byte("\neng\n")) {
		t.Skip("requires tesseract-data-eng")
	}
	if err := exec.Command("magick", "-font", "Liberation-Sans", "label:test", "null:").Run(); err != nil {
		t.Skip("requires Liberation Sans")
	}

	// Simulate a 5K desktop at 2x with non-zero logical offsets. The same
	// source is captured at both the stream and full logical resolution.
	monitor := hypr.Monitor{Width: 5120, Height: 3200, Scale: 2, X: -2560, Y: 64}
	for _, w := range []int{1280, 2560} {
		t.Run(fmt.Sprintf("Inbox-%d", w), func(t *testing.T) {
			args := []string{
				"-size", "2560x1600", "xc:#F8FCFF", "-font", "Liberation-Sans",
				"-fill", "#c2e7ff", "-draw", "roundrectangle 8,72 160,128 15,15",
				"-fill", "#0F2040", "-pointsize", "14", "-annotate", "+50+105", "Compose",
				"-annotate", "+8+158", "Inbox", "-annotate", "+8+188", "Sent",
				"-annotate", "+8+218", "Drafts", "-annotate", "+493+51", "Search mail",
			}
			for i := 1; i <= 15; i++ {
				y := 72 + i*47
				args = append(args,
					"-annotate", fmt.Sprintf("+282+%d", y), "Someone",
					"-annotate", fmt.Sprintf("+493+%d", y), "Inbox update",
					"-annotate", fmt.Sprintf("+710+%d", y), "This is a test message with a file attachment")
				if w == 2560 {
					// Add enough distinct labels to exercise parallel recognition.
					args = append(args, "-annotate", fmt.Sprintf("+1200+%d", y), fmt.Sprintf("Mail %02d", i),
						"-annotate", fmt.Sprintf("+1450+%d", y), fmt.Sprintf("Note %02d", i))
				}
			}
			args = append(args, "-resize", fmt.Sprintf("%dx%d", w, w*5/8))
			shot := synthetic(t, args)
			shot.Monitor = monitor
			nx, ny, err := Locate(t.Context(), shot, " cOMPOse ")
			if err != nil {
				t.Fatal(err)
			}
			x, y := shot.ToGlobalNorm(nx, ny)
			if math.Abs(x-(-2560+80)) > 3 || math.Abs(y-(64+101)) > 3 {
				t.Fatalf("got %.1f,%.1f", x, y)
			}
		})
	}

	t.Run("DarkGrid", func(t *testing.T) {
		var draw strings.Builder
		for y := range 15 {
			for x := range 15 {
				fmt.Fprintf(&draw, "rectangle %d,%d %d,%d ", x*80+1, y*80+1, x*80+78, y*80+78)
			}
		}
		args := []string{
			"-size", "1200x1200", "xc:#111111", "-font", "Liberation-Sans",
			"-fill", "#333333", "-draw", draw.String(),
			"-fill", "#082e57", "-draw", "rectangle 961,881 1038,958",
			"-fill", "#F8FCFF", "-pointsize", "14", "-annotate", "+970+925", "Compose",
		}
		nx, ny, err := Locate(t.Context(), synthetic(t, args), "Compose")
		if err != nil || math.Abs(nx*1.2-1000) > 3 || math.Abs(ny*1.2-920) > 3 {
			t.Fatalf("got %.1f,%.1f %v", nx, ny, err)
		}
		args = append(args, "-annotate", "+170+205", "Compose")
		if _, _, err := Locate(t.Context(), synthetic(t, args), "Compose"); !errors.Is(err, ErrAmbiguous) {
			t.Fatal(err)
		}
	})

	t.Run("TwoTiledApps", func(t *testing.T) {
		shot := synthetic(t, []string{"-size", "1280x720", "xc:white", "-font", "Liberation-Sans", "-pointsize", "18", "-annotate", "+45+120", "Compose", "-annotate", "+800+440", "Compose"})
		if _, _, err := Locate(t.Context(), shot, "Compose"); !errors.Is(err, ErrAmbiguous) {
			t.Fatalf("full desktop should be ambiguous, got %v", err)
		}
		x, y, err := LocateIn(t.Context(), shot, "Compose", image.Rect(650, 90, 1280, 700))
		if err != nil || x < 620 || x > 695 || y < 590 || y > 615 {
			t.Fatalf("focused tile got %g,%g: %v", x, y, err)
		}
	})
	t.Run("RejectPartialAction", func(t *testing.T) {
		for _, size := range []string{"14", "28"} {
			args := []string{"-size", "640x480", "xc:white", "-font", "Liberation-Sans", "-fill", "black", "-pointsize", size, "-annotate", "+55+160", "Send later"}
			shot := synthetic(t, args)
			if _, _, err := Locate(t.Context(), shot, "Send"); !errors.Is(err, ErrNotFound) {
				t.Errorf("size %s, Send matched Send later: %v", size, err)
			}
			if _, _, err := Locate(t.Context(), shot, "Send later"); err != nil {
				t.Errorf("size %s, Send later: %v", size, err)
			}
		}
	})
}

func synthetic(t *testing.T, args []string) *screen.Shot {
	t.Helper()
	jpg, err := exec.Command("magick", append(args, "-quality", "70", "jpeg:-")...).Output()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpg))
	if err != nil {
		t.Fatal(err)
	}
	return &screen.Shot{JPEG: jpg, Width: cfg.Width, Height: cfg.Height}
}

func TestLocateNearIgnoresTextCutByItsEdge(t *testing.T) {
	whole := image.Rect(0, 0, 2000, 1000)
	area := image.Rect(500, 300, 1200, 600)
	cut, clear := image.Rect(1150, 400, 1195, 415), image.Rect(700, 400, 760, 415)
	if got := inside([]image.Rectangle{cut, clear}, whole, area); len(got) != 1 || got[0] != clear {
		t.Fatal(got)
	}
	// The same position is fine when the window itself ends there.
	if got := inside([]image.Rectangle{cut}, area, area); len(got) != 1 {
		t.Fatal(got)
	}
}

func TestUnchangedRawPixels(t *testing.T) {
	shot := func(shade byte) *screen.Shot {
		img := image.NewRGBA(image.Rect(0, 0, 640, 360))
		for i := range img.Pix {
			img.Pix[i] = 255
		}
		img.SetRGBA(320, 180, color.RGBA{shade, shade, shade, 255})
		return &screen.Shot{Pixels: img, Width: 640, Height: 360, Monitor: hypr.Monitor{Width: 1280, Height: 720, Scale: 2}}
	}
	if !Unchanged(shot(255), shot(255), 500, 500) || Unchanged(shot(255), shot(0), 500, 500) {
		t.Fatal("raw pixels compared incorrectly")
	}
}

func makeSceneShot(t testing.TB, w, h int, mutate func(*image.RGBA)) *screen.Shot {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			i := y*img.Stride + x*4
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = byte(20+(x*3)%200), byte(30+(y*5)%200), byte(40+((x+y)*2)%200), 255
		}
	}
	// Draw a crisp target control centered near (512, 340) on 0..1000.
	cx, cy := int(512*float64(w)/1000), int(340*float64(h)/1000)
	draw.Draw(img, image.Rect(cx-36, cy-16, cx+36, cy+16), image.NewUniform(color.RGBA{30, 120, 220, 255}), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(cx-20, cy-4, cx+20, cy+4), image.White, image.Point{}, draw.Src)
	if mutate != nil {
		mutate(img)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 70}); err != nil {
		t.Fatal(err)
	}
	return &screen.Shot{
		JPEG:    buf.Bytes(),
		Width:   w,
		Height:  h,
		Monitor: hypr.Monitor{Name: "DP-1", Width: 5120, Height: 2880, X: -2560, Y: 0, Scale: 2},
	}
}

func TestUnchangedPointEdgesAndCorruptIdenticalJPEG(t *testing.T) {
	base := makeSceneShot(t, 1280, 720, nil)
	clockTick := makeSceneShot(t, 1280, 720, func(img *image.RGBA) {
		draw.Draw(img, image.Rect(1180, 8, 1268, 28), image.Black, image.Point{}, draw.Src)
	})
	moved := makeSceneShot(t, 1280, 720, func(img *image.RGBA) {
		cx, cy := 512*1280/1000, 340*720/1000
		draw.Draw(img, image.Rect(cx-19, cy-4, cx+21, cy+4), image.Black, image.Point{}, draw.Src)
	})
	chromaChanged := makeSceneShot(t, 1280, 720, func(img *image.RGBA) {
		cx, cy := 512*1280/1000, 340*720/1000
		draw.Draw(img, image.Rect(cx-10, cy-10, cx+10, cy+10), image.NewUniform(color.RGBA{220, 60, 30, 255}), image.Point{}, draw.Src)
	})

	if bytes.Equal(base.JPEG, clockTick.JPEG) {
		t.Fatal("expected different JPEG bytes after corner update")
	}
	if !Unchanged(base, base, 512, 340) {
		t.Fatal("identical valid JPEG rejected")
	}
	if !Unchanged(base, clockTick, 512, 340) {
		t.Fatal("unrelated corner update rejected")
	}
	if Unchanged(base, moved, 512, 340) || Unchanged(base, chromaChanged, 512, 340) {
		t.Fatal("changed target accepted")
	}

	// Edge normalized coordinates must work cleanly.
	for _, pt := range [][2]float64{{0, 0}, {1000, 1000}, {0, 1000}, {1000, 0}} {
		if !Unchanged(base, base, pt[0], pt[1]) {
			t.Fatalf("edge coordinate %v rejected", pt)
		}
	}
	for _, pt := range [][2]float64{{-0.1, 500}, {1000.1, 500}, {500, math.Inf(1)}, {math.NaN(), 500}} {
		if Unchanged(base, base, pt[0], pt[1]) {
			t.Fatalf("invalid coordinate %v accepted", pt)
		}
	}

	// Corrupt/truncated/malformed JPEGs must be rejected even when before and
	// after hold identical bytes (including a valid EOI after corrupt scan data).
	dummy := *base
	dummy.JPEG = []byte("not a jpeg")
	truncated := *base
	truncated.JPEG = append([]byte(nil), base.JPEG[:len(base.JPEG)/2]...)
	corruptScan := *base
	corruptScan.JPEG = append([]byte(nil), base.JPEG...)
	if sos := bytes.Index(corruptScan.JPEG, []byte{0xff, 0xda}); sos > 0 && sos+32 < len(corruptScan.JPEG)-2 {
		// Inject an invalid marker inside the scan while preserving trailing EOI.
		corruptScan.JPEG[sos+24] = 0xff
		corruptScan.JPEG[sos+25] = 0xc0
	}
	zeroDims := *base
	zeroDims.Width, zeroDims.Height = 0, 0
	badMon := *base
	badMon.Monitor = hypr.Monitor{}
	for name, bad := range map[string]*screen.Shot{
		"dummy":        &dummy,
		"truncated":    &truncated,
		"corrupt-scan": &corruptScan,
		"zero-dims":    &zeroDims,
		"bad-monitor":  &badMon,
	} {
		if Unchanged(bad, bad, 512, 340) {
			t.Errorf("%s identical shot accepted", name)
		}
	}

	// Identical JPEG bytes must not hide differing raw Pixels.
	p1 := image.NewRGBA(image.Rect(0, 0, 1280, 720))
	p2 := image.NewRGBA(image.Rect(0, 0, 1280, 720))
	p2.SetRGBA(512*1280/1000, 340*720/1000, color.RGBA{255, 0, 0, 255})
	rawA, rawB := *base, *base
	rawA.Pixels, rawB.Pixels = p1, p2
	if Unchanged(&rawA, &rawB, 512, 340) {
		t.Fatal("differing Pixels masked by matching JPEG bytes")
	}
}

func BenchmarkUnchangedIdenticalJPEG(b *testing.B) {
	shot := makeSceneShot(b, 1280, 720, nil)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if !Unchanged(shot, shot, 512, 340) {
			b.Fatal("expected unchanged")
		}
	}
}

func BenchmarkUnchangedDifferentJPEGUnchangedSpot(b *testing.B) {
	before := makeSceneShot(b, 1280, 720, nil)
	after := makeSceneShot(b, 1280, 720, func(img *image.RGBA) {
		draw.Draw(img, image.Rect(1180, 8, 1268, 28), image.Black, image.Point{}, draw.Src)
	})
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if !Unchanged(before, after, 512, 340) {
			b.Fatal("expected unchanged")
		}
	}
}

func BenchmarkUnchangedRawPixels(b *testing.B) {
	mon := hypr.Monitor{Name: "DP-1", Width: 5120, Height: 2880, Scale: 2}
	img1 := image.NewRGBA(image.Rect(0, 0, 1280, 720))
	img2 := image.NewRGBA(image.Rect(0, 0, 1280, 720))
	s1 := &screen.Shot{Pixels: img1, Width: 1280, Height: 720, Monitor: mon}
	s2 := &screen.Shot{Pixels: img2, Width: 1280, Height: 720, Monitor: mon}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if !Unchanged(s1, s2, 512, 340) {
			b.Fatal("expected unchanged")
		}
	}
}
