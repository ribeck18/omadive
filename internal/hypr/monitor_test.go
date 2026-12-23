package hypr

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestResolveMonitor(t *testing.T) {
	// Mixed scale, negative origins, rotated monitor, and a disabled output.
	monitors := []Monitor{
		{ID: 0, Name: "DP-1", Width: 5120, Height: 2880, Scale: 2, X: -2560, Y: 0, Focused: false},  // [-2560, 0) x [0, 1440)
		{ID: 1, Name: "eDP-1", Width: 2880, Height: 1800, Scale: 1.5, X: 0, Y: 0, Focused: true},    // [0, 1920) x [0, 1200)
		{ID: 2, Name: "HDMI-A-1", Width: 3840, Height: 2160, Scale: 2, X: 1920, Y: 0, Transform: 1}, // [1920, 3000) x [0, 1920)
		{ID: 3, Name: "DP-2", Width: 1920, Height: 1080, Scale: 1, X: 0, Y: -1080, Focused: false},  // [0, 1920) x [-1080, 0)
		{ID: 4, Name: "DP-OFF", Width: 1920, Height: 1080, Scale: 1, X: 0, Y: 1200, Disabled: true}, // disabled: ignored
	}

	cases := []struct {
		target string
		want   string
	}{
		{"DP-1", "DP-1"},
		{"dp-1", "DP-1"},
		{"HDMI-A-1", "HDMI-A-1"},
		{"0", "DP-1"},
		{"1", "eDP-1"},
		{"2", "HDMI-A-1"},
		{"3", "DP-2"},
		{"left", "DP-1"},
		{"RIGHT", "HDMI-A-1"},
		{"up", "DP-2"},
	}
	for _, tc := range cases {
		got, err := ResolveMonitor(monitors, tc.target)
		if err != nil {
			t.Errorf("ResolveMonitor(%q) error: %v", tc.target, err)
			continue
		}
		if got.Name != tc.want {
			t.Errorf("ResolveMonitor(%q) = %q, want %q", tc.target, got.Name, tc.want)
		}
	}

	// Reject disabled, unknown, bad ID, injection string, and direction with no neighbor.
	for _, bad := range []string{
		"",
		"DP-OFF",
		"4",
		"99",
		"+1",
		"-1",
		"down", // DP-OFF is below eDP-1, but disabled; side-by-side monitors must NOT match down!
		`DP-1"}); os.execute("id") --`,
		"unknown",
	} {
		if got, err := ResolveMonitor(monitors, bad); err == nil {
			t.Errorf("ResolveMonitor(%q) unexpectedly succeeded with %+v", bad, got)
		}
	}
}

func TestResolveMonitorDirectionalSideBySideNoFalseVertical(t *testing.T) {
	// Side-by-side monitors of different heights must not match "up" or "down".
	monitors := []Monitor{
		{ID: 0, Name: "DP-1", Width: 1920, Height: 1080, Scale: 1, X: -1920, Y: 0},
		{ID: 1, Name: "eDP-1", Width: 2560, Height: 1440, Scale: 1, X: 0, Y: 0, Focused: true},
		{ID: 2, Name: "HDMI-1", Width: 1920, Height: 1080, Scale: 1, X: 2560, Y: 0},
	}
	if _, err := ResolveMonitor(monitors, "up"); err == nil {
		t.Fatal("side-by-side shorter monitor falsely matched 'up'")
	}
	if _, err := ResolveMonitor(monitors, "down"); err == nil {
		t.Fatal("side-by-side shorter monitor falsely matched 'down'")
	}
	// Three in a row: prefer immediate neighbor (gap 0) over farther one.
	row := []Monitor{
		{ID: 0, Name: "LEFT-FAR", Width: 1920, Height: 1080, Scale: 1, X: -3840, Y: 0},
		{ID: 1, Name: "LEFT-NEAR", Width: 1920, Height: 1080, Scale: 1, X: -1920, Y: 0},
		{ID: 2, Name: "CUR", Width: 1920, Height: 1080, Scale: 1, X: 0, Y: 0, Focused: true},
	}
	got, err := ResolveMonitor(row, "left")
	if err != nil || got.Name != "LEFT-NEAR" {
		t.Fatalf("got %+v, %v; want LEFT-NEAR", got, err)
	}
}

type fakeHyprSocket struct {
	mu       sync.Mutex
	monitors []Monitor
	commands []string
	onCmd    func(cmd string) string
}

func startFakeHypr(t *testing.T, initial []Monitor, onCmd func(cmd string) string) (*Client, *fakeHyprSocket) {
	t.Helper()
	dir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(dir, ".socket.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	f := &fakeHyprSocket{monitors: append([]Monitor(nil), initial...), onCmd: onCmd}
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
			f.mu.Lock()
			f.commands = append(f.commands, cmd)
			if cmd == "j/monitors" {
				b, _ := json.Marshal(f.monitors)
				reply = string(b)
			} else if f.onCmd != nil {
				reply = f.onCmd(cmd)
			} else {
				reply = "ok"
			}
			f.mu.Unlock()
			_, _ = conn.Write([]byte(reply))
			conn.Close()
		}
	}()
	return NewWithDir(dir), f
}

func (f *fakeHyprSocket) setFocused(name string) {
	for i := range f.monitors {
		f.monitors[i].Focused = f.monitors[i].Name == name
	}
}

func (f *fakeHyprSocket) dispatches() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.commands {
		if strings.HasPrefix(c, "dispatch ") {
			out = append(out, c)
		}
	}
	return out
}

