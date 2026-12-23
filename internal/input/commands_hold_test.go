package input

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestHoldComboNormalAndFast(t *testing.T) {
	t.Run("single key exact duration", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d := recordInput(t)
			start := time.Now()
			if err := d.Commands(t.Context(), false).HoldCombo("w", 250*time.Millisecond); err != nil {
				t.Fatal(err)
			}
			if got := time.Since(start); got != 250*time.Millisecond {
				t.Fatalf("elapsed %s, want 250ms", got)
			}
			checkWrites(t, d, []inputEvent{
				{Type: evKey, Code: 17, Value: 1}, {},
				{Type: evKey, Code: 17, Value: 0}, {},
			})
		})
	})

	t.Run("chord modifiers first reverse release and dedupe", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d := recordInput(t)
			start := time.Now()
			if err := d.Commands(t.Context(), true).HoldCombo("a+ctrl+shift+ctrl", 400*time.Millisecond); err != nil {
				t.Fatal(err)
			}
			if got := time.Since(start); got != 400*time.Millisecond {
				t.Fatalf("elapsed %s, want 400ms", got)
			}
			checkWrites(t, d, []inputEvent{
				{Type: evKey, Code: keyLeftCtrl, Value: 1}, {},
				{Type: evKey, Code: keyLeftShift, Value: 1}, {},
				{Type: evKey, Code: 30, Value: 1}, {},
				{Type: evKey, Code: 30, Value: 0}, {},
				{Type: evKey, Code: keyLeftShift, Value: 0}, {},
				{Type: evKey, Code: keyLeftCtrl, Value: 0}, {},
			})
		})
	})

	t.Run("paced chord waits keyInterval between keys and holds full duration", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d := recordInput(t)
			start := time.Now()
			if err := d.HoldCombo(t.Context(), "ctrl+a", 100*time.Millisecond); err != nil {
				t.Fatal(err)
			}
			want := 100*time.Millisecond + 2*keyGap
			if got := time.Since(start); got != want {
				t.Fatalf("elapsed %s, want %s", got, want)
			}
		})
	})
}

func TestHoldButton(t *testing.T) {
	for _, tc := range []struct {
		name string
		btn  Button
		code uint16
	}{
		{"left", Left, btnLeft},
		{"right", Right, btnRight},
		{"middle", Middle, btnMiddle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := recordInput(t)
				start := time.Now()
				if err := d.Commands(t.Context(), true).HoldButton(tc.btn, 180*time.Millisecond); err != nil {
					t.Fatal(err)
				}
				if got := time.Since(start); got != 180*time.Millisecond {
					t.Fatalf("elapsed %s, want 180ms", got)
				}
				checkWrites(t, d, []inputEvent{
					{Type: evKey, Code: tc.code, Value: 1}, {},
					{Type: evKey, Code: tc.code, Value: 0}, {},
				})
			})
		})
	}
}

func TestHoldValidationAndCancelledStart(t *testing.T) {
	d := recordInput(t)
	if err := d.HoldCombo(t.Context(), "w", 0); err == nil {
		t.Error("expected error for zero duration")
	}
	if err := d.HoldCombo(t.Context(), "not_a_key", time.Second); err == nil {
		t.Error("expected error for bad key")
	}
	if err := d.HoldButton(t.Context(), Button(99), time.Second); err == nil {
		t.Error("expected error for bad button")
	}
	if err := d.HoldButton(t.Context(), Left, -time.Millisecond); err == nil {
		t.Error("expected error for negative duration")
	}

	ctx, cancel := context.WithCancelCause(t.Context())
	stop := errors.New("paused")
	cancel(stop)
	if err := d.HoldCombo(ctx, "ctrl+w", time.Second); !errors.Is(err, stop) {
		t.Fatalf("expected pause cause, got %v", err)
	}
	if err := d.HoldButton(ctx, Right, time.Second); !errors.Is(err, stop) {
		t.Fatalf("expected pause cause, got %v", err)
	}
	checkWrites(t, d, nil)
}

