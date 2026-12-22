package input

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ribeck18/omadive/internal/hypr"
)

type heldTestCompositor struct {
	binds    []hypr.Bind
	commands []string
	err      error
}

func (c *heldTestCompositor) Binds() ([]hypr.Bind, error) { return c.binds, nil }
func (c *heldTestCompositor) Dispatch(s string) error {
	c.commands = append(c.commands, s)
	return c.err
}
func (c *heldTestCompositor) Eval(s string) error { return c.Dispatch(s) }

func TestHeldShortcutsTargetAppOrExactDesktopBinding(t *testing.T) {
	c := &heldTestCompositor{binds: []hypr.Bind{
		{Modmask: 65, Key: "B", Description: "Browser"},
		{Modmask: 64, Key: "B", Description: "Other action"},
		{Modmask: 4, Key: "L", Release: true},
	}}
	var called []string
	h := Held{Context: t.Context(), Client: c, DispatchBinding: func(_ context.Context, b hypr.Bind) error {
		called = append(called, b.Description)
		return nil
	}}
	for _, key := range []string{"shift+meta+b", "Control+l", "Return", "ctrl+shift+z"} {
		if err := h.Combo(key); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(called, []string{"Browser"}) {
		t.Fatal(called)
	}
	want := []string{
		`hl.dsp.send_shortcut({mods="CTRL",key="code:46"})`,
		`hl.dsp.send_shortcut({mods="",key="code:36"})`,
		`hl.dsp.send_shortcut({mods="CTRL SHIFT",key="code:52"})`,
	}
	if !slices.Equal(c.commands, want) {
		t.Fatalf("app requests: %v", c.commands)
	}
	for _, bad := range []string{"ctrl", "a+b", `ctrl+l");hl.dispatch(hl.dsp.exit())`} {
		if err := h.Combo(bad); err == nil {
			t.Fatalf("accepted invalid shortcut %q", bad)
		}
	}
	if !slices.Equal(c.commands, want) {
		t.Fatal("invalid shortcut reached compositor")
	}
}

func TestHeldPointerAndTakeback(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := &heldTestCompositor{}
	h := Held{Context: ctx, Client: c}
	if err := h.Click(Right, 2); err != nil {
		t.Fatal(err)
	}
	if err := h.Press(Left); err != nil {
		t.Fatal(err)
	}
	cancel()
	if err := h.Release(Left); err != nil {
		t.Fatal(err)
	}
	if err := h.Click(Middle, 1); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := h.Combo("Return"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	want := []string{
		`hl.dsp.send_shortcut({mods="",key="mouse:273"})`,
		`hl.dsp.send_shortcut({mods="",key="mouse:273"})`,
		`hl.dsp.send_key_state({mods="",key="mouse:272",state="down"})`,
		`hl.dsp.send_key_state({mods="",key="mouse:272",state="up"})`,
	}
	if !slices.Equal(c.commands, want) {
		t.Fatal(c.commands)
	}
}

func TestHeldScrollSkipsConflictingBinding(t *testing.T) {
	c := &heldTestCompositor{binds: []hypr.Bind{{Modmask: 65, Key: "mouse_down"}}, err: errors.New("wheel is bound")}
	calls := 0
	h := Held{Context: t.Context(), Client: c, Wheel: func(dx, dy int) error {
		calls++
		if dx != 0 || dy != 5 {
			t.Errorf("unexpected wheel %d/%d", dx, dy)
		}
		return nil
	}}
	if err := h.Scroll(0, 5); !errors.Is(err, c.err) || calls != 0 || !strings.Contains(c.commands[0], "mods==65") {
		t.Fatal(err, c.commands, calls)
	}
	c.err = nil
	if err := h.Scroll(0, 5); err != nil || calls != 1 {
		t.Fatal(err, calls)
	}
}

func TestHeldTextNeverInterpolatesSourceIntoLua(t *testing.T) {
	keymap, dispatch := textBatch([]rune("H\né北\t\"});hl.dispatch("))
	for _, part := range []string{"U0048", "Return", "U00E9", "U5317", "Tab", "U0022"} {
		if !strings.Contains(keymap, part) {
			t.Fatalf("missing %s in keymap", part)
		}
	}
	if !strings.HasSuffix(keymap, "\x00") || strings.Contains(keymap, "hl.dispatch") || strings.Count(dispatch, "hl.dispatch") != 1 || !strings.Contains(dispatch, `mods=""`) {
		t.Fatalf("unexpected keyboard dispatch %q (%q)", dispatch, keymap)
	}
}

func TestHeldTextRequiresItsVirtualKeymap(t *testing.T) {
	t.Setenv("WAYLAND_DISPLAY", "")
	c := &heldTestCompositor{}
	h := Held{Context: t.Context(), Client: c}
	if err := h.TypeText(t.Context(), "secret"); err == nil || len(c.commands) > 0 {
		t.Fatal(err, c.commands)
	}
}

func TestOmarchySpecialShortcutKeys(t *testing.T) {
	for name, want := range map[string]Shortcut{
		"ALT+Alt_R":      {8, keyRightAlt},
		"XF86Calculator": {0, 140}, "XF86Display": {0, 227}, "XF86Eject": {0, 161},
		"XF86KbdLightOnOff": {0, 228}, "XF86KbdBrightnessDown": {0, 229}, "XF86KbdBrightnessUp": {0, 230},
		"XF86TouchpadToggle": {0, 0x212}, "XF86TouchpadOn": {0, 0x213}, "XF86TouchpadOff": {0, 0x214},
	} {
		if got, err := ParseShortcut(name); err != nil || got != want {
			t.Errorf("%s = %+v, %v", name, got, err)
		}
	}
}
