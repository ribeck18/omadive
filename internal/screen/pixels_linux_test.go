package screen

import (
	"encoding/binary"
	"fmt"
	"image"
	"testing"
	"time"
)

func TestScaleFormatsAndRounding(t *testing.T) {
	for _, tc := range []struct{ format, pixel uint32 }{
		{1, 0xff123456},
		{0x34324241, 0xff563412},
		{0x30335258, 0x12<<22 | 0x34<<12 | 0x56<<2},
		{0x30334241, 0x56<<22 | 0x34<<12 | 0x12<<2},
	} {
		src := make([]byte, 5*3*4)
		for i := 0; i < len(src); i += 4 {
			binary.LittleEndian.PutUint32(src[i:], tc.pixel)
		}
		binary.LittleEndian.PutUint32(src, 0)
		dst := image.NewRGBA(image.Rect(0, 0, 2, 1))
		scalePixels(src, 5, 3, tc.format, dst)
		for i, want := range []byte{15, 43, 72, 255, 18, 52, 86, 255} {
			if dst.Pix[i] != want {
				t.Fatalf("format %x produced %v at byte %d, expected %d", tc.format, dst.Pix, i, want)
			}
		}
	}
}

// BenchmarkStreamJPEG measures from a filled 32-bit wl_shm buffer through
// scaling, thumbnail, change detection and the encoded, immutable JPEG. The
// compositor and network are outside this benchmark.
func BenchmarkStreamJPEG(b *testing.B) {
	for _, size := range [][2]int{{1280, 800}, {5120, 2880}} {
		w, h := size[0], size[1]
		b.Run(fmt.Sprintf("%dx%d", w, h), func(b *testing.B) {
			src := make([]byte, 4*w*h)
			for i := range src {
				src[i] = byte(i/4%157 + i/639%23)
			}
			s := NewStream(StreamOptions{}).(*liveStream)
			ow, oh := TargetSize(w, h, s.Options)
			last := &Shot{Thumb: make([]byte, ThumbW*ThumbH)}
			b.ReportAllocs()
			b.SetBytes(int64(len(src)))
			for b.Loop() {
				start := time.Now()
				img := frameImage(ow, oh)
				scalePixels(src, w, h, 1, img)
				f := &rawFrame{img: img, Shot: Shot{Width: ow, Height: oh, StartedAt: start}}
				if shot, err := s.sample(f, last); err != nil || shot == nil {
					b.Fatalf("sample failed: %v", err)
				}
			}
		})
	}
}

func TestScalePixelsAgainstReference(t *testing.T) {
	const w, h = 48, 28
	rgb := synth(w, h)
	shm := make([]byte, w*h*4)
	for _, format := range []uint32{0, 0x34324258, 0x30335258} {
		r, g, b, _ := pixelShifts(format)
		for i := range w * h {
			p := rgb[3*i : 3*i+3]
			binary.LittleEndian.PutUint32(shm[4*i:], uint32(p[0])<<r|uint32(p[1])<<g|uint32(p[2])<<b)
		}
		for _, size := range [][2]int{{w, h}, {w / 2, h / 2}, {w / 4, h / 4}, {13, 9}} {
			ow, oh := size[0], size[1]
			dst := image.NewRGBA(image.Rect(0, 0, ow, oh))
			scalePixels(shm, w, h, format, dst)
			for y := range oh {
				for x := range ow {
					want := refPixel(rgb, w, h, ow, oh, x, y)
					p := dst.RGBAAt(x, y)
					if got := [3]byte{p.R, p.G, p.B}; got != want || p.A != 255 {
						t.Fatalf("format %x %dx%d at (%d,%d) got %v, want %v", format, ow, oh, x, y, p, want)
					}
				}
			}
		}
	}
}

func TestScaleOutputTransforms(t *testing.T) {
	// Each buffer is the same 4x2 pattern transformed by wl_output.
	for transform, pattern := range []string{
		"12345678", "48372615", "87654321", "51627384",
		"43218765", "15263748", "56781234", "84736251",
	} {
		w := wayland{width: 4, height: 2, transform: uint32(transform)}
		if transform&1 != 0 {
			w.width, w.height = w.height, w.width
		}
		for _, v := range pattern {
			w.pixels = append(w.pixels, 0, 0, byte(v), 255)
		}
		dst := w.scaledImage(Options{MaxWidth: 4, MaxHeight: 2})
		if dst.Rect != image.Rect(0, 0, 4, 2) {
			t.Fatalf("transform %d produced wrong bounds %s", transform, dst.Rect)
		}
		for i, v := range "12345678" {
			if dst.Pix[i*4] != byte(v) {
				t.Fatalf("transform %d: incorrect pixel %d", transform, i)
			}
		}
	}
}
