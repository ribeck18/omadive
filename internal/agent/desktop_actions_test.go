package agent

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
)

type mockHoldKeyboard struct {
	mu           sync.Mutex
	events       []string
	pressErr     error
	releaseErr   error
	holdComboFn  func(ctx context.Context, combo string, d time.Duration) error
	holdButtonFn func(ctx context.Context, b input.Button, d time.Duration) error
}

func (m *mockHoldKeyboard) record(ev string) {
	m.mu.Lock()
	m.events = append(m.events, ev)
	m.mu.Unlock()
}

func (m *mockHoldKeyboard) Click(input.Button, int) error { return nil }
func (m *mockHoldKeyboard) Scroll(int, int) error         { return nil }
func (m *mockHoldKeyboard) Combo(string) error            { return nil }

func (m *mockHoldKeyboard) Press(b input.Button) error {
	m.record("press:" + buttonName(b))
	return m.pressErr
}

func (m *mockHoldKeyboard) Release(b input.Button) error {
	m.record("release:" + buttonName(b))
	return m.releaseErr
}

type mockFullHoldKeyboard struct {
	mockHoldKeyboard
}

type mockCmdHoldKeyboard struct {
	mockHoldKeyboard
}

func (m *mockCmdHoldKeyboard) HoldCombo(combo string, d time.Duration) error {
	m.record("cmd_hold_key:" + combo)
	return nil
}

func (m *mockCmdHoldKeyboard) HoldButton(b input.Button, d time.Duration) error {
	m.record("cmd_hold_button:" + buttonName(b))
	return nil
}

func (m *mockFullHoldKeyboard) HoldCombo(ctx context.Context, combo string, d time.Duration) error {
	m.record("hold_key:" + combo)
	if m.holdComboFn != nil {
		return m.holdComboFn(ctx, combo, d)
	}
	sleepCtx(ctx, d)
	m.record("release_key:" + combo)
	return context.Cause(ctx)
}

func (m *mockFullHoldKeyboard) HoldButton(ctx context.Context, b input.Button, d time.Duration) error {
	m.record("hold_button:" + buttonName(b))
	if m.holdButtonFn != nil {
		return m.holdButtonFn(ctx, b, d)
	}
	sleepCtx(ctx, d)
	m.record("release_button:" + buttonName(b))
	return context.Cause(ctx)
}

