package agent

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
)

func TestWindowPlacement(t *testing.T) {
	const appDispatch = `hl.dsp.exec_cmd("'uwsm-app' '-t' 'scope' '--' 'example.desktop'", { workspace = "emptynm" })`
	const urlDispatch = `hl.dsp.exec_cmd("'xdg-open' 'https://example.com/?a=1&b=2'", { workspace = "emptynm" })`
	const target = "https://example.com/?a=1&b=2"
	for _, tt := range []struct {
		name         string
		action       Action
		newWorkspace bool
		want         []string
	}{
		{"app in current workspace", Action{Op: "launch", App: "Example"}, false, []string{"omarchy-launch-or-focus", "example", "--", "uwsm-app", "--", "example.desktop"}},
		{"app in new workspace", Action{Op: "launch", App: "Example"}, true, []string{"omarchy-launch-or-focus", "example", "--", "hyprctl", "dispatch", appDispatch}},
		{"URL in current workspace", Action{Op: "open_url", URL: target}, false, []string{"xdg-open", target}},
		{"URL in new workspace", Action{Op: "open_url", URL: target}, true, []string{"hyprctl", "dispatch", urlDispatch}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var command []string
			ranInCompositor := false
			h := &Hands{
				Apps:               []App{{ID: "example.desktop", Name: "Example"}},
				NewWindowWorkspace: func() bool { return tt.newWorkspace },
				Start: func(name string, args ...string) error {
					command = append([]string{name}, args...)
					return nil
				},
				Run: func(_ context.Context, name string, args ...string) (string, error) {
					ranInCompositor = true
					command = append([]string{name}, args...)
					return "ok\n", nil
				},
			}
			if _, err := h.Exec(context.Background(), tt.action, nil); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(command, tt.want) || ranInCompositor != tt.newWorkspace {
				t.Errorf("ran %q (compositor: %t), want %q (compositor: %t)", command, ranInCompositor, tt.want, tt.newWorkspace)
			}
		})
	}
}

// slowPointer blocks MoveCursor until released, like a glide in flight.
type slowPointer struct {
	fakePointer
	started, release chan struct{}
}

func (s *slowPointer) MoveCursor(x, y float64) error {
	close(s.started)
	<-s.release
	return s.fakePointer.MoveCursor(x, y)
}

func TestUserMovedIgnoresOwnMoves(t *testing.T) {
	p := &slowPointer{started: make(chan struct{}), release: make(chan struct{})}
	h := &Hands{Pointer: p}
	h.Rebaseline() // expected = 0,0

	done := make(chan error)
	go func() { done <- h.setCursor(500, 400) }()
	<-p.started
	// Mid-glide: expected is already the target, the cursor isn't there yet.
	if h.UserMoved(40) {
		t.Fatal("our own glide counted as the user moving")
	}
	h.Rebaseline() // must not record the mid-glide position
	close(p.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if h.UserMoved(40) {
		t.Fatal("cursor at our target counted as moved (stale rebaseline?)")
	}

	// Something else moves the cursor (the user, or a compositor warp).
	p.fakePointer.MoveCursor(900, 100)
	if !h.UserMoved(40) {
		t.Fatal("outside move not seen")
	}
	h.Rebaseline()
	if h.UserMoved(40) {
		t.Fatal("rebaseline did not take")
	}
}

type recordingPacedKeys struct {
	fakeKeys
	cmdMu sync.Mutex
	fasts []bool
}

func (k *recordingPacedKeys) Commands(_ context.Context, fast bool) Keyboard {
	k.cmdMu.Lock()
	k.fasts = append(k.fasts, fast)
	k.cmdMu.Unlock()
	return k
}

func (k *recordingPacedKeys) recordedFasts() []bool {
	k.cmdMu.Lock()
	defer k.cmdMu.Unlock()
	return slices.Clone(k.fasts)
}

func (k *recordingPacedKeys) events() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.log)
}

type hookPointer struct {
	fakePointer
	hookMu sync.Mutex
	moves  int
	onMove func(step int)
}

func (p *hookPointer) MoveCursor(x, y float64) error {
	if err := p.fakePointer.MoveCursor(x, y); err != nil {
		return err
	}
	p.hookMu.Lock()
	p.moves++
	step, fn := p.moves, p.onMove
	p.hookMu.Unlock()
	if fn != nil {
		fn(step)
	}
	return nil
}

func testShot() *screen.Shot {
	return &screen.Shot{
		Width:   1000,
		Height:  1000,
		Monitor: hypr.Monitor{Width: 1000, Height: 1000, Scale: 1},
	}
}

func floatPtr(v float64) *float64 { return &v }

