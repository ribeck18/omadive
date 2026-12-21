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
