package agent

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ribeck18/omadive/internal/input"
)

// ParseStreamTool translates the direct providers' shared tool vocabulary to
// Hands actions. Validate before moving or pressing anything. Never decode an
// arbitrary Action from a model, especially its op or coordinate space.
func ParseStreamTool(name string, args json.RawMessage) (Action, error) {
	args, last, err := takeLast(name, args)
	if err != nil {
		return Action{}, err
	}
	a, err := parseStreamTool(name, args)
	a.last = last && err == nil && a.Op != "browser_elements" && a.Op != "browser_eval" && a.Op != "monitors"
	return a, err
}

// takeLast removes the flag shared by the desktop actions, leaving the
// arguments of each tool to its own strict decoder.
func takeLast(name string, args json.RawMessage) (json.RawMessage, bool, error) {
	switch name {
	case "shell", "wait", "reply", "done", "yield", "escalate", "monitors":
		return args, false, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(args, &fields) != nil || fields["last"] == nil {
		return args, false, nil // malformed arguments are reported by the decoder
	}
	var last bool
	if err := json.Unmarshal(fields["last"], &last); err != nil {
		return nil, false, fmt.Errorf("%s last must be a boolean", name)
	}
	delete(fields, "last")
	args, err := json.Marshal(fields)
	return args, last, err
}

func parseStreamTool(name string, args json.RawMessage) (Action, error) {
	args = bytes.TrimSpace(args)
	if name == "done" && len(args) == 0 {
		return Action{Op: name}, nil // some providers omit empty arguments
	}
	if len(args) == 0 || args[0] != '{' {
		return Action{}, fmt.Errorf("%s needs an argument object", name)
	}
	decode := func(dst any) error {
		d := json.NewDecoder(bytes.NewReader(args))
		d.DisallowUnknownFields()
		if err := d.Decode(dst); err != nil {
			return fmt.Errorf("%s arguments: %w", name, err)
		}
		if len(bytes.TrimSpace(args[d.InputOffset():])) > 0 {
			return fmt.Errorf("%s: trailing arguments", name)
		}
		return nil
	}
	a := Action{Op: name}
	switch name {
	case "click", "click_icon":
		var p struct {
			X, Y          *float64
			Label, Target *string
			Button        string
			Count         *int
			ThenWait      string   `json:"then_wait"`
			WaitText      string   `json:"wait_text"`
			MaxSeconds    *float64 `json:"max_seconds"`
		}
		if err := decode(&p); err != nil {
			return Action{}, err
		}
		a.Op = "click"
		if name == "click" && p.Label != nil {
			a.Label = strings.TrimSpace(*p.Label)
			if !validTarget(a.Label) || p.Target != nil {
				return Action{}, fmt.Errorf("click needs one exact visible label")
			}
			// Keep model coordinates apart from a located target. They are
			// a fallback that needs a close-up check before any press.
			if validPoint(p.X, p.Y) {
				a.GuessX, a.GuessY = p.X, p.Y
			}
		} else {
			if !validPoint(p.X, p.Y) || p.Label != nil {
				return Action{}, fmt.Errorf("%s needs x,y in 0..1000", name)
			}
			if name == "click_icon" {
				if p.Target == nil || !validTarget(strings.TrimSpace(*p.Target)) {
					return Action{}, fmt.Errorf("click_icon needs a visual description")
				}
				a.Icon = strings.TrimSpace(*p.Target)
			} else if p.Target != nil {
				return Action{}, fmt.Errorf("click needs label")
			}
			a.X, a.Y = p.X, p.Y
		}
		a.Normalized = true
		a.Count = 1
		switch p.Button {
		case "", "left":
			a.Button = input.Left
		case "right":
			a.Button = input.Right
		case "middle":
			a.Button = input.Middle
		default:
			return Action{}, fmt.Errorf("invalid click button")
		}
		if p.Count != nil {
			if *p.Count < 1 || *p.Count > 3 {
				return Action{}, fmt.Errorf("click count must be 1..3")
			}
			a.Count = *p.Count
		}
		// A time limit alone still asks for a wait.
		if p.ThenWait != "" || p.WaitText != "" || p.MaxSeconds != nil {
			w, err := parseWait(name, p.ThenWait, p.WaitText, p.MaxSeconds)
			if err != nil {
				return Action{}, err
			}
			a.wait = w
		}
	case "wait":
		var p struct {
			Mode, Text string
			MaxSeconds *float64 `json:"max_seconds"`
		}
		if err := decode(&p); err != nil {
			return Action{}, err
		}
		w, err := parseWait(name, p.Mode, p.Text, p.MaxSeconds)
		if err != nil {
			return Action{}, err
		}
		a.wait = w
	case "drag":
		var p struct{ X1, Y1, X2, Y2 *float64 }
		if err := decode(&p); err != nil {
			return Action{}, err
		}
		if !validPoint(p.X1, p.Y1) || !validPoint(p.X2, p.Y2) {
			return Action{}, fmt.Errorf("drag needs x1,y1 and x2,y2 in 0..1000")
		}
		a.X, a.Y, a.EndX, a.EndY, a.Normalized = p.X1, p.Y1, p.X2, p.Y2, true
	case "move":
		var p struct{ X, Y *float64 }
		if err := decode(&p); err != nil {
			return Action{}, err
		}
		if !validPoint(p.X, p.Y) {
			return Action{}, fmt.Errorf("move needs x,y in 0..1000")
		}
		a.X, a.Y, a.Normalized = p.X, p.Y, true
	case "clipboard":
		var p struct{ Text string }
		if err := decode(&p); err != nil {
			return Action{}, err
		}
		if p.Text == "" {
			return Action{}, fmt.Errorf("clipboard needs text")
		}
		a.Text = p.Text
	case "yield", "escalate", "monitors":
		var p struct{}
		if err := decode(&p); err != nil {
			return Action{}, err
		}
	case "hold_key":
		var p struct {
			Combo string
			Ms    *int
		}
		if err := decode(&p); err != nil {
			return Action{}, err
		}
		combo := strings.TrimSpace(p.Combo)
		if combo == "" || strings.ContainsAny(combo, " \t\r\n\x00") {
			return Action{}, fmt.Errorf("hold_key needs a key combo")
		}
		if p.Ms == nil || *p.Ms < minHoldMs || *p.Ms > maxHoldMs {
			return Action{}, fmt.Errorf("hold_key ms must be %d..%d", minHoldMs, maxHoldMs)
		}
		a.Keys, a.Ms = combo, *p.Ms
	case "hold_button":
		var p struct {
			Button string
			Ms     *int
		}
		if err := decode(&p); err != nil {
			return Action{}, err
		}
		switch p.Button {
		case "left":
			a.Button = input.Left
		case "right":
			a.Button = input.Right
		case "middle":
			a.Button = input.Middle
		default:
			return Action{}, fmt.Errorf("hold_button button must be left, right or middle")
		}
		if p.Ms == nil || *p.Ms < minHoldMs || *p.Ms > maxHoldMs {
			return Action{}, fmt.Errorf("hold_button ms must be %d..%d", minHoldMs, maxHoldMs)
		}
		a.Ms = *p.Ms
	case "monitor":
		var p struct{ Target string }
		if err := decode(&p); err != nil {
			return Action{}, err
		}
		target := strings.TrimSpace(p.Target)
		if target == "" || len(target) > 128 || strings.ContainsAny(target, " \t\r\n\x00") {
			return Action{}, fmt.Errorf("monitor needs a name, id or direction")
		}
		a.Text = target
	case "draw":
		var p struct {
			Shape          string
			X1, Y1, X2, Y2 *float64
		}
		if err := decode(&p); err != nil {
			return Action{}, err
		}
		switch p.Shape {
		case "clear":
			if p.X1 != nil || p.Y1 != nil || p.X2 != nil || p.Y2 != nil {
				return Action{}, fmt.Errorf("draw clear takes no coordinates")
			}
			a.Text = "clear"
		case "line", "arrow", "box", "circle":
			if !validPoint(p.X1, p.Y1) || !validPoint(p.X2, p.Y2) {
				return Action{}, fmt.Errorf("draw %s needs x1,y1 and x2,y2 in 0..1000", p.Shape)
			}
			a.Text = p.Shape
			a.X, a.Y, a.EndX, a.EndY, a.Normalized = p.X1, p.Y1, p.X2, p.Y2, true
		default:
			return Action{}, fmt.Errorf("draw shape must be line, arrow, box, circle or clear")
		}
	case "scroll":
		var p struct {
			X, Y   *float64
			DX, DY int
		}
		if err := decode(&p); err != nil {
			return Action{}, err
		}
		if (p.X != nil || p.Y != nil) && !validPoint(p.X, p.Y) {
			return Action{}, fmt.Errorf("scroll position needs x,y in 0..1000")
		}
		if p.DX < -50 || p.DX > 50 || p.DY < -50 || p.DY > 50 || (p.DX == 0 && p.DY == 0) {
			return Action{}, fmt.Errorf("scroll needs motion within 50 notches")
		}
		a.X, a.Y, a.Normalized, a.DX, a.DY = p.X, p.Y, true, p.DX, p.DY
	case "type":
		var p struct {
			Text   string
			Submit bool
		}
		if err := decode(&p); err != nil {
			return Action{}, err
		}
		if p.Text == "" {
			return Action{}, fmt.Errorf("type needs text")
		}
		// Use wtype's existing newline handling.
		a.Text = strings.ReplaceAll(strings.ReplaceAll(p.Text, "\r\n", "\n"), "\r", "\n")
		if p.Submit && !strings.HasSuffix(a.Text, "\n") {
			a.Text += "\n"
		}
	case "key":
		var p struct {
			Combo string
			Count json.RawMessage
		}
		if err := decode(&p); err != nil {
			return Action{}, err
		}
		if strings.TrimSpace(p.Combo) == "" {
			return Action{}, fmt.Errorf("key needs a nonempty argument")
		}
		a.Keys = p.Combo
		if len(p.Count) > 0 {
			if strings.ContainsAny(p.Combo, "\r\n\x00") {
				return Action{}, fmt.Errorf("key needs a valid combo")
			}
			if _, err := input.ParseCombo(p.Combo); err != nil {
				return Action{}, fmt.Errorf("key combo: %w", err)
			}
			n, err := decodeStrictKeyCount(p.Count)
			if err != nil {
				return Action{}, err
			}
			a.Count = n
		}
	case "launch", "open_url", "omarchy", "shell", "reply", "done":
		var p struct{ App, URL, Command, Text, Say string }
		if err := decode(&p); err != nil {
			return Action{}, err
		}
		var arg string
		switch name {
		case "launch":
			a.App, arg = p.App, p.App
			a.URL = p.URL
		case "open_url":
			a.URL, arg = p.URL, p.URL
		case "omarchy", "shell":
			a.Command, arg = p.Command, p.Command
		case "reply":
			a.Text, arg = p.Text, p.Text
		case "done":
			a.Text = p.Say
			return a, nil
		}
		if strings.TrimSpace(arg) == "" {
			return Action{}, fmt.Errorf("%s needs a nonempty argument", name)
		}
	case "browser":
		var p struct {
			Op      string
			Element *int
			Text    *string
			Submit  bool
			URL, JS string
		}
		if err := decode(&p); err != nil {
			return Action{}, err
		}
		switch p.Op {
		case "elements":
		case "click", "type":
			if p.Element == nil || *p.Element < 0 {
				return Action{}, fmt.Errorf("browser %s needs an element", p.Op)
			}
			a.Element = p.Element
			if p.Op == "type" {
				if p.Text == nil {
					return Action{}, fmt.Errorf("browser type needs text")
				}
				a.Text, a.Submit = *p.Text, p.Submit
			}
		case "new_window", "navigate":
			if p.Op == "navigate" && strings.TrimSpace(p.URL) == "" {
				return Action{}, fmt.Errorf("browser navigate needs a URL")
			}
			if p.Element != nil || p.Text != nil || p.JS != "" || p.Submit {
				return Action{}, fmt.Errorf("browser %s only accepts a URL", p.Op)
			}
			a.URL = strings.TrimSpace(p.URL)
		case "eval":
			if strings.TrimSpace(p.JS) == "" {
				return Action{}, fmt.Errorf("browser eval needs js")
			}
			a.JS = p.JS
		default:
			return Action{}, fmt.Errorf("unknown browser operation %q", p.Op)
		}
		a.Op = "browser_" + p.Op
	default:
		return Action{}, fmt.Errorf("unknown tool %q", name)
	}
	return canonicalBrowserAction(a)
}

func decodeStrictKeyCount(raw json.RawMessage) (int, error) {
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, fmt.Errorf("key count must be an integer in 1..%d", maxKeyRepeat)
	}
	if n < 1 || n > maxKeyRepeat {
		return 0, fmt.Errorf("key count must be in 1..%d", maxKeyRepeat)
	}
	return n, nil
}

func validPoint(x, y *float64) bool {
	return x != nil && *x >= 0 && *x <= 1000 && y != nil && *y >= 0 && *y <= 1000
}

func validTarget(s string) bool {
	return s != "" && len(s) <= 192 && !strings.ContainsAny(s, "\x00\r\n")
}
