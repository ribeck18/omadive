package agent

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/stream"
)

const (
	maxFastWaitMs        = int(maxTimeWait / time.Millisecond)
	defaultScrollNotches = 5
	maxScrollNotches     = 50
)

// ParseFastCommand parses one complete plain-text fast-loop command line into a
// validated EventToolCall (with ID left empty for the caller). Only blank lines
// return a zero Event and nil error; markdown fences, comments, bullets, and
// malformed commands return an error so the caller does not silently treat them
// as a no-op.
func ParseFastCommand(line string) (stream.Event, error) {
	raw := strings.TrimSuffix(line, "\n")
	raw = strings.TrimSuffix(raw, "\r")
	if strings.ContainsAny(raw, "\r\n\x00") {
		return stream.Event{}, fmt.Errorf("fast command must be a single line")
	}
	trimmedLeft := strings.TrimLeft(raw, " \t")
	if trimmedLeft == "" {
		return stream.Event{}, nil
	}

	cmd, rawRest, hasSep := cutSingleSep(trimmedLeft)
	cmd = strings.ToLower(cmd)
	rest := strings.TrimSpace(rawRest)

	switch cmd {
	case "wait":
		if rest == "" {
			return fastEvent("yield", nil)
		}
		ms, err := parseFastMs(rest, 1, maxFastWaitMs)
		if err != nil {
			return stream.Event{}, fmt.Errorf("wait takes milliseconds (1..%d): %w", maxFastWaitMs, err)
		}
		return fastEvent("wait", struct {
			Mode       string  `json:"mode"`
			MaxSeconds float64 `json:"max_seconds"`
		}{Mode: "time", MaxSeconds: float64(ms) / 1000})

	case "escalate":
		if rest != "" {
			return stream.Event{}, fmt.Errorf("escalate takes no arguments")
		}
		return fastEvent("escalate", nil)

	case "done":
		if rest == "" {
			return fastEvent("done", nil)
		}
		return fastEvent("done", struct {
			Say string `json:"say"`
		}{Say: rest})

	case "say":
		if rest == "" {
			return stream.Event{}, fmt.Errorf("say needs text")
		}
		return fastEvent("reply", struct {
			Text string `json:"text"`
		}{Text: rest})

	case "click", "double_click", "right_click", "middle_click":
		x, y, label, err := takePointAndTail(rest)
		if err != nil {
			return stream.Event{}, fmt.Errorf("%s takes x y [label]: %w", cmd, err)
		}
		if label != "" && !validTarget(label) {
			return stream.Event{}, fmt.Errorf("%s label is invalid", cmd)
		}
		payload := struct {
			X      float64 `json:"x"`
			Y      float64 `json:"y"`
			Label  string  `json:"label,omitempty"`
			Button string  `json:"button,omitempty"`
			Count  int     `json:"count,omitempty"`
		}{X: x, Y: y, Label: label}
		switch cmd {
		case "double_click":
			payload.Count = 2
		case "right_click":
			payload.Button = "right"
		case "middle_click":
			payload.Button = "middle"
		}
		return fastEvent("click", payload)

	case "click_icon":
		x, y, desc, err := takePointAndTail(rest)
		if err != nil {
			return stream.Event{}, fmt.Errorf("click_icon takes x y description: %w", err)
		}
		if !validTarget(desc) {
			return stream.Event{}, fmt.Errorf("click_icon needs a visual description")
		}
		return fastEvent("click_icon", struct {
			X      float64 `json:"x"`
			Y      float64 `json:"y"`
			Target string  `json:"target"`
		}{X: x, Y: y, Target: desc})

	case "move":
		x, y, tail, err := takePointAndTail(rest)
		if err != nil || tail != "" {
			return stream.Event{}, fmt.Errorf("move takes x y in 0..1000")
		}
		return fastEvent("move", struct {
			X float64 `json:"x"`
			Y float64 `json:"y"`
		}{X: x, Y: y})

	case "drag":
		x1, y1, tail, err := takePointAndTail(rest)
		if err != nil {
			return stream.Event{}, fmt.Errorf("drag takes x1 y1 x2 y2: %w", err)
		}
		x2, y2, tail2, err := takePointAndTail(tail)
		if err != nil || tail2 != "" {
			return stream.Event{}, fmt.Errorf("drag takes x1 y1 x2 y2 in 0..1000")
		}
		return fastEvent("drag", struct {
			X1 float64 `json:"x1"`
			Y1 float64 `json:"y1"`
			X2 float64 `json:"x2"`
			Y2 float64 `json:"y2"`
		}{X1: x1, Y1: y1, X2: x2, Y2: y2})

	case "scroll":
		return parseFastScroll(rest)

	case "elements":
		if rest != "" {
			return stream.Event{}, fmt.Errorf("elements takes no arguments")
		}
		return fastEvent("browser", struct {
			Op string `json:"op"`
		}{Op: "elements"})

	case "bclick":
		tok, tail := takeToken(rest)
		if tok == "" || tail != "" {
			return stream.Event{}, fmt.Errorf("bclick takes an element number")
		}
		n, err := parseStrictInt(tok, 0, math.MaxInt32)
		if err != nil {
			return stream.Event{}, fmt.Errorf("bclick element: %w", err)
		}
		return fastEvent("browser", struct {
			Op      string `json:"op"`
			Element int    `json:"element"`
		}{Op: "click", Element: n})

	case "btype", "bsubmit":
		if !hasSep {
			return stream.Event{}, fmt.Errorf("%s takes an element number and text", cmd)
		}
		tok, rawText, hasTextSep := cutSingleSep(strings.TrimLeft(rawRest, " \t"))
		if tok == "" {
			return stream.Event{}, fmt.Errorf("%s takes an element number and text", cmd)
		}
		n, err := parseStrictInt(tok, 0, math.MaxInt32)
		if err != nil {
			return stream.Event{}, fmt.Errorf("%s element: %w", cmd, err)
		}
		if !hasTextSep || rawText == "" {
			return stream.Event{}, fmt.Errorf("%s needs text", cmd)
		}
		return fastEvent("browser", struct {
			Op      string `json:"op"`
			Element int    `json:"element"`
			Text    string `json:"text"`
			Submit  bool   `json:"submit,omitempty"`
		}{Op: "type", Element: n, Text: unescapeText(rawText), Submit: cmd == "bsubmit"})

	case "type":
		if !hasSep || rawRest == "" {
			return stream.Event{}, fmt.Errorf("type needs text")
		}
		return fastEvent("type", struct {
			Text string `json:"text"`
		}{Text: unescapeText(rawRest)})

	case "copy", "clipboard":
		if !hasSep || rawRest == "" {
			return stream.Event{}, fmt.Errorf("%s needs text", cmd)
		}
		return fastEvent("clipboard", struct {
			Text string `json:"text"`
		}{Text: unescapeText(rawRest)})

	case "hold":
		return parseFastHold(rest)

	case "monitors":
		if rest != "" {
			return stream.Event{}, fmt.Errorf("monitors takes no arguments")
		}
		return fastEvent("monitors", nil)

	case "monitor":
		target, tail := takeToken(rest)
		if target == "" || tail != "" || len(target) > 128 {
			return stream.Event{}, fmt.Errorf("monitor takes one name, id or direction")
		}
		return fastEvent("monitor", struct {
			Target string `json:"target"`
		}{Target: target})

	case "draw":
		return parseFastDraw(rest)

	case "key", "keys", "press":
		return parseFastKey(rest)

	case "launch", "open", "open_url", "goto", "new_window", "nav", "navigate", "omarchy", "shell", "eval":
		canonical := cmd
		if rest != "" {
			canonical += " " + rest
		}
		pl := parseLine(canonical)
		if pl.kind != lineAction {
			msg := pl.text
			if msg == "" {
				msg = fmt.Sprintf("invalid %s command", cmd)
			}
			return stream.Event{}, fmt.Errorf("%s", msg)
		}
		return fastTextAction(pl.act)
	}

	return stream.Event{}, fmt.Errorf("unknown command %q", clip(strings.TrimSpace(raw), 60))
}