func TestHandsFastPacingFallbackAndLiveOverride(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shot := testShot()
		click := Action{Op: "click", X: floatPtr(100), Y: floatPtr(200)}
		drag := Action{Op: "drag", X: floatPtr(100), Y: floatPtr(200), EndX: floatPtr(400), EndY: floatPtr(500)}
		key := Action{Op: "key", Keys: "ctrl+l"}

		// Nil FastPacing falls back to FastMode bool (false).
		kSlow := &recordingPacedKeys{}
		hSlow := &Hands{FastMode: false, Pointer: &fakePointer{}, Keys: kSlow}
		start := time.Now()
		if _, err := hSlow.Exec(t.Context(), click, shot); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != 12*time.Millisecond {
			t.Fatalf("fallback slow click took %s, want 12ms", d)
		}
		start = time.Now()
		if _, err := hSlow.Exec(t.Context(), drag, shot); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != 144*time.Millisecond {
			t.Fatalf("fallback slow drag took %s, want 144ms", d)
		}
		if got := kSlow.recordedFasts(); !slices.Equal(got, []bool{false, false}) {
			t.Fatalf("fallback slow Commands fast flags = %v, want [false false]", got)
		}

		// Nil FastPacing falls back to FastMode bool (true).
		kFast := &recordingPacedKeys{}
		hFast := &Hands{FastMode: true, Pointer: &fakePointer{}, Keys: kFast}
		start = time.Now()
		if _, err := hFast.Exec(t.Context(), click, shot); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != 0 {
			t.Fatalf("fallback fast click took %s, want 0", d)
		}
		start = time.Now()
		if _, err := hFast.Exec(t.Context(), drag, shot); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != time.Millisecond {
			t.Fatalf("fallback fast drag took %s, want 1ms", d)
		}
		if got := kFast.recordedFasts(); !slices.Equal(got, []bool{true, true}) {
			t.Fatalf("fallback fast Commands fast flags = %v, want [true true]", got)
		}

		// Non-nil FastPacing overrides FastMode and reflects live changes without mutating FastMode.
		var liveFast atomic.Bool
		kLive := &recordingPacedKeys{}
		hLive := &Hands{
			FastMode:   true, // startup bool stays true; live accessor overrides it
			FastPacing: liveFast.Load,
			Pointer:    &fakePointer{},
			Keys:       kLive,
		}
		liveFast.Store(false)
		start = time.Now()
		if _, err := hLive.Exec(t.Context(), click, shot); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != 12*time.Millisecond {
			t.Fatalf("live false click took %s, want 12ms", d)
		}
		start = time.Now()
		if _, err := hLive.Exec(t.Context(), drag, shot); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != 144*time.Millisecond {
			t.Fatalf("live false drag took %s, want 144ms", d)
		}
		if _, err := hLive.Exec(t.Context(), key, shot); err != nil {
			t.Fatal(err)
		}

		liveFast.Store(true)
		start = time.Now()
		if _, err := hLive.Exec(t.Context(), click, shot); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != 0 {
			t.Fatalf("live true click took %s, want 0", d)
		}
		start = time.Now()
		if _, err := hLive.Exec(t.Context(), drag, shot); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != time.Millisecond {
			t.Fatalf("live true drag took %s, want 1ms", d)
		}
		if _, err := hLive.Exec(t.Context(), key, shot); err != nil {
			t.Fatal(err)
		}

		wantFasts := []bool{false, false, false, true, true, true}
		if got := kLive.recordedFasts(); !slices.Equal(got, wantFasts) {
			t.Fatalf("live Commands fast flags = %v, want %v", got, wantFasts)
		}
		if !hLive.FastMode {
			t.Fatal("FastMode bool was unexpectedly mutated")
		}

		// FastMode=false overridden by FastPacing returning true.
		kOverrideTrue := &recordingPacedKeys{}
		hOverrideTrue := &Hands{
			FastMode:   false,
			FastPacing: func() bool { return true },
			Pointer:    &fakePointer{},
			Keys:       kOverrideTrue,
		}
		start = time.Now()
		if _, err := hOverrideTrue.Exec(t.Context(), click, shot); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != 0 {
			t.Fatalf("override-true click took %s, want 0", d)
		}
		if got := kOverrideTrue.recordedFasts(); !slices.Equal(got, []bool{true}) {
			t.Fatalf("override-true Commands fast flags = %v, want [true]", got)
		}
	})
}

