package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
)

// heldInput isolates agent actions from the keys holding push-to-talk open.
// Use the pointer's compositor connection so input reaches the same seat.
func (h *Hands) heldInput(ctx context.Context, keys Keyboard, typeText func(context.Context, string) error, appOnly bool) (Keyboard, func(context.Context, string) error) {
	var c *hypr.Client
	switch p := h.Pointer.(type) {
	case *hypr.Client:
		c = p
	case interface{ HeldInputClient() *hypr.Client }:
		c = p.HeldInputClient()
	}
	if c == nil {
		return keys, typeText
	}
	k := input.Held{Context: ctx, Client: c}
	if keys != nil {
		k.Wheel = keys.Scroll
	}
	if !appOnly {
		k.DispatchBinding = dispatchHeldBinding
	}
	return k, k.TypeText
}

// Hyprland's Lua bindings expose a display-only integer through "binds".
// Resolve the exact live chord using Omarchy's local dispatch records. Only
// data supplied by that menu can become a dispatcher or command argument.
func dispatchHeldBinding(ctx context.Context, bind hypr.Bind) error {
	const menu = "omarchy-menu-keybindings"
	records, err := heldBindingRecords(ctx, menu)
	if err != nil {
		return fmt.Errorf("read Omarchy bindings: %w", err)
	}
	dispatcher, arg, err := matchBinding(string(records), bind)
	if err != nil {
		return err
	}
	result, err := RunCommand(ctx, menu, "--dispatch", dispatcher, arg)
	if err != nil {
		return fmt.Errorf("dispatch %s: %w", bind.Combo(), err)
	}
	if reply := strings.TrimSpace(result); reply != "" && reply != "ok" {
		return fmt.Errorf("dispatch %s: %s", bind.Combo(), reply)
	}
	return nil
}

// On a cache miss the menu evaluates the user's Lua configuration. Omarchy's
// bind_hold treats an existing hold marker as a compositor restart and calls
// the release action. Expose just the command socket to that scan so it can
// read live bindings without consuming the real push-to-talk marker.
func heldBindingRecords(ctx context.Context, menu string) ([]byte, error) {
	rt, sig := os.Getenv("XDG_RUNTIME_DIR"), os.Getenv("HYPRLAND_INSTANCE_SIGNATURE")
	if !filepath.IsAbs(rt) || sig == "" || sig == "." || sig == ".." || filepath.Base(sig) != sig {
		return nil, fmt.Errorf("missing Hyprland runtime directory or instance signature")
	}
	tmp, err := os.MkdirTemp("/tmp", "od-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	dir := filepath.Join(tmp, "hypr", sig)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if err := os.Symlink(filepath.Join(rt, "hypr", sig, ".socket.sock"), filepath.Join(dir, ".socket.sock")); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, menu, "--records")
	cmd.Env = append(CommandEnv(), "XDG_RUNTIME_DIR="+tmp)
	return cmd.Output()
}

func matchBinding(records string, bind hypr.Bind) (string, string, error) {
	want, err := input.ParseShortcut(bind.Combo())
	if err != nil {
		return "", "", err
	}
	var dispatcher, arg string
	for line := range strings.SplitSeq(records, "\n") {
		label, meta, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		name, value, ok := strings.Cut(meta, "\t")
		if !ok || name == "" {
			continue
		}
		chords, _, ok := strings.Cut(label, " → ")
		if !ok {
			continue
		}
		for chord := range strings.SplitSeq(chords, " / ") {
			// The menu uses space-separated modifiers and a final " + ".
			parts := strings.Fields(strings.ReplaceAll(chord, " + ", " "))
			if len(parts) == 0 {
				continue
			}
			if parts[len(parts)-1] == "~" {
				parts[len(parts)-1] = "grave"
			}
			got, e := input.ParseShortcut(strings.Join(parts, "+"))
			if e != nil || got != want {
				continue
			}
			if dispatcher != "" && (dispatcher != name || arg != value) {
				return "", "", fmt.Errorf("ambiguous Omarchy shortcut %s", bind.Combo())
			}
			dispatcher, arg = name, value
		}
	}
	if dispatcher == "" {
		return "", "", fmt.Errorf("no dispatch record for Omarchy shortcut %s", bind.Combo())
	}
	return dispatcher, arg, nil
}
