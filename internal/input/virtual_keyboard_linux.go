package input

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// errNoKeyboard means nothing was typed, so another method can be tried.
var errNoKeyboard = errors.New("input: virtual keyboard unavailable")

const (
	// The compositor confirms each batch before the next one starts. That
	// also bounds how much is typed after a cancellation.
	typeBatch = 8
	// Chromium and foot lose nothing even without a pause (see the typing
	// test in tools/waylandbench). But Chromium takes about 0.22 ms per
	// character, and whatever it still has queued can't be stopped anymore.
	typePace = 250 * time.Microsecond
	// Let the focused client take in its queued keys before their meaning
	// changes, and the new keymap before the first key that needs it.
	keymapPause = 25 * time.Millisecond

	wlTimeout = 2 * time.Second
)

// Characters on a US keyboard keep their usual keys. Pages see ordinary key
// codes, and Hyprland, which looks up shortcuts by code in the user's own
// layout, sees the same thing as real typing.
var usKeys = []struct {
	first uint32 // evdev code of the first character
	plain string
	shift string
}{
	{2, "1234567890-=", "!@#$%^&*()_+"},
	{16, "qwertyuiop[]", "QWERTYUIOP{}"},
	{30, "asdfghjkl;'`", "ASDFGHJKL:\"~"},
	{43, `\zxcvbnm,./`, "|ZXCVBNM<>?"},
	{57, " ", " "},
}

// Everything else goes on the AltGr levels of the same keys, like accents on
// a European keyboard. Spare key codes won't do. Chromium ignores those it
// has no name for, and others could set off a media shortcut.
var extraKeys = func() []uint32 {
	var codes []uint32
	for _, row := range usKeys[:len(usKeys)-1] { // not the space bar
		for i := range row.plain {
			codes = append(codes, row.first+uint32(i))
		}
	}
	return codes
}()

// Modifier masks of the generated keymap.
const (
	modShift = 1 << 0
	modAltGr = 1 << 7 // Mod5
)

// Punctuation that models like to write, available without a keymap change.
const commonExtras = "’‘“”—–…•éèàçüöäñ°£€×→"

type stroke struct{ code, mods uint32 }

var usStrokes = func() map[rune]stroke {
	m := map[rune]stroke{'\n': {28, 0}, '\t': {15, 0}}
	for _, row := range usKeys {
		for i, r := range row.plain {
			m[r] = stroke{row.first + uint32(i), 0}
		}
		for i, r := range row.shift {
			if r != ' ' {
				m[r] = stroke{row.first + uint32(i), modShift}
			}
		}
	}
	return m
}()

const maxExtras = 2 * 47 // two AltGr levels on each of extraKeys

// extraStrokes assigns up to maxExtras characters, plain AltGr first.
func extraStrokes(extras []rune) map[rune]stroke {
	m := make(map[rune]stroke, len(extras))
	for i, r := range extras {
		s := stroke{extraKeys[i%len(extraKeys)], modAltGr}
		if i >= len(extraKeys) {
			s.mods |= modShift
		}
		m[r] = s
	}
	return m
}

func keymapText(extras []rune) string {
	levels := make(map[stroke]rune)
	for r, s := range usStrokes {
		levels[s] = r
	}
	for r, s := range extraStrokes(extras) {
		levels[s] = r
	}
	var codes, keys strings.Builder
	for _, code := range extraKeys {
		fmt.Fprintf(&codes, "<K%d> = %d;\n", code, code+8)
		fmt.Fprintf(&keys, "key <K%d> { type = \"FOUR_LEVEL\", [ ", code)
		for i, mods := range []uint32{0, modShift, modAltGr, modAltGr | modShift} {
			if i > 0 {
				keys.WriteString(", ")
			}
			if r, ok := levels[stroke{code, mods}]; ok {
				fmt.Fprintf(&keys, "U%04X", r)
			} else {
				keys.WriteString("NoSymbol")
			}
		}
		keys.WriteString(" ] };\n")
	}
	return `xkb_keymap {
xkb_keycodes "omadive" { minimum = 8; maximum = 255;
<TAB> = 23; <RET> = 36; <SPC> = 65; <LFSH> = 50; <RALT> = 108;
` + codes.String() + `};
xkb_types "omadive" { include "complete" };
xkb_compatibility "omadive" { include "complete" };
xkb_symbols "omadive" {
key <TAB> { [ Tab ] };
key <RET> { [ Return ] };
key <SPC> { [ space ] };
key <LFSH> { [ Shift_L ] };
key <RALT> { [ ISO_Level3_Shift ] };
modifier_map Shift { <LFSH> };
modifier_map Mod5 { <RALT> };
` + keys.String() + `};
};
`
}

