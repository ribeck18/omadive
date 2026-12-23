package daemon

import (
	"fmt"
	"net"
	"path/filepath"
	"strings"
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
		dist        float64
		least, want int
	}{{0, landingMs, 90}, {100, landingMs, 107}, {100, approachMs, 180}, {1000, approachMs, 260}, {3000, landingMs, 350}} {
		if got := flightMs(c.dist, c.least); got != c.want {
			t.Errorf("flightMs(%v, %d) = %d, want %d", c.dist, c.least, got, c.want)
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
