// Package accessibility invokes a focused application's AT-SPI actions without
// synthesizing pointer events or inheriting the user's held modifiers.
package accessibility

import (
	"context"
	_ "embed"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ErrUnavailable = errors.New("no accessible interface for focused application")
	ErrNotFound    = errors.New("no matching accessible control")
	ErrAmbiguous   = errors.New("multiple matching accessible controls or windows")
	ErrBlocked     = errors.New("cannot verify a focused, enabled accessible control")
	ErrActivation  = errors.New("accessible action failed or outcome unknown, do not retry")
)

//go:embed click.py
var helper string

// ClickLabel invokes a single exact, visible match in the focused PID.
// ErrActivation means the action may already have happened.
func ClickLabel(ctx context.Context, pid int, label string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	label = strings.TrimSpace(label)
	if label == "" || len(label) > 96 || !utf8.ValidString(label) || strings.ContainsRune(label, 0) {
		return ErrBlocked
	}
	_, err := invoke(ctx, pid, label)
	return err
}

// SelectTab returns the selected tab's opaque AT-SPI identity in the active
// browser window. A nonempty id selects that same tab if it still exists.
func SelectTab(ctx context.Context, pid int, id string) (string, error) {
	return invoke(ctx, pid, id, "tab")
}

// DocumentURL returns the current document address if exposed by AT-SPI.
func DocumentURL(ctx context.Context, pid int) string {
	address, _ := invoke(ctx, pid, "", "url")
	return address
}

func invoke(ctx context.Context, pid int, text string, args ...string) (string, error) {
	socket := busSocket()
	if pid <= 0 || socket == "" {
		return "", ErrUnavailable
	}
	run, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(run, "python3", append([]string{"-I", "-B", "-c", helper, socket, strconv.Itoa(pid)}, args...)...)
	cmd.Stdin = strings.NewReader(text)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	if err == nil {
		return strings.TrimSpace(string(out)), nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if cmd.Process == nil {
		return "", ErrUnavailable
	}
	switch cmd.ProcessState.ExitCode() {
	case 10:
		return "", ErrUnavailable
	case 11:
		return "", ErrNotFound
	case 12:
		return "", ErrAmbiguous
	case 13:
		return "", ErrBlocked
	default:
		// A timeout, crash or lost reply may follow a successful activation.
		return "", ErrActivation
	}
}

// Connecting to an existing local socket avoids starting the accessibility
// service. The AT-SPI launcher appends DISPLAY with the colon replaced by "_".
func busSocket() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if !filepath.IsAbs(dir) {
		return ""
	}
	display := strings.Replace(os.Getenv("DISPLAY"), ":", "_", 1)
	for _, suffix := range []string{display, ""} {
		if strings.ContainsAny(suffix, "/,;") {
			continue
		}
		path := filepath.Join(dir, "at-spi", "bus"+suffix)
		if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return path
		}
	}
	return ""
}
