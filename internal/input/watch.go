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
	// in one burst to count on the legacy stop-on-move path: a deliberate
	// nudge, not a bumped desk.
	relThreshold = 25
	// relTailThreshold is the smaller movement that keeps an active gesture
	// alive during fine positioning (e.g., resetting a 2s stillness timer).
	relTailThreshold = 4
	// Fast-path thresholds catch small deliberate physical motion for
	// pause-and-resume without tripping on 1-2 count sensor noise.
	fastRelThreshold     = 6
	fastRelTailThreshold = 2
	// absFraction of a touchpad's width counts as a deliberate move.
	absFraction     = 0.02
	absDefault      = 40 // abs units when the axis range is unknown
	fastAbsFraction = 0.006
	fastAbsDefault  = 16
	// burstGap ends a burst: motion further apart starts counting again.
	burstGap = 300 * time.Millisecond
	// activeTail keeps the lower threshold active across a 2s stillness window.
	activeTail = 2500 * time.Millisecond
	// holdHeartbeat repeats activity while a physical mouse button is held still,
	// keeping a 2s stillness timer paused until release (or disconnect/SYN_DROPPED).
	holdHeartbeat = 250 * time.Millisecond

	rescanEvery = time.Second
	pollMs      = 100
	eventSize   = 24 // struct input_event on 64-bit
	// keyBitmapBytes covers Linux key codes 0..maxKeyCode (0x2ff), including BTN_LEFT..BTN_TASK.
	keyBitmapBytes = (maxKeyCode + 1 + 7) / 8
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
	relThreshold     int
	relTailThreshold int
	absThreshold     int

	accum      int
	lastMove   time.Time
	lastActive time.Time
	buttons    uint32 // bitmask of mouse buttons pressed on this device

	x, y         int32
	haveX, haveY bool
	px, py       int32 // position at the last report
	havePrev     bool
	lifted       bool // finger or pen left in this report
	dropped      bool // skipping incomplete events between SYN_DROPPED and next SYN_REPORT
	needSync     bool // set on the SYN_REPORT after SYN_DROPPED to trigger EVIOCGKEY resync
}

func (a *activity) held() bool { return a.buttons != 0 }

func (a *activity) active(at time.Time) bool {
	if a.lastActive.IsZero() {
		return false
	}
	d := at.Sub(a.lastActive)
	return d >= 0 && d <= activeTail
}

func (a *activity) trigger(at time.Time) bool {
	a.accum = 0
	a.lastActive = at
	return true
}

// feed takes one event and reports whether the user has taken or is still
// using the pointer: a mouse-button press (or release of a pressed button), a
// wheel turn, a burst of motion past the threshold, or smaller follow-up motion
// during the active tail. Resting a finger on a touchpad, or lifting it and
// touching down elsewhere, is not motion. Keyboard keys are ignored.
func (a *activity) feed(typ, code uint16, val int32, at time.Time) bool {
	if typ == evSyn && code == synDropped {
		a.havePrev = false
		a.haveX, a.haveY = false, false
		a.lifted = false
		a.buttons = 0
		a.dropped = true
		return false
	}
	if a.dropped {
		// Events between SYN_DROPPED and the next SYN_REPORT belong to an
		// incomplete frame; skip them and resync button state on SYN_REPORT.
		if typ == evSyn && code == synReport {
			a.dropped = false
			a.needSync = true
		}
		return false
	}
	switch typ {
	case evKey:
		if code >= btnMouseFirst && code <= btnMouseLast {
			bit := uint32(1) << (code - btnMouseFirst)
			switch val {
			case 1:
				a.buttons |= bit
				return a.trigger(at)
			case 0:
				held := a.buttons&bit != 0
				a.buttons &^= bit
				if held {
					return a.trigger(at)
				}
			}
			return false
		}
		if (code == btnTouch || code == btnToolFinger || code == btnToolPen || code == btnStylus) && val == 0 {
			a.lifted = true
		}
	case evRel:
		switch code {
		case relX, relY:
			threshold := a.relThreshold
			if threshold <= 0 {
				threshold = relThreshold
			}
			tail := a.relTailThreshold
			if tail <= 0 {
				tail = relTailThreshold
			}
			return a.add(int(abs32(val)), threshold, tail, at)
		case relWheel, relHWheel, relWheelHi, relHWheelHi:
			if val != 0 {
				return a.trigger(at)
			}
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
				threshold := a.absThreshold
				if threshold <= 0 {
					threshold = absDefault
				}
				tail := min(threshold, max(6, threshold/4))
				moved = a.add(int(abs32(a.x-a.px)+abs32(a.y-a.py)), threshold, tail, at)
			}
			a.px, a.py, a.havePrev = a.x, a.y, true
			return moved
		}
	}
	return false
}

