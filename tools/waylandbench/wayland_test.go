//go:build linux

// Package waylandbench exercises Omadive on a private Linux compositor.
// Run with OMADIVE_WAYLAND_BENCH=60s go test -v -count=1 ./tools/waylandbench
package waylandbench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/clickbench"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

func benchmarkDuration(t *testing.T) time.Duration {
	t.Helper()
	raw := os.Getenv("OMADIVE_WAYLAND_BENCH")
	if raw == "" {
		t.Skip("set OMADIVE_WAYLAND_BENCH=60s to start isolated Sway and Chromium")
	}
	duration, err := time.ParseDuration(raw)
	if err != nil || duration < time.Second {
		t.Fatal("expected a duration of at least one second")
	}
	return duration
}

var standard = hypr.Monitor{Name: "HEADLESS-1", Width: 1280, Height: 800, Scale: 1, Focused: true}

func TestWaylandClickSprint(t *testing.T) {
	duration := benchmarkDuration(t)
	hidpi := hypr.Monitor{Name: "HEADLESS-1", Width: 5120, Height: 2880, Scale: 2, Focused: true}
	t.Run("GeminiWire", func(t *testing.T) {
		detector := clickbench.NewDetector(0)
		defer detector.Close()
		runSprint(t, duration, standard, 5, stream.Gemini{URL: detector.URL})
	})
	t.Run("OpenAIWire", func(t *testing.T) {
		detector := clickbench.NewOpenAIDetector(0)
		defer detector.Close()
		runSprint(t, duration, standard, 5, stream.OpenAI{ResponsesURL: detector.URL})
	})
	t.Run("OpenAIWire30FPS", func(t *testing.T) {
		detector := clickbench.NewOpenAIDetector(0)
		defer detector.Close()
		runSprint(t, duration, standard, 30, stream.OpenAI{ResponsesURL: detector.URL})
	})
	t.Run("HiDPI", func(t *testing.T) {
		detector := clickbench.NewDetector(0)
		defer detector.Close()
		runSprint(t, duration, hidpi, 5, stream.Gemini{URL: detector.URL})
	})
}