func TestHandsHoldKey(t *testing.T) {
	t.Run("valid chord hold", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			kb := &mockFullHoldKeyboard{}
			h := &Hands{Keys: kb}
			start := time.Now()
			out, err := h.Exec(t.Context(), Action{Op: "hold_key", Keys: "shift+w", Ms: 350}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(start); elapsed != 350*time.Millisecond {
				t.Fatalf("elapsed %s, want 350ms", elapsed)
			}
			if !strings.Contains(out, "shift+w") || !strings.Contains(out, "350 ms") {
				t.Fatalf("unexpected result: %q", out)
			}
		})
	})

	t.Run("validation bounds and unavailable device", func(t *testing.T) {
		kb := &mockFullHoldKeyboard{}
		h := &Hands{Keys: kb}
		for _, bad := range []Action{
			{Op: "hold_key", Keys: "", Ms: 500},
			{Op: "hold_key", Keys: "w", Ms: 0},
			{Op: "hold_key", Keys: "w", Ms: -10},
			{Op: "hold_key", Keys: "w", Ms: 30001},
			{Op: "hold_key", Keys: "totally_bogus_key", Ms: 100},
		} {
			if _, err := h.Exec(t.Context(), bad, nil); err == nil {
				t.Errorf("expected error for %+v", bad)
			}
		}
		// Plain keyboard without KeyHolder fails safely.
		plain := &Hands{Keys: &mockHoldKeyboard{}}
		if _, err := plain.Exec(t.Context(), Action{Op: "hold_key", Keys: "w", Ms: 100}, nil); err == nil {
			t.Fatal("expected unavailable error without KeyHolder")
		}
		if _, err := (&Hands{}).Exec(t.Context(), Action{Op: "hold_key", Keys: "w", Ms: 100}, nil); err == nil {
			t.Fatal("expected unavailable error with nil Keys")
		}
	})

	t.Run("pause signal cancels hold and releases keys", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			paused := make(chan struct{})
			kb := &mockFullHoldKeyboard{}
			h := &Hands{
				Keys:        kb,
				PauseSignal: func() <-chan struct{} { return paused },
			}
			time.AfterFunc(40*time.Millisecond, func() { close(paused) })
			start := time.Now()
			_, err := h.Exec(t.Context(), Action{Op: "hold_key", Keys: "ctrl+w", Ms: 10000}, nil)
			if !errors.Is(err, ErrPaused) {
				t.Fatalf("got %v, want ErrPaused", err)
			}
			if elapsed := time.Since(start); elapsed != 40*time.Millisecond {
				t.Fatalf("elapsed %s, want 40ms", elapsed)
			}
			if got := strings.Join(kb.events, ","); got != "hold_key:ctrl+w,release_key:ctrl+w" {
				t.Fatalf("events = %q", got)
			}
		})
	})

	t.Run("already paused refuses to press anything", func(t *testing.T) {
		paused := make(chan struct{})
		close(paused)
		kb := &mockFullHoldKeyboard{}
		h := &Hands{
			Keys:        kb,
			PauseSignal: func() <-chan struct{} { return paused },
		}
		if _, err := h.Exec(t.Context(), Action{Op: "hold_key", Keys: "w", Ms: 100}, nil); !errors.Is(err, ErrPaused) {
			t.Fatalf("got %v, want ErrPaused", err)
		}
		if len(kb.events) != 0 {
			t.Fatalf("unexpected events when paused: %v", kb.events)
		}
	})

	t.Run("BeforeHold wraps hold and cleans up on success, cancel, and hook error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			kb := &mockFullHoldKeyboard{}
			var gotCombo string
			var gotDur time.Duration
			h := &Hands{
				Keys: kb,
				BeforeHold: func(_ context.Context, combo string, d time.Duration) (func(), error) {
					gotCombo, gotDur = combo, d
					kb.record("before_hold")
					return func() { kb.record("cleanup") }, nil
				},
			}
			if _, err := h.Exec(t.Context(), Action{Op: "hold_key", Keys: "ctrl+w", Ms: 120}, nil); err != nil {
				t.Fatal(err)
			}
			if gotCombo != "ctrl+w" || gotDur != 120*time.Millisecond {
				t.Fatalf("BeforeHold got (%q, %s)", gotCombo, gotDur)
			}
			if got := strings.Join(kb.events, ","); got != "before_hold,hold_key:ctrl+w,release_key:ctrl+w,cleanup" {
				t.Fatalf("order = %q", got)
			}
		})

		// Hook error with non-nil cleanup must skip hold and still run cleanup.
		kb := &mockFullHoldKeyboard{}
		hookErr := errors.New("protect failed")
		h := &Hands{
			Keys: kb,
			BeforeHold: func(context.Context, string, time.Duration) (func(), error) {
				kb.record("before_hold")
				return func() { kb.record("cleanup") }, hookErr
			},
		}
		if _, err := h.Exec(t.Context(), Action{Op: "hold_key", Keys: "w", Ms: 100}, nil); !errors.Is(err, hookErr) {
			t.Fatalf("got %v, want %v", err, hookErr)
		}
		if got := strings.Join(kb.events, ","); got != "before_hold,cleanup" {
			t.Fatalf("events = %q", got)
		}

		// Cancellation during BeforeHold must skip hold and still run cleanup.
		kb = &mockFullHoldKeyboard{}
		ctx, cancel := context.WithCancelCause(t.Context())
		h = &Hands{
			Keys: kb,
			BeforeHold: func(context.Context, string, time.Duration) (func(), error) {
				kb.record("before_hold")
				cancel(ErrPaused)
				return func() { kb.record("cleanup") }, nil
			},
		}
		if _, err := h.Exec(ctx, Action{Op: "hold_key", Keys: "w", Ms: 100}, nil); !errors.Is(err, ErrPaused) {
			t.Fatalf("got %v, want ErrPaused", err)
		}
		if got := strings.Join(kb.events, ","); got != "before_hold,cleanup" {
			t.Fatalf("events = %q", got)
		}
	})

	t.Run("cmdKeyHolder and cmdButtonHolder interface paths", func(t *testing.T) {
		kb := &mockCmdHoldKeyboard{}
		h := &Hands{Keys: kb}
		if _, err := h.Exec(t.Context(), Action{Op: "hold_key", Keys: "space", Ms: 50}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Exec(t.Context(), Action{Op: "hold_button", Button: input.Middle, Ms: 50}, nil); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(kb.events, ","); got != "cmd_hold_key:space,cmd_hold_button:middle" {
			t.Fatalf("events = %q", got)
		}
	})
}

