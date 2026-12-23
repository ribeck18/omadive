package input

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestKeymapCompiles(t *testing.T) {
	if _, err := exec.LookPath("xkbcli"); err != nil {
		t.Skip("xkbcli not installed")
	}
	cmd := exec.Command("xkbcli", "compile-keymap", "--keymap")
	cmd.Stdin = strings.NewReader(keymapText([]rune(commonExtras + "😀")))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "U1F600") && !strings.Contains(string(out), "0x101f600") {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestSpanFitsOneKeymap(t *testing.T) {
	var many []rune
	for r := rune(0x4e00); len(many) < 2*(maxExtras+5); r++ {
		many = append(many, r, 'a')
	}
	n, extras := span(many)
	if n != 2*maxExtras || len(extras) != maxExtras || maxExtras != 2*len(extraKeys) {
		t.Fatal(n, len(extras))
	}
	seen := make(map[stroke]bool)
	for _, s := range extraStrokes(extras) {
		if seen[s] {
			t.Fatal("two characters share a key")
		}
		seen[s] = true
	}
}

func TestTypeableDropsControls(t *testing.T) {
	if got := string(typeable("a\x1b\b\x7f\u0085\r\nb\rc\td\xff")); got != "a\nb\nc\td" {
		t.Fatalf("%q", got)
	}
}

// A compositor that only knows the virtual keyboard. It decodes the keys
// with the same tables, which TestKeymapCompiles and the typing benchmark
// check against real ones.
type fakeCompositor struct {
	t       *testing.T
	typed   chan rune
	keymaps chan struct{}
	limit   int // hang up after this many characters, zero for never
	lacking bool
}

func (f *fakeCompositor) listen() {
	dir := f.t.TempDir()
	l, err := net.Listen("unix", filepath.Join(dir, "wl"))
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { l.Close() })
	f.t.Setenv("WAYLAND_DISPLAY", filepath.Join(dir, "wl"))
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go f.serve(c.(*net.UnixConn))
		}
	}()
}

func (f *fakeCompositor) serve(c *net.UnixConn) {
	defer c.Close()
	event := func(obj, op uint32, body []byte) {
		msg := binary.NativeEndian.AppendUint32(nil, obj)
		msg = binary.NativeEndian.AppendUint32(msg, uint32(8+len(body))<<16|op)
		c.Write(append(msg, body...))
	}
	str := func(name uint32, s string) []byte {
		b := binary.NativeEndian.AppendUint32(nil, name)
		b = binary.NativeEndian.AppendUint32(b, uint32(len(s)+1))
		b = append(b, s...)
		b = append(b, make([]byte, 4-len(s)%4)...)
		return binary.NativeEndian.AppendUint32(b, 1)
	}
	var manager, device uint32
	keys := make(map[stroke]rune)
	var mods uint32
	var pending []byte
	var count int
	oob, data := make([]byte, 256), make([]byte, 64<<10)
	for {
		n, oobn, _, _, err := c.ReadMsgUnix(data, oob)
		if err != nil || n == 0 {
			return
		}
		pending = append(pending, data[:n]...)
		var fds []int
		if oobn > 0 {
			msgs, _ := unix.ParseSocketControlMessage(oob[:oobn])
			for _, m := range msgs {
				got, _ := unix.ParseUnixRights(&m)
				fds = append(fds, got...)
			}
		}
		for len(pending) >= 8 {
			obj, word := binary.NativeEndian.Uint32(pending), binary.NativeEndian.Uint32(pending[4:])
			size := int(word >> 16)
			if len(pending) < size {
				break
			}
			args := pending[8:size]
			last := func() uint32 { return binary.NativeEndian.Uint32(args[len(args)-4:]) }
			switch op := word & 0xffff; {
			case obj == wlDisplay && op == 1:
				event(last(), 0, str(1, "wl_seat"))
				if !f.lacking {
					event(last(), 0, str(2, "zwp_virtual_keyboard_manager_v1"))
				}
			case obj == wlDisplay && op == 0:
				event(last(), 0, make([]byte, 4))
				event(wlDisplay, 1, args)
			case obj == wlRegistry:
				if binary.NativeEndian.Uint32(args) == 2 {
					manager = last()
				}
			case obj == manager && manager != 0:
				device = last()
			case obj == device && op == 0:
				file := os.NewFile(uintptr(fds[0]), "keymap")
				text, _ := io.ReadAll(io.NewSectionReader(file, 0, int64(last())))
				file.Close()
				fds = fds[1:]
				clear(keys)
				keys[stroke{28, 0}], keys[stroke{15, 0}], keys[stroke{57, 0}] = '\n', '\t', ' '
				for _, line := range strings.Split(string(text), "\n") {
					var code uint32
					if n, _ := fmt.Sscanf(line, "key <K%d>", &code); n != 1 {
						continue
					}
					_, list, _ := strings.Cut(line, "[ ")
					list, _, _ = strings.Cut(list, " ]")
					for i, sym := range strings.Split(list, ", ") {
						var r rune
						if n, _ := fmt.Sscanf(sym, "U%X", &r); n == 1 {
							keys[stroke{code, []uint32{0, modShift, modAltGr, modAltGr | modShift}[i]}] = r
						}
					}
				}
				f.keymaps <- struct{}{}
			case obj == device && op == 2:
				mods = binary.NativeEndian.Uint32(args)
			case obj == device && op == 1 && last() == 1:
				if f.limit > 0 && count == f.limit {
					return
				}
				count++
				f.typed <- keys[stroke{binary.NativeEndian.Uint32(args[4:]), mods}]
			}
			pending = pending[size:]
		}
	}
}

