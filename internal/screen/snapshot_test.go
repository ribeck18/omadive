package screen

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
)

func testRawFrame(mon hypr.Monitor, w, h int, shade byte) *rawFrame {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			i := y*img.Stride + x*4
			img.Pix[i] = byte((int(shade) + x*3) & 0xff)
			img.Pix[i+1] = byte((int(shade) + y*5) & 0xff)
			img.Pix[i+2] = byte((int(shade) + (x ^ y)) & 0xff)
			img.Pix[i+3] = 255
		}
	}
	now := time.Now()
	return &rawFrame{
		img: img,
		Shot: Shot{
			Width: w, Height: h, Monitor: mon,
			StartedAt: now, TakenAt: now,
		},
	}
}

func stubSnapshotBackends(t *testing.T, wl, grim func(context.Context, hypr.Monitor, Options) (*rawFrame, error)) {
	t.Helper()
	origWL, origGrim := snapshotWayland, snapshotGrim
	t.Cleanup(func() {
		snapshotWayland, snapshotGrim = origWL, origGrim
	})
	snapshotWayland, snapshotGrim = wl, grim
}

func TestSnapshotJPEGNativeAndSameCodec(t *testing.T) {
	mon := hypr.Monitor{Name: "DP-1", Width: 2560, Height: 1440, Scale: 2}
	opts := Options{MaxWidth: 640, MaxHeight: 360, Quality: 70}
	var captured *rawFrame
	stubSnapshotBackends(t,
		func(_ context.Context, gotMon hypr.Monitor, gotOpt Options) (*rawFrame, error) {
			if gotMon != mon || gotOpt != opts {
				t.Fatalf("unexpected capture args: %+v %+v", gotMon, gotOpt)
			}
			captured = testRawFrame(mon, 640, 360, 40)
			return captured, nil
		},
		func(context.Context, hypr.Monitor, Options) (*rawFrame, error) {
			t.Fatal("grim fallback should not run when Wayland succeeds")
			return nil, nil
		},
	)

	shot, err := SnapshotJPEG(t.Context(), mon, opts)
	if err != nil {
		t.Fatal(err)
	}
	if shot.Pixels != nil {
		t.Fatal("SnapshotJPEG must not retain pooled raw pixels")
	}
	if captured.img != nil {
		t.Fatal("SnapshotJPEG did not release raw frame buffer back to pool")
	}
	if shot.Monitor != mon || shot.Width != 640 || shot.Height != 360 || len(shot.JPEG) == 0 || len(shot.Thumb) != ThumbW*ThumbH {
		t.Fatalf("unexpected shot metadata: %+v jpeg=%d thumb=%d", shot.Monitor, len(shot.JPEG), len(shot.Thumb))
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(shot.JPEG))
	if err != nil || cfg.Width != 640 || cfg.Height != 360 {
		t.Fatalf("invalid JPEG: %+v %v", cfg, err)
	}

	// Stream frames encode via (*rawFrame).encode(opt.Quality); identical
	// pixels and options must produce bit-identical same-codec JPEG bytes.
	streamRef := testRawFrame(mon, 640, 360, 40)
	defer streamRef.release()
	want, err := streamRef.encode(opts.Quality)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(shot.JPEG, want.JPEG) {
		t.Fatal("SnapshotJPEG codec output diverged from Stream encoder")
	}
}