func TestFocusMonitorValidateDispatchVerify(t *testing.T) {
	switchTo := func(c *Client, ctx context.Context, target string) (Monitor, bool, error) {
		return SwitchMonitor(ctx, c.Monitors, func(_ context.Context, name string) error {
			return c.FocusMonitorByName(name)
		}, target)
	}
	initial := []Monitor{
		{ID: 0, Name: "DP-1", Width: 5120, Height: 2880, Scale: 2, X: -2560, Y: 0, Focused: false},
		{ID: 1, Name: "eDP-1", Width: 1920, Height: 1080, Scale: 1, X: 0, Y: 0, Focused: true},
	}

	t.Run("rejects invalid target without dispatching", func(t *testing.T) {
		c, fake := startFakeHypr(t, initial, nil)
		if _, _, err := switchTo(c, t.Context(), "HDMI-99"); err == nil {
			t.Fatal("expected error for unknown monitor")
		}
		if d := fake.dispatches(); len(d) != 0 {
			t.Fatalf("unexpected dispatches: %q", d)
		}
	})

	t.Run("switches by direction and verifies focus", func(t *testing.T) {
		var fake *fakeHyprSocket
		c, fake := startFakeHypr(t, initial, func(cmd string) string {
			if cmd == `dispatch hl.dsp.focus({monitor="DP-1"})` {
				fake.setFocused("DP-1")
				return "ok"
			}
			return "bad cmd"
		})
		got, changed, err := switchTo(c, t.Context(), "left")
		if err != nil {
			t.Fatal(err)
		}
		if !changed || got.Name != "DP-1" || !got.Focused {
			t.Fatalf("got %+v, want focused DP-1", got)
		}
		if d := fake.dispatches(); len(d) != 1 || d[0] != `dispatch hl.dsp.focus({monitor="DP-1"})` {
			t.Fatalf("unexpected dispatches: %q", d)
		}
	})

	t.Run("falls back to classic focusmonitor when Lua rejected", func(t *testing.T) {
		var fake *fakeHyprSocket
		c, fake := startFakeHypr(t, initial, func(cmd string) string {
			if cmd == `dispatch hl.dsp.focus({monitor="DP-1"})` {
				return "Invalid dispatcher"
			}
			if cmd == "dispatch focusmonitor DP-1" {
				fake.setFocused("DP-1")
				return "ok"
			}
			return "bad cmd"
		})
		got, changed, err := switchTo(c, t.Context(), "0")
		if err != nil {
			t.Fatal(err)
		}
		if !changed || got.Name != "DP-1" || !got.Focused {
			t.Fatalf("got %+v", got)
		}
		if d := fake.dispatches(); len(d) != 2 {
			t.Fatalf("expected lua + classic fallback, got %q", d)
		}
	})

	t.Run("already focused skips dispatch", func(t *testing.T) {
		c, fake := startFakeHypr(t, initial, nil)
		got, changed, err := switchTo(c, t.Context(), "eDP-1")
		if err != nil || changed || got.Name != "eDP-1" {
			t.Fatalf("got %+v, %v", got, err)
		}
		if d := fake.dispatches(); len(d) != 0 {
			t.Fatalf("unexpected dispatch when already focused: %q", d)
		}
	})

	t.Run("fails verification if compositor focus does not move", func(t *testing.T) {
		c, _ := startFakeHypr(t, initial, func(cmd string) string {
			return "ok" // claims ok, never moves focus
		})
		_, _, err := switchTo(c, t.Context(), "DP-1")
		if err == nil || !strings.Contains(err.Error(), "verification failed") {
			t.Fatalf("expected verification error, got %v", err)
		}
	})

	t.Run("respects cancelled context", func(t *testing.T) {
		c, fake := startFakeHypr(t, initial, nil)
		ctx, cancel := context.WithCancelCause(t.Context())
		stop := errors.New("paused")
		cancel(stop)
		if _, _, err := switchTo(c, ctx, "DP-1"); !errors.Is(err, stop) {
			t.Fatalf("got %v, want %v", err, stop)
		}
		if d := fake.dispatches(); len(d) != 0 {
			t.Fatalf("dispatched after cancel: %q", d)
		}
	})
}

func TestSwitchMonitorRequiresOneFocusedOutput(t *testing.T) {
	ms := []Monitor{{Name: "a", Width: 800, Height: 600}, {Name: "b", Width: 800, Height: 600, X: 800}}
	if _, err := ResolveMonitor(ms, "right"); err == nil {
		t.Fatal("direction resolved without a focused output")
	}
	ms[0].Focused, ms[1].Focused = true, true
	if _, err := ResolveMonitor(ms, "right"); err == nil {
		t.Fatal("direction resolved with ambiguous focus")
	}
	attempts := 0
	m, err := VerifyFocusedMonitor(t.Context(), func() ([]Monitor, error) {
		attempts++
		ms[0].Focused = attempts == 1
		return ms, nil
	}, "b")
	if err != nil || m.Name != "b" || attempts != 2 {
		t.Fatalf("focused %q after %d checks, want b after 2, err=%v", m.Name, attempts, err)
	}
}

func TestFormatMonitors(t *testing.T) {
	ms := []Monitor{
		{ID: 0, Name: "DP-1", Width: 5120, Height: 2880, Scale: 2, X: -2560, Y: 0, Focused: true},
		{ID: 1, Name: "eDP-1", Width: 2880, Height: 1800, Scale: 1.5, X: 0, Y: 0},
		{ID: 2, Name: "OFF", Width: 1920, Height: 1080, Scale: 1, Disabled: true},
	}
	want := "0: DP-1 2560x1440 at -2560,0 scale 2 (focused)\n1: eDP-1 1920x1200 at 0,0 scale 1.5"
	if got := FormatMonitors(ms); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}
