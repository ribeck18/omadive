package screen

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"os"
	"testing"

	"github.com/ribeck18/omadive/internal/hypr"
)

func TestParsePPM(t *testing.T) {
	good := append([]byte("P6\n# c\n2 1\n255\n"), 1, 2, 3, 4, 5, 6)
	w, h, rgb, err := ParsePPM(good)
	if err != nil || w != 2 || h != 1 || !bytes.Equal(rgb, []byte{1, 2, 3, 4, 5, 6}) {
		t.Fatal(w, h, rgb, err)
	}
	for name, in := range map[string][]byte{
		"magic":    []byte("P5\n1 1\n255\nabc"),
		"short":    []byte("P6\n2 2\n255\nabc"),
		"maxval":   []byte("P6\n1 1\n65535\nabcdef"),
		"nonnum":   []byte("P6\nx 1\n255\n"),
		"empty":    {},
		"zerodims": []byte("P6\n0 1\n255\n"),
	} {
		if _, _, _, err := ParsePPM(in); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestTargetSize(t *testing.T) {
	tests := []struct{ w, h, ow, oh int }{
		{5120, 2880, 1280, 720},
		{2560, 1600, 1280, 800},
		{1000, 500, 1000, 500},
		{1920, 1080, 1280, 720},
		{1440, 2560, 450, 800},
	}
	for _, tt := range tests {
		ow, oh := TargetSize(tt.w, tt.h, Options{})
		if ow != tt.ow || oh != tt.oh {
			t.Errorf("%dx%d: got %dx%d want %dx%d", tt.w, tt.h, ow, oh, tt.ow, tt.oh)
		}
	}
}

func synth(w, h int) []byte {
	b := make([]byte, w*h*3)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := (y*w + x) * 3
			b[i], b[i+1], b[i+2] = byte(x*7+y), byte(y*3), byte(x+y*5)
		}
	}
	return b
}

// reference: mean over the exact integer-edge box.
func refPixel(src []byte, w, h, ow, oh, ox, oy int) [3]byte {
	var s [3]int
	n := 0
	for y := oy * h / oh; y < (oy+1)*h/oh; y++ {
		for x := ox * w / ow; x < (ox+1)*w/ow; x++ {
			for c := 0; c < 3; c++ {
				s[c] += int(src[(y*w+x)*3+c])
			}
			n++
		}
	}
	var o [3]byte
	for c := range o {
		o[c] = byte((s[c] + n/2) / n)
	}
	return o
}

func TestDownscale(t *testing.T) {
	tests := []struct{ w, h, ow, oh int }{
		{64, 32, 16, 8},    // 4x4 fast path
		{60, 30, 20, 10},   // 3x3 exact
		{64, 36, 20, 11},   // non-integer
		{100, 50, 100, 50}, // identity
		{30, 20, 7, 3},
	}
	for _, tt := range tests {
		src := synth(tt.w, tt.h)
		img := Downscale(src, tt.w, tt.h, tt.ow, tt.oh)
		for oy := 0; oy < tt.oh; oy++ {
			for ox := 0; ox < tt.ow; ox++ {
				want := refPixel(src, tt.w, tt.h, tt.ow, tt.oh, ox, oy)
				i := oy*img.Stride + ox*4
				got := [3]byte{img.Pix[i], img.Pix[i+1], img.Pix[i+2]}
				if got != want || img.Pix[i+3] != 255 {
					t.Fatalf("%+v (%d,%d): got %v want %v", tt, ox, oy, got, want)
				}
			}
		}
	}
}

func TestToFromGlobal(t *testing.T) {
	s := &Shot{Width: 1280, Height: 720, Monitor: hypr.Monitor{Width: 5120, Height: 2880, Scale: 2, X: 100, Y: 50}}
	tests := []struct{ px, py, gx, gy float64 }{
		{0, 0, 100, 50},
		{640, 360, 1380, 770},
		{1280, 720, 2660, 1490},
	}
	for _, tt := range tests {
		gx, gy := s.ToGlobal(tt.px, tt.py)
		if gx != tt.gx || gy != tt.gy {
			t.Errorf("ToGlobal(%v,%v)=%v,%v want %v,%v", tt.px, tt.py, gx, gy, tt.gx, tt.gy)
		}
		px, py := s.FromGlobal(gx, gy)
		if math.Abs(px-tt.px) > 1e-9 || math.Abs(py-tt.py) > 1e-9 {
			t.Errorf("roundtrip %v,%v -> %v,%v", tt.px, tt.py, px, py)
		}
	}
	// rotated monitor: logical dims swap
	r := &Shot{Width: 450, Height: 800, Monitor: hypr.Monitor{Width: 5120, Height: 2880, Scale: 2, Transform: 1}}
	if x, y := r.ToGlobal(450, 800); x != 1440 || y != 2560 {
		t.Errorf("rotated: %v,%v", x, y)
	}
}

func TestHash(t *testing.T) {
	grad := image.NewRGBA(image.Rect(0, 0, 90, 80))
	inv := image.NewRGBA(image.Rect(0, 0, 90, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 90; x++ {
			v := byte(x * 2)
			grad.Pix[y*grad.Stride+x*4], grad.Pix[y*grad.Stride+x*4+1], grad.Pix[y*grad.Stride+x*4+2] = v, v, v
			inv.Pix[y*inv.Stride+x*4], inv.Pix[y*inv.Stride+x*4+1], inv.Pix[y*inv.Stride+x*4+2] = 255-v, 255-v, 255-v
		}
	}
	if h := DHash(grad); h != math.MaxUint64 {
		t.Errorf("increasing gradient hash %x", h)
	}
	if h := DHash(inv); h != 0 {
		t.Errorf("decreasing gradient hash %x", h)
	}
	if d := Distance(DHash(grad), DHash(inv)); d != 64 {
		t.Errorf("distance %d", d)
	}
	if Distance(5, 5) != 0 || Distance(0, 7) != 3 {
		t.Error("Distance")
	}
}

func BenchmarkDownscale4x(b *testing.B) {
	src := synth(5120, 2880)
	b.SetBytes(int64(len(src)))
	for i := 0; i < b.N; i++ {
		Downscale(src, 5120, 2880, 1280, 720)
	}
}

func TestLiveCapture(t *testing.T) {
	if os.Getenv("HYPRLAND_INSTANCE_SIGNATURE") == "" || os.Getenv("WAYLAND_DISPLAY") == "" {
		t.Skip("no Wayland session")
	}
	c, err := hypr.New()
	if err != nil {
		t.Skip(err)
	}
	mon, err := c.FocusedMonitor()
	if err != nil {
		t.Skip(err)
	}
	var best *Shot
	for i := 0; i < 8; i++ {
		s, err := Capture(context.Background(), mon, Options{})
		if err != nil {
			t.Fatal(err)
		}
		tm := s.Timing
		t.Logf("run %d: total=%v spawn(hdr)=%v read=%v scale-tail=%v encode+hash=%v jpeg=%dKB %dx%d src=%v",
			i, tm.Total, tm.Spawn, tm.Read, tm.Scale, tm.Encode, len(s.JPEG)/1024, s.Width, s.Height, tm.SrcSize)
		if best == nil || tm.Total < best.Timing.Total {
			best = s
		}
	}
	if _, err := jpeg.Decode(bytes.NewReader(best.JPEG)); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(os.Stderr, "best total %v\n", best.Timing.Total)
	_ = bufio.NewReader
}
