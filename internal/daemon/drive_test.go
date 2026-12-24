package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/ipc"
)

func TestNearWarpTarget(t *testing.T) {
	w := &hypr.Window{At: [2]int{100, 50}, Size: [2]int{801, 600}}         // middle 500.5, 350
	m := &hypr.Monitor{X: 1920, Y: 0, Width: 3840, Height: 2160, Scale: 2} // middle 2880, 540
	tests := []struct {
		x, y float64
		w    *hypr.Window
		m    *hypr.Monitor
		want bool
	}{
		{500, 350, w, m, true},  // warped to the focused window
		{501, 352, w, m, true},  // rounding
		{520, 350, w, m, false}, // a hand on the mouse
		{2880, 540, w, m, true}, // empty workspace: monitor middle
		{2880, 540, nil, m, true},
		{500, 350, nil, nil, false},
		{0, 0, &hypr.Window{}, nil, false}, // no size: not a target
	}
	for _, tt := range tests {
		if got := nearWarpTarget(tt.x, tt.y, tt.w, tt.m); got != tt.want {
			t.Errorf("nearWarpTarget(%v,%v) = %v, want %v", tt.x, tt.y, got, tt.want)
		}
	}
}

func TestFastPointerWarpsOnce(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(dir, ".socket.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var commands []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 512)
			n, _ := conn.Read(buf)
			commands = append(commands, string(buf[:n]))
			conn.Write([]byte("ok"))
			conn.Close()
		}
	}()
	d := &Daemon{cfg: config.Config{Provider: "openai", FastCursor: true, CursorGlideMs: 150}, server: &ipc.Server{}}
	pointer := glidePointer{d: d, h: hypr.NewWithDir(dir)}
	if err := pointer.MoveCursor(-300, 800); err != nil {
		t.Fatal(err)
	}
	ln.Close()
	<-done
	if len(commands) != 1 || commands[0] != "dispatch hl.dsp.cursor.move({x=-300,y=800})" {
		t.Fatalf("unexpected compositor calls: %q", commands)
	}
}

func TestFlightTiming(t *testing.T) {
	for _, c := range []struct {
		dist       float64
		move, land int
	}{{0, 0, 0}, {2, 35, 18}, {100, 42, 20}, {500, 70, 30}, {1000, 105, 42}, {3000, 120, 48}} {
		if got := flightMsFor(c.dist, "normal", false); got != c.move {
			t.Errorf("move %v px: got %d ms, want %d", c.dist, got, c.move)
		}
		if got := flightMsFor(c.dist, "normal", true); got != c.land {
			t.Errorf("landing %v px: got %d ms, want %d", c.dist, got, c.land)
		}
	}
	start := time.Now()
	f := flight{fromX: 100, toX: 300, fromY: 50, toY: 50, start: start, length: 200 * time.Millisecond}
	for ms, want := range map[int]float64{-5: 100, 0: 100, 100: 200, 200: 300, 900: 300} {
		if x, y := f.at(start.Add(time.Duration(ms) * time.Millisecond)); x != want || y != 50 {
			t.Errorf("at %d ms: %v,%v, want %v", ms, x, y, want)
		}
	}
}

// Without an overlay there is nothing to wait for before a press.
func TestNoFlightWithoutOverlay(t *testing.T) {
	d := &Daemon{cfg: config.Config{Provider: "openai", PillEnabled: true}, server: &ipc.Server{}}
	g := glidePointer{d: d, h: hypr.NewWithDir(t.TempDir())}
	if wait := g.ShowPosition(500, 500); wait != 0 {
		t.Fatal(wait)
	}
}

func TestPointerSpeedPresets(t *testing.T) {
	instant := flightMsFor(500, "instant", true)
	fast := flightMsFor(500, "fast", true)
	normal := flightMsFor(500, "normal", true)
	slow := flightMsFor(500, "slow", true)
	if instant != 0 || normal != 30 || !(instant < fast && fast < normal && normal < slow) {
		t.Fatalf("flightMsFor ordering: instant=%d fast=%d normal=%d slow=%d", instant, fast, normal, slow)
	}

	gi := glideMsFor(1000, 110, "instant")
	gf := glideMsFor(1000, 110, "fast")
	gn := glideMsFor(1000, 110, "normal")
	gs := glideMsFor(1000, 110, "slow")
	if gi != 0 || gn != 100 || !(gi < gf && gf < gn && gn < gs) {
		t.Fatalf("glideMsFor ordering: instant=%d fast=%d normal=%d slow=%d", gi, gf, gn, gs)
	}
	// Honor existing cursor_glide_ms = 0 and custom values.
	if got := glideMsFor(1000, 0, "normal"); got != 0 {
		t.Fatalf("cursor_glide_ms=0 got %d", got)
	}
	if got := glideMsFor(3000, 200, "normal"); got != 200 {
		t.Fatalf("custom cursor_glide_ms=200 got %d", got)
	}
}