func fastTextAction(a Action) (stream.Event, error) {
	switch a.Op {
	case "launch":
		return fastEvent("launch", struct {
			App string `json:"app"`
		}{App: a.App})
	case "open_url":
		return fastEvent("open_url", struct {
			URL string `json:"url"`
		}{URL: a.URL})
	case "browser_new_window":
		return fastEvent("browser", struct {
			Op  string `json:"op"`
			URL string `json:"url,omitempty"`
		}{Op: "new_window", URL: a.URL})
	case "browser_navigate":
		return fastEvent("browser", struct {
			Op  string `json:"op"`
			URL string `json:"url"`
		}{Op: "navigate", URL: a.URL})
	case "omarchy":
		return fastEvent("omarchy", struct {
			Command string `json:"command"`
		}{Command: strings.TrimSpace(a.Command)})
	case "shell":
		return fastEvent("shell", struct {
			Command string `json:"command"`
		}{Command: a.Command})
	case "browser_eval":
		return fastEvent("browser", struct {
			Op string `json:"op"`
			JS string `json:"js"`
		}{Op: "eval", JS: a.JS})
	default:
		return stream.Event{}, fmt.Errorf("unsupported command op %q", a.Op)
	}
}

func parseFastKey(rest string) (stream.Event, error) {
	if rest == "" {
		return stream.Event{}, fmt.Errorf("key needs a combo")
	}
	combo, rem := takeToken(rest)
	if rem == "" {
		return fastEvent("key", struct {
			Combo string `json:"combo"`
		}{Combo: combo})
	}
	prefix, last := splitLastToken(rest)
	signedCount := len(last) > 1 && last[0] == '+' && func() bool {
		_, err := parseStrictInt(last[1:], 0, math.MaxInt)
		return err == nil && !allModifiers(prefix)
	}()
	if !signedCount {
		if _, err := input.ParseCombo(rest); err == nil {
			return fastEvent("key", struct {
				Combo string `json:"combo"`
			}{Combo: rest})
		}
	}
	if _, err := input.ParseCombo(prefix); err != nil {
		return stream.Event{}, fmt.Errorf("invalid key combo %q: %w", prefix, err)
	}
	count, err := parseStrictInt(last, 1, maxKeyRepeat)
	if err != nil {
		return stream.Event{}, fmt.Errorf("key count must be 1..%d: %w", maxKeyRepeat, err)
	}
	payload := struct {
		Combo string `json:"combo"`
		Count int    `json:"count,omitempty"`
	}{Combo: prefix}
	if count > 1 {
		payload.Count = count
	}
	return fastEvent("key", payload)
}

