package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ribeck18/omadive/internal/input"
)

type holdStopModMask uint8

const (
	holdStopModShift holdStopModMask = 1 << iota
	holdStopModCtrl
	holdStopModAlt
	holdStopModSuper
	holdStopMod5
)

// Linux evdev keycodes matching internal/input/keys.go modifier definitions.
const (
	evdevLeftCtrl   uint16 = 29
	evdevLeftShift  uint16 = 42
	evdevRightShift uint16 = 54
	evdevLeftAlt    uint16 = 56
	evdevRightCtrl  uint16 = 97
	evdevRightAlt   uint16 = 100
	evdevLeftMeta   uint16 = 125
	evdevRightMeta  uint16 = 126
)

const (
	holdStopTimerGrace = 2 * time.Second
	holdStopTimerMax   = 5 * time.Minute
	holdStopRegistry   = "__omadive_hold_stop"
)

var (
	holdStopSeq   atomic.Uint64
	holdStopNonce = initHoldStopNonce()
)

func initHoldStopNonce() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("%x", time.Now().UnixNano())
}

func nextHoldStopID() string {
	return fmt.Sprintf("h%d_%s_%d", os.Getpid(), holdStopNonce, holdStopSeq.Add(1))
}

// protectStopDuringHold temporarily protects d.cfg.BindStop while a timed key
// hold keeps extra modifiers down on the virtual keyboard. On Hyprland 0.57.2,
// combined keyboard modifier masks must match a bind exactly, so holding
// Shift+W or Alt prevents Super+Ctrl+Escape from matching unless a temporary
// bind includes those extra modifiers.
//
// Each registration creates narrowly scoped temporary hl.bind handle(s) with no
// ignore_mods and removes only its own specific handle(s) on cleanup, backed by
// an independent Hyprland oneshot timer in case the daemon crashes mid-hold.
func (d *Daemon) protectStopDuringHold(ctx context.Context, combo string, duration time.Duration) (func(), error) {
	if ctx != nil {
		if err := context.Cause(ctx); err != nil {
			return nil, err
		}
	}
	if d == nil {
		return nil, nil
	}

	d.mu.Lock()
	stopBind := d.cfg.BindStop
	exe := d.exe
	d.mu.Unlock()
	hc := d.hypr

	chords, err := holdStopChords(stopBind, combo)
	if err != nil {
		return nil, err
	}
	if len(chords) == 0 || hc == nil {
		return nil, nil
	}

	id := nextHoldStopID()
	addLua := buildHoldStopAddLua(id, chords, holdStopCommand(exe), holdStopTimeoutMs(duration))
	removeLua := buildHoldStopRemoveLua(id)

	if err := hc.Eval(addLua); err != nil {
		return nil, fmt.Errorf("protect stop shortcut during hold: %w", err)
	}

	cleanup := sync.OnceFunc(func() {
		if err := hc.Eval(removeLua); err != nil {
			log.Printf("remove temporary stop bind %s: %v", id, err)
		}
	})
	if ctx != nil {
		if err := context.Cause(ctx); err != nil {
			cleanup()
			return nil, err
		}
	}
	return cleanup, nil
}

type parsedStopBind struct {
	tokens    []string
	insertAt  int
	mods      holdStopModMask
	validBind bool
}

// holdStopChords returns the temporary stop chord(s) needed while holding
// combo, or nil when no extra protection is needed (disabled stop shortcut,
// non-modifier hold, or all held modifiers already included in stopBind).
func holdStopChords(stopBind, combo string) ([]string, error) {
	if strings.TrimSpace(stopBind) == "" {
		return nil, nil
	}
	codes, err := input.ParseCombo(combo)
	if err != nil {
		return nil, err
	}
	baseMods, hasRightAlt := holdStopKeycodeMods(codes)
	if baseMods == 0 && !hasRightAlt {
		return nil, nil
	}

	parsed := parseHoldStopBind(stopBind)
	if !parsed.validBind {
		return nil, nil
	}

	var masks []holdStopModMask
	if !hasRightAlt {
		if extra := baseMods &^ parsed.mods; extra != 0 {
			masks = append(masks, extra)
		}
	} else {
		// Right Alt (evdev 100) activates ALT (Mod1) on plain layouts and
		// MOD5 (ISO_Level3_Shift) on AltGr layouts. Cover both without ever
		// merging them into one impossible chord.
		if extraAlt := (baseMods | holdStopModAlt) &^ parsed.mods; extraAlt != 0 {
			masks = append(masks, extraAlt)
		}
		if extraMod5 := (baseMods | holdStopMod5) &^ parsed.mods; extraMod5 != 0 && (len(masks) == 0 || extraMod5 != masks[0]) {
			masks = append(masks, extraMod5)
		}
	}
	if len(masks) == 0 {
		return nil, nil
	}

	chords := make([]string, 0, len(masks))
	for _, extra := range masks {
		chords = append(chords, parsed.withExtra(extra))
	}
	return chords, nil
}

