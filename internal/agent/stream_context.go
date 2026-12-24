package agent

import (
	"slices"

	"github.com/ribeck18/omadive/internal/input"
)

// trackContext notes when a successful action moved focus to an unseen place,
// and when a later one put it somewhere predictable again. Opening an app or
// page is not that: it may not have focus yet.
func (b *streamBatch) trackContext(a Action) {
	switch {
	case a.Op == "browser_type" && a.Submit:
		b.unseen = true
	case a.Op == "click":
		b.unseen = false // checked on the live desktop, and focuses its target
	case a.Op == "key":
		has := comboKeys(a.Keys)
		ctrl, super := has("ctrl", "ctrl_r"), has("super", "super_r")
		switch {
		case ctrl && has("return", "kp_enter"), // sends or submits
			(ctrl || super || has("alt", "alt_r")) && has("tab"),
			ctrl && !super && has("pageup", "pagedown", "1", "2", "3", "4", "5", "6", "7", "8", "9"),
			super && !has("shift", "shift_r") && has("left", "right", "up", "down", "0", "1", "2", "3", "4", "5", "6", "7", "8", "9"):
			b.unseen = true
		case ctrl && has("l", "t", "f"), super && has("space"):
			b.unseen = false // address bar, new tab, find, launcher
		}
	}
}

// blindInput reports whether an action changes whatever has focus, or relies on
// positions or element numbers from the screen before a switch. Moving around,
// further switches, checked clicks and done don't.
func blindInput(a Action) bool {
	switch a.Op {
	case "type", "browser_type", "browser_click", "drag", "hold_button":
		return true
	case "key", "hold_key":
		has := comboKeys(a.Keys)
		if has("super", "super_r") {
			return false
		}
		if has("ctrl", "ctrl_r", "alt", "alt_r") {
			return has("return", "kp_enter", "v", "x")
		}
		return !has("tab", "escape", "left", "right", "up", "down", "home", "end", "pageup", "pagedown",
			"f1", "f2", "f3", "f4", "f5", "f6", "f7", "f8", "f9", "f10", "f11", "f12")
	}
	return false
}

func comboKeys(combo string) func(...string) bool {
	codes, _ := input.ParseCombo(combo)
	return func(names ...string) bool {
		return slices.ContainsFunc(names, func(name string) bool {
			code, err := input.KeyCode(name)
			return err == nil && slices.Contains(codes, code)
		})
	}
}
