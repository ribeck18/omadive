package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/screen"
)

func floatPtr(v float64) *float64 { return &v }

func TestConfigureDesktopActionsMonitorsAndHypr(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(dir, ".socket.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mu sync.Mutex
	monitors := []hypr.Monitor{
		{ID: 0, Name: "DP-1", Width: 5120, Height: 2880, Scale: 2, X: -2560, Y: 0, Focused: false},
		{ID: 1, Name: "eDP-1", Width: 1920, Height: 1080, Scale: 1, X: 0, Y: 0, Focused: true},
	}
	var cmds []string
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			n, _ := conn.Read(buf)
			cmd := string(buf[:n])
			var reply string
			mu.Lock()
			cmds = append(cmds, cmd)
			switch cmd {
			case "j/monitors":
				b, _ := json.Marshal(monitors)
				reply = string(b)
			case `dispatch hl.dsp.focus({monitor="DP-1"})`:
				for i := range monitors {
					monitors[i].Focused = monitors[i].Name == "DP-1"
				}
				reply = "ok"
			default:
				reply = "ok"
			}
			mu.Unlock()
			_, _ = conn.Write([]byte(reply))
			conn.Close()
		}
	}()

	d := &Daemon{
		hypr:   hypr.NewWithDir(dir),
		server: &ipc.Server{},
		hands:  &agent.Hands{},
	}
	d.configureDesktopActions()
	if d.hands.BeforeHold == nil {
		t.Fatal("BeforeHold hook not configured")
	}

	// configureDesktopActions must not touch Hyprland eagerly.
	mu.Lock()
	eagerCount := len(cmds)
	mu.Unlock()
	if eagerCount != 0 {
		t.Fatalf("unexpected Hyprland calls during configureDesktopActions: %v", cmds)
	}

	out, err := d.hands.Exec(t.Context(), agent.Action{Op: "monitors"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "DP-1") || !strings.Contains(out, "eDP-1") {
		t.Fatalf("unexpected monitors output: %q", out)
	}

	// Switch to DP-1 via direction "left".
	out, err = d.hands.Exec(t.Context(), agent.Action{Op: "monitor", Text: "left"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "focused monitor 0: DP-1") {
		t.Fatalf("unexpected switch output: %q", out)
	}
}

func TestConfigureDesktopActionsDrawLifecycle(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "control.sock")
	t.Setenv("OMADIVE_SOCKET", sock)
	srv, err := ipc.Listen(sock, func(ipc.Request) ipc.Reply { return ipc.Reply{OK: true} }, func() ipc.Status { return ipc.Status{State: "idle"} })
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	d := &Daemon{
		server: srv,
		hands:  &agent.Hands{},
	}
	d.configureDesktopActions()
	if d.hands.BeforeHold == nil {
		t.Fatal("BeforeHold hook not configured")
	}

	shot := &screen.Shot{
		Width:  1280,
		Height: 720,
		Monitor: hypr.Monitor{
			ID:      0,
			Name:    "DP-1",
			Width:   5120,
			Height:  2880,
			Scale:   2,
			X:       -2560,
			Y:       -100,
			Focused: true,
		},
	}

	// Without any subscriber, drawing fails safely.
	if _, err := d.hands.Exec(t.Context(), agent.Action{
		Op: "draw", Text: "box", X: floatPtr(100), Y: floatPtr(200), EndX: floatPtr(500), EndY: floatPtr(600),
	}, shot); !errors.Is(err, agent.ErrDrawUnavailable) {
		t.Fatalf("got %v, want ErrDrawUnavailable", err)
	}

	// A plain diagnostic subscriber (omadive watch, no annotation renderer)
	// must NOT make drawing report success, yet still receives annotation events
	// once a real renderer connects.
	watchEvents := make(chan ipc.Event, 16)
	watchCtx, watchCancel := context.WithCancel(t.Context())
	defer watchCancel()
	go func() {
		_ = ipc.Subscribe(watchCtx, func(ev ipc.Event) {
			watchEvents <- ev
		})
	}()
	select {
	case ev := <-watchEvents:
		if ev.Type != "status" {
			t.Fatalf("expected initial status on watcher, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for watcher status")
	}
	if _, err := d.hands.Exec(t.Context(), agent.Action{
		Op: "draw", Text: "box", X: floatPtr(100), Y: floatPtr(200), EndX: floatPtr(500), EndY: floatPtr(600),
	}, shot); !errors.Is(err, agent.ErrDrawUnavailable) {
		t.Fatalf("plain watcher should not count as overlay: got %v, want ErrDrawUnavailable", err)
	}

	// Connect an overlay subscriber advertising annotation support.
	events := make(chan ipc.Event, 16)
	subCtx, subCancel := context.WithCancel(t.Context())
	subDone := make(chan error, 1)
	go func() {
		subDone <- ipc.SubscribeAnnotations(subCtx, func(ev ipc.Event) {
			events <- ev
		})
	}()
	// Wait for initial status event so the subscription is active.
	select {
	case ev := <-events:
		if ev.Type != "status" {
			t.Fatalf("expected initial status event, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial status event")
	}

	// Draw an arrow with a short TTL and verify both renderer and diagnostic watcher see it.
	out, err := d.hands.Exec(t.Context(), agent.Action{
		Op: "draw", Text: "arrow", X: floatPtr(0), Y: floatPtr(500), EndX: floatPtr(1000), EndY: floatPtr(1000), Ms: 60,
	}, shot)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "arrow") || !strings.Contains(out, "DP-1") {
		t.Fatalf("unexpected draw output: %q", out)
	}

	var drawID string
	select {
	case ev := <-events:
		if ev.Type != "annotation" || ev.Annotation == nil {
			t.Fatalf("expected annotation event, got %+v", ev)
		}
		a := ev.Annotation
		if a.Monitor != "DP-1" || a.Shape != "arrow" || a.X != -2560 || a.Y != 620 || a.EndX != -1 || a.EndY != 1339 || a.Ms != 60 {
			t.Fatalf("unexpected annotation payload: %+v", a)
		}
		drawID = a.ID
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for draw event")
	}
	select {
	case ev := <-watchEvents:
		if ev.Type != "annotation" || ev.Annotation == nil || ev.Annotation.ID != drawID {
			t.Fatalf("diagnostic watcher missed annotation: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for draw event on diagnostic watcher")
	}

	// Automatic expiry event arrives after TTL.
	select {
	case ev := <-events:
		if ev.Type != "annotation" || ev.Annotation == nil || ev.Annotation.Shape != "expire" || ev.Annotation.ID != drawID {
			t.Fatalf("expected expire for %s, got %+v", drawID, ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for expiry event")
	}

	// Explicit clear cancels pending expiry timers and sends clear event.
	if _, err := d.hands.Exec(t.Context(), agent.Action{
		Op: "draw", Text: "circle", X: floatPtr(250), Y: floatPtr(250), EndX: floatPtr(750), EndY: floatPtr(750), Ms: 80,
	}, shot); err != nil {
		t.Fatal(err)
	}
	<-events // circle event
	if _, err := d.hands.Exec(t.Context(), agent.Action{Op: "draw", Text: "clear"}, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-events:
		if ev.Type != "annotation" || ev.Annotation == nil || ev.Annotation.Shape != "clear" {
			t.Fatalf("expected clear event, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for clear event")
	}
	// Ensure the cancelled circle timer does not emit a stray expire event.
	select {
	case ev := <-events:
		t.Fatalf("unexpected stray event after clear: %+v", ev)
	case <-time.After(120 * time.Millisecond):
	}

	// Disconnect cleanup: renderer drops (even while diagnostic watcher remains
	// connected) -> drawing fails safely again.
	subCancel()
	<-subDone
	deadline := time.Now().Add(2 * time.Second)
	for srv.AnnotationSubscribers() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.AnnotationSubscribers() != 0 || srv.Subscribers() != 1 {
		t.Fatalf("subscribers=%d annotationSubscribers=%d", srv.Subscribers(), srv.AnnotationSubscribers())
	}
	if _, err := d.hands.Exec(t.Context(), agent.Action{
		Op: "draw", Text: "line", X: floatPtr(0), Y: floatPtr(0), EndX: floatPtr(100), EndY: floatPtr(100),
	}, shot); !errors.Is(err, agent.ErrDrawUnavailable) {
		t.Fatalf("expected ErrDrawUnavailable after renderer disconnect, got %v", err)
	}
}

func TestDrawRechecksCtxAfterLayerRule(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "control.sock")
	t.Setenv("OMADIVE_SOCKET", sock)
	srv, err := ipc.Listen(sock, func(ipc.Request) ipc.Reply { return ipc.Reply{OK: true} }, func() ipc.Status { return ipc.Status{State: "idle"} })
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	events := make(chan ipc.Event, 4)
	subCtx, subCancel := context.WithCancel(t.Context())
	defer subCancel()
	go func() {
		_ = ipc.SubscribeAnnotations(subCtx, func(ev ipc.Event) {
			events <- ev
		})
	}()
	<-events // initial status

	ctx, cancel := context.WithCancelCause(t.Context())
	tracker := newAnnotationTracker(srv, func() {
		// Simulate pause/cancel arriving while ensureLayerRule blocks on IPC.
		cancel(agent.ErrPaused)
	})
	err = tracker.handle(ctx, agent.DrawSpec{
		Monitor:  "DP-1",
		Shape:    "box",
		X:        10,
		Y:        20,
		EndX:     100,
		EndY:     200,
		Duration: time.Second,
	})
	if !errors.Is(err, agent.ErrPaused) {
		t.Fatalf("got %v, want ErrPaused", err)
	}
	select {
	case ev := <-events:
		t.Fatalf("published drawing after pause during layer rule: %+v", ev)
	case <-time.After(50 * time.Millisecond):
	}
}