func newFakeCompositor(t *testing.T) *fakeCompositor {
	f := &fakeCompositor{t: t, typed: make(chan rune, 1<<16), keymaps: make(chan struct{}, 64)}
	t.Setenv("PATH", t.TempDir()) // a fallback to wtype must fail
	return f
}

func (f *fakeCompositor) text() string {
	var b strings.Builder
	for len(f.typed) > 0 {
		b.WriteRune(<-f.typed)
	}
	return b.String()
}

func TestVirtualKeyboardReusesItsKeymap(t *testing.T) {
	f := newFakeCompositor(t)
	f.listen()
	var k virtualKeyboard
	defer k.close()
	want := "Hello, World! “Quoted” — ~`|\\ {x}\n\tnaïve?"
	for range 3 {
		if err := k.typeText(t.Context(), want); err != nil {
			t.Fatal(err)
		}
		if got := f.text(); got != want {
			t.Fatalf("typed %q", got)
		}
	}
	// One at startup and one for ï.
	if n := len(f.keymaps); n != 2 {
		t.Fatalf("%d keymaps", n)
	}
	var many strings.Builder
	for r := rune(0x4e00); r < 0x4e00+200; r++ {
		many.WriteRune(r)
	}
	if err := k.typeText(t.Context(), many.String()); err != nil || f.text() != many.String() {
		t.Fatal("wrong characters across keymap changes", err)
	}
}

func TestVirtualKeyboardCancelStopsBetweenBatches(t *testing.T) {
	f := newFakeCompositor(t)
	f.listen()
	k := virtualKeyboard{pace: time.Millisecond}
	defer k.close()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	begin := time.Now()
	err := k.typeText(ctx, strings.Repeat("Long text ", 500))
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(begin) > time.Second {
		t.Fatal(err, time.Since(begin))
	}
	if n := len(f.text()); n == 0 || n > 200 {
		t.Fatalf("%d characters typed", n)
	}
	if err := k.typeText(t.Context(), "ok"); err != nil || f.text() != "ok" {
		t.Fatal("unusable after a cancellation", err)
	}
}

func TestVirtualKeyboardNeverRetypes(t *testing.T) {
	f := newFakeCompositor(t)
	f.limit = 20
	f.listen()
	var k virtualKeyboard
	defer k.close()
	err := k.typeText(t.Context(), strings.Repeat("abcdefghij", 5))
	if err == nil || errors.Is(err, errNoKeyboard) {
		t.Fatal("a partial write must not fall back:", err)
	}
	if got := f.text(); got != "abcdefghijabcdefghij" {
		t.Fatal(got)
	}
	// The next call reconnects.
	if err := k.typeText(t.Context(), "again"); err != nil || f.text() != "again" {
		t.Fatal(err)
	}
}

func TestVirtualKeyboardUnavailable(t *testing.T) {
	f := newFakeCompositor(t)
	f.lacking = true
	f.listen()
	var k virtualKeyboard
	if err := k.typeText(t.Context(), "x"); !errors.Is(err, errNoKeyboard) {
		t.Fatal(err)
	}
}
