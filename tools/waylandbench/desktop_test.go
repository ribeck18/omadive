//go:build linux

package waylandbench

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/cdp"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
)

// Start each program with a fresh home and only the private display. Never
// inherit the user's compositor socket, Chromium profile, or desktop bus.
func startPrivateProgram(t *testing.T, dir string, env []string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = append(env, "PATH=/usr/bin:/bin", "HOME="+dir, "XDG_RUNTIME_DIR="+dir)
	cmd.Dir = dir
	log, err := os.Create(filepath.Join(dir, name+".log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		stop := time.AfterFunc(3*time.Second, func() { _ = cmd.Process.Kill() })
		_ = cmd.Wait()
		stop.Stop()
		if t.Failed() {
			b, _ := os.ReadFile(log.Name())
			t.Logf("%s: %s", name, b)
		}
	})
}

func waitFor(t *testing.T, description string, ready func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if ready() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func desktop(t *testing.T, monitor hypr.Monitor) (*virtualPointer, *cdp.Client, string) {
	t.Helper()
	return desktopPage(t, monitor, "../../cmd/clickbench/index.html", "auto&seed=123")
}

func desktopPage(t *testing.T, monitor hypr.Monitor, path, query string) (*virtualPointer, *cdp.Client, string) {
	t.Helper()
	page, err := filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	target := url.URL{Scheme: "file", Path: page, RawQuery: query}
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	settings := fmt.Sprintf("xwayland disable\noutput * mode %dx%d scale %g\ndefault_border none\n", monitor.Width, monitor.Height, monitor.Scale)
	if err := os.WriteFile(cfg, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	startPrivateProgram(t, dir, []string{"WLR_BACKENDS=headless", "WLR_HEADLESS_OUTPUTS=1", "WLR_RENDERER=pixman"}, "sway", "-c", cfg)
	var display string
	waitFor(t, "headless Sway", func() bool {
		displays, _ := filepath.Glob(filepath.Join(dir, "wayland-*[0-9]"))
		if len(displays) != 1 {
			return false
		}
		display = filepath.Base(displays[0])
		return true
	})
	conn, err := net.DialTimeout("unix", filepath.Join(dir, display), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	width, height := monitor.LogicalSize()
	pointer := &virtualPointer{conn: conn, width: uint32(width), height: uint32(height)}
	if err := pointer.bind(); err != nil {
		t.Fatal(err)
	}
	// Route the in-process capture client to exactly the same display.
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("WAYLAND_DISPLAY", display)
	t.Setenv("WAYLAND_SOCKET", "")
	if err := os.Unsetenv("WAYLAND_SOCKET"); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(dir, "profile")
	startPrivateProgram(t, dir, []string{"WAYLAND_DISPLAY=" + display}, "chromium", "--ozone-platform=wayland",
		"--user-data-dir="+profile, "--remote-debugging-port=0", "--kiosk",
		"--disable-background-networking", "--disable-component-update", "--disable-sync",
		"--host-resolver-rules=MAP * ~NOTFOUND", "--password-store=basic",
		"--disable-gpu", "--no-first-run", "--no-default-browser-check", target.String())
	var client *cdp.Client
	var id string
	waitFor(t, "Chromium page", func() bool {
		if client == nil {
			raw, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort"))
			if err != nil {
				return false
			}
			port, _ := strconv.Atoi(strings.SplitN(string(raw), "\n", 2)[0])
			if port <= 0 {
				return false
			}
			client = cdp.New(port)
			t.Cleanup(client.Close)
		}
		tabs, _ := client.Tabs(t.Context())
		for _, tab := range tabs {
			if tab.URL == target.String() {
				check := fmt.Sprintf("document.readyState === 'complete' && innerWidth === %d && innerHeight === %d", pointer.width, pointer.height)
				ready, _ := client.Eval(t.Context(), tab.ID, check)
				if ready == "true" {
					id = tab.ID
					return true
				}
			}
		}
		return false
	})
	return pointer, client, id
}

// Headless Sway has no seat pointer by default, so create one with
// wlr-virtual-pointer-v1. This client only connects to the private socket
// above and never accesses /dev/uinput.
type virtualPointer struct {
	conn          net.Conn
	width, height uint32
	x, y          float64
}

func (s *virtualPointer) request(id, opcode uint32, words ...uint32) error {
	packet := binary.NativeEndian.AppendUint32(nil, id)
	packet = binary.NativeEndian.AppendUint32(packet, uint32(8+len(words)*4)<<16|opcode)
	for _, w := range words {
		packet = binary.NativeEndian.AppendUint32(packet, w)
	}
	if err := s.conn.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	_, err := s.conn.Write(packet)
	return err
}

func (s *virtualPointer) bind() error {
	// Object ids: display 1, registry 2, manager 3, pointer 4.
	if err := s.request(1, 1, 2); err != nil { // wl_display.get_registry
		return err
	}
	if err := s.conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		return err
	}
	for {
		var header [2]uint32
		if err := binary.Read(s.conn, binary.NativeEndian, &header); err != nil {
			return fmt.Errorf("waiting for virtual pointer manager: %w", err)
		}
		size := int(header[1] >> 16)
		if size < 8 || size%4 != 0 {
			return fmt.Errorf("bad Wayland event size %d", size)
		}
		body := make([]byte, size-8)
		if _, err := io.ReadFull(s.conn, body); err != nil {
			return err
		}
		const manager = "zwlr_virtual_pointer_manager_v1\x00"
		if header[0] != 2 || header[1]&0xffff != 0 || len(body) < 12+len(manager) ||
			binary.NativeEndian.Uint32(body[4:]) != uint32(len(manager)) || string(body[8:8+len(manager)]) != manager {
			continue
		}
		// Reuse the announced name and nul-terminated interface for
		// wl_registry.bind(name, interface, version=1, new_id=3).
		words := make([]uint32, len(body)/4)
		for i := range words {
			words[i] = binary.NativeEndian.Uint32(body[4*i:])
		}
		words[len(words)-1] = 1
		if err := s.request(2, 0, append(words, 3)...); err != nil {
			return err
		}
		return s.request(3, 0, 0, 4) // create_virtual_pointer(null seat, new_id)
	}
}

func (s *virtualPointer) MoveCursor(x, y float64) error {
	// motion_absolute(time, x, y, width, height), followed by frame.
	if err := s.request(4, 1, uint32(time.Now().UnixMilli()), uint32(math.Round(x)), uint32(math.Round(y)), s.width, s.height); err != nil {
		return err
	}
	// The launch path needs a position to rebaseline. Actual hit locations
	// are checked independently from the trusted events in Chromium.
	s.x, s.y = math.Round(x), math.Round(y)
	return s.request(4, 4)
}

func (s *virtualPointer) Click(b input.Button, n int) error {
	if b != input.Left || n != 1 {
		return fmt.Errorf("expected a single left click")
	}
	for _, state := range []uint32{1, 0} {
		if err := s.request(4, 2, uint32(time.Now().UnixMilli()), 0x110, state); err != nil { // BTN_LEFT
			return err
		}
		if err := s.request(4, 4); err != nil {
			return err
		}
	}
	return nil
}

func (s *virtualPointer) CursorPos() (float64, float64, error) { return s.x, s.y, nil }
func (*virtualPointer) Press(input.Button) error               { panic("unexpected press") }
func (*virtualPointer) Release(input.Button) error             { panic("unexpected release") }
func (*virtualPointer) Scroll(int, int) error                  { panic("unexpected scroll") }
func (*virtualPointer) Combo(string) error                     { panic("unexpected key") }
