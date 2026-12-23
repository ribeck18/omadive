// Package input drives the keyboard and mouse through a uinput virtual device
// (key combos, clicks, scrolling) and a Wayland virtual keyboard (unicode text).
package input

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/ribeck18/omadive/internal/hypr"
)

// DeviceName is the uinput device name.
const DeviceName = "omadive virtual input"

// Button is a mouse button.
type Button int

const (
	Left Button = iota
	Right
	Middle
)

func (b Button) code() (uint16, error) {
	switch b {
	case Left:
		return btnLeft, nil
	case Right:
		return btnRight, nil
	case Middle:
		return btnMiddle, nil
	}
	return 0, fmt.Errorf("input: bad button %d", int(b))
}

const (
	evSyn = 0x00
	evKey = 0x01
	evRel = 0x02

	relX         = 0x00
	relY         = 0x01
	relHWheel    = 0x06
	relWheel     = 0x08
	relWheelHi   = 0x0b
	relHWheelHi  = 0x0c
	maxKeyCode   = 0x2ff
	keyGap       = 8 * time.Millisecond
	clickHold    = 15 * time.Millisecond
	dblClickGap  = 40 * time.Millisecond
	scrollGap    = 4 * time.Millisecond
	registerWait = 1500 * time.Millisecond
)

// ioctl numbers for uinput ('U').
const (
	uiDevCreate  = 0x5501
	uiDevDestroy = 0x5502
	uiDevSetup   = 0x405c5503 // _IOW('U', 3, struct uinput_setup) size 92
	uiSetEvBit   = 0x40045564
	uiSetKeyBit  = 0x40045565
	uiSetRelBit  = 0x40045566
)

type inputEvent struct {
	Sec, Usec int64
	Type      uint16
	Code      uint16
	Value     int32
}

type uinputSetup struct {
	Bustype, Vendor, Product, Version uint16
	Name                              [80]byte
	FFEffectsMax                      uint32
}

// Device is the virtual keyboard/mouse.
type Device struct {
	mu      sync.Mutex
	f       *os.File
	closed  bool
	writeFn func(typ, code uint16, val int32) error // optional test hook
}

func ioctl(fd uintptr, req uintptr, arg uintptr) error {
	if _, _, e := unix.Syscall(unix.SYS_IOCTL, fd, req, arg); e != 0 {
		return e
	}
	return nil
}

// Open creates the uinput device and waits until Hyprland lists it.
func Open() (*Device, error) {
	f, err := os.OpenFile("/dev/uinput", os.O_WRONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("input: open /dev/uinput: %w", err)
	}
	fd := f.Fd()
	fail := func(err error) (*Device, error) { f.Close(); return nil, err }
	for _, ev := range []uintptr{evKey, evRel, evSyn} {
		if err := ioctl(fd, uiSetEvBit, ev); err != nil {
			return fail(fmt.Errorf("input: UI_SET_EVBIT: %w", err))
		}
	}
	for c := uintptr(1); c < 249; c++ { // all regular keyboard keys
		if err := ioctl(fd, uiSetKeyBit, c); err != nil {
			return fail(fmt.Errorf("input: UI_SET_KEYBIT %d: %w", c, err))
		}
	}
	seen := map[uint16]bool{}
	for _, c := range keyNames {
		seen[c] = true
	}
	for c := range seen {
		if c >= 249 {
			if err := ioctl(fd, uiSetKeyBit, uintptr(c)); err != nil {
				return fail(fmt.Errorf("input: UI_SET_KEYBIT %d: %w", c, err))
			}
		}
	}
	for _, c := range []uintptr{btnLeft, btnRight, btnMiddle} {
		if err := ioctl(fd, uiSetKeyBit, c); err != nil {
			return fail(err)
		}
	}
	for _, c := range []uintptr{relX, relY, relWheel, relHWheel, relWheelHi, relHWheelHi} {
		if err := ioctl(fd, uiSetRelBit, c); err != nil {
			return fail(fmt.Errorf("input: UI_SET_RELBIT: %w", err))
		}
	}
	var setup uinputSetup
	setup.Bustype, setup.Vendor, setup.Product, setup.Version = 0x06 /*BUS_VIRTUAL*/, 0x6a61, 0x0001, 1
	copy(setup.Name[:], DeviceName)
	if err := ioctl(fd, uiDevSetup, uintptr(unsafe.Pointer(&setup))); err != nil {
		return fail(fmt.Errorf("input: UI_DEV_SETUP: %w", err))
	}
	if err := ioctl(fd, uiDevCreate, 0); err != nil {
		return fail(fmt.Errorf("input: UI_DEV_CREATE: %w", err))
	}
	d := &Device{f: f}
	d.waitRegistered()
	return d, nil
}