// Even with an active overlay subscriber, ShowPosition must animate the drawn
// pointer at pointer_speed while returning 0 so checked clicks never block.
func TestShowPositionDoesNotBlockWithOverlay(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "control.sock")
	t.Setenv("OMADIVE_SOCKET", sock)
	d := &Daemon{
		cfg: config.Config{Provider: "openai", PillEnabled: true, PointerSpeed: "normal"},
	}
	srv, err := ipc.Listen(sock, func(ipc.Request) ipc.Reply { return ipc.Reply{OK: true} }, d.snapshot)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	d.server = srv

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cursors := make(chan ipc.Event, 8)
	subscribed := make(chan struct{})
	var once sync.Once
	go func() {
		_ = ipc.Subscribe(ctx, func(ev ipc.Event) {
			if ev.Type == "status" {
				once.Do(func() { close(subscribed) })
			}
			if ev.Type == "cursor" {
				cursors <- ev
			}
		})
	}()
	select {
	case <-subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("overlay subscriber did not connect")
	}

	g := glidePointer{d: d, h: hypr.NewWithDir(t.TempDir())}
	gotMs := map[string]int{}
	for i, preset := range []string{"instant", "fast", "normal", "slow"} {
		d.mu.Lock()
		d.cfg.PointerSpeed = preset
		d.mu.Unlock()
		x := float64(400 * (i + 1))
		if preset == "instant" {
			g.Approach(x, 300, 90)
			if !g.flight.start.IsZero() {
				t.Fatal("instant mode published an intermediate move")
			}
		}
		if wait := g.ShowPosition(x, 300); wait != 0 {
			t.Fatalf("preset %q blocked checked click for %s", preset, wait)
		}
		select {
		case ev := <-cursors:
			if ev.X == nil || *ev.X != x {
				t.Fatalf("unexpected cursor event for %s: %+v", preset, ev)
			}
			gotMs[preset] = ev.Ms
		case <-time.After(2 * time.Second):
			t.Fatalf("preset %q did not publish cursor event", preset)
		}
	}
	if gotMs["instant"] != 0 || !(gotMs["instant"] < gotMs["fast"] && gotMs["fast"] < gotMs["normal"] && gotMs["normal"] < gotMs["slow"]) {
		t.Fatalf("cursor event durations by preset: %+v", gotMs)
	}
}

func TestInstantPointerSpeedWarpsOnceWithoutFastCursor(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(dir, ".socket.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var commands []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 512)
			n, _ := conn.Read(buf)
			commands = append(commands, string(buf[:n]))
			conn.Write([]byte("ok"))
			conn.Close()
		}
	}()
	d := &Daemon{cfg: config.Config{Provider: "openrouter", FastCursor: false, CursorGlideMs: 150, PointerSpeed: "instant"}, server: &ipc.Server{}}
	pointer := glidePointer{d: d, h: hypr.NewWithDir(dir)}
	if err := pointer.MoveCursor(400, 600); err != nil {
		t.Fatal(err)
	}
	ln.Close()
	<-done
	if len(commands) != 1 || commands[0] != "dispatch hl.dsp.cursor.move({x=400,y=600})" {
		t.Fatalf("unexpected compositor calls: %q", commands)
	}
}

func TestMoveCursorContextCancelStopsBeforeDestination(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(dir, ".socket.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	cause := errors.New("paused by user")
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	var mu sync.Mutex
	var moves []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 512)
			n, _ := conn.Read(buf)
			cmd := string(buf[:n])
			if strings.Contains(cmd, "cursorpos") {
				_, _ = conn.Write([]byte(`{"x":0,"y":0}`))
			} else {
				mu.Lock()
				moves = append(moves, cmd)
				count := len(moves)
				mu.Unlock()
				if count == 2 {
					cancel(cause)
				}
				_, _ = conn.Write([]byte("ok"))
			}
			conn.Close()
		}
	}()

	d := &Daemon{cfg: config.Config{Provider: "openai", FastCursor: false, CursorGlideMs: 300, PointerSpeed: "slow"}, server: &ipc.Server{}}
	pointer := glidePointer{d: d, h: hypr.NewWithDir(dir)}

	start := time.Now()
	err = pointer.MoveCursorContext(ctx, 1000, 800)
	elapsed := time.Since(start)
	ln.Close()
	<-done

	if !errors.Is(err, cause) {
		t.Fatalf("err = %v, want %v", err, cause)
	}
	if elapsed >= 250*time.Millisecond {
		t.Fatalf("MoveCursorContext did not cancel promptly: took %s", elapsed)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(moves) != 2 {
		t.Fatalf("expected cancel after 2 intermediate steps, got %d moves: %q", len(moves), moves)
	}
	for _, m := range moves {
		if m == "dispatch hl.dsp.cursor.move({x=1000,y=800})" {
			t.Fatalf("warped to final destination after cancel: %q", moves)
		}
	}
}

