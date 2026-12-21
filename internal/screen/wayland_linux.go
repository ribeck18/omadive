package screen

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
	"time"

	"golang.org/x/sys/unix"
)

// A private Wayland connection for ext-image-copy-capture-v1. Only the client
// sends a file descriptor (wl_shm.create_pool). Keeping the protocol subset
// here avoids a generated C binding or an external capture process.
// https://wayland.freedesktop.org/docs/book/Protocol.html
// https://wayland.app/protocols/ext-image-copy-capture-v1
type wayland struct {
	*net.UnixConn
	reader *bufio.Reader
	id     uint32
	free   []uint32

	shm, sourceManager, captureManager, output uint32
	session, buffer                            uint32
	width, height, format                      uint32
	pixels                                     []byte
	presented                                  time.Time
}

const (
	wlDisplay  = 1
	wlRegistry = 2
)

var wire = binary.NativeEndian

func (w *wayland) newID() uint32 {
	if n := len(w.free); n > 0 {
		id := w.free[n-1]
		w.free = w.free[:n-1]
		return id
	}
	w.id++
	return w.id
}

func request(obj, opcode uint32, args ...uint32) []byte {
	msg := make([]byte, 8+4*len(args))
	wire.PutUint32(msg, obj)
	wire.PutUint32(msg[4:], uint32(len(msg))<<16|opcode)
	for i, arg := range args {
		wire.PutUint32(msg[8+i*4:], arg)
	}
	return msg
}

func (w *wayland) send(obj, opcode uint32, args ...uint32) error {
	_, err := w.Write(request(obj, opcode, args...))
	return err
}

type wlEvent struct {
	object, op uint32
	args       []byte
}

func (w *wayland) readEvent() (wlEvent, error) {
	var header [8]byte
	if _, err := io.ReadFull(w.reader, header[:]); err != nil {
		return wlEvent{}, err
	}
	word := wire.Uint32(header[4:])
	size := int(word >> 16)
	if size < 8 || size%4 != 0 {
		return wlEvent{}, errors.New("bad Wayland message size")
	}
	e := wlEvent{wire.Uint32(header[:]), word & 0xffff, make([]byte, size-8)}
	if _, err := io.ReadFull(w.reader, e.args); err != nil {
		return wlEvent{}, err
	}
	if e.object == wlDisplay {
		switch e.op {
		case 0: // error
			if len(e.args) < 8 {
				return wlEvent{}, errors.New("Wayland protocol error")
			}
			return wlEvent{}, fmt.Errorf("Wayland protocol error %d on object %d: %s",
				wire.Uint32(e.args[4:]), wire.Uint32(e.args), wlString(e.args[8:]))
		case 1: // delete_id: only reuse IDs after they have been acknowledged
			if len(e.args) == 4 {
				w.free = append(w.free, wire.Uint32(e.args))
			}
		}
	}
	return e, nil
}

func wlString(data []byte) string {
	if len(data) < 4 {
		return ""
	}
	n := int(wire.Uint32(data))
	if n <= 0 || n > len(data)-4 || data[3+n] != 0 {
		return ""
	}
	return string(data[4 : 3+n])
}

func (w *wayland) bindOutput(name string) error {
	if err := w.send(wlDisplay, 1, wlRegistry); err != nil { // get_registry
		return err
	}
	outputs := make(map[uint32]bool)
	// Round trip once for registry globals, then again for wl_output.name.
	for phase := range 2 {
		done := w.newID()
		if err := w.send(wlDisplay, 0, done); err != nil { // sync
			return err
		}
		for {
			e, err := w.readEvent()
			if err != nil {
				return err
			}
			if e.object == done {
				break
			}
			if outputs[e.object] && e.op == 4 && wlString(e.args) == name {
				w.output = e.object
			}
			if phase != 0 || e.object != wlRegistry || e.op != 0 || len(e.args) < 12 {
				continue
			}
			// wl_registry.bind takes the same name, interface and version
			// as global, followed by the allocated object id.
			var target *uint32
			var outputID uint32
			version := uint32(1)
			switch wlString(e.args[4:]) {
			case "wl_output":
				target, version = &outputID, 4
			case "wl_shm":
				target = &w.shm
			case "ext_output_image_capture_source_manager_v1":
				target = &w.sourceManager
			case "ext_image_copy_capture_manager_v1":
				target = &w.captureManager
			default:
				continue
			}
			v := e.args[len(e.args)-4:]
			if wire.Uint32(v) < version {
				continue
			}
			wire.PutUint32(v, version)
			*target = w.newID()
			if outputID != 0 {
				outputs[outputID] = true
			}
			msg := append(request(wlRegistry, 0), e.args...)
			msg = wire.AppendUint32(msg, *target)
			wire.PutUint32(msg[4:], uint32(len(msg))<<16)
			if _, err := w.Write(msg); err != nil {
				return err
			}
		}
	}
	if w.shm == 0 || w.sourceManager == 0 || w.captureManager == 0 {
		return errors.New("compositor lacks ext-image-copy-capture-v1 with shared memory")
	}
	if w.output == 0 {
		return fmt.Errorf("Wayland output %q unavailable", name)
	}
	return nil
}