func allModifiers(combo string) bool {
	codes, err := input.ParseCombo(combo)
	if err != nil || len(codes) == 0 {
		return false
	}
	for _, code := range codes {
		isMod := false
		for _, name := range []string{"ctrl", "ctrl_r", "shift", "shift_r", "alt", "alt_r", "super", "super_r"} {
			if mod, err := input.KeyCode(name); err == nil && code == mod {
				isMod = true
				break
			}
		}
		if !isMod {
			return false
		}
	}
	return true
}

func splitLastToken(s string) (prefix, last string) {
	s = strings.TrimRight(s, " \t")
	i := strings.LastIndexAny(s, " \t")
	if i < 0 {
		return "", s
	}
	return strings.TrimRight(s[:i], " \t"), s[i+1:]
}

func parseFastScroll(rest string) (stream.Event, error) {
	dir, rem := takeToken(rest)
	if dir == "" {
		return stream.Event{}, fmt.Errorf("scroll takes direction [amount] [x y]")
	}
	dir = strings.ToLower(dir)
	switch dir {
	case "up", "down", "left", "right":
	default:
		return stream.Event{}, fmt.Errorf("scroll direction must be up, down, left or right")
	}

	amount := defaultScrollNotches
	var x, y *float64
	if rem != "" {
		t1, rem1 := takeToken(rem)
		if rem1 == "" {
			if strings.Contains(t1, ",") {
				px, py, tail, err := takePointAndTail(rem)
				if err != nil || tail != "" {
					return stream.Event{}, fmt.Errorf("scroll position needs x y in 0..1000")
				}
				x, y = &px, &py
			} else {
				n, err := parseStrictInt(t1, 1, maxScrollNotches)
				if err != nil {
					return stream.Event{}, fmt.Errorf("scroll amount must be 1..%d: %w", maxScrollNotches, err)
				}
				amount = n
			}
		} else {
			t2, rem2 := takeToken(rem1)
			if rem2 == "" && !strings.Contains(t2, ",") {
				px, py, tail, err := takePointAndTail(rem)
				if err != nil || tail != "" {
					return stream.Event{}, fmt.Errorf("scroll position needs x y in 0..1000")
				}
				x, y = &px, &py
			} else {
				n, err := parseStrictInt(t1, 1, maxScrollNotches)
				if err != nil {
					return stream.Event{}, fmt.Errorf("scroll amount must be 1..%d: %w", maxScrollNotches, err)
				}
				px, py, tail, err := takePointAndTail(rem1)
				if err != nil || tail != "" {
					return stream.Event{}, fmt.Errorf("scroll takes direction [amount] [x y]")
				}
				amount = n
				x, y = &px, &py
			}
		}
	}

	var dx, dy int
	switch dir {
	case "up":
		dy = -amount
	case "down":
		dy = amount
	case "left":
		dx = -amount
	case "right":
		dx = amount
	}
	return fastEvent("scroll", struct {
		DX int      `json:"dx"`
		DY int      `json:"dy"`
		X  *float64 `json:"x,omitempty"`
		Y  *float64 `json:"y,omitempty"`
	}{DX: dx, DY: dy, X: x, Y: y})
}