func (a *activity) add(d, threshold, tailThreshold int, at time.Time) bool {
	if d == 0 {
		return false
	}
	limit := threshold
	if a.active(at) {
		limit = tailThreshold
	}
	if delta := at.Sub(a.lastMove); delta < 0 || delta > burstGap {
		a.accum = 0
	}
	a.accum += d
	a.lastMove = at
	if a.accum >= limit {
		return a.trigger(at)
	}
	return false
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

type watchThresholds struct {
	rel, relTail int
	absFraction  float64
	absDefault   int
	syncButtons  bool // sync pressed mouse buttons via EVIOCGKEY on open and SYN_DROPPED resync
}

var (
	legacyThresholds = watchThresholds{
		rel:         relThreshold,
		relTail:     relTailThreshold,
		absFraction: absFraction,
		absDefault:  absDefault,
	}
	fastThresholds = watchThresholds{
		rel:         fastRelThreshold,
		relTail:     fastRelTailThreshold,
		absFraction: fastAbsFraction,
		absDefault:  fastAbsDefault,
		syncButtons: true,
	}
)

type pointerWatch struct {
	sysDir, devDir string
	thresh         watchThresholds
	queryButtons   func(fd int) (uint32, bool)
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
// sends coalesced activity notifications on moved whenever the user moves,
// clicks or scrolls one of them (including smaller follow-up motion during the
// active tail and periodic notifications while a mouse button is held) until
// ctx ends. readable is how many pointer devices it opened, unreadable how many
// it found but could not open (no access yet: see 70-omadive-pointers.rules).
// It keeps the conservative legacy initial thresholds (for OpenRouter stop
// semantics), skips Omadive's own virtual device and keyboards, picks up
// devices plugged in later, and stops when ctx ends.
func WatchPointers(ctx context.Context) (moved <-chan struct{}, readable, unreadable int) {
	return watchPointers(ctx, "/sys/class/input", "/dev/input")
}

// WatchPointerActivity is like WatchPointers, with sensitive initial thresholds
// for the fast pause-and-resume path so even small deliberate physical motion
// pauses Omadive immediately without tripping on sensor jitter or keyboards.
func WatchPointerActivity(ctx context.Context) (moved <-chan struct{}, readable, unreadable int) {
	return watchPointersWith(ctx, "/sys/class/input", "/dev/input", fastThresholds)
}

func watchPointers(ctx context.Context, sysDir, devDir string) (<-chan struct{}, int, int) {
	return watchPointersWith(ctx, sysDir, devDir, legacyThresholds)
}

func watchPointersWith(ctx context.Context, sysDir, devDir string, thresh watchThresholds) (<-chan struct{}, int, int) {
	return watchPointersWithQuery(ctx, sysDir, devDir, thresh, mouseButtonState)
}

func watchPointersWithQuery(ctx context.Context, sysDir, devDir string, thresh watchThresholds, query func(int) (uint32, bool)) (<-chan struct{}, int, int) {
	if query == nil {
		query = mouseButtonState
	}
	w := &pointerWatch{sysDir: sysDir, devDir: devDir, thresh: thresh, queryButtons: query, open: map[string]*openNode{}, denied: map[string]bool{}}
	w.scan()
	readable, unreadable := len(w.open), len(w.denied) // before the loop owns w
	ch := make(chan struct{}, 1)
	go w.loop(ctx, ch)
	return ch, readable, unreadable
}

func (w *pointerWatch) syncNodeButtons(on *openNode, at time.Time) bool {
	if !w.thresh.syncButtons || w.queryButtons == nil {
		return false
	}
	buttons, ok := w.queryButtons(on.fd)
	if !ok {
		return false
	}
	on.act.buttons = buttons
	if buttons != 0 {
		on.act.lastActive = at
		return true
	}
	return false
}

func (w *pointerWatch) scan() {
	now := time.Now()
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
		on.act.relThreshold = w.thresh.rel
		on.act.relTailThreshold = w.thresh.relTail
		on.act.absThreshold = w.thresh.absDefault
		if n.abs {
			if lo, hi, ok := absRange(fd, absX); ok && hi > lo {
				on.act.absThreshold = max(1, int(float64(hi-lo)*w.thresh.absFraction))
			}
		}
		w.syncNodeButtons(on, now)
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
	var lastHold time.Time
	notify := func() {
		lastHold = time.Now()
		select {
		case moved <- struct{}{}:
		default:
		}
	}
	notifyHeld := func() {
		held := false
		now := time.Now()
		for _, on := range w.open {
			if on.act.held() {
				held = true
			}
		}
		if !held {
			lastHold = time.Time{}
		} else if lastHold.IsZero() || now.Sub(lastHold) >= holdHeartbeat {
			for _, on := range w.open {
				if on.act.held() {
					on.act.lastActive = now
				}
			}
			notify()
		}
	}
	// If a button was already pressed before the watcher opened, notify right away.
	notifyHeld()
	lastScan := time.Now()
	buf := make([]byte, eventSize*64)
	for ctx.Err() == nil {
		if time.Since(lastScan) >= rescanEvery {
			w.scan()
			lastScan = time.Now()
			notifyHeld()
		}
		paths := make([]string, 0, len(w.open))
		fds := make([]unix.PollFd, 0, len(w.open))
		for p, on := range w.open {
			paths = append(paths, p)
			fds = append(fds, unix.PollFd{Fd: int32(on.fd), Events: unix.POLLIN})
		}
		if len(fds) == 0 {
			lastHold = time.Time{}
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
				if w.read(w.open[paths[i]], buf, notify) {
					w.drop(paths[i])
				}
			} else if pfd.Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
				w.drop(paths[i]) // unplugged
			}
		}
		notifyHeld()
	}
}

