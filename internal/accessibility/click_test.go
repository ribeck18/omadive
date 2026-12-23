package accessibility

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClickLabelWithoutBus(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	if err := ClickLabel(t.Context(), 123, "Compose"); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	for _, label := range []string{"  ", "x\x00", strings.Repeat("x", 97)} {
		if err := ClickLabel(t.Context(), 123, label); !errors.Is(err, ErrBlocked) {
			t.Fatalf("invalid label returned %v", err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := ClickLabel(ctx, 123, "Compose"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// Exercise the real D-Bus protocol on a private socket. Neither process can
// inherit the user's desktop bus, display or runtime directory.
func TestClickLabelPrivateBus(t *testing.T) {
	if _, err := exec.LookPath("dbus-daemon"); err != nil {
		t.Skip("dbus-daemon unavailable")
	}
	if err := exec.Command("python3", "-I", "-B", "-c", "import dbus, gi").Run(); err != nil {
		t.Skip("python-dbus and PyGObject required for the fixture")
	}
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("DISPLAY", ":8")
	if err := os.Mkdir(filepath.Join(dir, "at-spi"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	start := func(name string, args ...string) int {
		t.Helper()
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR=" + dir, "HOME=" + dir}
		cmd.Stderr = os.Stderr
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		if !bufio.NewScanner(out).Scan() {
			t.Fatalf("private %s failed to start", name)
		}
		return cmd.Process.Pid
	}
	address := "unix:path=" + filepath.Join(dir, "at-spi", "bus_8")
	start("dbus-daemon", "--session", "--nofork", "--print-address", "--address="+address)
	log := filepath.Join(dir, "clicked")
	pid := start("python3", "-I", "-B", "testdata/fixture.py", address, log)
	if err := ClickLabel(ctx, os.Getpid(), "Compose"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("wrong PID returned %v", err)
	}
	for _, tc := range []struct {
		label string
		want  error
	}{
		{"  COMPOSE ", nil},
		{"Compose opt", ErrNotFound},
		{"Disabled", ErrBlocked},
		{"Duplicate", ErrAmbiguous},
		{"Changed", ErrBlocked},
		{"Rejected", ErrActivation},
	} {
		if err := ClickLabel(ctx, pid, tc.label); !errors.Is(err, tc.want) {
			t.Errorf("ClickLabel(%q) = %v, want %v", tc.label, err, tc.want)
		}
	}
	if got, err := os.ReadFile(log); err != nil || string(got) != "Compose\nRejected\n" {
		t.Fatalf("activation log %q, error %v", got, err)
	}
	inbox, err := SelectTab(ctx, pid, "")
	if err != nil || !strings.HasSuffix(inbox, "/inbox") {
		t.Fatalf("selected browser tab %q: %v", inbox, err)
	}
	owner := strings.TrimSuffix(inbox, "/inbox")
	if _, err := SelectTab(ctx, pid, owner+"/aria"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("page tab mistaken for a browser tab: %v", err)
	}
	for _, want := range []string{owner + "/other", inbox} {
		if _, err := SelectTab(ctx, pid, want); err != nil {
			t.Fatal(err)
		}
		if got, err := SelectTab(ctx, pid, ""); got != want || err != nil {
			t.Fatalf("tab %q after selecting %q: %v", got, want, err)
		}
		if got := DocumentURL(ctx, pid); got != "https://example.org"+strings.TrimPrefix(want, owner) {
			t.Fatalf("document on %q: %s", want, got)
		}
	}
}