// typeable drops control characters. Escape or backspace in a text would act
// on the application instead of appearing in it.
func typeable(text string) []rune {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	out := make([]rune, 0, len(text))
	for _, r := range text {
		if r == '\n' || r == '\t' || r >= ' ' && r != 0xfffd && (r < 0x7f || r > 0x9f) {
			out = append(out, r)
		}
	}
	return out
}

// virtualKeyboard is a private Wayland connection for one
// zwp_virtual_keyboard_v1. It stays open, so typing needs neither a process
// nor a keymap upload each time.
// https://wayland.app/protocols/virtual-keyboard-unstable-v1
type virtualKeyboard struct {
	mu      sync.Mutex
	conn    *net.UnixConn
	path    string
	reader  *bufio.Reader
	id      uint32
	free    []uint32
	device  uint32
	extras  []rune
	strokes map[rune]stroke
	start   time.Time
	pace    time.Duration
}

const (
	wlDisplay  = 1
	wlRegistry = 2
)

var keyboard = virtualKeyboard{pace: typePace}

func displayPath() (string, error) {
	path := os.Getenv("WAYLAND_DISPLAY")
	if path == "" {
		return "", errors.New("WAYLAND_DISPLAY is unset")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), path)
	}
	return path, nil
}

func wlRequest(buf []byte, obj, opcode uint32, args ...uint32) []byte {
	buf = binary.NativeEndian.AppendUint32(buf, obj)
	buf = binary.NativeEndian.AppendUint32(buf, uint32(8+4*len(args))<<16|opcode)
	for _, a := range args {
		buf = binary.NativeEndian.AppendUint32(buf, a)
	}
	return buf
}

func (k *virtualKeyboard) close() {
	if k.conn != nil {
		k.conn.Close() // the compositor destroys the keyboard with its client
		k.conn = nil
	}
}

func (k *virtualKeyboard) readEvent() (obj, op uint32, args []byte, err error) {
	var header [8]byte
	if _, err = io.ReadFull(k.reader, header[:]); err != nil {
		return
	}
	obj = binary.NativeEndian.Uint32(header[:])
	word := binary.NativeEndian.Uint32(header[4:])
	size := int(word >> 16)
	if size < 8 || size%4 != 0 {
		return 0, 0, nil, errors.New("bad Wayland message size")
	}
	op, args = word&0xffff, make([]byte, size-8)
	if _, err = io.ReadFull(k.reader, args); err != nil {
		return
	}
	if obj == wlDisplay && len(args) >= 4 {
		switch op {
		case 0:
			return 0, 0, nil, errors.New("Wayland protocol error from the virtual keyboard")
		case 1:
			k.free = append(k.free, binary.NativeEndian.Uint32(args))
		}
	}
	return
}

func (k *virtualKeyboard) newID() uint32 {
	if n := len(k.free); n > 0 {
		id := k.free[n-1]
		k.free = k.free[:n-1]
		return id
	}
	k.id++
	return k.id
}

// flush sends requests and waits until the compositor has processed them.
func (k *virtualKeyboard) flush(buf []byte, event func(obj, op uint32, args []byte) error) error {
	done := k.newID()
	if err := k.conn.SetDeadline(time.Now().Add(wlTimeout)); err != nil {
		return err
	}
	if _, err := k.conn.Write(wlRequest(buf, wlDisplay, 0, done)); err != nil { // sync
		return err
	}
	for {
		obj, op, args, err := k.readEvent()
		if err != nil {
			return err
		}
		if obj == done {
			return nil
		}
		if event != nil {
			if err := event(obj, op, args); err != nil {
				return err
			}
		}
	}
}

func (k *virtualKeyboard) connect(ctx context.Context) error {
	path, err := displayPath()
	if err != nil {
		k.close()
		return err
	}
	if k.conn != nil {
		if k.path == path && k.flush(nil, nil) == nil {
			return nil
		}
		k.close() // the compositor restarted or dropped us
	}
	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	k.conn, k.path, k.reader = conn.(*net.UnixConn), path, bufio.NewReader(conn)
	k.id, k.free, k.extras, k.strokes, k.start = wlRegistry, nil, nil, nil, time.Now()
	if err := k.bind(); err != nil {
		k.close()
		return err
	}
	return nil
}

func (k *virtualKeyboard) bind() error {
	var seat, manager uint32
	var binds []byte
	err := k.flush(wlRequest(nil, wlDisplay, 1, wlRegistry), func(obj, op uint32, args []byte) error {
		if obj != wlRegistry || op != 0 || len(args) < 12 { // global
			return nil
		}
		n := int(binary.NativeEndian.Uint32(args[4:]))
		if n < 1 || n > len(args)-12 {
			return nil
		}
		var target *uint32
		switch string(args[8 : 7+n]) {
		case "wl_seat":
			target = &seat
		case "zwp_virtual_keyboard_manager_v1":
			target = &manager
		}
		if target == nil || *target != 0 {
			return nil
		}
		*target = k.newID()
		// bind takes the global's name, interface and version, then the ID.
		words := make([]uint32, len(args)/4, len(args)/4+1)
		for i := range words {
			words[i] = binary.NativeEndian.Uint32(args[4*i:])
		}
		words[len(words)-1] = 1
		binds = wlRequest(binds, wlRegistry, 0, append(words, *target)...)
		return nil
	})
	if err != nil {
		return err
	}
	if seat == 0 || manager == 0 {
		return errors.New("compositor lacks zwp_virtual_keyboard_v1")
	}
	k.device = k.newID()
	if err := k.flush(wlRequest(binds, manager, 0, seat, k.device), nil); err != nil {
		return err
	}
	return k.useKeymap([]rune(commonExtras))
}