func TestSnapshotJPEGFallbackToGrim(t *testing.T) {
	mon := hypr.Monitor{Name: "DP-1", Width: 1280, Height: 720, Scale: 1}
	grimCalls := 0
	stubSnapshotBackends(t,
		func(context.Context, hypr.Monitor, Options) (*rawFrame, error) {
			return nil, errors.New("wayland protocol unavailable")
		},
		func(_ context.Context, gotMon hypr.Monitor, gotOpt Options) (*rawFrame, error) {
			grimCalls++
			if gotMon != mon || gotOpt != (Options{}).norm() {
				t.Fatalf("unexpected fallback args: %+v %+v", gotMon, gotOpt)
			}
			return testRawFrame(mon, 320, 180, 90), nil
		},
	)

	shot, err := SnapshotJPEG(t.Context(), mon, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if grimCalls != 1 || shot.Pixels != nil || len(shot.JPEG) == 0 || shot.Width != 320 || shot.Height != 180 {
		t.Fatalf("fallback failed: calls=%d shot=%+v", grimCalls, shot)
	}
	if _, err := jpeg.Decode(bytes.NewReader(shot.JPEG)); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotJPEGErrCaptureStoppedNeverFallsBack(t *testing.T) {
	mon := hypr.Monitor{Name: "DP-1", Width: 1280, Height: 720, Scale: 1}
	stubSnapshotBackends(t,
		func(context.Context, hypr.Monitor, Options) (*rawFrame, error) {
			return nil, ErrCaptureStopped
		},
		func(context.Context, hypr.Monitor, Options) (*rawFrame, error) {
			t.Fatal("must not switch backends after ErrCaptureStopped")
			return nil, nil
		},
	)

	if _, err := SnapshotJPEG(t.Context(), mon, Options{}); !errors.Is(err, ErrCaptureStopped) {
		t.Fatalf("got %v, want ErrCaptureStopped", err)
	}
}

func TestSnapshotJPEGCancellation(t *testing.T) {
	mon := hypr.Monitor{Name: "DP-1", Width: 1280, Height: 720, Scale: 1}

	t.Run("precanceled", func(t *testing.T) {
		stubSnapshotBackends(t,
			func(context.Context, hypr.Monitor, Options) (*rawFrame, error) {
				t.Fatal("should not call Wayland on canceled context")
				return nil, nil
			},
			func(context.Context, hypr.Monitor, Options) (*rawFrame, error) {
				t.Fatal("should not call grim on canceled context")
				return nil, nil
			},
		)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := SnapshotJPEG(ctx, mon, Options{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	})

	t.Run("during-wayland", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var leaked *rawFrame
		stubSnapshotBackends(t,
			func(context.Context, hypr.Monitor, Options) (*rawFrame, error) {
				cancel()
				leaked = testRawFrame(mon, 64, 64, 10)
				return leaked, nil
			},
			func(context.Context, hypr.Monitor, Options) (*rawFrame, error) {
				t.Fatal("must not fall back to grim after cancellation")
				return nil, nil
			},
		)
		if _, err := SnapshotJPEG(ctx, mon, Options{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
		if leaked.img != nil {
			t.Fatal("frame buffer was not released on cancellation")
		}
	})

	t.Run("during-grim", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var leaked *rawFrame
		stubSnapshotBackends(t,
			func(context.Context, hypr.Monitor, Options) (*rawFrame, error) {
				return nil, errors.New("no wayland")
			},
			func(context.Context, hypr.Monitor, Options) (*rawFrame, error) {
				cancel()
				leaked = testRawFrame(mon, 64, 64, 10)
				return leaked, nil
			},
		)
		if _, err := SnapshotJPEG(ctx, mon, Options{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
		if leaked.img != nil {
			t.Fatal("grim frame buffer was not released on cancellation")
		}
	})
}

func TestSnapshotJPEGEndToEndFakeGrimFallback(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("PATH", dir)
	const script = "#!/bin/sh\nprintf 'P6\\n4 2\\n255\\nabcdefghijklmnopqrstuvwx'\n"
	if err := os.WriteFile(filepath.Join(dir, "grim"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	mon := hypr.Monitor{Name: "TEST", Width: 4, Height: 2, Scale: 1}
	shot, err := SnapshotJPEG(t.Context(), mon, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if shot.Pixels != nil || shot.Width != 4 || shot.Height != 2 || len(shot.JPEG) == 0 {
		t.Fatalf("unexpected shot: %+v", shot)
	}
	if _, err := jpeg.Decode(bytes.NewReader(shot.JPEG)); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotRawPixelsRetained(t *testing.T) {
	mon := hypr.Monitor{Name: "DP-1", Width: 640, Height: 360, Scale: 1}
	stubSnapshotBackends(t,
		func(context.Context, hypr.Monitor, Options) (*rawFrame, error) {
			return testRawFrame(mon, 640, 360, 20), nil
		},
		func(context.Context, hypr.Monitor, Options) (*rawFrame, error) {
			t.Fatal("unexpected grim fallback")
			return nil, nil
		},
	)
	shot, err := Snapshot(t.Context(), mon, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if shot.Pixels == nil || len(shot.JPEG) != 0 || shot.Pixels.Rect != image.Rect(0, 0, 640, 360) {
		t.Fatalf("unexpected raw snapshot: %+v", shot)
	}
}

func BenchmarkSnapshotJPEGEncode(b *testing.B) {
	mon := hypr.Monitor{Name: "DP-1", Width: 2560, Height: 1440, Scale: 2}
	base := testRawFrame(mon, 1280, 720, 55).img
	origWL, origGrim := snapshotWayland, snapshotGrim
	b.Cleanup(func() { snapshotWayland, snapshotGrim = origWL, origGrim })
	snapshotWayland = func(context.Context, hypr.Monitor, Options) (*rawFrame, error) {
		img := frameImage(1280, 720)
		copy(img.Pix, base.Pix)
		now := time.Now()
		return &rawFrame{img: img, Shot: Shot{Width: 1280, Height: 720, Monitor: mon, StartedAt: now, TakenAt: now}}, nil
	}
	snapshotGrim = func(context.Context, hypr.Monitor, Options) (*rawFrame, error) {
		return nil, errors.New("unexpected grim")
	}
	ctx := context.Background()
	opts := Options{MaxWidth: 1280, MaxHeight: 800, Quality: 70}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := SnapshotJPEG(ctx, mon, opts); err != nil {
			b.Fatal(err)
		}
	}
}
