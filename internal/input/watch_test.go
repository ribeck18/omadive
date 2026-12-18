package input

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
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
	for range 5 {
		send(evRel, relX, 8)
		send(evSyn, synReport, 0)
	}
	select {
	case <-moved:
	case <-time.After(2 * time.Second):
		t.Fatal("real motion not reported")
	}
}
