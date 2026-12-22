package input

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

type keyboardRecorder struct {
	bytes.Buffer
	t      *testing.T
	keymap string
}

func (c *keyboardRecorder) WriteMsgUnix(msg, oob []byte, _ *net.UnixAddr) (int, int, error) {
	c.t.Helper()
	control, err := unix.ParseSocketControlMessage(oob)
	if err != nil || len(control) != 1 {
		c.t.Fatalf("missing keymap descriptor: %v", err)
	}
	fds, err := unix.ParseUnixRights(&control[0])
	if err != nil || len(fds) != 1 {
		c.t.Fatalf("invalid keymap descriptor: %v", err)
	}
	data := make([]byte, len(c.keymap)+1)
	n, err := unix.Read(fds[0], data)
	if err != nil || string(data[:n]) != c.keymap {
		c.t.Fatalf("wrong keymap: %v", err)
	}
	written, err := c.Write(msg)
	return written, len(oob), err
}

// Replay Wayland registry announcements and synchronization callbacks
// without access to a compositor, keyboard or clipboard.
func TestHeldKeyboardProtocol(t *testing.T) {
	wire := binary.NativeEndian
	global := func(name string, id uint32) []byte {
		n := len(name) + 1
		msg := keyboardRequest(2, 0, id, uint32(n))
		nameField := make([]byte, (n+3)&^3)
		copy(nameField, name)
		msg = wire.AppendUint32(append(msg, nameField...), 1)
		wire.PutUint32(msg[4:], uint32(len(msg))<<16)
		return msg
	}
	manager := global("zwp_virtual_keyboard_manager_v1", 17)
	seat := global("wl_seat", 18)
	bind := func(msg []byte, id uint32) []byte {
		b := wire.AppendUint32(bytes.Clone(msg), id)
		wire.PutUint32(b[4:], uint32(len(b))<<16)
		return b
	}
	server := bytes.Join([][]byte{
		manager, seat, keyboardRequest(3, 0, 1), keyboardRequest(7, 0, 2), keyboardRequest(8, 0, 3),
	}, nil)
	keymap, _ := textBatch([]rune("A!"))
	client := &keyboardRecorder{t: t, keymap: keymap}
	k := virtualKeyboard{keyboardSocket: client, reader: bufio.NewReader(bytes.NewReader(server)), lastID: wlRegistry}
	ready := bytes.Join([][]byte{
		keyboardRequest(1, 1, 2), // get_registry
		keyboardRequest(1, 0, 3), // sync
		bind(manager, 4), bind(seat, 5),
		keyboardRequest(4, 0, 5, 6), // create_virtual_keyboard
		keyboardRequest(6, 0, 1, uint32(len(keymap))),
		keyboardRequest(1, 0, 7), // sync
	}, nil)
	dispatched := false
	err := k.typeBatch(t.Context(), keymap, func() error {
		if !bytes.Equal(client.Bytes(), ready) {
			t.Fatalf("unexpected setup requests %x", client.Bytes())
		}
		client.Reset()
		dispatched = true
		return nil
	})
	teardown := append(keyboardRequest(6, 3), keyboardRequest(1, 0, 8)...) // destroy + sync
	if err != nil || !dispatched || !bytes.Equal(client.Bytes(), teardown) {
		t.Fatalf("dispatch=%v, teardown=%x, error=%v", dispatched, client.Bytes(), err)
	}
}