// waitRegistered polls Hyprland until it lists the device (best effort).
func (d *Device) waitRegistered() {
	c, err := hypr.New()
	if err != nil {
		time.Sleep(150 * time.Millisecond)
		return
	}
	deadline := time.Now().Add(registerWait)
	for time.Now().Before(deadline) {
		if b, err := c.Request("j/devices"); err == nil && devicesListed(b) {
			time.Sleep(20 * time.Millisecond) // let libinput finish attaching
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func devicesListed(b []byte) bool {
	s := strings.ToLower(string(b))
	return strings.Contains(s, "omadive-virtual-input") || strings.Contains(s, "omadive virtual input")
}

// Close destroys the device. Safe to call more than once.
func (d *Device) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	ioctl(d.f.Fd(), uiDevDestroy, 0)
	return d.f.Close()
}

func (d *Device) write(typ, code uint16, val int32) error {
	if d.writeFn != nil {
		return d.writeFn(typ, code, val)
	}
	if d.f == nil {
		return errors.New("input: device not open")
	}
	ev := inputEvent{Type: typ, Code: code, Value: val}
	b := (*[unsafe.Sizeof(ev)]byte)(unsafe.Pointer(&ev))[:]
	n, err := d.f.Write(b)
	if err != nil {
		return fmt.Errorf("input: write event: %w", err)
	}
	if n != len(b) {
		return errors.New("input: short event write")
	}
	return nil
}

// emit writes one event followed by SYN_REPORT. Caller holds mu.
func (d *Device) emit(typ, code uint16, val int32) error {
	if d.closed {
		return errors.New("input: device closed")
	}
	if err := d.write(typ, code, val); err != nil {
		return err
	}
	return d.write(evSyn, 0, 0)
}

// Commands scopes pacing and cancellation to a single operation, without
// changing the timing of other users of the same virtual device.
type Commands struct {
	*Device
	ctx                               context.Context
	hold, keyInterval, scrollInterval time.Duration
}

// Commands returns a context-aware view of the device. In fast mode a
// separate SYN_REPORT still delimits each press and release.
func (d *Device) Commands(ctx context.Context, fast bool) Commands {
	c := Commands{Device: d, ctx: ctx}
	if !fast {
		c.hold, c.keyInterval, c.scrollInterval = clickHold, keyGap, scrollGap
	}
	return c
}

// PaceScroll spreads wheel notches out, so an app scrolls smoothly instead of
// receiving them all in the same instant.
func (c Commands) PaceScroll(interval time.Duration) Commands {
	c.scrollInterval = interval
	return c
}

func (c Commands) pause(d time.Duration) error {
	if err := context.Cause(c.ctx); err != nil || d == 0 {
		return err
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-c.ctx.Done():
		return context.Cause(c.ctx)
	}
}

// Press holds a mouse button down.
func (d *Device) Press(b Button) error {
	return d.Commands(context.Background(), false).Press(b)
}

func (d Commands) Press(b Button) error {
	c, err := b.code()
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := context.Cause(d.ctx); err != nil {
		return err
	}
	return d.emit(evKey, c, 1)
}

// Release lets go of a mouse button.
func (d *Device) Release(b Button) error {
	c, err := b.code()
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.emit(evKey, c, 0)
}

// Click clicks count times (2 = double click) at the current cursor position.
func (d *Device) Click(b Button, count int) error {
	return d.Commands(context.Background(), false).Click(b, count)
}

func (d Commands) Click(b Button, count int) error {
	if count < 1 {
		count = 1
	}
	c, err := b.code()
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := 0; i < count; i++ {
		if err := context.Cause(d.ctx); err != nil {
			return err
		}
		if i > 0 {
			// Keep distinct clicks apart even in fast mode so input
			// debouncing does not swallow the second press.
			if err := d.pause(dblClickGap); err != nil {
				return err
			}
		}
		err := d.emit(evKey, c, 1)
		if err == nil {
			err = d.pause(d.hold)
		}
		// Always release a pressed button, including on takeback.
		if releaseErr := d.emit(evKey, c, 0); err == nil {
			err = releaseErr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Scroll moves the wheel by notches; dy>0 scrolls down, dx>0 scrolls right.
func (d *Device) Scroll(dx, dy int) error {
	return d.Commands(context.Background(), false).Scroll(dx, dy)
}

func (d Commands) Scroll(dx, dy int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	step := func(lo, hi uint16, n int) error {
		sign := int32(1)
		if n < 0 {
			sign, n = -1, -n
		}
		for i := 0; i < n; i++ {
			if err := context.Cause(d.ctx); err != nil {
				return err
			}
			if err := d.write(evRel, hi, sign*120); err != nil {
				return err
			}
			if err := d.write(evRel, lo, sign); err != nil {
				return err
			}
			if err := d.write(evSyn, 0, 0); err != nil {
				return err
			}
			if i < n-1 {
				if err := d.pause(d.scrollInterval); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if d.closed {
		return errors.New("input: device closed")
	}
	// REL_WHEEL positive = up, so invert for "dy>0 scrolls down".
	if err := step(relWheel, relWheelHi, -dy); err != nil {
		return err
	}
	return step(relHWheel, relHWheelHi, dx)
}

// Combo presses the keys in order, releases them in reverse.
func (d *Device) Combo(combo string) error {
	return d.Commands(context.Background(), false).Combo(combo)
}

func (d Commands) Combo(combo string) error {
	codes, err := ParseCombo(combo)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	pressed := 0
	for i, c := range codes {
		if err = context.Cause(d.ctx); err != nil {
			break
		}
		pressed = i + 1
		if err = d.emit(evKey, c, 1); err != nil {
			break
		}
		if err = d.pause(d.keyInterval); err != nil {
			break
		}
	}
	// Release modifiers in reverse order on success, failure and cancellation.
	for i := pressed - 1; i >= 0; i-- {
		if releaseErr := d.emit(evKey, codes[i], 0); err == nil {
			err = releaseErr
		}
		if i > 0 && err == nil {
			err = d.pause(d.keyInterval)
		}
	}
	return err
}

// KeyDown presses a single key (for holds).
func (d *Device) KeyDown(name string) error {
	c, err := KeyCode(name)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.emit(evKey, c, 1)
}

// KeyUp releases a single key.
func (d *Device) KeyUp(name string) error {
	c, err := KeyCode(name)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.emit(evKey, c, 0)
}

// TypeText types text into the focused window. Newlines become Return
// presses, everything else is typed verbatim, including unicode. It uses a
// virtual keyboard on the running compositor. wtype takes over only if that
// is unavailable and nothing has been typed yet.
func TypeText(ctx context.Context, text string) error {
	err := keyboard.typeText(ctx, text)
	if !errors.Is(err, errNoKeyboard) {
		return err
	}
	if fallback := typeWithWtype(ctx, text); fallback != nil {
		return fmt.Errorf("%w (%w)", fallback, err)
	}
	return nil
}

func typeWithWtype(ctx context.Context, text string) error {
	for _, a := range wtypeArgs(text) {
		if len(a) == 0 {
			continue
		}
		cmd := exec.CommandContext(ctx, "wtype", a...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("input: wtype: %w: %s", err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// wtypeArgs builds one or more wtype argument lists. A text segment that
// starts with "-" cannot share an invocation with others (wtype would read it
// as an option), so it gets its own "wtype -- seg".
func wtypeArgs(text string) [][]string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	if text == "" {
		return nil
	}
	if !strings.Contains(text, "\n") {
		return [][]string{{"--", text}}
	}
	var cmds [][]string
	cur := []string{}
	flush := func() {
		if len(cur) > 0 {
			cmds = append(cmds, cur)
			cur = []string{}
		}
	}
	for i, seg := range strings.Split(text, "\n") {
		if i > 0 {
			cur = append(cur, "-k", "Return")
		}
		if seg == "" {
			continue
		}
		if strings.HasPrefix(seg, "-") {
			flush()
			cmds = append(cmds, []string{"--", seg})
			continue
		}
		cur = append(cur, seg)
	}
	flush()
	return cmds
}

func sizeofSetup(s uinputSetup) uintptr { return unsafe.Sizeof(s) }
func sizeofEvent(e inputEvent) uintptr  { return unsafe.Sizeof(e) }