func (w *wayland) openSession() error {
	source := w.newID()
	if err := w.send(w.sourceManager, 0, source, w.output); err != nil {
		return err
	}
	w.session = w.newID()
	if err := w.send(w.captureManager, 0, w.session, source, 0); err != nil { // omit pointer
		return err
	}
	var hasFormat bool
	for {
		e, err := w.readEvent()
		if err != nil {
			return err
		}
		if e.object != w.session {
			continue
		}
		switch e.op {
		case 0: // buffer_size
			if len(e.args) != 8 {
				return errors.New("missing capture dimensions")
			}
			w.width, w.height = wire.Uint32(e.args), wire.Uint32(e.args[4:])
		case 1: // shm_format
			if len(e.args) == 4 {
				f := wire.Uint32(e.args)
				if validFormat(f) && (!hasFormat || f <= 1) {
					w.format, hasFormat = f, true
				}
			}
		case 4: // done
			if !hasFormat {
				return errors.New("no compatible wl_shm pixel format")
			}
			return w.makeBuffer()
		case 5: // stopped
			return ErrCaptureStopped
		}
	}
}

func (w *wayland) makeBuffer() error {
	if w.width == 0 || w.height == 0 || uint64(w.width)*uint64(w.height) > 128<<20 {
		return fmt.Errorf("invalid Wayland capture dimensions %dx%d", w.width, w.height)
	}
	size := w.width * w.height * 4
	fd, err := unix.MemfdCreate("omadive-capture", unix.MFD_CLOEXEC)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.Ftruncate(fd, int64(size)); err != nil {
		return err
	}
	w.pixels, err = unix.Mmap(fd, 0, int(size), unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		return err
	}
	pool := w.newID()
	msg := request(w.shm, 0, pool, size)
	if n, _, err := w.WriteMsgUnix(msg, unix.UnixRights(fd), nil); err != nil {
		return err
	} else if n != len(msg) {
		return io.ErrShortWrite
	}
	w.buffer = w.newID()
	if err := w.send(pool, 0, w.buffer, 0, w.width, w.height, w.width*4, w.format); err != nil {
		return err
	}
	return w.send(pool, 1) // pool.destroy leaves wl_buffer valid
}

func (w *wayland) copyFrame(first bool) error {
	w.presented = time.Time{}
	id := w.newID()
	msg := request(w.session, 0, id)               // create_frame
	msg = append(msg, request(id, 1, w.buffer)...) // attach_buffer
	if first {
		// Thereafter the sole wl_buffer already holds all undamaged pixels.
		msg = append(msg, request(id, 2, 0, 0, w.width, w.height)...)
	}
	msg = append(msg, request(id, 3)...) // capture
	if _, err := w.Write(msg); err != nil {
		return err
	}
	for {
		e, err := w.readEvent()
		if err != nil {
			return err
		}
		if e.object == w.session {
			if e.op == 5 {
				return ErrCaptureStopped
			}
			return errors.New("Wayland capture constraints changed")
		}
		if e.object != id {
			continue
		}
		switch e.op {
		case 0: // transform
			if len(e.args) != 4 || wire.Uint32(e.args) != 0 {
				return errors.New("capture requires output transformation")
			}
		case 2: // presentation_time, on the compositor's monotonic clock
			w.presented = presentationTime(e.args)
		case 3: // ready
			return w.send(id, 0) // frame.destroy
		case 4: // failed
			if len(e.args) == 4 && wire.Uint32(e.args) == 2 { // stopped
				return ErrCaptureStopped
			}
			return errors.New("compositor failed to copy frame")
		}
	}
}

// A capture request can predate a click by seconds if the desktop was idle.
// Use when the compositor presented the image to order it against an action.
func presentationTime(args []byte) time.Time {
	var now unix.Timespec
	if len(args) != 12 || unix.ClockGettime(unix.CLOCK_MONOTONIC, &now) != nil {
		return time.Time{}
	}
	sec := uint64(wire.Uint32(args))<<32 | uint64(wire.Uint32(args[4:]))
	ns := wire.Uint32(args[8:])
	if sec > uint64(now.Sec) || ns >= 1e9 || (sec == 0 && ns == 0) {
		return time.Time{}
	}
	age := time.Duration(now.Nano() - int64(sec)*1e9 - int64(ns))
	if age < 0 {
		return time.Time{}
	}
	return time.Now().Add(-age)
}

func captureWayland(ctx context.Context, o *output) error {
	path := os.Getenv("WAYLAND_DISPLAY")
	if path == "" {
		return errors.New("WAYLAND_DISPLAY is unset")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), path)
	}
	begin := time.Now()
	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(ctx, "unix", path)
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	defer conn.Close()
	w := wayland{UnixConn: conn.(*net.UnixConn), reader: bufio.NewReader(conn), id: wlRegistry}
	defer func() {
		if w.pixels != nil {
			unix.Munmap(w.pixels)
		}
	}()
	w.SetDeadline(time.Now().Add(2 * time.Second))
	if err := w.bindOutput(o.mon.Name); err != nil {
		return err
	}
	if err := w.openSession(); err != nil {
		return err
	}
	width, height := int(w.width), int(w.height)
	ow, oh := TargetSize(width, height, o.opts.Options)
	startup := time.Since(begin)
	for first := true; ctx.Err() == nil; first = false {
		started := time.Now()
		if err := w.copyFrame(first); err != nil {
			return err
		}
		if first {
			// Subsequent requests may wait indefinitely for output damage.
			// Closing the connection interrupts a blocked read on cancellation.
			w.SetDeadline(time.Time{})
		}
		ready := time.Now()
		taken := w.presented
		if taken.IsZero() {
			taken = ready
		}
		img := frameImage(ow, oh)
		scalePixels(w.pixels, width, height, w.format, img)
		o.offer(&rawFrame{img: img, Shot: Shot{
			// Waiting for damage is idle time, not frame processing time.
			Width: ow, Height: oh, Monitor: o.mon, StartedAt: taken, TakenAt: taken,
			Timing: Timing{Spawn: startup, Read: ready.Sub(taken), Scale: time.Since(ready), SrcSize: [2]int{width, height}},
		}})
		startup = 0
		o.wait(ctx, started, captureInterval)
	}
	return ctx.Err()
}