func TestHandsFastPacingSnapshotConsistentWithinAction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shot := testShot()
		click := Action{Op: "click", X: floatPtr(100), Y: floatPtr(200)}
		drag := Action{Op: "drag", X: floatPtr(100), Y: floatPtr(200), EndX: floatPtr(400), EndY: floatPtr(500)}

		// Mid-click toggle after move must not skip the 12ms pre-click delay.
		var liveFast atomic.Bool
		var reads atomic.Int32
		p := &hookPointer{onMove: func(int) { liveFast.Store(true) }}
		k := &recordingPacedKeys{}
		h := &Hands{
			FastPacing: func() bool {
				reads.Add(1)
				return liveFast.Load()
			},
			Pointer: p,
			Keys:    k,
		}
		start := time.Now()
		if _, err := h.Exec(t.Context(), click, shot); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != 12*time.Millisecond {
			t.Fatalf("click toggled mid-move took %s, want 12ms", d)
		}
		if reads.Load() != 1 || !slices.Equal(k.recordedFasts(), []bool{false}) {
			t.Fatalf("click reads=%d fasts=%v, want 1 and [false]", reads.Load(), k.recordedFasts())
		}

		// Mid-drag toggle from slow->fast must keep slow pacing for the entire drag.
		liveFast.Store(false)
		reads.Store(0)
		p = &hookPointer{onMove: func(step int) {
			if step == 4 {
				liveFast.Store(true)
			}
		}}
		k = &recordingPacedKeys{}
		h.Pointer, h.Keys = p, k
		start = time.Now()
		if _, err := h.Exec(t.Context(), drag, shot); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != 144*time.Millisecond {
			t.Fatalf("slow drag toggled mid-way took %s, want 144ms", d)
		}
		if reads.Load() != 1 || !slices.Equal(k.recordedFasts(), []bool{false}) {
			t.Fatalf("slow drag reads=%d fasts=%v, want 1 and [false]", reads.Load(), k.recordedFasts())
		}

		// Mid-drag toggle from fast->slow must keep fast pacing for the entire drag.
		liveFast.Store(true)
		reads.Store(0)
		p = &hookPointer{onMove: func(step int) {
			if step == 4 {
				liveFast.Store(false)
			}
		}}
		k = &recordingPacedKeys{}
		h.Pointer, h.Keys = p, k
		start = time.Now()
		if _, err := h.Exec(t.Context(), drag, shot); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != time.Millisecond {
			t.Fatalf("fast drag toggled mid-way took %s, want 1ms", d)
		}
		if reads.Load() != 1 || !slices.Equal(k.recordedFasts(), []bool{true}) {
			t.Fatalf("fast drag reads=%d fasts=%v, want 1 and [true]", reads.Load(), k.recordedFasts())
		}
	})
}

func TestHandsFastPacingCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		shot := testShot()
		click := Action{Op: "click", X: floatPtr(100), Y: floatPtr(200)}
		drag := Action{Op: "drag", X: floatPtr(100), Y: floatPtr(200), EndX: floatPtr(400), EndY: floatPtr(500)}
		stopErr := errors.New("cancelled during pacing")

		// Cancel during slow click pre-delay aborts before Click.
		ctx, cancel := context.WithCancelCause(t.Context())
		k := &recordingPacedKeys{}
		h := &Hands{
			FastMode:   true,
			FastPacing: func() bool { return false },
			Pointer:    &fakePointer{},
			Keys:       k,
		}
		time.AfterFunc(4*time.Millisecond, func() { cancel(stopErr) })
		start := time.Now()
		if _, err := h.Exec(ctx, click, shot); !errors.Is(err, stopErr) {
			t.Fatalf("slow click cancel err = %v, want %v", err, stopErr)
		}
		if d := time.Since(start); d != 4*time.Millisecond {
			t.Fatalf("slow click cancel took %s, want 4ms", d)
		}
		if evs := k.events(); len(evs) != 0 {
			t.Fatalf("click fired after cancellation: %v", evs)
		}

		// Cancel during slow drag releases button promptly.
		ctx, cancel = context.WithCancelCause(t.Context())
		k = &recordingPacedKeys{}
		h.Keys = k
		time.AfterFunc(20*time.Millisecond, func() { cancel(stopErr) })
		start = time.Now()
		if _, err := h.Exec(ctx, drag, shot); !errors.Is(err, stopErr) {
			t.Fatalf("slow drag cancel err = %v, want %v", err, stopErr)
		}
		if d := time.Since(start); d != 20*time.Millisecond {
			t.Fatalf("slow drag cancel took %s, want 20ms", d)
		}
		if evs := k.events(); !slices.Equal(evs, []string{"press", "release"}) {
			t.Fatalf("slow drag cancel events = %v, want [press release]", evs)
		}

		// Cancel during fast drag 1ms press settle releases button promptly.
		ctx, cancel = context.WithCancelCause(t.Context())
		k = &recordingPacedKeys{}
		h.Keys = k
		h.FastPacing = func() bool { return true }
		time.AfterFunc(500*time.Microsecond, func() { cancel(stopErr) })
		start = time.Now()
		if _, err := h.Exec(ctx, drag, shot); !errors.Is(err, stopErr) {
			t.Fatalf("fast drag cancel err = %v, want %v", err, stopErr)
		}
		if d := time.Since(start); d != 500*time.Microsecond {
			t.Fatalf("fast drag cancel took %s, want 500us", d)
		}
		if evs := k.events(); !slices.Equal(evs, []string{"press", "release"}) {
			t.Fatalf("fast drag cancel events = %v, want [press release]", evs)
		}
	})
}
