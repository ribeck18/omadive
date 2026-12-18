package input

// Physical pointer watch: tells "the user took the mouse" apart from the
// compositor moving the cursor by itself (Hyprland warps it on focus and
// workspace changes), by reading the evdev nodes of the real mice and
// touchpads. Only pointer nodes are opened, and only motion, mouse-button
// presses and wheel turns are looked at.

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	evAbs = 0x03

	absX = 0x00
	absY = 0x01

	synReport  = 0
	synDropped = 3

	btnMouseFirst = 0x110 // BTN_LEFT
	btnMouseLast  = 0x117 // BTN_TASK
	btnToolPen    = 0x140
	btnToolFinger = 0x145
	btnTouch      = 0x14a
	btnStylus     = 0x14b

	// relThreshold is how far (device counts, |dx|+|dy|) a mouse must travel
	// in one burst to count: a deliberate nudge, not a bumped desk.
	relThreshold = 25
	// absFraction of a touchpad's width counts as a deliberate move.
	absFraction = 0.02
	absDefault  = 40 // abs units when the axis range is unknown
	// burstGap ends a burst: motion further apart starts counting again.
	burstGap = 300 * time.Millisecond

	rescanEvery = time.Second
	pollMs      = 250
	eventSize   = 24 // struct input_event on 64-bit
)

// bitmap is a sysfs capability mask ("1943", "3 0 fffe": most significant
// word first, one unsigned long per word).
type bitmap []uint64

func parseBitmap(s string) bitmap {
	f := strings.Fields(s)
	b := make(bitmap, len(f))
	for i, w := range f {
		v, _ := strconv.ParseUint(w, 16, 64)
		b[len(f)-1-i] = v
	}
	return b
}

func (b bitmap) has(bit int) bool {
	w := bit / 64
	return w < len(b) && b[w]&(1<<(bit%64)) != 0
}

// pointerNode is an evdev node that reports pointer input.
type pointerNode struct {
	path string // /dev/input/eventN
	name string
	abs  bool // absolute (touchpad, tablet, touchscreen)
}

// classify reports whether a device with these capabilities is a pointer the
// user moves by hand. Mice and trackpoints report relative X/Y. Touchpads,
// tablets and touchscreens report absolute X/Y plus a touch or tool key;
// requiring that key leaves out joysticks and accelerometers (the Apple SMC
// one on Macs), which also report absolute X/Y and would jitter.
func classify(ev, key, rel, abs bitmap) (pointer, absolute bool) {
	if ev.has(evRel) && rel.has(relX) && rel.has(relY) {
		return true, false
	}
	if ev.has(evAbs) && abs.has(absX) && abs.has(absY) && ev.has(evKey) &&
		(key.has(btnTouch) || key.has(btnToolFinger) || key.has(btnToolPen) || key.has(btnStylus)) {
		return true, true
	}
	return false, false
}

// scanPointers lists the pointer nodes under sysDir (/sys/class/input),
// skipping Omadive's own virtual device. sysfs is world-readable, so this
// opens no device.
func scanPointers(sysDir, devDir string) []pointerNode {
	entries, err := os.ReadDir(sysDir)
	if err != nil {
		return nil
	}
	read := func(parts ...string) string {
		b, _ := os.ReadFile(filepath.Join(parts...))
		return strings.TrimSpace(string(b))
	}
	var out []pointerNode
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "event") {
			continue
		}
		dev := filepath.Join(sysDir, e.Name(), "device")
		name := read(dev, "name")
		if name == DeviceName {
			continue
		}
		caps := filepath.Join(dev, "capabilities")
		ok, abs := classify(parseBitmap(read(caps, "ev")), parseBitmap(read(caps, "key")),
			parseBitmap(read(caps, "rel")), parseBitmap(read(caps, "abs")))
		if ok {
			out = append(out, pointerNode{path: filepath.Join(devDir, e.Name()), name: name, abs: abs})
		}
	}
	return out
}

// activity turns one device's event stream into "the user is using it".
type activity struct {
	absThreshold int

	accum    int
	lastMove time.Time

	x, y         int32
	haveX, haveY bool
	px, py       int32 // position at the last report
	havePrev     bool
	lifted       bool // finger or pen left in this report
}

// feed takes one event and reports whether the user has now clearly taken
// the pointer: a mouse-button press, a wheel turn, or a burst of motion past
// the threshold. Resting a finger on a touchpad, or lifting it and touching
// down elsewhere, is not motion.
func (a *activity) feed(typ, code uint16, val int32, at time.Time) bool {
	switch typ {
	case evKey:
		if code >= btnMouseFirst && code <= btnMouseLast {
			return val == 1
		}
		if (code == btnTouch || code == btnToolFinger || code == btnToolPen) && val == 0 {
			a.lifted = true
		}
	case evRel:
		switch code {
		case relX, relY:
			return a.add(int(abs32(val)), relThreshold, at)
		case relWheel, relHWheel, relWheelHi, relHWheelHi:
			return val != 0
		}
	case evAbs:
		switch code {
		case absX:
			a.x, a.haveX = val, true
		case absY:
			a.y, a.haveY = val, true
		}
	case evSyn:
		switch code {
		case synDropped:
			a.havePrev = false
		case synReport:
			if a.lifted { // the next touch starts afresh
				a.lifted, a.havePrev = false, false
				return false
			}
			if !a.haveX || !a.haveY {
				return false
			}
			moved := false
			if a.havePrev {
				moved = a.add(int(abs32(a.x-a.px)+abs32(a.y-a.py)), a.absThreshold, at)
			}
			a.px, a.py, a.havePrev = a.x, a.y, true
			return moved
		}
	}
	return false
}

