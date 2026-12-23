package input

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestBitmap(t *testing.T) {
	b := parseBitmap("1943")
	for _, bit := range []int{relX, relY, relHWheel, relWheel, relWheelHi, relHWheelHi} {
		if !b.has(bit) {
			t.Errorf("1943 should have bit %d", bit)
		}
	}
	if b.has(2) || b.has(64) {
		t.Error("1943 has extra bits")
	}
	// Most significant word first: "ff0000 0 0 0 0" puts BTN_LEFT..BTN_TASK
	// (0x110..0x117) in word 4.
	k := parseBitmap("ff0000 0 0 0 0")
	if !k.has(btnMouseFirst) || !k.has(btnMouseLast) || k.has(btnTouch) {
		t.Errorf("mouse button bits wrong: %x", k)
	}
	if parseBitmap("").has(0) {
		t.Error("empty bitmap has bits")
	}
}

// writeDev fakes /sys/class/input/<event>/device for scanPointers.
func writeDev(t *testing.T, sys, event, name, ev, key, rel, abs string) {
	t.Helper()
	caps := filepath.Join(sys, event, "device", "capabilities")
	if err := os.MkdirAll(caps, 0o755); err != nil {
		t.Fatal(err)
	}
	must := func(p, s string) {
		if err := os.WriteFile(p, []byte(s+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	must(filepath.Join(sys, event, "device", "name"), name)
	must(filepath.Join(caps, "ev"), ev)
	must(filepath.Join(caps, "key"), key)
	must(filepath.Join(caps, "rel"), rel)
	must(filepath.Join(caps, "abs"), abs)
}

func TestScanPointers(t *testing.T) {
	sys := t.TempDir()
	// Capabilities copied from a real machine (/proc/bus/input/devices).
	writeDev(t, sys, "event9", "Logitech G304 X", "12001f",
		"3f00733fff 0 0 483ffff17aff32d bfd4444600000000 ffff0001 130ff38b17d007 ffe77bfad9415fed fdbeffdf77cfffff fffffffffffffffe",
		"1943", "100000000")
	writeDev(t, sys, "event5", "Keychron Keychron K3 Version 3 Mouse", "17", "ff0000 0 0 0 0", "1943", "0")
	writeDev(t, sys, "event4", "Keychron Keychron K3 Version 3", "120013",
		"1000000000007 ff9f207ac14057ff febeffdfffefffff fffffffffffffffe", "0", "0")
	writeDev(t, sys, "event7", "Keychron Keychron K3 Version 3 Consumer Control", "1f",
		"733fff 0 0 483ffff17aff32d bfd4444600000000 1 130ff38b17c000 677bfad9415fed 19ed68000004400 10000002",
		"1040", "100000000")
	writeDev(t, sys, "event20", DeviceName, "7",
		"70000 1ffffffffffffff ffffffffffffffff ffffffffffffffff fffffffffffffffe", "1943", "0")
	// Touchpad: ABS_X/Y plus BTN_TOUCH (0x14a) and BTN_TOOL_FINGER (0x145).
	writeDev(t, sys, "event11", "bcm5974", "b", "6420 30000 0 0 0 0", "0", "260800000000003")
	// Accelerometer: ABS_X/Y/Z, no touch or tool key. Must be ignored.
	writeDev(t, sys, "event12", "applesmc", "9", "0", "0", "7")
	if err := os.WriteFile(filepath.Join(sys, "mice"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	got := map[string]pointerNode{}
	for _, n := range scanPointers(sys, "/dev/input") {
		got[n.name] = n
	}
	want := map[string]bool{ // name -> absolute
		"Logitech G304 X":                      false,
		"Keychron Keychron K3 Version 3 Mouse": false,
		"bcm5974":                              true,
	}
	if len(got) != len(want) {
		t.Errorf("found %v, want %v", got, want)
	}
	for name, abs := range want {
		n, ok := got[name]
		if !ok {
			t.Errorf("%s not found as a pointer", name)
			continue
		}
		if n.abs != abs {
			t.Errorf("%s abs = %v, want %v", name, n.abs, abs)
		}
	}
	if got["Logitech G304 X"].path != "/dev/input/event9" {
		t.Errorf("path = %q", got["Logitech G304 X"].path)
	}
}

func TestActivityRel(t *testing.T) {
	t0 := time.Unix(1000, 0)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }

	a := activity{absThreshold: absDefault}
	// A bumped desk: a few counts, then nothing.
	for i := range 3 {
		if a.feed(evRel, relX, 3, at(i)) {
			t.Fatal("tiny jitter counted as a move")
		}
	}
	// Long after: counting starts over, so 3+3+3 earlier doesn't carry.
	if a.feed(evRel, relY, -20, at(1000)) {
		t.Fatal("jitter carried across a pause")
	}
	if !a.feed(evRel, relX, 6, at(1005)) {
		t.Fatal("a 26-count burst should count")
	}

	b := activity{}
	if b.feed(evKey, btnLeft, 0, at(0)) {
		t.Fatal("button release counted")
	}
	if !b.feed(evKey, btnRight, 1, at(0)) {
		t.Fatal("button press not counted")
	}
	if !(&activity{}).feed(evRel, relWheel, -1, at(0)) {
		t.Fatal("wheel not counted")
	}
	if (&activity{}).feed(evKey, 30 /* KEY_A on a combo receiver */, 1, at(0)) {
		t.Fatal("keyboard key counted")
	}
}

func TestActivityAbs(t *testing.T) {
	t0 := time.Unix(1000, 0)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	frame := func(a *activity, ms int, x, y int32) bool {
		a.feed(evAbs, absX, x, at(ms))
		a.feed(evAbs, absY, y, at(ms))
		return a.feed(evSyn, synReport, 0, at(ms))
	}
	a := activity{absThreshold: 100}
	a.feed(evKey, btnTouch, 1, at(0))
	if frame(&a, 0, 500, 500) {
		t.Fatal("touch-down counted as a move")
	}
	// A resting finger wobbles a little.
	for i := 1; i <= 5; i++ {
		if frame(&a, i*400, 500+int32(i%2)*4, 500) {
			t.Fatal("resting finger counted")
		}
	}
	// Lift and touch down far away: a jump, not motion.
	a.feed(evKey, btnTouch, 0, at(3000))
	a.feed(evSyn, synReport, 0, at(3000))
	a.feed(evKey, btnTouch, 1, at(3100))
	if frame(&a, 3100, 3000, 2000) {
		t.Fatal("new touch counted as a move")
	}
	// A real swipe.
	moved := false
	for i := 1; i <= 10 && !moved; i++ {
		moved = frame(&a, 3100+i*8, 3000+int32(i)*20, 2000)
	}
	if !moved {
		t.Fatal("swipe not counted")
	}
}

// TestWatchPointersFIFO drives the whole watch loop with a FIFO standing in
// for an evdev node.
func TestWatchPointersFIFO(t *testing.T) {
	sys, dev := t.TempDir(), t.TempDir()
	writeDev(t, sys, "event3", "Test Mouse", "7", "ff0000 0 0 0 0", "3", "0")
	writeDev(t, sys, "event4", "Locked Mouse", "7", "ff0000 0 0 0 0", "3", "0")
	node := filepath.Join(dev, "event3")
	if err := unix.Mkfifo(node, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	// event4 has no device node at all: found but not readable.
	w, err := os.OpenFile(node, os.O_RDWR, 0) // O_RDWR: doesn't wait for a reader
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	if r, u := pointerAccess(sys, dev); len(r) != 1 || r[0] != "Test Mouse" || len(u) != 1 || u[0] != "Locked Mouse" {
		t.Fatalf("pointerAccess = %q, %q", r, u)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	moved, readable, unreadable := watchPointers(ctx, sys, dev)
	if readable != 1 || unreadable != 1 {
		t.Fatalf("readable=%d unreadable=%d, want 1 and 1", readable, unreadable)
	}

	send := func(typ, code uint16, val int32) {
		var b [eventSize]byte
		now := time.Now()
		binary.NativeEndian.PutUint64(b[0:], uint64(now.Unix()))
		binary.NativeEndian.PutUint64(b[8:], uint64(now.Nanosecond()/1000))
		binary.NativeEndian.PutUint16(b[16:], typ)
		binary.NativeEndian.PutUint16(b[18:], code)
		binary.NativeEndian.PutUint32(b[20:], uint32(val))
		if _, err := w.Write(b[:]); err != nil {
			t.Fatal(err)
		}
	}
	send(evRel, relX, 2)
	send(evSyn, synReport, 0)
	select {
	case <-moved:
		t.Fatal("2 counts should not stop the task")
	case <-time.After(150 * time.Millisecond):
	}
	// One deterministic 26-count write crosses the 25-count threshold exactly once,
	// keeping subsequent slow-tail and keyboard assertions synchronized.
	send(evRel, relX, 26)
	send(evSyn, synReport, 0)
	select {
	case <-moved:
	case <-time.After(2 * time.Second):
		t.Fatal("real motion not reported")
	}

	// Watcher keeps running: a single slow-tail nudge triggers exactly once.
	send(evRel, relX, 5)
	send(evSyn, synReport, 0)
	select {
	case <-moved:
	case <-time.After(2 * time.Second):
		t.Fatal("slow tail motion not reported")
	}

	// Keyboard events on a combo receiver are ignored even while active.
	send(evKey, 30 /* KEY_A */, 1)
	send(evSyn, synReport, 0)
	select {
	case <-moved:
		t.Fatal("keyboard key reported as pointer activity")
	case <-time.After(150 * time.Millisecond):
	}

	// Repeated rapid bursts written atomically coalesce without blocking when unread.
	var burst []byte
	now := time.Now()
	appendEv := func(typ, code uint16, val int32) {
		var b [eventSize]byte
		binary.NativeEndian.PutUint64(b[0:], uint64(now.Unix()))
		binary.NativeEndian.PutUint64(b[8:], uint64(now.Nanosecond()/1000))
		binary.NativeEndian.PutUint16(b[16:], typ)
		binary.NativeEndian.PutUint16(b[18:], code)
		binary.NativeEndian.PutUint32(b[20:], uint32(val))
		burst = append(burst, b[:]...)
	}
	for range 20 {
		appendEv(evRel, relX, 10)
		appendEv(evSyn, synReport, 0)
	}
	if _, err := w.Write(burst); err != nil {
		t.Fatal(err)
	}
	select {
	case <-moved:
	case <-time.After(2 * time.Second):
		t.Fatal("coalesced activity missing")
	}
	select {
	case <-moved:
		t.Fatal("atomic burst emitted multiple notifications instead of coalescing")
	case <-time.After(120 * time.Millisecond):
	}
	send(evRel, relWheel, 1)
	send(evSyn, synReport, 0)
	select {
	case <-moved:
	case <-time.After(2 * time.Second):
		t.Fatal("subsequent wheel activity not reported")
	}
}

func TestActivitySlowTail(t *testing.T) {
	t0 := time.Unix(1000, 0)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }

	a := activity{absThreshold: absDefault}
	if !a.feed(evRel, relX, 30, at(0)) {
		t.Fatal("initial burst did not trigger")
	}
	// Slow fine-positioning tail within the 2s stillness window resets the timer.
	if !a.feed(evRel, relX, 4, at(800)) {
		t.Fatal("slow-tail nudge did not trigger")
	}
	// Slow creep split across events within burstGap also resets.
	if a.feed(evRel, relX, 2, at(1600)) {
		t.Fatal("2 counts alone should not trigger yet")
	}
	if !a.feed(evRel, relY, -2, at(1750)) {
		t.Fatal("4-count slow-tail creep did not trigger")
	}
	// Single-count optical jitter spaced past burstGap must not keep resetting forever.
	for _, ms := range []int{2200, 2700, 3200, 3700} {
		if a.feed(evRel, relX, 1, at(ms)) {
			t.Fatalf("1-count jitter at %dms should not trigger", ms)
		}
	}
	// After activeTail has elapsed with no trigger (1750 -> 4500 = 2750ms > 2500ms),
	// full cold threshold applies again so a desk bump does not trigger.
	if a.feed(evRel, relX, 15, at(4500)) {
		t.Fatal("cold desk bump triggered after tail expired")
	}
	// Keyboard keys never trigger even during an active tail.
	if !a.feed(evKey, btnLeft, 1, at(5000)) {
		t.Fatal("mouse button press did not trigger")
	}
	if a.feed(evKey, 30 /* KEY_A */, 1, at(5100)) {
		t.Fatal("keyboard key triggered during active tail")
	}
	// Button press activates the slow tail; releasing the pressed button also reports activity.
	if !a.feed(evRel, relX, 4, at(5800)) {
		t.Fatal("slow tail after click did not trigger")
	}
	if !a.feed(evKey, btnLeft, 0, at(6500)) {
		t.Fatal("release of pressed mouse button did not trigger")
	}
	if a.feed(evKey, btnLeft, 0, at(6600)) {
		t.Fatal("stray mouse button release should not trigger")
	}
	// Wheel activates the slow tail as well.
	w := activity{}
	if !w.feed(evRel, relWheel, 1, at(0)) {
		t.Fatal("wheel did not trigger")
	}
	if !w.feed(evRel, relY, 4, at(1000)) {
		t.Fatal("slow tail after wheel did not trigger")
	}
}

func TestActivityAbsSlowTail(t *testing.T) {
	t0 := time.Unix(1000, 0)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	frame := func(a *activity, ms int, x, y int32) bool {
		a.feed(evAbs, absX, x, at(ms))
		a.feed(evAbs, absY, y, at(ms))
		return a.feed(evSyn, synReport, 0, at(ms))
	}
	a := activity{absThreshold: 100}
	a.feed(evKey, btnTouch, 1, at(0))
	frame(&a, 0, 500, 500)
	if !frame(&a, 20, 620, 500) {
		t.Fatal("initial swipe did not trigger")
	}
	// Slow follow-up adjustment (>= 25% of absThreshold) resets stillness timer.
	if !frame(&a, 900, 650, 500) {
		t.Fatal("slow touchpad tail did not trigger")
	}
	// Small resting wobble spaced past burstGap does not keep resetting.
	for i := 1; i <= 6; i++ {
		if frame(&a, 900+i*400, 650+int32(i%2)*4, 500) {
			t.Fatalf("resting wobble %d should not trigger", i)
		}
	}
	// After activeTail expires (900 -> 3600 = 2700ms > 2500ms), small motion stays below cold threshold.
	if frame(&a, 3600, 680, 500) {
		t.Fatal("small move triggered after touchpad tail expired")
	}
}

func writeInputEvent(t *testing.T, f *os.File, typ, code uint16, val int32) {
	t.Helper()
	var b [eventSize]byte
	now := time.Now()
	binary.NativeEndian.PutUint64(b[0:], uint64(now.Unix()))
	binary.NativeEndian.PutUint64(b[8:], uint64(now.Nanosecond()/1000))
	binary.NativeEndian.PutUint16(b[16:], typ)
	binary.NativeEndian.PutUint16(b[18:], code)
	binary.NativeEndian.PutUint32(b[20:], uint32(val))
	if _, err := f.Write(b[:]); err != nil {
		t.Fatal(err)
	}
}

func TestWatchPointersHeldButtonKeepalive(t *testing.T) {
	for _, end := range []string{"release", "syn_dropped", "disconnect"} {
		t.Run(end, func(t *testing.T) {
			t.Parallel()
			sys, dev := t.TempDir(), t.TempDir()
			writeDev(t, sys, "event3", "Test Mouse", "7", "ff0000 0 0 0 0", "3", "0")
			node := filepath.Join(dev, "event3")
			if err := unix.Mkfifo(node, 0o600); err != nil {
				t.Skipf("mkfifo: %v", err)
			}
			w, err := os.OpenFile(node, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			closed := false
			defer func() {
				if !closed {
					w.Close()
				}
			}()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			moved, readable, unreadable := watchPointersWith(ctx, sys, dev, fastThresholds)
			if readable != 1 || unreadable != 0 {
				t.Fatalf("readable=%d unreadable=%d", readable, unreadable)
			}

			// Press and hold without moving.
			writeInputEvent(t, w, evKey, btnLeft, 1)
			writeInputEvent(t, w, evSyn, synReport, 0)
			select {
			case <-moved:
			case <-time.After(time.Second):
				t.Fatal("initial button press not reported")
			}

			if end == "release" {
				// Hold still for >2s and verify a 2s stillness timer never fires until release.
				stillness := time.NewTimer(2 * time.Second)
				defer stillness.Stop()
				holdUntil := time.After(2200 * time.Millisecond)
				keepalives := 0
			holding:
				for {
					select {
					case <-moved:
						keepalives++
						if !stillness.Stop() {
							select {
							case <-stillness.C:
							default:
							}
						}
						stillness.Reset(2 * time.Second)
					case <-stillness.C:
						t.Fatal("2s stillness timer fired while physical mouse button was still held")
					case <-holdUntil:
						break holding
					}
				}
				if keepalives < 4 {
					t.Fatalf("too few keepalives over 2.2s hold: %d", keepalives)
				}
			} else {
				for i := range 2 {
					select {
					case <-moved:
					case <-time.After(3 * holdHeartbeat):
						t.Fatalf("missing held-button keepalive #%d", i+1)
					}
				}
			}

			switch end {
			case "release":
				writeInputEvent(t, w, evKey, btnLeft, 0)
				writeInputEvent(t, w, evSyn, synReport, 0)
				select {
				case <-moved:
				case <-time.After(time.Second):
					t.Fatal("button release not reported")
				}
			case "syn_dropped":
				writeInputEvent(t, w, evSyn, synDropped, 0)
				// Drain any in-flight keepalive emitted just before SYN_DROPPED was read.
				time.Sleep(pollMs*time.Millisecond + 50*time.Millisecond)
				select {
				case <-moved:
				default:
				}
			case "disconnect":
				// Remove the sysfs entry so rescan won't re-open the FIFO after drop.
				_ = os.RemoveAll(filepath.Join(sys, "event3"))
				w.Close()
				closed = true
				time.Sleep(pollMs*time.Millisecond + 50*time.Millisecond)
				select {
				case <-moved:
				default:
				}
			}

			// Once released/dropped/disconnected, no further keepalives should fire.
			select {
			case <-moved:
				t.Fatalf("unexpected activity after %s", end)
			case <-time.After(2*holdHeartbeat + 150*time.Millisecond):
			}
		})
	}
}

func TestFastPointerThresholds(t *testing.T) {
	sys, dev := t.TempDir(), t.TempDir()
	writeDev(t, sys, "event3", "Test Mouse", "7", "ff0000 0 0 0 0", "3", "0")
	writeDev(t, sys, "event4", DeviceName, "7", "ff0000 0 0 0 0", "3", "0")
	node := filepath.Join(dev, "event3")
	if err := unix.Mkfifo(node, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	w, err := os.OpenFile(node, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	moved, readable, unreadable := watchPointersWith(ctx, sys, dev, fastThresholds)
	if readable != 1 || unreadable != 0 {
		t.Fatalf("readable=%d unreadable=%d (own virtual device must be ignored)", readable, unreadable)
	}

	// Tiny 2-count sensor noise does not trip the fast watcher.
	writeInputEvent(t, w, evRel, relX, 2)
	writeInputEvent(t, w, evSyn, synReport, 0)
	select {
	case <-moved:
		t.Fatal("2-count noise tripped fast watcher")
	case <-time.After(150 * time.Millisecond):
	}

	// Small deliberate physical motion (8 counts, below legacy 25) trips fast watcher.
	time.Sleep(burstGap + 20*time.Millisecond)
	writeInputEvent(t, w, evRel, relX, 8)
	writeInputEvent(t, w, evSyn, synReport, 0)
	select {
	case <-moved:
	case <-time.After(time.Second):
		t.Fatal("small deliberate motion (8 counts) missed by fast watcher")
	}

	// Active tail catches even smaller fine adjustments (2 counts).
	writeInputEvent(t, w, evRel, relY, 2)
	writeInputEvent(t, w, evSyn, synReport, 0)
	select {
	case <-moved:
	case <-time.After(time.Second):
		t.Fatal("fast slow-tail (2 counts) missed")
	}

	// Legacy watcher still requires its full 25-count threshold for an 8-count nudge.
	legacy := activity{relThreshold: legacyThresholds.rel, relTailThreshold: legacyThresholds.relTail}
	if legacy.feed(evRel, relX, 8, time.Unix(1000, 0)) {
		t.Fatal("legacy threshold broke on 8-count nudge")
	}

	// Fast touchpad threshold ignores resting wobble while catching small deliberate slides.
	t0 := time.Unix(1000, 0)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	frame := func(a *activity, ms int, x, y int32) bool {
		a.feed(evAbs, absX, x, at(ms))
		a.feed(evAbs, absY, y, at(ms))
		return a.feed(evSyn, synReport, 0, at(ms))
	}
	tp := activity{absThreshold: fastThresholds.absDefault}
	tp.feed(evKey, btnTouch, 1, at(0))
	frame(&tp, 0, 500, 500)
	for i := 1; i <= 5; i++ {
		if frame(&tp, i*400, 500+int32(i%2)*4, 500) {
			t.Fatalf("resting touchpad wobble %d tripped fast watcher", i)
		}
	}
	if !frame(&tp, 2500, 520, 500) {
		t.Fatal("small deliberate touchpad slide missed by fast watcher")
	}
}

func TestFastPointerButtonSyncOnOpenAndSynDropped(t *testing.T) {
	t.Run("held before open", func(t *testing.T) {
		t.Parallel()
		sys, dev := t.TempDir(), t.TempDir()
		writeDev(t, sys, "event3", "Test Mouse", "7", "ff0000 0 0 0 0", "3", "0")
		node := filepath.Join(dev, "event3")
		if err := unix.Mkfifo(node, 0o600); err != nil {
			t.Skipf("mkfifo: %v", err)
		}
		w, err := os.OpenFile(node, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()

		var state atomic.Uint32
		state.Store(1) // BTN_LEFT already physically held before watcher opens
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		moved, readable, _ := watchPointersWithQuery(ctx, sys, dev, fastThresholds, func(int) (uint32, bool) {
			return state.Load(), true
		})
		if readable != 1 {
			t.Fatalf("readable=%d", readable)
		}

		// Immediate notification on open plus follow-up keepalive while still held.
		select {
		case <-moved:
		case <-time.After(time.Second):
			t.Fatal("pre-held button not reported on open")
		}
		select {
		case <-moved:
		case <-time.After(3 * holdHeartbeat):
			t.Fatal("missing keepalive for pre-held button")
		}

		// Releasing clears the held state and stops keepalives.
		state.Store(0)
		writeInputEvent(t, w, evKey, btnLeft, 0)
		writeInputEvent(t, w, evSyn, synReport, 0)
		select {
		case <-moved:
		case <-time.After(time.Second):
			t.Fatal("release of pre-held button not reported")
		}
		select {
		case <-moved:
			t.Fatal("unexpected keepalive after releasing pre-held button")
		case <-time.After(2*holdHeartbeat + 150*time.Millisecond):
		}
	})

	t.Run("resync after SYN_DROPPED skips bad events", func(t *testing.T) {
		t.Parallel()
		sys, dev := t.TempDir(), t.TempDir()
		writeDev(t, sys, "event3", "Test Mouse", "7", "ff0000 0 0 0 0", "3", "0")
		node := filepath.Join(dev, "event3")
		if err := unix.Mkfifo(node, 0o600); err != nil {
			t.Skipf("mkfifo: %v", err)
		}
		w, err := os.OpenFile(node, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()

		var state atomic.Uint32
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		moved, _, _ := watchPointersWithQuery(ctx, sys, dev, fastThresholds, func(int) (uint32, bool) {
			return state.Load(), true
		})

		// SYN_DROPPED with bad events before SYN_REPORT, while kernel still reports button held.
		state.Store(1)
		writeInputEvent(t, w, evSyn, synDropped, 0)
		writeInputEvent(t, w, evRel, relX, 200) // bad event in dropped frame, must be skipped
		writeInputEvent(t, w, evKey, btnLeft, 0)
		select {
		case <-moved:
			t.Fatal("bad event between SYN_DROPPED and SYN_REPORT triggered activity")
		case <-time.After(150 * time.Millisecond):
		}

		// Next SYN_REPORT triggers EVIOCGKEY resync and keeps held button paused.
		writeInputEvent(t, w, evSyn, synReport, 0)
		select {
		case <-moved:
		case <-time.After(time.Second):
			t.Fatal("resync after SYN_DROPPED+SYN_REPORT did not report held button")
		}
		select {
		case <-moved:
		case <-time.After(3 * holdHeartbeat):
			t.Fatal("missing keepalive for button still held after SYN_DROPPED resync")
		}

		// Next SYN_DROPPED + SYN_REPORT when button is now released stops keepalives.
		state.Store(0)
		writeInputEvent(t, w, evSyn, synDropped, 0)
		writeInputEvent(t, w, evSyn, synReport, 0)
		time.Sleep(pollMs*time.Millisecond + 50*time.Millisecond)
		select {
		case <-moved:
		default:
		}
		select {
		case <-moved:
			t.Fatal("unexpected keepalive after resyncing released button")
		case <-time.After(2*holdHeartbeat + 150*time.Millisecond):
		}
	})
}