func holdStopKeycodeMods(codes []uint16) (base holdStopModMask, hasRightAlt bool) {
	for _, c := range codes {
		switch c {
		case evdevLeftShift, evdevRightShift:
			base |= holdStopModShift
		case evdevLeftCtrl, evdevRightCtrl:
			base |= holdStopModCtrl
		case evdevLeftAlt:
			base |= holdStopModAlt
		case evdevRightAlt:
			hasRightAlt = true
		case evdevLeftMeta, evdevRightMeta:
			base |= holdStopModSuper
		}
	}
	return base, hasRightAlt
}

func parseHoldStopBind(raw string) parsedStopBind {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return parsedStopBind{}
	}
	parts := strings.Split(raw, "+")
	tokens := make([]string, 0, len(parts))
	var mods holdStopModMask
	firstNonMod := -1
	firstSided := -1
	for i, part := range parts {
		tok := strings.TrimSpace(part)
		if tok == "" {
			return parsedStopBind{}
		}
		if strings.HasPrefix(strings.ToLower(tok), "switch:") {
			return parsedStopBind{}
		}
		tokens = append(tokens, tok)
		m, isMod, sided := hyprStopTokenModifier(tok)
		if isMod {
			mods |= m
			if sided && firstSided < 0 {
				firstSided = i
			}
		} else if firstNonMod < 0 {
			firstNonMod = i
		}
	}
	// Hyprland requires at least one trigger (non-modifier or sided modifier).
	if firstNonMod < 0 && firstSided < 0 {
		return parsedStopBind{}
	}
	insertAt := firstNonMod
	if insertAt < 0 {
		insertAt = firstSided
	}
	return parsedStopBind{
		tokens:    tokens,
		insertAt:  insertAt,
		mods:      mods,
		validBind: true,
	}
}

func hyprStopTokenModifier(tok string) (mask holdStopModMask, isMod, sided bool) {
	switch strings.ToUpper(tok) {
	case "SHIFT":
		return holdStopModShift, true, false
	case "SHIFT_L", "SHIFT_R":
		return holdStopModShift, true, true
	case "CTRL", "CONTROL":
		return holdStopModCtrl, true, false
	case "CTRL_L", "CONTROL_L", "CTRL_R", "CONTROL_R":
		return holdStopModCtrl, true, true
	case "ALT", "MOD1":
		return holdStopModAlt, true, false
	case "ALT_L", "ALT_R":
		return holdStopModAlt, true, true
	case "SUPER", "WIN", "LOGO", "META", "MOD4":
		return holdStopModSuper, true, false
	case "SUPER_L", "SUPER_R":
		return holdStopModSuper, true, true
	case "MOD5":
		return holdStopMod5, true, false
	case "CAPS", "LOCK", "MOD2", "MOD3":
		return 0, true, false
	default:
		return 0, false, false
	}
}

func (p parsedStopBind) withExtra(extra holdStopModMask) string {
	extraNames := holdStopModNames(extra)
	out := make([]string, 0, len(p.tokens)+len(extraNames))
	out = append(out, p.tokens[:p.insertAt]...)
	out = append(out, extraNames...)
	out = append(out, p.tokens[p.insertAt:]...)
	return strings.Join(out, " + ")
}

func holdStopModNames(mask holdStopModMask) []string {
	var names []string
	if mask&holdStopModShift != 0 {
		names = append(names, "SHIFT")
	}
	if mask&holdStopModCtrl != 0 {
		names = append(names, "CTRL")
	}
	if mask&holdStopModAlt != 0 {
		names = append(names, "ALT")
	}
	if mask&holdStopModSuper != 0 {
		names = append(names, "SUPER")
	}
	if mask&holdStopMod5 != 0 {
		names = append(names, "MOD5")
	}
	return names
}