func TestHoldCancelReleasesEverything(t *testing.T) {
	t.Run("mid-press chord cancel releases only pressed keys", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d := recordInput(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			stop := errors.New("paused")
			time.AfterFunc(time.Millisecond, func() { cancel(stop) })
			if err := d.Commands(ctx, false).HoldCombo("ctrl+shift+a", 5*time.Second); !errors.Is(err, stop) {
				t.Fatalf("got %v, want %v", err, stop)
			}
			checkWrites(t, d, []inputEvent{
				{Type: evKey, Code: keyLeftCtrl, Value: 1}, {},
				{Type: evKey, Code: keyLeftCtrl, Value: 0}, {},
			})
		})
	})

	t.Run("mid-hold chord cancel releases all keys immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d := recordInput(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			stop := errors.New("takeback")
			time.AfterFunc(50*time.Millisecond, func() { cancel(stop) })
			start := time.Now()
			if err := d.Commands(ctx, true).HoldCombo("ctrl+shift+w", 10*time.Second); !errors.Is(err, stop) {
				t.Fatalf("got %v, want %v", err, stop)
			}
			if got := time.Since(start); got != 50*time.Millisecond {
				t.Fatalf("elapsed %s, want 50ms", got)
			}
			checkWrites(t, d, []inputEvent{
				{Type: evKey, Code: keyLeftCtrl, Value: 1}, {},
				{Type: evKey, Code: keyLeftShift, Value: 1}, {},
				{Type: evKey, Code: 17, Value: 1}, {},
				{Type: evKey, Code: 17, Value: 0}, {},
				{Type: evKey, Code: keyLeftShift, Value: 0}, {},
				{Type: evKey, Code: keyLeftCtrl, Value: 0}, {},
			})
		})
	})

	t.Run("mid-release chord cancel still releases remaining keys", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d := recordInput(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			stop := errors.New("interrupted")
			// Press: ctrl (0ms), pause 8ms, shift (8ms), pause 8ms, w (16ms).
			// Hold: 100ms -> release w at 116ms, pause 8ms (cancel at 117ms!).
			time.AfterFunc(117*time.Millisecond, func() { cancel(stop) })
			if err := d.Commands(ctx, false).HoldCombo("ctrl+shift+w", 100*time.Millisecond); !errors.Is(err, stop) {
				t.Fatalf("got %v, want %v", err, stop)
			}
			checkWrites(t, d, []inputEvent{
				{Type: evKey, Code: keyLeftCtrl, Value: 1}, {},
				{Type: evKey, Code: keyLeftShift, Value: 1}, {},
				{Type: evKey, Code: 17, Value: 1}, {},
				{Type: evKey, Code: 17, Value: 0}, {},
				{Type: evKey, Code: keyLeftShift, Value: 0}, {},
				{Type: evKey, Code: keyLeftCtrl, Value: 0}, {},
			})
		})
	})

	t.Run("mid-hold button cancel releases immediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d := recordInput(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			stop := errors.New("paused")
			time.AfterFunc(30*time.Millisecond, func() { cancel(stop) })
			start := time.Now()
			if err := d.Commands(ctx, true).HoldButton(Middle, 10*time.Second); !errors.Is(err, stop) {
				t.Fatalf("got %v, want %v", err, stop)
			}
			if got := time.Since(start); got != 30*time.Millisecond {
				t.Fatalf("elapsed %s, want 30ms", got)
			}
			checkWrites(t, d, []inputEvent{
				{Type: evKey, Code: btnMiddle, Value: 1}, {},
				{Type: evKey, Code: btnMiddle, Value: 0}, {},
			})
		})
	})
}

