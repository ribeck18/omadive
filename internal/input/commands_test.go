package input

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

// Record the actual evdev writes without injecting anything into the desktop.
func recordInput(t *testing.T) *Device {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "events")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return &Device{f: f}
}

func checkWrites(t *testing.T, d *Device, want []inputEvent) {
	t.Helper()
	data, err := os.ReadFile(d.f.Name())
	if err != nil {
		t.Fatal(err)
	}
	got := make([]inputEvent, len(want))
	n, err := binary.Decode(data, binary.NativeEndian, &got)
	if err != nil || n != len(data) || !slices.Equal(got, want) {
		t.Fatalf("got %v (%d/%d bytes, %v), want %v", got, n, len(data), err, want)
	}
}

func TestFastCommands(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := recordInput(t)
		c := d.Commands(t.Context(), true)
		start := time.Now()
		if err := c.Click(Right, 1); err != nil {
			t.Fatal(err)
		}
		if err := c.Combo("super+space"); err != nil {
			t.Fatal(err)
		}
		if err := c.Scroll(1, 2); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("fast input slept for %s", elapsed)
		}
		checkWrites(t, d, []inputEvent{
			{Type: evKey, Code: btnRight, Value: 1}, {},
			{Type: evKey, Code: btnRight}, {},
			{Type: evKey, Code: keyLeftMeta, Value: 1}, {},
			{Type: evKey, Code: 57, Value: 1}, {},
			{Type: evKey, Code: 57}, {},
			{Type: evKey, Code: keyLeftMeta}, {},
			{Type: evRel, Code: relWheelHi, Value: -120}, {Type: evRel, Code: relWheel, Value: -1}, {},
			{Type: evRel, Code: relWheelHi, Value: -120}, {Type: evRel, Code: relWheel, Value: -1}, {},
			{Type: evRel, Code: relHWheelHi, Value: 120}, {Type: evRel, Code: relHWheel, Value: 1}, {},
		})
	})
}

func TestCancelCommandsReleasesInput(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(Commands) error
		code uint16
		fast bool
	}{
		{"mid click", func(c Commands) error { return c.Click(Left, 1) }, btnLeft, false},
		{"between clicks", func(c Commands) error { return c.Click(Left, 2) }, btnLeft, true},
		{"after modifier", func(c Commands) error { return c.Combo("ctrl+l") }, keyLeftCtrl, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := recordInput(t)
				ctx, cancel := context.WithCancelCause(t.Context())
				stop := errors.New("takeback")
				time.AfterFunc(time.Millisecond, func() { cancel(stop) })
				if err := tc.run(d.Commands(ctx, tc.fast)); !errors.Is(err, stop) {
					t.Fatalf("expected takeback, got %v", err)
				}
				checkWrites(t, d, []inputEvent{
					{Type: evKey, Code: tc.code, Value: 1}, {},
					{Type: evKey, Code: tc.code}, {},
				})
			})
		})
	}
}

func TestCancelledCommandsSkipNewPress(t *testing.T) {
	d := recordInput(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c := d.Commands(ctx, true)
	for _, err := range []error{c.Press(Left), c.Click(Right, 1), c.Scroll(1, 1), c.Combo("ctrl+l")} {
		if !errors.Is(err, context.Canceled) {
			t.Errorf("expected cancellation, got %v", err)
		}
	}
	checkWrites(t, d, nil)
}

func TestPacedScrollSpreadsNotches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := recordInput(t)
		start := time.Now()
		if err := d.Commands(t.Context(), true).PaceScroll(20*time.Millisecond).Scroll(0, 5); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 80*time.Millisecond {
			t.Fatal(elapsed)
		}
	})
}