// read drains queued events from one device, calling notify on pointer
// activity. gone reports that the device closed or failed.
func (w *pointerWatch) read(on *openNode, buf []byte, notify func()) (gone bool) {
	for range 32 {
		n, err := unix.Read(on.fd, buf)
		if err != nil {
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
				return false
			}
			return true
		}
		if n <= 0 {
			return true
		}
		hit := false
		for off := 0; off+eventSize <= n; off += eventSize {
			e := buf[off : off+eventSize]
			sec := int64(binary.NativeEndian.Uint64(e[0:8]))
			usec := int64(binary.NativeEndian.Uint64(e[8:16]))
			typ := binary.NativeEndian.Uint16(e[16:18])
			code := binary.NativeEndian.Uint16(e[18:20])
			val := int32(binary.NativeEndian.Uint32(e[20:24]))
			at := time.Unix(sec, usec*1000)
			if on.act.feed(typ, code, val, at) {
				hit = true
			}
			if on.act.needSync {
				on.act.needSync = false
				if w.syncNodeButtons(on, at) {
					hit = true
				}
			}
		}
		if hit {
			notify()
		}
	}
	return false
}

// mouseButtonState reads currently held mouse buttons via EVIOCGKEY.
// Returns ok=false when the fd does not support evdev ioctls (e.g. test FIFOs).
func mouseButtonState(fd int) (buttons uint32, ok bool) {
	var bits [keyBitmapBytes]byte
	req := uintptr(2<<30 | uintptr(len(bits))<<16 | 'E'<<8 | 0x18)
	if err := ioctl(uintptr(fd), req, uintptr(unsafe.Pointer(&bits[0]))); err != nil {
		return 0, false
	}
	for code := btnMouseFirst; code <= btnMouseLast; code++ {
		if bits[code/8]&(1<<(code%8)) != 0 {
			buttons |= uint32(1) << (code - btnMouseFirst)
		}
	}
	return buttons, true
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
