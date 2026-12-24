package ipc

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestAnnotationEventWireFormat(t *testing.T) {
	// Zero and negative global logical coordinates must serialize explicitly
	// so QML never sees undefined coordinates.
	ev := Event{
		Type: "annotation",
		Annotation: &Annotation{
			ID:      "ann-1",
			Monitor: "DP-1",
			Shape:   "box",
			X:       0,
			Y:       -1440,
			EndX:    -1,
			EndY:    0,
			Ms:      6000,
		},
	}
	data, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if raw["type"] != "annotation" {
		t.Fatalf("type = %v", raw["type"])
	}
	ann, ok := raw["annotation"].(map[string]any)
	if !ok {
		t.Fatalf("missing annotation object: %s", data)
	}
	if ann["id"] != "ann-1" || ann["monitor"] != "DP-1" || ann["shape"] != "box" ||
		ann["x"] != float64(0) || ann["y"] != float64(-1440) ||
		ann["end_x"] != float64(-1) || ann["end_y"] != float64(0) ||
		ann["ms"] != float64(6000) {
		t.Fatalf("unexpected annotation wire format: %s", data)
	}

	var decoded Event
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Annotation == nil || *decoded.Annotation != *ev.Annotation {
		t.Fatalf("round-trip mismatch: %+v vs %+v", decoded.Annotation, ev.Annotation)
	}
}

func TestSubscriberDisconnectHookAndServerClose(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "c.sock")
	t.Setenv("OMADIVE_SOCKET", sock)
	srv, err := Listen(sock, func(Request) Reply { return Reply{OK: true} }, func() Status { return Status{State: "idle"} })
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	disconnected := make(chan int, 4)
	srv.OnDisconnect(func(remaining int) {
		disconnected <- remaining
	})

	sub1Ready := make(chan struct{})
	sub1Ctx, sub1Cancel := context.WithCancel(t.Context())
	sub1Done := make(chan error, 1)
	go func() {
		once := false
		sub1Done <- Subscribe(sub1Ctx, func(Event) {
			if !once {
				once = true
				close(sub1Ready)
			}
		})
	}()
	<-sub1Ready

	sub2Ready := make(chan struct{})
	sub2Done := make(chan error, 1)
	go func() {
		once := false
		sub2Done <- SubscribeAnnotations(t.Context(), func(Event) {
			if !once {
				once = true
				close(sub2Ready)
			}
		})
	}()
	<-sub2Ready

	if got := srv.Subscribers(); got != 2 {
		t.Fatalf("subscribers = %d, want 2", got)
	}
	if got := srv.AnnotationSubscribers(); got != 1 {
		t.Fatalf("annotation subscribers = %d, want 1", got)
	}

	// Disconnect first subscriber: 1 remains.
	sub1Cancel()
	<-sub1Done
	select {
	case rem := <-disconnected:
		if rem != 1 {
			t.Fatalf("remaining = %d, want 1", rem)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first disconnect hook")
	}

	// Closing the server disconnects the remaining subscriber promptly.
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sub2Done:
	case <-time.After(2 * time.Second):
		t.Fatal("subscriber did not exit on server Close")
	}
	select {
	case rem := <-disconnected:
		if rem != 0 {
			t.Fatalf("remaining = %d, want 0", rem)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for final disconnect hook")
	}
}

func TestLateSubscribeAfterCloseRejected(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "c.sock")
	srv, err := Listen(sock, func(Request) Reply { return Reply{OK: true} }, func() Status { return Status{State: "idle"} })
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	conn, err := net.DialTimeout("unix", sock, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Send subscribe JSON without terminating newline so serve() is mid-read.
	if _, err := io.WriteString(conn, `{"v":1,"cmd":"subscribe","annotations":true}`); err != nil {
		t.Fatal(err)
	}
	// Close the server while the accepted connection is still reading its line.
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	// Now finish the line; server must reject registration and close conn.
	_, _ = io.WriteString(conn, "\n")
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	reply, _ := io.ReadAll(conn)
	if len(reply) != 0 {
		t.Fatalf("late subscriber after Close received reply %q", reply)
	}
	if got := srv.Subscribers(); got != 0 {
		t.Fatalf("subscribers = %d after Close, want 0", got)
	}
	if got := srv.AnnotationSubscribers(); got != 0 {
		t.Fatalf("annotation subscribers = %d after Close, want 0", got)
	}
}