func parseFastHold(rest string) (stream.Event, error) {
	kind, rem := takeToken(rest)
	switch strings.ToLower(kind) {
	case "key":
		combo, msPart := takeToken(rem)
		if combo == "" || msPart == "" {
			return stream.Event{}, fmt.Errorf("hold key takes COMBO MS")
		}
		ms, err := parseFastMs(msPart, minHoldMs, maxHoldMs)
		if err != nil {
			return stream.Event{}, fmt.Errorf("hold key duration must be %d..%d ms: %w", minHoldMs, maxHoldMs, err)
		}
		return fastEvent("hold_key", struct {
			Combo string `json:"combo"`
			Ms    int    `json:"ms"`
		}{Combo: combo, Ms: ms})
	case "button":
		btn, msPart := takeToken(rem)
		btn = strings.ToLower(btn)
		switch btn {
		case "left", "right", "middle":
		default:
			return stream.Event{}, fmt.Errorf("hold button takes left|right|middle MS")
		}
		if msPart == "" {
			return stream.Event{}, fmt.Errorf("hold button takes left|right|middle MS")
		}
		ms, err := parseFastMs(msPart, minHoldMs, maxHoldMs)
		if err != nil {
			return stream.Event{}, fmt.Errorf("hold button duration must be %d..%d ms: %w", minHoldMs, maxHoldMs, err)
		}
		return fastEvent("hold_button", struct {
			Button string `json:"button"`
			Ms     int    `json:"ms"`
		}{Button: btn, Ms: ms})
	default:
		return stream.Event{}, fmt.Errorf("hold takes key COMBO MS or button left|right|middle MS")
	}
}

