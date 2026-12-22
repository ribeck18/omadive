package agent

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ribeck18/omadive/internal/hypr"
)

func TestMatchHeldOmarchyBinding(t *testing.T) {
	records := "SUPER + B                          → Notes\texec\tnotes\n" +
		"SUPER SHIFT + B                    → Browser\texec\tomarchy-launch-browser\n" +
		"SUPER + W / SUPER + Q              → Close window\tlua\thl.dsp.window.close()\n" +
		"SUPER + MINUS                      → Zoom out\tsendshortcut\tCTRL,minus,\n"
	for _, tc := range []struct {
		bind      hypr.Bind
		name, arg string
	}{
		{hypr.Bind{Modmask: 65, Key: "B"}, "exec", "omarchy-launch-browser"},
		{hypr.Bind{Modmask: 64, Key: "Q"}, "lua", "hl.dsp.window.close()"},
		{hypr.Bind{Modmask: 64, Keycode: 20}, "sendshortcut", "CTRL,minus,"},
	} {
		name, arg, err := matchBinding(records, tc.bind)
		if name != tc.name || arg != tc.arg || err != nil {
			t.Fatalf("%s: got %q %q %v", tc.bind.Combo(), name, arg, err)
		}
	}
	bind := hypr.Bind{Modmask: 64, Key: "B"}
	for _, bad := range []string{"", records + "SUPER + B → Other action\texec\tother\n"} {
		if _, _, err := matchBinding(bad, bind); err == nil {
			t.Fatal("accepted missing or ambiguous binding")
		}
	}
}

func TestOmarchyMenuScanDoesNotConsumeHold(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "hypr", "test")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{".socket.sock", "hold"} {
		if err := os.WriteFile(filepath.Join(dir, file), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", root)
	t.Setenv("XDG_RUNTIME_DIR", root)
	t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", "test")
	// Simulate the menu scanning Lua configuration, then dispatching a
	// shortcut. Only the latter must see the user's actual runtime dir.
	const menu = `#!/bin/sh
set -eu
dir="$XDG_RUNTIME_DIR/hypr/$HYPRLAND_INSTANCE_SIGNATURE"
test -e "$dir/.socket.sock"
case "$1" in
  --records)
    test ! -e "$dir/hold"
    printf 'SUPER SHIFT + B → Browser\texec\tomarchy-launch-browser --arg\n'
    ;;
  --dispatch)
    test -e "$dir/hold"
    test "$2" = exec
    test "$3" = 'omarchy-launch-browser --arg'
    printf ok
    ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(root, "omarchy-menu-keybindings"), []byte(menu), 0700); err != nil {
		t.Fatal(err)
	}
	if err := dispatchHeldBinding(t.Context(), hypr.Bind{Modmask: 65, Key: "B"}); err != nil {
		t.Fatal(err)
	}
}