func (a *activity) add(d, threshold int, at time.Time) bool {
	if d == 0 {
		return false
	}
	if at.Sub(a.lastMove) > burstGap {
		a.accum = 0
	}
	a.accum += d
	a.lastMove = at
	return a.accum >= threshold
}

func abs32(v int32) int32 {
	if v < 0 {
		return -v
	}
	return v
}

// openNode is one pointer device being read.
type openNode struct {
	fd  int
	act activity
}

type pointerWatch struct {
	sysDir, devDir string
	open           map[string]*openNode
	denied         map[string]bool
}

// PointerAccess reports which physical mice and touchpads Omadive can read
// (by name), without watching them: for `omadive setup`.
func PointerAccess() (readable, unreadable []string) {
	return pointerAccess("/sys/class/input", "/dev/input")
}

func pointerAccess(sysDir, devDir string) (readable, unreadable []string) {
	for _, n := range scanPointers(sysDir, devDir) {
		fd, err := unix.Open(n.path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			unreadable = append(unreadable, n.name)
			continue
		}
		unix.Close(fd)
		readable = append(readable, n.name)
	}
	return readable, unreadable
}

// WatchPointers watches the physical mice and touchpads Omadive can read and
// sends once on moved when the user moves, clicks or scrolls one of them.
// readable is how many pointer devices it opened, unreadable how many it
// found but could not open (no access yet: see 70-omadive-pointers.rules).
// It picks up devices plugged in later, and stops when ctx ends.
func WatchPointers(ctx context.Context) (moved <-chan struct{}, readable, unreadable int) {
	return watchPointers(ctx, "/sys/class/input", "/dev/input")
}

func watchPointers(ctx context.Context, sysDir, devDir string) (<-chan struct{}, int, int) {
	w := &pointerWatch{sysDir: sysDir, devDir: devDir, open: map[string]*openNode{}, denied: map[string]bool{}}
	w.scan()
	readable, unreadable := len(w.open), len(w.denied) // before the loop owns w
	ch := make(chan struct{}, 1)
	go w.loop(ctx, ch)
	return ch, readable, unreadable
}

func (w *pointerWatch) scan() {
	for _, n := range scanPointers(w.sysDir, w.devDir) {
		if w.open[n.path] != nil {
			continue
		}
		fd, err := unix.Open(n.path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			w.denied[n.path] = true
			continue
		}
		delete(w.denied, n.path)
		on := &openNode{fd: fd}
		on.act.absThreshold = absDefault
		if n.abs {
			if lo, hi, ok := absRange(fd, absX); ok && hi > lo {
				on.act.absThreshold = max(1, int(float64(hi-lo)*absFraction))
			}
		}
		w.open[n.path] = on
	}
}

func (w *pointerWatch) drop(path string) {
	if on := w.open[path]; on != nil {
		unix.Close(on.fd)
		delete(w.open, path)
	}
}

func (w *pointerWatch) closeAll() {
	for p := range w.open {
		w.drop(p)
	}
}

func (w *pointerWatch) loop(ctx context.Context, moved chan<- struct{}) {
	defer w.closeAll()
	lastScan := time.Now()
	buf := make([]byte, eventSize*64)
	for ctx.Err() == nil {
		if time.Since(lastScan) >= rescanEvery {
			w.scan()
			lastScan = time.Now()
		}
		paths := make([]string, 0, len(w.open))
		fds := make([]unix.PollFd, 0, len(w.open))
		for p, on := range w.open {
			paths = append(paths, p)
			fds = append(fds, unix.PollFd{Fd: int32(on.fd), Events: unix.POLLIN})
		}
		if len(fds) == 0 {
			select {
			case <-ctx.Done():
			case <-time.After(pollMs * time.Millisecond):
			}
			continue
		}
		if _, err := unix.Poll(fds, pollMs); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return
		}
		for i, pfd := range fds {
			if pfd.Revents&unix.POLLIN != 0 {
				hit, gone := w.read(w.open[paths[i]], buf)
				if hit {
					moved <- struct{}{}
					return
				}
				if gone {
					w.drop(paths[i])
				}
			} else if pfd.Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
				w.drop(paths[i]) // unplugged
			}
		}
	}
}

// read drains one device. hit: the user took the pointer; gone: the device
// went away.
func (w *pointerWatch) read(on *openNode, buf []byte) (hit, gone bool) {
	for {
		n, err := unix.Read(on.fd, buf)
		if err != nil {
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
				return false, false
			}
			return false, true
		}
		if n <= 0 {
			return false, true
		}
		for off := 0; off+eventSize <= n; off += eventSize {
			e := buf[off : off+eventSize]
			sec := int64(binary.NativeEndian.Uint64(e[0:8]))
			usec := int64(binary.NativeEndian.Uint64(e[8:16]))
			typ := binary.NativeEndian.Uint16(e[16:18])
			code := binary.NativeEndian.Uint16(e[18:20])
			val := int32(binary.NativeEndian.Uint32(e[20:24]))
			if on.act.feed(typ, code, val, time.Unix(sec, usec*1000)) {
				return true, false
			}
		}
	}
}

// absRange reads an absolute axis's min and max (EVIOCGABS).
func absRange(fd int, axis uintptr) (lo, hi int32, ok bool) {
	var info struct{ Value, Min, Max, Fuzz, Flat, Resolution int32 }
	req := uintptr(2<<30 | uintptr(unsafe.Sizeof(info))<<16 | 'E'<<8 | (0x40 + axis))
	if err := ioctl(uintptr(fd), req, uintptr(unsafe.Pointer(&info))); err != nil {
		return 0, 0, false
	}
	return info.Min, info.Max, true
}