func TestHandsHoldButton(t *testing.T) {
	t.Run("generic keyboard press/release always releases on cancel", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			kb := &mockHoldKeyboard{}
			h := &Hands{Keys: kb}
			ctx, cancel := context.WithCancelCause(t.Context())
			stop := errors.New("takeback")
			time.AfterFunc(25*time.Millisecond, func() { cancel(stop) })

			start := time.Now()
			_, err := h.Exec(ctx, Action{Op: "hold_button", Button: input.Right, Ms: 5000}, nil)
			if !errors.Is(err, stop) {
				t.Fatalf("got %v, want %v", err, stop)
			}
			if elapsed := time.Since(start); elapsed != 25*time.Millisecond {
				t.Fatalf("elapsed %s, want 25ms", elapsed)
			}
			if got := strings.Join(kb.events, ","); got != "press:right,release:right" {
				t.Fatalf("events = %q", got)
			}
		})
	})

	t.Run("button holder and validation", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			kb := &mockFullHoldKeyboard{}
			h := &Hands{Keys: kb}
			for _, btn := range []input.Button{input.Left, input.Right, input.Middle} {
				out, err := h.Exec(t.Context(), Action{Op: "hold_button", Button: btn, Ms: 100}, nil)
				if err != nil {
					t.Fatalf("button %v: %v", btn, err)
				}
				if !strings.Contains(out, buttonName(btn)) {
					t.Fatalf("unexpected output %q", out)
				}
			}
			for _, bad := range []Action{
				{Op: "hold_button", Button: input.Button(9), Ms: 100},
				{Op: "hold_button", Button: input.Left, Ms: 0},
				{Op: "hold_button", Button: input.Left, Ms: 30001},
			} {
				if _, err := h.Exec(t.Context(), bad, nil); err == nil {
					t.Errorf("expected error for %+v", bad)
				}
			}
			if _, err := (&Hands{}).Exec(t.Context(), Action{Op: "hold_button", Button: input.Left, Ms: 100}, nil); err == nil {
				t.Fatal("expected error for nil Keys")
			}
		})
	})
}

