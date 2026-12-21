package screen

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestWaylandPresentationTime(t *testing.T) {
	var ts unix.Timespec
	before := time.Now()
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		t.Fatal(err)
	}
	sec := uint64(ts.Sec)
	args := request(42, 2, uint32(sec>>32), uint32(sec), uint32(ts.Nsec))[8:]
	got := presentationTime(args)
	if got.Before(before.Add(-time.Millisecond)) || got.After(time.Now()) {
		t.Fatalf("presentation time %v outside local bounds", got)
	}
	if !presentationTime(args[:4]).IsZero() || !presentationTime(make([]byte, 12)).IsZero() {
		t.Fatal("accepted invalid presentation time")
	}
}

// A private fake compositor lets us exercise permission revocation and
// cancellation, including the no-grim policy, without capturing a real screen.
func TestWaylandStop(t *testing.T) {
	for _, mode := range []string{"session-stopped", "frame-stopped", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "wayland")
			l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			t.Setenv("WAYLAND_DISPLAY", path)
			t.Setenv("PATH", t.TempDir()) // grim unavailable
			errs := make(chan error, 2)
			s := NewStream(StreamOptions{FocusedMonitor: fakeMonitor, OnError: func(err error) { errs <- err }})
			defer s.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if err := s.Start(ctx); err != nil {
				t.Fatal(err)
			}
			deadline, _ := ctx.Deadline()
			l.SetDeadline(deadline)
			c, err := l.AcceptUnix()
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.SetDeadline(deadline)
			read := func() []byte {
				t.Helper()
				var header [8]byte
				if _, err := io.ReadFull(c, header[:]); err != nil {
					t.Fatal(err)
				}
				body := make([]byte, int(wire.Uint32(header[4:])>>16)-8)
				if _, err := io.ReadFull(c, body); err != nil {
					t.Fatal(err)
				}
				return body
			}
			write := func(msg []byte) {
				t.Helper()
				wire.PutUint32(msg[4:], uint32(len(msg))<<16|wire.Uint32(msg[4:])&0xffff)
				if _, err := c.Write(msg); err != nil {
					t.Fatal(err)
				}
			}
			str := func(name string) []byte {
				data := make([]byte, 4+((len(name)+4)&^3))
				wire.PutUint32(data, uint32(len(name)+1))
				copy(data[4:], name)
				return data
			}
			registry := wire.Uint32(read())
			sync := wire.Uint32(read())
			names := []string{"wl_output", "wl_shm", "ext_output_image_capture_source_manager_v1", "ext_image_copy_capture_manager_v1"}
			for i, name := range names {
				msg := append(request(registry, 0, uint32(i+1)), str(name)...)
				write(wire.AppendUint32(msg, 4))
			}
			write(request(sync, 0, 0))
			for i := range names {
				bind := read()
				if i == 0 {
					out := wire.Uint32(bind[len(bind)-4:])
					write(append(request(out, 4), str("TEST")...))
				}
			}
			write(request(wire.Uint32(read()), 0, 0)) // output round trip
			read()                                    // create_source
			session := wire.Uint32(read())
			if mode == "session-stopped" {
				write(request(session, 5))
			} else {
				write(request(session, 0, ThumbW, ThumbH))
				write(request(session, 1, 1))
				write(request(session, 4))
				for range 3 {
					read()
				} // create_pool, create_buffer, destroy pool
				frame := wire.Uint32(read())
				for range 3 {
					read()
				} // attach_buffer, damage_buffer, capture
				if mode == "frame-stopped" {
					write(request(frame, 4, 2))
				} else {
					cancel() // while waiting for damage
				}
			}
			if _, open := <-s.Frames(); open {
				t.Fatal("capture continued after stop")
			}
			if mode != "cancel" {
				if len(errs) != 1 || !errors.Is(<-errs, ErrCaptureStopped) {
					t.Fatal("capture stop was not terminal")
				}
			} else if len(errs) != 0 {
				t.Fatal("cancellation raised an error")
			}
		})
	}
}
