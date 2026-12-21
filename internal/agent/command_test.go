package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCommandEnvironment(t *testing.T) {
	for _, key := range []string{"GEMINI_API_KEY", "OPENAI_API_KEY", "OPENROUTER_API_KEY", "DEEPGRAM_API_KEY"} {
		t.Setenv(key, "test-key")
	}
	profile := filepath.Join(t.TempDir(), "profile")
	if err := os.WriteFile(profile, []byte("export GEMINI_API_KEY=reloaded\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BASH_ENV", profile)
	t.Setenv("OMADIVE_DESKTOP_TEST", "kept")
	h := Hands{Run: RunCommand}
	out, err := h.Exec(t.Context(), Action{Op: "shell", Command: `printf %s "$GEMINI_API_KEY$OPENAI_API_KEY$OPENROUTER_API_KEY$DEEPGRAM_API_KEY$OMADIVE_DESKTOP_TEST"`}, nil)
	if err != nil || out != "kept" {
		t.Fatalf("unexpected environment, len=%d, err=%v", len(out), err)
	}
	if os.Getenv("GEMINI_API_KEY") != "test-key" {
		t.Error("modified parent environment")
	}
}

func TestCommandBoundedOutput(t *testing.T) {
	out, err := RunCommand(t.Context(), "bash", "-c", "printf abc; printf def >&2; head -c 1048576 /dev/zero")
	if err != nil || len(out) != commandOutputLimit || !strings.HasPrefix(out, "abcdef") {
		t.Fatalf("combined output length %d, err %v", len(out), err)
	}
}

func TestCommandTakebackStopsChildren(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	done := make(chan error, 1)
	go func() {
		_, err := RunCommand(ctx, "bash", "-c", `sleep 5 & echo $! > "$1"; wait`, "test", pidFile)
		done <- err
	}()
	var pid int
	deadline := time.Now().Add(2 * time.Second)
	for pid <= 0 {
		if time.Now().After(deadline) {
			t.Fatal("child never started")
		}
		raw, _ := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		if pid <= 0 {
			time.Sleep(time.Millisecond)
		}
	}
	cancel(ErrUserMoved)
	select {
	case err := <-done:
		if !errors.Is(err, ErrUserMoved) {
			t.Fatalf("lost cancellation cause: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("an inherited output pipe blocked takeback")
	}
	// The child may remain a zombie until init reaps it.
	status := "/proc/" + strconv.Itoa(pid) + "/stat"
	for deadline := time.Now().Add(time.Second); ; {
		b, err := os.ReadFile(status)
		if errors.Is(err, os.ErrNotExist) || strings.Contains(string(b), ") Z ") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child still running after takeback: %s, %v", b, err)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCommandPreservesOmarchyDispatcherExit(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid unavailable")
	}
	helper := filepath.Join(t.TempDir(), "omarchy-launch-or-focus")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nexec setsid \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	out, err := RunCommand(t.Context(), helper, "sh", "-c", "printf rejected >&2; exit 17")
	var status *exec.ExitError
	if out != "rejected" || !errors.As(err, &status) || status.ExitCode() != 17 {
		t.Fatalf("lost dispatcher exit: %q, %v", out, err)
	}
}

func TestCommandAllowsDetachedApp(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid unavailable")
	}
	// Mimic a launcher returning while a new session retains stdout.
	ctx, cancel := context.WithTimeout(t.Context(), 700*time.Millisecond)
	defer cancel()
	out, err := RunCommand(ctx, "bash", "-c", "setsid sleep 1 & printf launched")
	if err != nil || out != "launched" {
		t.Fatalf("launch: %q, %v", out, err)
	}
}