func TestHandsMonitorsAndSwitch(t *testing.T) {
	t.Run("list monitors and switch with validation and verification", func(t *testing.T) {
		var mu sync.Mutex
		monitors := []hypr.Monitor{
			{ID: 0, Name: "DP-1", Width: 5120, Height: 2880, Scale: 2, X: -2560, Y: 0, Focused: false},
			{ID: 1, Name: "eDP-1", Width: 2880, Height: 1800, Scale: 1.5, X: 0, Y: 0, Focused: true},
			{ID: 2, Name: "DP-OFF", Width: 1920, Height: 1080, Scale: 1, X: 1920, Y: 0, Disabled: true},
		}
		var dispatched []string
		ptr := &fakePointer{}
		ptr.MoveCursor(100, 100)

		h := &Hands{
			Pointer: ptr,
			Monitors: func() ([]hypr.Monitor, error) {
				mu.Lock()
				defer mu.Unlock()
				return append([]hypr.Monitor(nil), monitors...), nil
			},
			FocusMonitor: func(_ context.Context, name string) error {
				mu.Lock()
				defer mu.Unlock()
				dispatched = append(dispatched, name)
				for i := range monitors {
					monitors[i].Focused = monitors[i].Name == name
				}
				// Simulate Hyprland warping the cursor on monitor change.
				ptr.MoveCursor(-1280, 720)
				return nil
			},
		}

		// List active monitors (disabled output excluded).
		listed, err := h.Exec(t.Context(), Action{Op: "monitors"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(listed, "DP-1") || !strings.Contains(listed, "eDP-1") || strings.Contains(listed, "DP-OFF") {
			t.Fatalf("unexpected monitor list:\n%s", listed)
		}

		// Invalid target must fail before dispatch.
		if _, err := h.Exec(t.Context(), Action{Op: "monitor", Text: "DP-OFF"}, nil); err == nil {
			t.Fatal("expected error for disabled monitor")
		}
		if _, err := h.Exec(t.Context(), Action{Op: "monitor", Text: "right"}, nil); err == nil {
			t.Fatal("expected error for direction with no active neighbor")
		}
		if len(dispatched) != 0 {
			t.Fatalf("dispatched on invalid targets: %v", dispatched)
		}

		// Valid switch by direction "left" -> resolves to DP-1, verifies, rebaselines cursor.
		out, err := h.Exec(t.Context(), Action{Op: "monitor", Text: "left"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "DP-1") || len(dispatched) != 1 || dispatched[0] != "DP-1" {
			t.Fatalf("out=%q dispatched=%v", out, dispatched)
		}
		if h.UserMoved(10) {
			t.Fatal("pointer was not rebaselined after monitor switch")
		}

		// Switch by numeric ID "1" -> back to eDP-1.
		out, err = h.Exec(t.Context(), Action{Op: "monitor", Text: "1"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "eDP-1") || len(dispatched) != 2 || dispatched[1] != "eDP-1" {
			t.Fatalf("out=%q dispatched=%v", out, dispatched)
		}

		// Already focused skips dispatch.
		out, err = h.Exec(t.Context(), Action{Op: "monitor", Text: "eDP-1"}, nil)
		if err != nil || !strings.Contains(out, "already focused") || len(dispatched) != 2 {
			t.Fatalf("already focused: out=%q err=%v dispatched=%v", out, err, dispatched)
		}
	})

	t.Run("verification failure and unavailable hooks", func(t *testing.T) {
		h := &Hands{
			Monitors: func() ([]hypr.Monitor, error) {
				return []hypr.Monitor{
					{ID: 0, Name: "DP-1", Width: 1920, Height: 1080, Scale: 1, X: -1920, Y: 0},
					{ID: 1, Name: "eDP-1", Width: 1920, Height: 1080, Scale: 1, X: 0, Y: 0, Focused: true},
				}, nil
			},
			FocusMonitor: func(context.Context, string) error { return nil }, // never changes focus
		}
		if _, err := h.Exec(t.Context(), Action{Op: "monitor", Text: "DP-1"}, nil); err == nil || !strings.Contains(err.Error(), "verification failed") {
			t.Fatalf("expected verification error, got %v", err)
		}

		if _, err := (&Hands{}).Exec(t.Context(), Action{Op: "monitors"}, nil); err == nil {
			t.Fatal("expected unavailable error for monitors")
		}
		if _, err := (&Hands{}).Exec(t.Context(), Action{Op: "monitor", Text: "DP-1"}, nil); err == nil {
			t.Fatal("expected unavailable error for monitor")
		}
	})
}

func TestHandsDrawMappingAndValidation(t *testing.T) {
	// Mixed scale (2x), rotated (Transform=1 -> logical 1440x2560), negative origin (-1440, -500).
	shot := &screen.Shot{
		Width:  720,
		Height: 1280,
		Monitor: hypr.Monitor{
			ID:        2,
			Name:      "DP-LEFT",
			Width:     5120,
			Height:    2880,
			Scale:     2,
			Transform: 1, // logical size = 1440 x 2560
			X:         -1440,
			Y:         -500,
			Focused:   true,
		},
	}

	var got []DrawSpec
	h := &Hands{
		Draw: func(_ context.Context, spec DrawSpec) error {
			got = append(got, spec)
			return nil
		},
	}

	for _, shape := range []string{"line", "arrow", "box", "circle"} {
		out, err := h.Exec(t.Context(), Action{
			Op:   "draw",
			Text: shape,
			X:    ptr(0.0),
			Y:    ptr(500.0),
			EndX: ptr(1000.0),
			EndY: ptr(1000.0),
			Ms:   2500,
		}, shot)
		if err != nil {
			t.Fatalf("draw %s: %v", shape, err)
		}
		if !strings.Contains(out, shape) || !strings.Contains(out, "DP-LEFT") {
			t.Fatalf("unexpected draw result: %q", out)
		}
	}
	if len(got) != 4 {
		t.Fatalf("got %d draw specs, want 4", len(got))
	}
	s := got[0]
	// Logical size 1440x2560 at (-1440, -500):
	// (0, 500) -> (-1440, -500 + 1280) = (-1440, 780)
	// (1000, 1000) -> (-1440 + 1439, -500 + 2559) = (-1, 2059) — stays on DP-LEFT!
	if s.Monitor != "DP-LEFT" || s.X != -1440 || s.Y != 780 || s.EndX != -1 || s.EndY != 2059 || s.Duration != 2500*time.Millisecond || s.Clear {
		t.Fatalf("unexpected mapped spec: %+v", s)
	}

	// Default duration when Ms == 0.
	if _, err := h.Exec(t.Context(), Action{
		Op: "draw", Text: "BOX", X: ptr(250.0), Y: ptr(250.0), EndX: ptr(750.0), EndY: ptr(750.0),
	}, shot); err != nil {
		t.Fatal(err)
	}
	if got[4].Shape != "box" || got[4].Duration != defaultDrawMs*time.Millisecond {
		t.Fatalf("unexpected default draw: %+v", got[4])
	}

	// Explicit clear does not need coordinates or a shot.
	out, err := h.Exec(t.Context(), Action{Op: "draw", Text: "clear"}, nil)
	if err != nil || !strings.Contains(out, "cleared") || !got[5].Clear || got[5].Shape != "clear" {
		t.Fatalf("clear: out=%q err=%v spec=%+v", out, err, got[5])
	}

	// Validation errors and unavailable Draw hook.
	nan := math.NaN()
	for _, bad := range []struct {
		a    Action
		shot *screen.Shot
	}{
		{Action{Op: "draw", Text: "triangle", X: ptr(0.0), Y: ptr(0.0), EndX: ptr(10.0), EndY: ptr(10.0)}, shot},
		{Action{Op: "draw", Text: "box", X: ptr(0.0), Y: ptr(0.0)}, shot},
		{Action{Op: "draw", Text: "box", X: ptr(-1.0), Y: ptr(0.0), EndX: ptr(10.0), EndY: ptr(10.0)}, shot},
		{Action{Op: "draw", Text: "box", X: ptr(0.0), Y: ptr(0.0), EndX: ptr(1001.0), EndY: ptr(10.0)}, shot},
		{Action{Op: "draw", Text: "box", X: &nan, Y: ptr(0.0), EndX: ptr(10.0), EndY: ptr(10.0)}, shot},
		{Action{Op: "draw", Text: "box", X: ptr(0.0), Y: ptr(0.0), EndX: ptr(10.0), EndY: ptr(10.0), Ms: -5}, shot},
		{Action{Op: "draw", Text: "box", X: ptr(0.0), Y: ptr(0.0), EndX: ptr(10.0), EndY: ptr(10.0), Ms: 30001}, shot},
		{Action{Op: "draw", Text: "box", X: ptr(0.0), Y: ptr(0.0), EndX: ptr(10.0), EndY: ptr(10.0)}, nil},
	} {
		if _, err := h.Exec(t.Context(), bad.a, bad.shot); err == nil {
			t.Errorf("expected error for %+v", bad.a)
		}
	}

	unavail := &Hands{}
	if _, err := unavail.Exec(t.Context(), Action{
		Op: "draw", Text: "box", X: ptr(10.0), Y: ptr(10.0), EndX: ptr(20.0), EndY: ptr(20.0),
	}, shot); !errors.Is(err, ErrDrawUnavailable) {
		t.Fatalf("got %v, want ErrDrawUnavailable", err)
	}
	if _, err := unavail.Exec(t.Context(), Action{Op: "draw", Text: "clear"}, nil); !errors.Is(err, ErrDrawUnavailable) {
		t.Fatalf("got %v, want ErrDrawUnavailable", err)
	}
}

type fakeCtxPointer struct {
	fakePointer
	ctxCalls    int
	legacyCalls int
	errOnCall   int
	err         error
}

func (p *fakeCtxPointer) MoveCursor(x, y float64) error {
	p.legacyCalls++
	return p.fakePointer.MoveCursor(x, y)
}

func (p *fakeCtxPointer) MoveCursorContext(ctx context.Context, x, y float64) error {
	p.ctxCalls++
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if p.errOnCall > 0 && p.ctxCalls == p.errOnCall {
		return p.err
	}
	return p.fakePointer.MoveCursor(x, y)
}

func TestHandsPrefersMoveCursorContext(t *testing.T) {
	shot := &screen.Shot{
		Width:   1000,
		Height:  1000,
		Monitor: hypr.Monitor{Width: 1000, Height: 1000, Scale: 1},
	}

	t.Run("moveAndCheck and drag use MoveCursorContext", func(t *testing.T) {
		p := &fakeCtxPointer{}
		kb := &mockHoldKeyboard{}
		h := &Hands{FastMode: true, Pointer: p, Keys: kb}
		if _, err := h.Exec(t.Context(), Action{Op: "move", X: ptr(100.0), Y: ptr(200.0)}, shot); err != nil {
			t.Fatal(err)
		}
		if p.ctxCalls != 1 || p.legacyCalls != 0 {
			t.Fatalf("move: ctxCalls=%d legacyCalls=%d", p.ctxCalls, p.legacyCalls)
		}
		if _, err := h.Exec(t.Context(), Action{Op: "drag", X: ptr(100.0), Y: ptr(200.0), EndX: ptr(300.0), EndY: ptr(400.0)}, shot); err != nil {
			t.Fatal(err)
		}
		if p.ctxCalls != 14 || p.legacyCalls != 0 {
			t.Fatalf("drag: ctxCalls=%d legacyCalls=%d", p.ctxCalls, p.legacyCalls)
		}
	})

	t.Run("drag releases button when MoveCursorContext returns takeover error", func(t *testing.T) {
		takeover := errors.New("user moved mouse")
		p := &fakeCtxPointer{errOnCall: 3, err: takeover}
		kb := &mockHoldKeyboard{}
		h := &Hands{FastMode: true, Pointer: p, Keys: kb}
		if _, err := h.Exec(t.Context(), Action{Op: "drag", X: ptr(100.0), Y: ptr(200.0), EndX: ptr(300.0), EndY: ptr(400.0)}, shot); !errors.Is(err, takeover) {
			t.Fatalf("got %v, want %v", err, takeover)
		}
		if got := strings.Join(kb.events, ","); got != "press:left,release:left" {
			t.Fatalf("drag did not release button: %q", got)
		}
	})

	t.Run("legacy Pointer still works", func(t *testing.T) {
		p := &fakePointer{}
		h := &Hands{Pointer: p}
		if _, err := h.Exec(t.Context(), Action{Op: "move", X: ptr(250.0), Y: ptr(350.0)}, shot); err != nil {
			t.Fatal(err)
		}
		x, y, _ := p.CursorPos()
		if x != 250 || y != 350 {
			t.Fatalf("legacy pointer at (%v,%v), want (250,350)", x, y)
		}
	})
}
