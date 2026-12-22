package input

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
)

type heldCompositor interface {
	Dispatch(string) error
	Eval(string) error
	Binds() ([]hypr.Bind, error)
}

// Held sends application input with explicit modifiers. Hyprland combines
// modifiers across keyboards, including uinput and wtype virtual keyboards.
type Held struct {
	Context         context.Context
	Client          heldCompositor
	Wheel           func(dx, dy int) error
	DispatchBinding func(context.Context, hypr.Bind) error
}

func (h Held) Click(b Button, count int) error {
	code, err := b.code()
	if err != nil {
		return err
	}
	for i := range max(1, count) {
		if i > 0 {
			select {
			case <-h.Context.Done():
				return context.Cause(h.Context)
			case <-time.After(dblClickGap):
			}
		}
		if err := context.Cause(h.Context); err != nil {
			return err
		}
		if err := h.Client.Dispatch(fmt.Sprintf(`hl.dsp.send_shortcut({mods="",key="mouse:%d"})`, code)); err != nil {
			return err
		}
	}
	return nil
}

func (h Held) Press(b Button) error {
	if err := context.Cause(h.Context); err != nil {
		return err
	}
	if err := h.button(b, "down"); err != nil {
		return errors.Join(err, h.Release(b))
	}
	return nil
}

func (h Held) Release(b Button) error { return h.button(b, "up") }

func (h Held) button(b Button, state string) error {
	code, err := b.code()
	if err != nil {
		return err
	}
	return h.Client.Dispatch(fmt.Sprintf(`hl.dsp.send_key_state({mods="",key="mouse:%d",state=%q})`, code, state))
}

func (h Held) Scroll(dx, dy int) error {
	if err := context.Cause(h.Context); err != nil {
		return err
	}
	if dx == 0 && dy == 0 {
		return nil
	}
	if h.Wheel == nil {
		return errors.New("input: no wheel device")
	}
	binds, err := h.Client.Binds()
	if err != nil {
		return err
	}
	// Wheel events go through the compositor. Avoid dispatching a global
	// mouse binding (e.g. Super + wheel to switch workspace) by accident.
	var checks []string
	for _, b := range binds {
		switch strings.ToLower(b.Key) {
		case "mouse_up", "mouse_down":
			if dy == 0 {
				continue
			}
		case "mouse_left", "mouse_right":
			if dx == 0 {
				continue
			}
		default:
			continue
		}
		checks = append(checks, fmt.Sprintf("mods==%d", b.Modmask))
	}
	var guard string
	if len(checks) != 0 {
		guard = `local function mask(k,m) if hl.is_key_down(k.."_L") or hl.is_key_down(k.."_R") then return m end return 0 end
local mods=mask("Shift",1)+mask("Control",4)+mask("Alt",8)+mask("Super",64)
if ` + strings.Join(checks, " or ") + ` then error("wheel is bound to a desktop shortcut with the held modifiers") end
`
	}
	// A release of KEY_RESERVED (XKB 8) updates client modifiers without
	// typing a key, changing the real keyboard state or releasing the hold.
	if err := h.Client.Eval(guard + `hl.dispatch(hl.dsp.send_key_state({mods="",key="code:8",state="up"}))`); err != nil {
		return err
	}
	if err := context.Cause(h.Context); err != nil {
		return err
	}
	return h.Wheel(dx, dy)
}

// Shortcut identifies the same physical chord regardless of spelling,
// aliases and modifier order.
type Shortcut struct {
	mask int
	key  uint16
}

func ParseShortcut(combo string) (Shortcut, error) {
	codes, err := ParseCombo(combo)
	if err != nil {
		return Shortcut{}, err
	}
	var s Shortcut
	// A physical modifier can itself be a Hyprland target (ALT+Alt_R).
	// An explicit side distinguishes this from an incomplete chord.
	if i := strings.LastIndexByte(combo, '+'); i > 0 {
		target := strings.ToLower(strings.TrimSpace(combo[i+1:]))
		if strings.HasSuffix(target, "_r") || strings.HasSuffix(target, "_l") {
			if code, err := KeyCode(target); err == nil && isModifier(code) && codes[len(codes)-1] == code {
				s.key = code
				codes = codes[:len(codes)-1]
			}
		}
	}
	for _, code := range codes {
		switch code {
		case keyLeftMeta, keyRightMeta:
			s.mask |= 64
		case keyLeftShift, keyRightShift:
			s.mask |= 1
		case keyLeftAlt, keyRightAlt:
			s.mask |= 8
		case keyLeftCtrl, keyRightCtrl:
			s.mask |= 4
		default:
			if s.key != 0 {
				return Shortcut{}, errors.New("input: use one shortcut per key action")
			}
			s.key = code
		}
	}
	if s.key == 0 {
		return Shortcut{}, errors.New("input: shortcut needs a non-modifier key")
	}
	return s, nil
}

func (h Held) Combo(combo string) error {
	s, err := ParseShortcut(combo)
	if err != nil {
		return err
	}
	if err := context.Cause(h.Context); err != nil {
		return err
	}
	// send_shortcut targets a client, bypassing compositor bindings. Route
	// live desktop chords through the same dispatcher as Omarchy's menu.
	if h.DispatchBinding != nil {
		binds, err := h.Client.Binds()
		if err != nil {
			return err
		}
		if err := context.Cause(h.Context); err != nil {
			return err
		}
		for _, b := range binds {
			if b.Mouse || b.Release || b.Modmask != s.mask {
				continue
			}
			if other, e := ParseShortcut(b.Combo()); e == nil && other == s {
				return h.DispatchBinding(h.Context, b)
			}
		}
	}
	mods := strings.Join((hypr.Bind{Modmask: s.mask}).Modifiers(), " ")
	return h.Client.Dispatch(fmt.Sprintf(`hl.dsp.send_shortcut({mods=%q,key="code:%d"})`, mods, s.key+8))
}
