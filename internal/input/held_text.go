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
	"time"

	"golang.org/x/sys/unix"
)

// TypeText installs a short-lived virtual keyboard keymap as wtype does,
// but never presses a virtual key. Only the compositor sends events, with
// an explicit empty modifier mask. This avoids both hotkey leakage and
// layout assumptions, without copying dictated text to the clipboard.
func (h Held) TypeText(ctx context.Context, text string) error {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	runes := []rune(text)
	for len(runes) > 0 {
		n := min(len(runes), len(textCodes))
		keymap, dispatch := textBatch(runes[:n])
		if err := withKeymap(ctx, keymap, func() error { return h.Client.Eval(dispatch) }); err != nil {
			return fmt.Errorf("input: type with held shortcut: %w", err)
		}
		runes = runes[n:]
	}
	return nil
}

// Keep physical modifiers, function keys and media keys out of the map.
var textCodes = [...]int{
	10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21,
	24, 25, 26, 27, 28, 29, 30, 31, 32, 33, 34, 35,
	38, 39, 40, 41, 42, 43, 44, 45, 46, 47, 48, 49,
	51, 52, 53, 54, 55, 56, 57, 58, 59, 60, 61,
}

func textBatch(chars []rune) (string, string) {
	var codes, syms, events strings.Builder
	for i, r := range chars {
		code := textCodes[i]
		symbol := fmt.Sprintf("U%04X", r)
		switch r {
		case '\n':
			symbol = "Return"
		case '\t':
			symbol = "Tab"
		}
		fmt.Fprintf(&codes, "<T%d>=%d; ", i, code)
		fmt.Fprintf(&syms, "key <T%d> { [ %s ] }; ", i, symbol)
		fmt.Fprintf(&events, "%d,", code)
	}
	// Only integers and fixed keywords reach Lua and XKB.
	keymap := `xkb_keymap {
xkb_keycodes "omadive" { minimum=8; maximum=255; ` + codes.String() + `};
xkb_types "omadive" { type "ONE_LEVEL" { modifiers=none; level_name[Level1]="base"; }; };
xkb_compatibility "omadive" {};
xkb_symbols "omadive" { ` + syms.String() + `};
};` + "\x00"
	dispatch := `for _,c in ipairs({` + events.String() + `}) do hl.dispatch(hl.dsp.send_shortcut({mods="",key="code:"..c})) end`
	return keymap, dispatch
}

// A private zwp_virtual_keyboard_v1 connection for one text batch. Sync
// on both sides of dispatch so the map is active before the first character
// and the normal layout is restored before the next shortcut (e.g. Return).
func withKeymap(ctx context.Context, keymap string, dispatch func() error) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	path := os.Getenv("WAYLAND_DISPLAY")
	if path == "" {
		return errors.New("WAYLAND_DISPLAY is unset")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), path)
	}
	dialer := net.Dialer{Timeout: time.Second}
	c, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	vk := virtualKeyboard{keyboardSocket: c.(*net.UnixConn), reader: bufio.NewReader(c), lastID: wlRegistry}
	return vk.typeBatch(ctx, keymap, dispatch)
}

const (
	wlDisplay  = 1
	wlRegistry = 2
)

type keyboardSocket interface {
	io.Writer
	WriteMsgUnix([]byte, []byte, *net.UnixAddr) (int, int, error)
}

type virtualKeyboard struct {
	keyboardSocket
	reader                          *bufio.Reader
	lastID, seat, manager, keyboard uint32
}

func (k *virtualKeyboard) newID() uint32 {
	k.lastID++
	return k.lastID
}

func (k *virtualKeyboard) typeBatch(ctx context.Context, keymap string, dispatch func() error) error {
	if err := k.install(keymap); err != nil {
		return err
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := dispatch(); err != nil {
		return err
	}
	if _, err := k.Write(keyboardRequest(k.keyboard, 3)); err != nil { // destroy
		return err
	}
	return k.sync()
}

func keyboardRequest(object, opcode uint32, args ...uint32) []byte {
	wire := binary.NativeEndian
	header := uint32((2+len(args))*4)<<16 | opcode
	data := wire.AppendUint32(nil, object)
	data = wire.AppendUint32(data, header)
	for _, v := range args {
		data = wire.AppendUint32(data, v)
	}
	return data
}

// Bind the first seat and keyboard manager in announcement order. Wayland
// allocates object IDs sequentially even when globals appear in reverse.
func (k *virtualKeyboard) bind(args []byte) error {
	wire := binary.NativeEndian
	if len(args) < 12 {
		return errors.New("invalid Wayland global")
	}
	n := int(wire.Uint32(args[4:]))
	if n < 1 || n > len(args)-12 {
		return errors.New("invalid Wayland interface length")
	}
	var target *uint32
	switch string(args[8 : 8+n-1]) {
	case "wl_seat":
		target = &k.seat
	case "zwp_virtual_keyboard_manager_v1":
		target = &k.manager
	default:
		return nil
	}
	if *target != 0 {
		return nil
	}
	*target = k.newID()
	// wl_registry.bind copies name/interface, then version and id.
	wire.PutUint32(args[len(args)-4:], 1)
	msg := append(keyboardRequest(wlRegistry, 0), args...)
	msg = wire.AppendUint32(msg, *target)
	wire.PutUint32(msg[4:], uint32(len(msg))<<16)
	_, err := k.Write(msg)
	return err
}

func (k *virtualKeyboard) sync() error {
	callback := k.newID()
	if _, err := k.Write(keyboardRequest(wlDisplay, 0, callback)); err != nil {
		return err
	}
	wire := binary.NativeEndian
	for {
		var header [8]byte
		if _, err := io.ReadFull(k.reader, header[:]); err != nil {
			return err
		}
		object, word := wire.Uint32(header[:]), wire.Uint32(header[4:])
		size, opcode := int(word>>16), word&0xffff
		if size < 8 || size%4 != 0 {
			return errors.New("invalid Wayland message")
		}
		args := make([]byte, size-8)
		if _, err := io.ReadFull(k.reader, args); err != nil {
			return err
		}
		if object == callback {
			return nil
		}
		if object == wlDisplay && opcode == 0 {
			return errors.New("Wayland virtual keyboard rejected")
		}
		if object == wlRegistry && opcode == 0 {
			if err := k.bind(args); err != nil {
				return err
			}
		}
	}
}

func (k *virtualKeyboard) install(keymap string) error {
	if _, err := k.Write(keyboardRequest(wlDisplay, 1, wlRegistry)); err != nil {
		return err
	} // get_registry
	if err := k.sync(); err != nil {
		return err
	}
	if k.seat == 0 || k.manager == 0 {
		return errors.New("compositor has no virtual keyboard protocol")
	}
	k.keyboard = k.newID()
	if _, err := k.Write(keyboardRequest(k.manager, 0, k.seat, k.keyboard)); err != nil {
		return err
	}
	fd, err := unix.MemfdCreate("omadive-keymap", unix.MFD_CLOEXEC)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if n, err := unix.Write(fd, []byte(keymap)); err != nil {
		return err
	} else if n != len(keymap) {
		return io.ErrShortWrite
	}
	if _, err := unix.Seek(fd, 0, io.SeekStart); err != nil {
		return err
	}
	msg := keyboardRequest(k.keyboard, 0, 1, uint32(len(keymap))) // keymap(XKB_V1, fd, size)
	if n, _, err := k.WriteMsgUnix(msg, unix.UnixRights(fd), nil); err != nil {
		return err
	} else if n != len(msg) {
		return io.ErrShortWrite
	}
	return k.sync()
}
