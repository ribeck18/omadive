package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// A tool result is clipped to at most 2,000 runes before sending it. Keep
// draining verbose commands but never buffer their entire output in memory.
const commandOutputLimit = 16 << 10

type commandOutput struct {
	buf strings.Builder
}

func (o *commandOutput) Write(p []byte) (int, error) {
	o.buf.Write(p[:min(len(p), commandOutputLimit-o.buf.Len())])
	return len(p), nil
}

// CommandEnv keeps the user's desktop session environment without copying
// Omadive's provider credentials to launched programs. This is not a sandbox.
func CommandEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GEMINI_API_KEY", "OPENAI_API_KEY", "OPENROUTER_API_KEY", "DEEPGRAM_API_KEY", "BASH_ENV":
			return true
		}
		return false
	})
}

// RunCommand runs a foreground tool. Give it its own process group so that
// cancelling a shell pipeline stops the children as well as the shell.
func RunCommand(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = CommandEnv()
	// This helper execs setsid before hyprctl. Making it a group leader
	// forces setsid to fork, hiding the dispatcher's actual exit status.
	if filepath.Base(name) != "omarchy-launch-or-focus" {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
	}
	// A detached app may inherit a write end even after its launcher exits.
	// Bound pipe draining without killing an intentionally detached session.
	cmd.WaitDelay = 100 * time.Millisecond
	var out commandOutput
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	} else if errors.Is(err, exec.ErrWaitDelay) {
		// The foreground process succeeded, only its pipes were still open.
		err = nil
	}
	return out.buf.String(), err
}