func runSprint(t *testing.T, duration time.Duration, monitor hypr.Monitor, fps float64, provider stream.Provider) {
	pointer, browser, id := desktop(t, monitor)

	// The loopback detector sees only JPEGs. It has no access to the
	// browser, RNG, page source or current target.
	session, err := provider.Connect(t.Context(), stream.SessionConfig{
		APIKey: "local", Model: "loopback-lime-detector", Tools: stream.Tools(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	capture := nativeCaptureFPS(t, monitor, fps)
	defer capture.Close()
	text := make(chan string, 1)
	started := false
	var timings []clickbench.Timing
	var encode []time.Duration
	run := agent.StreamSession{
		Session: session, Screen: capture, Text: text,
		Hands: &agent.Hands{FastMode: true, Pointer: pointer, Keys: pointer},
		Allow: func(a agent.Action) bool { return a.Op == "click" && a.Button == input.Left && a.Count == 1 },
		OnFrame: func(s *screen.Shot) {
			if s.Timing.SrcSize != [2]int{monitor.Width, monitor.Height} {
				t.Errorf("expected %d×%d source, got %v", monitor.Width, monitor.Height, s.Timing.SrcSize)
			}
			encode = append(encode, s.Timing.Encode)
			// The compositor can still be presenting a blank bootstrap frame,
			// especially at 5K. Start sending instructions on first real paint.
			if started {
				return
			}
			if _, _, err := clickbench.Detect(s.JPEG); err == nil {
				text <- clickbench.Instruction
				started = true
			}
		},
		OnTiming: func(m agent.StreamTiming) {
			if errors.Is(m.Err, context.DeadlineExceeded) || errors.Is(m.Err, context.Canceled) {
				return
			}
			if m.Err != nil {
				t.Error(m.Err)
				return
			}
			timings = append(timings, clickbench.Timing{FrameSent: m.FrameSent, Received: m.Received, Executed: m.Executed})
		},
	}
	// Once Chromium is ready, CDP only starts the clock and then reads
	// the trusted click log after time has expired.
	ctx, cancel := context.WithTimeout(t.Context(), duration)
	defer cancel()
	start := fmt.Sprintf(`new Promise(resolve => {
		window.bench.start(%d)
		requestAnimationFrame(() => requestAnimationFrame(() => resolve(true)))
	})`, duration.Milliseconds())
	if _, err := browser.Eval(ctx, id, start); err != nil {
		t.Fatal(err)
	}
	if err := capture.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := run.Run(ctx); !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("session ended early: %v", err)
	}
	score, err := browser.Eval(t.Context(), id, "window.bench.score()")
	if err != nil {
		t.Fatal(err)
	}
	var clicks []clickbench.Click
	if err := json.Unmarshal([]byte(score), &clicks); err != nil {
		t.Fatal(err)
	}
	result := clickbench.Summarize(duration, clicks, timings)
	t.Logf("native Wayland, local detector, %s: %s", duration, result)
	if len(encode) > 0 {
		slices.Sort(encode)
		t.Logf("JPEG + hash p50/p95: %s/%s", encode[(len(encode)-1)/2], encode[(len(encode)*95-1)/100])
	}
	if path := os.Getenv("OMADIVE_WAYLAND_CSV"); path != "" {
		name := "local-" + filepath.Base(t.Name())
		file, err := os.CreateTemp(path, name+"-*.csv")
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(result.WriteCSV(file, name), file.Close()); err != nil {
			t.Fatal(err)
		}
		t.Logf("timings %s", file.Name())
	}
	// The final press can be in flight when the clock expires.
	if len(timings) < result.Attempts || len(timings) > result.Attempts+1 {
		t.Errorf("page recorded %d clicks for %d completed actions", result.Attempts, len(timings))
	}
	if result.CPM < 150 || result.Accuracy != 100 {
		t.Fatal("expected at least 150 hits/min with no misses")
	}
}

func nativeCapture(t *testing.T, monitor hypr.Monitor) screen.Stream {
	t.Helper()
	return nativeCaptureFPS(t, monitor, 5)
}

func nativeCaptureFPS(t *testing.T, monitor hypr.Monitor, fps float64) screen.Stream {
	t.Helper()
	return screen.NewStream(screen.StreamOptions{
		FPSMax: fps,
		FocusedMonitor: func() (hypr.Monitor, error) {
			return monitor, nil
		},
		// Any fallback to grim would invalidate this native capture test.
		OnError: func(err error) { t.Error(err) },
	})
}

// Measure one change at a time with the rate limiter already open, so the
// 200 ms frame budget does not mask the compositor and capture costs.
func TestWaylandIdleChange(t *testing.T) {
	benchmarkDuration(t)
	_, browser, id := desktop(t, standard)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	capture := nativeCapture(t, standard)
	defer capture.Close()
	if err := capture.Start(ctx); err != nil {
		t.Fatal(err)
	}
	next := func() *screen.Shot {
		t.Helper()
		select {
		case s := <-capture.Frames():
			if s == nil {
				t.Fatal("capture ended")
			}
			return s
		case <-ctx.Done():
			t.Fatal("capture timed out")
			return nil
		}
	}
	next()
	// Consume any initial browser paints before measuring the static page.
	for {
		select {
		case s := <-capture.Frames():
			if s == nil {
				t.Fatal("capture ended")
			}
			continue
		case <-time.After(350 * time.Millisecond):
		}
		break
	}
	var total, reaction []time.Duration
	for i := range 10 {
		select {
		case <-capture.Frames():
			t.Fatal("unexpected frame on a static desktop")
		case <-time.After(250 * time.Millisecond):
		}
		color := []string{"white", "black"}[i%2]
		begin := time.Now()
		if _, err := browser.Eval(ctx, id, fmt.Sprintf("document.documentElement.style.backgroundColor=%q", color)); err != nil {
			t.Fatal(err)
		}
		frame := next()
		reaction = append(reaction, time.Since(begin))
		total = append(total, frame.Timing.Total)
	}
	slices.Sort(total)
	slices.Sort(reaction)
	p50 := (len(total) - 1) / 2
	t.Logf("p50 presentation to JPEG %s, CSS change request to sampled JPEG %s", total[p50], reaction[p50])
	if total[p50] >= 15*time.Millisecond || reaction[p50] >= 40*time.Millisecond {
		t.Fatal("missed native capture target")
	}
}
