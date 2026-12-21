package screen

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
)

func TestToGlobalNorm(t *testing.T) {
	s := Shot{Monitor: hypr.Monitor{Width: 5120, Height: 2880, Scale: 2, X: -2560, Y: 50}}
	for _, c := range []struct{ nx, ny, x, y float64 }{
		{0, 0, -2560, 50},
		{500, 250, -1280, 410},
		{1000, 1000, -1, 1489},
		{-1, 1001, -2560, 1489},
	} {
		if x, y := s.ToGlobalNorm(c.nx, c.ny); x != c.x || y != c.y {
			t.Errorf("ToGlobalNorm(%v,%v) = (%v,%v), want (%v,%v)", c.nx, c.ny, x, y, c.x, c.y)
		}
	}
	s.Monitor.Transform = 1
	if x, y := s.ToGlobalNorm(500, 500); x != -1840 || y != 1330 {
		t.Fatalf("rotated center (%v,%v)", x, y)
	}
}

func fakeMonitor() (hypr.Monitor, error) {
	return hypr.Monitor{Name: "TEST", Width: ThumbW, Height: ThumbH, Scale: 1}, nil
}

// Keep real timing, downscaling, change detection and JPEG work separate from
// deterministic scheduler tests. The fake source is driven one frame at a time.
func startTestStream(t *testing.T, opts StreamOptions) (*liveStream, <-chan *output) {
	t.Helper()
	if opts.FocusedMonitor == nil {
		opts.FocusedMonitor = fakeMonitor
	}
	s := NewStream(opts).(*liveStream)
	started := make(chan *output, 1)
	s.capture = func(ctx context.Context, o *output) error {
		started <- o
		<-ctx.Done()
		return ctx.Err()
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s, started
}

func frame(o *output, level byte) *rawFrame {
	img := image.NewRGBA(image.Rect(0, 0, ThumbW, ThumbH))
	for i := range img.Pix {
		img.Pix[i] = level
	}
	return &rawFrame{img: img, Shot: Shot{
		Width: ThumbW, Height: ThumbH, Monitor: o.mon, StartedAt: time.Now(), TakenAt: time.Now(),
	}}
}

func noFrame(t *testing.T, s Stream) {
	t.Helper()
	synctest.Wait()
	select {
	case <-s.Frames():
		t.Fatal("unexpected frame")
	default:
	}
}

func TestStreamStaticIgnoreAndImmediateChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, started := startTestStream(t, StreamOptions{Ignore: func(m hypr.Monitor) []image.Rectangle {
			return []image.Rectangle{image.Rect(m.X+5, 5, m.X+13, 13)}
		}})
		defer s.Close()
		o := <-started
		o.offer(frame(o, 0))
		first := <-s.Frames()
		if s.Latest() != first {
			t.Fatal("missing initial shot")
		}
		if _, err := jpeg.Decode(bytes.NewReader(first.JPEG)); err != nil {
			t.Fatal(err)
		}
		for range 60 {
			time.Sleep(captureInterval)
			f := frame(o, 0)
			// Glowing border, animated companion and one stray changed cell.
			for _, y := range []int{0, 6} {
				for x := 6; x <= 12; x++ {
					f.img.Pix[y*f.img.Stride+x*4] = 255
				}
			}
			f.img.Pix[40*f.img.Stride+40*4] = 255
			o.offer(f)
			s.Kick()
			noFrame(t, s)
		}
		if s.Latest() != first {
			t.Fatal("static frame replaced the last sent image")
		}
		start := time.Now()
		time.Sleep(captureInterval)
		f := frame(o, 0)
		for x := 40; x < 42; x++ {
			f.img.Pix[40*f.img.Stride+x*4] = 255
		}
		o.offer(f)
		select {
		case got := <-s.Frames():
			if got == first || got != s.Latest() || time.Since(start) >= 40*time.Millisecond {
				t.Fatal("change did not emit at the next capture")
			}
		case <-time.After(40*time.Millisecond - captureInterval):
			t.Fatal("change timed out")
		}
	})
}

func TestStreamThrottleAndBackpressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, started := startTestStream(t, StreamOptions{})
		defer s.Close()
		o := <-started
		o.offer(frame(o, 0))
		<-s.Frames()
		for i := range 4 {
			time.Sleep(40 * time.Millisecond)
			o.offer(frame(o, byte((i+1)*40)))
			s.Kick()
			noFrame(t, s)
		}
		time.Sleep(40 * time.Millisecond)
		synctest.Wait()
		if got := s.Latest().Thumb[0]; got != 160 {
			t.Fatalf("lost last change during throttle, got %d", got)
		}
		// Keep the frames channel full while a newer image arrives.
		o.offer(frame(o, 220))
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		if got := (<-s.Frames()).Thumb[0]; got != 220 {
			t.Fatalf("stale queued frame %d", got)
		}
	})
}

func TestStreamHeartbeatWhileCompositorIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, started := startTestStream(t, StreamOptions{FPSIdle: .5})
		defer s.Close()
		o := <-started
		o.offer(frame(o, 123))
		first := <-s.Frames()
		time.Sleep(1999 * time.Millisecond)
		noFrame(t, s)
		time.Sleep(time.Millisecond)
		hb := <-s.Frames()
		if first == hb || first.TakenAt != hb.TakenAt || &first.JPEG[0] != &hb.JPEG[0] {
			t.Fatal("heartbeat should reuse the original image")
		}
	})
}

func TestStreamMonitorSwitchAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mon, _ := fakeMonitor()
		s, started := startTestStream(t, StreamOptions{
			FocusedMonitor: func() (hypr.Monitor, error) { return mon, nil },
		})
		defer s.Close()
		a := <-started
		a.offer(frame(a, 88))
		synctest.Wait()
		mon.Name = "TEST-2"
		mon.X = -900
		s.Kick()
		b := <-started
		noFrame(t, s)
		if s.Latest() != nil || b.mon != mon {
			t.Fatal("stale capture after focus switch")
		}
		b.offer(frame(b, 88))
		noFrame(t, s) // output switches respect the same provider FPS budget
		time.Sleep(200 * time.Millisecond)
		if got := <-s.Frames(); got.Monitor != mon {
			t.Fatal("new output did not send an initial image")
		}
		if err := s.Start(t.Context()); err == nil {
			t.Fatal("stream started twice")
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if _, open := <-s.Frames(); open || s.Latest() != nil {
			t.Fatal("stream not closed")
		}
	})
}

func TestStreamFallback(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("PATH", dir)
	const script = "#!/bin/sh\nprintf 'P6\\n2 1\\n255\\nabcdef'\n"
	if err := os.WriteFile(filepath.Join(dir, "grim"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, 2)
	s := NewStream(StreamOptions{FocusedMonitor: fakeMonitor, OnError: func(err error) { errs <- err }})
	defer s.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if f := <-s.Frames(); f == nil || f.Width != 2 || f.Height != 1 || len(f.JPEG) == 0 {
		t.Fatalf("missing fallback image: %v", f)
	}
	select {
	case err := <-errs:
		if !strings.Contains(err.Error(), "falling back to grim") {
			t.Fatal(err)
		}
	default:
		t.Fatal("missing fallback diagnostic")
	}
}

func TestStreamStartupFailure(t *testing.T) {
	errFocus := errors.New("focus unavailable")
	errs := make(chan error, 1)
	s := NewStream(StreamOptions{
		FocusedMonitor: func() (hypr.Monitor, error) { return hypr.Monitor{}, errFocus },
		OnError:        func(err error) { errs <- err },
	})
	defer s.Close()
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, open := <-s.Frames(); open || !errors.Is(<-errs, errFocus) {
		t.Fatal("startup failure did not terminate stream")
	}
}