func parseFastDraw(rest string) (stream.Event, error) {
	shape, rem := takeToken(rest)
	shape = strings.ToLower(shape)
	if shape == "clear" {
		if rem != "" {
			return stream.Event{}, fmt.Errorf("draw clear takes no arguments")
		}
		return fastEvent("draw", struct {
			Shape string `json:"shape"`
		}{Shape: "clear"})
	}
	switch shape {
	case "line", "arrow", "box", "circle":
	default:
		return stream.Event{}, fmt.Errorf("draw takes line|arrow|box|circle X1 Y1 X2 Y2 or draw clear")
	}
	x1, y1, tail, err := takePointAndTail(rem)
	if err != nil {
		return stream.Event{}, fmt.Errorf("draw %s takes x1 y1 x2 y2: %w", shape, err)
	}
	x2, y2, tail2, err := takePointAndTail(tail)
	if err != nil || tail2 != "" {
		return stream.Event{}, fmt.Errorf("draw %s takes x1 y1 x2 y2 in 0..1000", shape)
	}
	return fastEvent("draw", struct {
		Shape string  `json:"shape"`
		X1    float64 `json:"x1"`
		Y1    float64 `json:"y1"`
		X2    float64 `json:"x2"`
		Y2    float64 `json:"y2"`
	}{Shape: shape, X1: x1, Y1: y1, X2: x2, Y2: y2})
}

func fastEvent(name string, payload any) (stream.Event, error) {
	var args json.RawMessage
	if payload == nil {
		args = json.RawMessage("{}")
	} else {
		b, err := json.Marshal(payload)
		if err != nil {
			return stream.Event{}, err
		}
		args = b
	}
	if _, err := ParseStreamTool(name, args); err != nil {
		return stream.Event{}, err
	}
	return stream.Event{Kind: stream.EventToolCall, Name: name, Args: args}, nil
}

func cutSingleSep(s string) (head, rest string, ok bool) {
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+1:], true
}

func takeToken(s string) (tok, rem string) {
	s = strings.TrimLeft(s, " \t")
	if s == "" {
		return "", ""
	}
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, ""
	}
	return s[:i], strings.TrimLeft(s[i:], " \t")
}

func takePointAndTail(s string) (x, y float64, tail string, err error) {
	t1, rem := takeToken(s)
	if t1 == "" {
		return 0, 0, "", fmt.Errorf("missing coordinates")
	}
	var xs, ys string
	if a, b, ok := strings.Cut(t1, ","); ok && b != "" {
		xs, ys, tail = a, b, rem
	} else {
		xs = strings.TrimSuffix(t1, ",")
		ys, tail = takeToken(rem)
	}
	if ys == "" {
		return 0, 0, "", fmt.Errorf("needs x y in 0..1000")
	}
	x, err = parseStrictCoord(xs)
	if err != nil {
		return 0, 0, "", fmt.Errorf("invalid x %q: %w", xs, err)
	}
	y, err = parseStrictCoord(ys)
	if err != nil {
		return 0, 0, "", fmt.Errorf("invalid y %q: %w", ys, err)
	}
	return x, y, strings.TrimSpace(tail), nil
}

func parseStrictCoord(s string) (float64, error) {
	if s == "" || s[0] == '.' || s[len(s)-1] == '.' {
		return 0, fmt.Errorf("malformed number")
	}
	digits, dots := 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c == '.':
			dots++
			if dots > 1 {
				return 0, fmt.Errorf("malformed number")
			}
		default:
			return 0, fmt.Errorf("malformed number")
		}
	}
	if digits == 0 {
		return 0, fmt.Errorf("malformed number")
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1000 {
		return 0, fmt.Errorf("coordinate must be in 0..1000")
	}
	return v, nil
}

func parseStrictInt(s string, minVal, maxVal int) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("empty integer")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("not a non-negative integer: %q", s)
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < minVal || v > maxVal {
		return 0, fmt.Errorf("integer must be in %d..%d", minVal, maxVal)
	}
	return v, nil
}

func parseFastMs(s string, minVal, maxVal int) (int, error) {
	f := strings.Fields(s)
	switch len(f) {
	case 1:
		return parseStrictInt(strings.TrimSuffix(f[0], "ms"), minVal, maxVal)
	case 2:
		if f[1] != "ms" {
			return 0, fmt.Errorf("unexpected trailing token %q", f[1])
		}
		return parseStrictInt(f[0], minVal, maxVal)
	default:
		return 0, fmt.Errorf("expected milliseconds")
	}
}