func TestHoldPartialWriteFailuresStillReleaseHeldInputs(t *testing.T) {
	ioErr := errors.New("write failed")

	t.Run("failure on second key down releases first key", func(t *testing.T) {
		var got []inputEvent
		calls := 0
		d := &Device{writeFn: func(typ, code uint16, val int32) error {
			calls++
			if calls == 3 { // 2nd key down (shift)
				return ioErr
			}
			got = append(got, inputEvent{Type: typ, Code: code, Value: val})
			return nil
		}}
		err := d.Commands(t.Context(), true).HoldCombo("ctrl+shift+a", 50*time.Millisecond)
		if !errors.Is(err, ioErr) {
			t.Fatalf("got %v, want %v", err, ioErr)
		}
		want := []inputEvent{
			{Type: evKey, Code: keyLeftCtrl, Value: 1}, {},
			{Type: evKey, Code: keyLeftCtrl, Value: 0}, {},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("failure on syn after second key down releases both keys", func(t *testing.T) {
		var got []inputEvent
		calls := 0
		d := &Device{writeFn: func(typ, code uint16, val int32) error {
			calls++
			if calls == 4 { // SYN after 2nd key down (shift)
				return ioErr
			}
			got = append(got, inputEvent{Type: typ, Code: code, Value: val})
			return nil
		}}
		err := d.Commands(t.Context(), true).HoldCombo("ctrl+shift+a", 50*time.Millisecond)
		if !errors.Is(err, ioErr) {
			t.Fatalf("got %v, want %v", err, ioErr)
		}
		want := []inputEvent{
			{Type: evKey, Code: keyLeftCtrl, Value: 1}, {},
			{Type: evKey, Code: keyLeftShift, Value: 1},
			{Type: evKey, Code: keyLeftShift, Value: 0}, {},
			{Type: evKey, Code: keyLeftCtrl, Value: 0}, {},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("failure releasing one key still releases remaining modifiers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var got []inputEvent
			d := &Device{writeFn: func(typ, code uint16, val int32) error {
				if typ == evKey && code == 30 && val == 0 {
					return ioErr // fail releasing 'a'
				}
				got = append(got, inputEvent{Type: typ, Code: code, Value: val})
				return nil
			}}
			err := d.Commands(t.Context(), true).HoldCombo("ctrl+a", 20*time.Millisecond)
			if !errors.Is(err, ioErr) {
				t.Fatalf("got %v, want %v", err, ioErr)
			}
			want := []inputEvent{
				{Type: evKey, Code: keyLeftCtrl, Value: 1}, {},
				{Type: evKey, Code: 30, Value: 1}, {},
				{Type: evKey, Code: keyLeftCtrl, Value: 0}, {},
			}
			if !slices.Equal(got, want) {
				t.Fatalf("got %v, want %v", got, want)
			}
		})
	})

	t.Run("button syn failure still releases button", func(t *testing.T) {
		var got []inputEvent
		calls := 0
		d := &Device{writeFn: func(typ, code uint16, val int32) error {
			calls++
			if calls == 2 { // SYN after button down
				return ioErr
			}
			got = append(got, inputEvent{Type: typ, Code: code, Value: val})
			return nil
		}}
		err := d.Commands(t.Context(), true).HoldButton(Left, 20*time.Millisecond)
		if !errors.Is(err, ioErr) {
			t.Fatalf("got %v, want %v", err, ioErr)
		}
		want := []inputEvent{
			{Type: evKey, Code: btnLeft, Value: 1},
			{Type: evKey, Code: btnLeft, Value: 0}, {},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})
}

func TestCloseDuringHoldDoesNotDeadlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := recordInput(t)
		done := make(chan error, 1)
		go func() {
			done <- d.Commands(t.Context(), true).HoldButton(Left, 5*time.Second)
		}()
		synctest.Wait()
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Second)
		if err := <-done; err == nil {
			t.Fatal("expected closed device error on release")
		}
	})
}

// A pause can land while another writer holds the device. The press that was
// waiting for the lock must not go out afterwards.
func TestHoldPressChecksCancelUnderDeviceLock(t *testing.T) {
	waitBlocked := func(t *testing.T) {
		t.Helper()
		buf := make([]byte, 1<<20)
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			if stacks := string(buf[:runtime.Stack(buf, true)]); strings.Contains(stacks, "emitKeyDown") {
				return
			}
		}
		t.Fatal("hold never reached the device lock")
	}
	for name, hold := range map[string]func(Commands) error{
		"combo":  func(c Commands) error { return c.HoldCombo("ctrl+w", time.Second) },
		"button": func(c Commands) error { return c.HoldButton(Left, time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			d := recordInput(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			stop := errors.New("takeback")
			d.mu.Lock()
			done := make(chan error, 1)
			go func() { done <- hold(d.Commands(ctx, false)) }()
			waitBlocked(t)
			cancel(stop)
			d.mu.Unlock()
			if err := <-done; !errors.Is(err, stop) {
				t.Fatalf("got %v, want %v", err, stop)
			}
			checkWrites(t, d, nil)
		})
	}

	t.Run("release still goes out after cancel", func(t *testing.T) {
		d := recordInput(t)
		ctx, cancel := context.WithCancelCause(t.Context())
		stop := errors.New("takeback")
		cancel(stop)
		if err := d.Commands(ctx, false).emitKeyUp(btnLeft); err != nil {
			t.Fatal(err)
		}
		checkWrites(t, d, []inputEvent{{Type: evKey, Code: btnLeft, Value: 0}, {}})
	})
}