func (k *virtualKeyboard) useKeymap(extras []rune) error {
	text := append([]byte(keymapText(extras)), 0)
	fd, err := unix.MemfdCreate("omadive-keymap", unix.MFD_CLOEXEC)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), "omadive-keymap")
	defer f.Close()
	if _, err := f.Write(text); err != nil {
		return err
	}
	if err := k.conn.SetDeadline(time.Now().Add(wlTimeout)); err != nil {
		return err
	}
	msg := wlRequest(nil, k.device, 0, 1, uint32(len(text))) // XKB text v1
	if n, _, err := k.conn.WriteMsgUnix(msg, unix.UnixRights(fd), nil); err != nil {
		return err
	} else if n != len(msg) {
		return io.ErrShortWrite
	}
	if err := k.flush(nil, nil); err != nil {
		return err
	}
	k.extras, k.strokes = extras, extraStrokes(extras)
	return nil
}

func (k *virtualKeyboard) stroke(r rune) (stroke, bool) {
	if s, ok := usStrokes[r]; ok {
		return s, true
	}
	s, ok := k.strokes[r]
	return s, ok
}

// span returns how much of the text one keymap can type, and the extra
// characters that part needs.
func span(text []rune) (int, []rune) {
	var extras []rune
	seen := make(map[rune]bool)
	for i, r := range text {
		if _, ok := usStrokes[r]; ok || seen[r] {
			continue
		}
		if len(extras) == maxExtras {
			return i, extras
		}
		seen[r] = true
		extras = append(extras, r)
	}
	return len(text), extras
}

// typeText reports errNoKeyboard only if no key was sent.
func (k *virtualKeyboard) typeText(ctx context.Context, text string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	runes := typeable(text)
	if len(runes) == 0 {
		return nil
	}
	if err := k.connect(ctx); err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return fmt.Errorf("%w: %w", errNoKeyboard, err)
	}
	next := time.Now()
	for sent := 0; sent < len(runes); {
		if err := waitUntil(ctx, next); err != nil {
			return err
		}
		if _, ok := k.stroke(runes[sent]); !ok {
			_, extras := span(runes[sent:])
			if err := k.changeKeymap(ctx, extras, sent > 0); err != nil {
				if sent == 0 && ctx.Err() == nil {
					return fmt.Errorf("%w: %w", errNoKeyboard, err)
				}
				return err
			}
			next = time.Now()
		}
		var buf []byte
		var mods uint32
		n := 0
		for ; n < typeBatch && sent+n < len(runes); n++ {
			s, ok := k.stroke(runes[sent+n])
			if !ok {
				break
			}
			if s.mods != mods {
				mods = s.mods
				buf = wlRequest(buf, k.device, 2, mods, 0, 0, 0)
			}
			at := uint32(time.Since(k.start).Milliseconds())
			buf = wlRequest(buf, k.device, 1, at, s.code, 1)
			buf = wlRequest(buf, k.device, 1, at, s.code, 0)
		}
		// Every batch releases what it pressed, so it is safe to stop
		// between any two of them.
		if mods != 0 {
			buf = wlRequest(buf, k.device, 2, 0, 0, 0, 0)
		}
		if err := k.flush(buf, nil); err != nil {
			k.close()
			return fmt.Errorf("input: typing stopped after about %d of %d characters: %w", sent, len(runes), err)
		}
		sent += n
		next = next.Add(time.Duration(n) * k.pace)
		if now := time.Now(); next.Before(now) {
			next = now
		}
	}
	return waitUntil(ctx, next)
}

func (k *virtualKeyboard) changeKeymap(ctx context.Context, extras []rune, typed bool) error {
	// Keep what is already mapped while there is room.
	for _, r := range k.extras {
		if len(extras) < maxExtras && !strings.ContainsRune(string(extras), r) {
			extras = append(extras, r)
		}
	}
	if typed {
		if err := waitUntil(ctx, time.Now().Add(keymapPause)); err != nil {
			return err
		}
	}
	if err := k.useKeymap(extras); err != nil {
		k.close()
		return err
	}
	return waitUntil(ctx, time.Now().Add(keymapPause))
}

func waitUntil(ctx context.Context, t time.Time) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	d := time.Until(t)
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}
