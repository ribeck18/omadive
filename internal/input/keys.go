package input

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// evdev key codes (linux/input-event-codes.h).
const (
	keyEsc        = 1
	keyLeftCtrl   = 29
	keyLeftShift  = 42
	keyRightShift = 54
	keyLeftAlt    = 56
	keyRightCtrl  = 97
	keyRightAlt   = 100
	keyLeftMeta   = 125
	keyRightMeta  = 126

	btnLeft   = 0x110
	btnRight  = 0x111
	btnMiddle = 0x112
)

var keyNames = map[string]uint16{
	// modifiers
	"super": keyLeftMeta, "meta": keyLeftMeta, "win": keyLeftMeta, "cmd": keyLeftMeta, "super_l": keyLeftMeta, "meta_l": keyLeftMeta,
	"super_r": keyRightMeta, "meta_r": keyRightMeta, "win_r": keyRightMeta,
	"ctrl": keyLeftCtrl, "control": keyLeftCtrl, "ctrl_l": keyLeftCtrl, "control_l": keyLeftCtrl,
	"ctrl_r": keyRightCtrl, "control_r": keyRightCtrl,
	"alt": keyLeftAlt, "alt_l": keyLeftAlt, "alt_r": keyRightAlt, "altgr": keyRightAlt, "option": keyLeftAlt,
	"shift": keyLeftShift, "shift_l": keyLeftShift, "shift_r": keyRightShift,

	// editing / navigation
	"return": 28, "enter": 28, "kp_enter": 96,
	"escape": keyEsc, "esc": keyEsc,
	"tab": 15, "backspace": 14, "delete": 111, "del": 111, "insert": 110, "ins": 110,
	"space": 57, "home": 102, "end": 107,
	"page_up": 104, "pageup": 104, "prior": 104, "pgup": 104,
	"page_down": 109, "pagedown": 109, "next": 109, "pgdn": 109,
	"left": 105, "right": 106, "up": 103, "down": 108,
	"print": 99, "printscreen": 99, "sysrq": 99,
	"caps_lock": 58, "capslock": 58, "num_lock": 69, "scroll_lock": 70, "pause": 119, "menu": 127,

	// punctuation: names and symbols
	"minus": 12, "-": 12, "equal": 13, "=": 13,
	"bracketleft": 26, "[": 26, "bracketright": 27, "]": 27,
	"semicolon": 39, ";": 39, "apostrophe": 40, "'": 40, "quoteright": 40,
	"grave": 41, "`": 41, "quoteleft": 41,
	"backslash": 43, "\\": 43, "comma": 51, ",": 51, "period": 52, ".": 52, "slash": 53, "/": 53,
	"plus": 78, "kp_add": 78, "kp_subtract": 74, "kp_multiply": 55, "kp_divide": 98, "asterisk": 55,

	// media
	"xf86audioraisevolume": 115, "xf86audiolowervolume": 114, "xf86audiomute": 113,
	"xf86audiomicmute": 248,
	"xf86audioplay":    200, "xf86audiopause": 201, "xf86audiostop": 166,
	"xf86audionext": 163, "xf86audioprev": 165,
	"xf86monbrightnessup": 225, "xf86monbrightnessdown": 224,
	"xf86poweroff": 116, "xf86sleep": 142,
	"xf86calculator": 140, "xf86eject": 161, "xf86display": 227,
	"xf86kbdlightonoff": 228, "xf86kbdbrightnessdown": 229, "xf86kbdbrightnessup": 230,
	"xf86touchpadtoggle": 0x212, "xf86touchpadon": 0x213, "xf86touchpadoff": 0x214,
}

func init() {
	letters := "qwertyuiop"
	for i, c := range letters {
		keyNames[string(c)] = uint16(16 + i)
	}
	for i, c := range "asdfghjkl" {
		keyNames[string(c)] = uint16(30 + i)
	}
	for i, c := range "zxcvbnm" {
		keyNames[string(c)] = uint16(44 + i)
	}
	for i := 1; i <= 9; i++ {
		keyNames[strconv.Itoa(i)] = uint16(1 + i)
	}
	keyNames["0"] = 11
	for i := 1; i <= 10; i++ {
		keyNames["f"+strconv.Itoa(i)] = uint16(58 + i)
	}
	keyNames["f11"] = 87
	keyNames["f12"] = 88
	for i := 13; i <= 24; i++ {
		keyNames["f"+strconv.Itoa(i)] = uint16(183 + i - 13)
	}
	for i := 0; i <= 9; i++ { // keypad digits
		codes := []uint16{82, 79, 80, 81, 75, 76, 77, 71, 72, 73}
		keyNames["kp_"+strconv.Itoa(i)] = codes[i]
	}
}

func isModifier(c uint16) bool {
	switch c {
	case keyLeftCtrl, keyRightCtrl, keyLeftShift, keyRightShift, keyLeftAlt, keyRightAlt, keyLeftMeta, keyRightMeta:
		return true
	}
	return false
}

// KeyCode resolves one key name to an evdev code. It accepts the names listed
// in ParseCombo plus Hyprland's "code:N" (an xkb keycode, i.e. evdev+8).
func KeyCode(name string) (uint16, error) {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return 0, fmt.Errorf("input: empty key name")
	}
	if c, ok := keyNames[n]; ok {
		return c, nil
	}
	if strings.HasPrefix(n, "code:") {
		v, err := strconv.Atoi(n[5:])
		if err != nil || v < 9 || v > 255+8 {
			return 0, fmt.Errorf("input: bad keycode %q", name)
		}
		return uint16(v - 8), nil
	}
	return 0, fmt.Errorf("input: unknown key %q", name)
}

// ParseCombo parses "super+shift+t" into evdev codes, modifiers first (in the
// order given), then the remaining keys. Names are case-insensitive.
func ParseCombo(s string) ([]uint16, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("input: empty combo")
	}
	parts := strings.Split(s, "+")
	// "ctrl++" => the '+' key; a lone "+" too.
	if len(parts) >= 2 && parts[len(parts)-1] == "" && parts[len(parts)-2] == "" {
		parts = append(parts[:len(parts)-2], "plus")
	} else if s == "+" {
		parts = []string{"plus"}
	}
	var codes []uint16
	for _, p := range parts {
		c, err := KeyCode(p)
		if err != nil {
			return nil, err
		}
		codes = append(codes, c)
	}
	sort.SliceStable(codes, func(i, j int) bool { return isModifier(codes[i]) && !isModifier(codes[j]) })
	return codes, nil
}