func holdStopTimeoutMs(duration time.Duration) int {
	if duration < 0 {
		duration = 0
	}
	if duration >= holdStopTimerMax-holdStopTimerGrace {
		return int(holdStopTimerMax / time.Millisecond)
	}
	total := duration + holdStopTimerGrace
	ms := int((total + time.Millisecond - 1) / time.Millisecond)
	if ms < 1 {
		return 1
	}
	return ms
}

func holdStopCommand(exe string) string {
	if exe == "" {
		exe = "omadive"
	}
	return quoteHoldStopShellArg(exe) + " stop"
}

func quoteHoldStopShellArg(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func quoteHoldStopLuaString(s string) string {
	var sb strings.Builder
	sb.Grow(len(s) + 2)
	sb.WriteByte('"')
	for i := 0; i < len(s); i++ {
		b := s[i]
		switch b {
		case '\\':
			sb.WriteString(`\\`)
		case '"':
			sb.WriteString(`\"`)
		case '\n':
			sb.WriteString(`\n`)
		case '\r':
			sb.WriteString(`\r`)
		case '\t':
			sb.WriteString(`\t`)
		default:
			if b < 0x20 || b == 0x7f {
				fmt.Fprintf(&sb, `\x%02x`, b)
			} else {
				sb.WriteByte(b)
			}
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

// buildHoldStopAddLua generates single-line Lua 5.5 code that registers the
// temporary stop bind handle(s) and an independent oneshot expiration timer
// under a unique lifetime ID. Expired handles are detected via tostring()
// before any field/method access (matching Omarchy's utilities.lua guard).
func buildHoldStopAddLua(id string, chords []string, cmd string, timeoutMs int) string {
	if timeoutMs < 1 {
		timeoutMs = 1
	}
	var sb strings.Builder
	fmt.Fprintf(&sb,
		`do local id=%s; local reg=_G[%s]; if type(reg)~="table" then reg={}; _G[%s]=reg end; `+
			`local entry={binds={}}; `+
			`local function drop(from_timer) `+
			`if reg[id]==entry then reg[id]=nil end; `+
			`local tm=entry.timer; entry.timer=nil; `+
			`if not from_timer and tm~=nil and tostring(tm)~="HL.Timer(expired)" then `+
			`pcall(function() if type(tm.set_enabled)=="function" then tm:set_enabled(false) end end) `+
			`end; `+
			`local binds=entry.binds; entry.binds=nil; `+
			`if type(binds)=="table" then `+
			`for i=1,#binds do local b=binds[i]; `+
			`if b~=nil and tostring(b)~="HL.Keybind(expired)" then `+
			`pcall(function() if type(b.remove)=="function" then b:remove() elseif type(b.set_enabled)=="function" then b:set_enabled(false) end end) `+
			`end end end end; `+
			`entry.cleanup=function() drop(false) end; `+
			`local ok,err=pcall(function() local cmd=%s; `,
		quoteHoldStopLuaString(id),
		quoteHoldStopLuaString(holdStopRegistry),
		quoteHoldStopLuaString(holdStopRegistry),
		quoteHoldStopLuaString(cmd),
	)
	for i, chord := range chords {
		fmt.Fprintf(&sb,
			`local b%d=hl.bind(%s, hl.dsp.exec_cmd(cmd)); if b%d==nil then error("hl.bind returned nil") end; entry.binds[#entry.binds+1]=b%d; `,
			i+1, quoteHoldStopLuaString(chord), i+1, i+1,
		)
	}
	fmt.Fprintf(&sb,
		`local tm=hl.timer(function() drop(true) end, {timeout=%d, type="oneshot"}); if tm==nil then error("hl.timer returned nil") end; entry.timer=tm end); `+
			`if not ok then drop(false); error(err) end; `+
			`reg[id]=entry end`,
		timeoutMs,
	)
	return sb.String()
}

// buildHoldStopRemoveLua generates single-line Lua 5.5 code that removes only
// the specific temporary handle(s) and cancels the timer associated with id.
func buildHoldStopRemoveLua(id string) string {
	qid := quoteHoldStopLuaString(id)
	qreg := quoteHoldStopLuaString(holdStopRegistry)
	return fmt.Sprintf(
		`do local reg=_G[%s]; if type(reg)~="table" then return end; local entry=reg[%s]; if type(entry)=="table" then reg[%s]=nil; if type(entry.cleanup)=="function" then pcall(entry.cleanup) end end end`,
		qreg, qid, qid,
	)
}