func TestMoveCursorContextAlreadyCancelledDoesNotMove(t *testing.T) {
	for _, fast := range []bool{false, true} {
		t.Run(fmt.Sprintf("fast=%t", fast), func(t *testing.T) {
			dir := t.TempDir()
			ln, err := net.Listen("unix", filepath.Join(dir, ".socket.sock"))
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			var calls atomic.Int32
			done := make(chan struct{})
			go func() {
				defer close(done)
				for {
					conn, err := ln.Accept()
					if err != nil {
						return
					}
					calls.Add(1)
					_, _ = conn.Write([]byte("ok"))
					conn.Close()
				}
			}()
			cause := errors.New("already stopped")
			ctx, cancel := context.WithCancelCause(t.Context())
			cancel(cause)
			d := &Daemon{cfg: config.Config{Provider: "openai", FastCursor: fast, CursorGlideMs: 150, PointerSpeed: "normal"}, server: &ipc.Server{}}
			pointer := glidePointer{d: d, h: hypr.NewWithDir(dir)}
			if err := pointer.MoveCursorContext(ctx, 500, 500); !errors.Is(err, cause) {
				t.Fatalf("err = %v, want %v", err, cause)
			}
			ln.Close()
			<-done
			if calls.Load() != 0 {
				t.Fatalf("unexpected %d compositor calls on cancelled context", calls.Load())
			}
		})
	}
}

func TestMoveCursorContextCompletesAtDestination(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(dir, ".socket.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var moves []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 512)
			n, _ := conn.Read(buf)
			cmd := string(buf[:n])
			if strings.Contains(cmd, "cursorpos") {
				_, _ = conn.Write([]byte(`{"x":0,"y":0}`))
			} else {
				mu.Lock()
				moves = append(moves, cmd)
				mu.Unlock()
				_, _ = conn.Write([]byte("ok"))
			}
			conn.Close()
		}
	}()

	d := &Daemon{cfg: config.Config{Provider: "openai", FastCursor: false, CursorGlideMs: 60, PointerSpeed: "fast"}, server: &ipc.Server{}}
	pointer := glidePointer{d: d, h: hypr.NewWithDir(dir)}
	if err := pointer.MoveCursorContext(t.Context(), 500, 300); err != nil {
		t.Fatal(err)
	}
	ln.Close()
	<-done

	mu.Lock()
	defer mu.Unlock()
	if len(moves) < 2 {
		t.Fatalf("expected animated steps + final landing, got %q", moves)
	}
	if last := moves[len(moves)-1]; last != "dispatch hl.dsp.cursor.move({x=500,y=300})" {
		t.Fatalf("last movement = %q, want exact destination", last)
	}
}

func TestSettleKeepsCursorHiddenUntilMouseMoves(t *testing.T) {
	for _, moves := range []bool{true, false} {
		t.Run(map[bool]string{true: "mouse moves", false: "new drive"}[moves], func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("XDG_RUNTIME_DIR", dir)
			ln, err := net.Listen("unix", filepath.Join(dir, ".socket.sock"))
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			var x atomic.Int32
			shown := make(chan struct{}, 4)
			go func() {
				for {
					conn, err := ln.Accept()
					if err != nil {
						return
					}
					buf := make([]byte, 512)
					n, _ := conn.Read(buf)
					if cmd := string(buf[:n]); strings.Contains(cmd, "cursorpos") {
						fmt.Fprintf(conn, `{"x":%d,"y":5}`, x.Load())
					} else {
						if strings.Contains(cmd, "invisible=false") {
							shown <- struct{}{}
						}
						conn.Write([]byte("ok"))
					}
					conn.Close()
				}
			}()
			d := &Daemon{server: &ipc.Server{}, hypr: hypr.NewWithDir(dir), cursorHidden: true, driving: true}
			d.settleDrive()
			select {
			case <-shown:
				t.Fatal("real cursor shown on top of the drawn one")
			case <-time.After(100 * time.Millisecond):
			}
			if moves {
				x.Store(40)
				select {
				case <-shown:
				case <-time.After(time.Second):
					t.Fatal("cursor still hidden after the mouse moved")
				}
				return
			}
			d.beginDrive() // the next request takes over
			select {
			case <-shown:
				t.Fatal("cursor shown during a new drive")
			case <-time.After(lingerTime + 100*time.Millisecond):
			}
			d.endDrive()
			<-shown
		})
	}
}

// A config reload drops runtime layer rules. Without this one Hyprland slides
// the companion home again each time its window shrinks after a flight.
func TestOverlayRuleReturnsAfterConfigReload(t *testing.T) {
	dir := t.TempDir()
	cmds, err := net.Listen("unix", filepath.Join(dir, ".socket.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer cmds.Close()
	events, err := net.Listen("unix", filepath.Join(dir, ".socket2.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	rules := make(chan struct{}, 4)
	go func() {
		for {
			conn, err := cmds.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			n, _ := conn.Read(buf)
			if string(buf[:n]) == "eval "+steadyOverlayLua {
				rules <- struct{}{}
			}
			_, _ = conn.Write([]byte("ok"))
			conn.Close()
		}
	}()
	go func() {
		conn, err := events.Accept()
		if err != nil {
			return
		}
		_, _ = conn.Write([]byte("configreloaded>>\n"))
	}()
	d := &Daemon{server: &ipc.Server{}, hypr: hypr.NewWithDir(dir)}
	go d.watchHyprland(t.Context())
	select {
	case <-rules:
	case <-time.After(5 * time.Second):
		t.Fatal("overlay rule was not restored")
	}
}
