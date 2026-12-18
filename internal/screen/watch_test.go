package screen

import (
	"context"
	"image"
	"image/color"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
)

func TestChangedSeesSmallEdits(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 1280, 800))
	for i := range img.Pix {
		img.Pix[i] = 240
	}
	a := &Shot{Thumb: Thumbnail(img), Hash: DHash(img)}
	// "Type" two dark 8x14 glyphs.
	for _, x0 := range []int{400, 409} {
		for y := 300; y < 314; y++ {
			for x := x0; x < x0+6; x++ {
				img.Set(x, y, color.RGBA{20, 20, 20, 255})
			}
		}
	}
	b := &Shot{Thumb: Thumbnail(img), Hash: DHash(img)}
	if Distance(a.Hash, b.Hash) > 1 {
		t.Log("dHash noticed too")
	}
	if !Changed(a, b) {
		t.Fatalf("two typed characters not detected (%d cells)", ChangedCells(a, b))
	}
	if Changed(a, a) {
		t.Fatal("identical frames reported as changed")
	}
	// The same edit inside an ignored rectangle (global logical px of a
	// 2560x1600 logical monitor) does not count.
	a.Monitor = hypr.Monitor{Width: 2560, Height: 1600, Scale: 1}
	b.Monitor = a.Monitor
	if Changed(a, b, image.Rect(780, 580, 840, 640)) {
		t.Fatalf("edit inside the ignored area counted (%d cells)", ChangedCells(a, b, image.Rect(780, 580, 840, 640)))
	}
}

func TestWatcherAfter(t *testing.T) {
	n := 0
	w := NewWatcher(func(ctx context.Context) (*Shot, error) {
		n++
		return &Shot{StartedAt: time.Now(), Hash: uint64(n)}, nil
	}, time.Hour) // only kicks capture
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)
	mark := time.Now()
	s, err := w.After(ctx, mark)
	if err != nil || s.StartedAt.Before(mark) {
		t.Fatalf("%v %v", s, err)
	}
}

// TestLiveCaptureCost logs how long one capture takes on this machine.
func TestLiveCaptureCost(t *testing.T) {
	h, err := hypr.New()
	if err != nil {
		t.Skip(err)
	}
	m, err := h.FocusedMonitor()
	if err != nil {
		t.Skip(err)
	}
	var total time.Duration
	for i := 0; i < 5; i++ {
		s, err := Capture(context.Background(), m, Options{})
		if err != nil {
			t.Fatal(err)
		}
		total += s.Timing.Total
	}
	t.Logf("capture %dx%d: %v average", m.Width, m.Height, total/5)
}
