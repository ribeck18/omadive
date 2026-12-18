package agent

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// The live loop's model writes plain commands, one per line, and each one
// runs the moment its line ends. That is fewer tokens than a JSON tool call
// before the first action, and nothing to hand back between ticks.

// lineKind says what a parsed line is.
type lineKind int

const (
	lineNone     lineKind = iota // blank, a code fence, or noise
	lineAction                   // a desktop action
	lineSay                      // a message for the user
	lineDone                     // the whole request is complete
	lineWait                     // nothing to do yet
	lineEscalate                 // hand over to the deep model
	lineBad                      // looked like a command but didn't parse
)

type parsedLine struct {
	kind lineKind
	act  Action
	text string // say text, or the error for lineBad
}

// lineSplitter turns streamed text into complete lines.
type lineSplitter struct{ buf strings.Builder }

// Feed adds a fragment and returns the lines it completed.
func (l *lineSplitter) Feed(frag string) []string {
	var out []string
	for {
		i := strings.IndexByte(frag, '\n')
		if i < 0 {
			l.buf.WriteString(frag)
			return out
		}
		l.buf.WriteString(frag[:i])
		out = append(out, l.buf.String())
		l.buf.Reset()
		frag = frag[i+1:]
	}
}

// Flush returns the unterminated last line, if any.
func (l *lineSplitter) Flush() string {
	s := l.buf.String()
	l.buf.Reset()
	return s
}

// unescapeText turns \n into a newline (Enter) and \\ into a backslash.
func unescapeText(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case 'n':
				b.WriteByte('\n')
				i++
				continue
			case 't':
				b.WriteByte('\t')
				i++
				continue
			case '\\':
				b.WriteByte('\\')
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func nums(fields []string) ([]float64, error) {
	out := make([]float64, 0, len(fields))
	for _, f := range fields {
		f = strings.Trim(f, "(),")
		if f == "" {
			continue
		}
		v, err := strconv.ParseFloat(f, 64)
		if err != nil {
			return nil, fmt.Errorf("not a number: %q", f)
		}
		out = append(out, v)
	}
	return out, nil
}

func ptr[T any](v T) *T { return &v }

// parseLine parses one command line.
func parseLine(line string) parsedLine {
	line = strings.TrimSpace(line)
	line = strings.TrimLeft(line, "-*• ")
	if line == "" || strings.HasPrefix(line, "```") || strings.HasPrefix(line, "#") {
		return parsedLine{}
	}
	cmd, rest, _ := strings.Cut(line, " ")
	cmd = strings.ToLower(strings.TrimSuffix(cmd, ":"))
	rest = strings.TrimSpace(rest)
	bad := func(f string, a ...any) parsedLine { return parsedLine{kind: lineBad, text: fmt.Sprintf(f, a...)} }
	act := func(a Action) parsedLine { return parsedLine{kind: lineAction, act: a} }
	needText := func(op string, a Action) parsedLine {
		if rest == "" {
			return bad("%s needs an argument", cmd)
		}
		a.Op = op
		return act(a)
	}

	switch cmd {
	case "done":
		return parsedLine{kind: lineDone}
	case "escalate":
		return parsedLine{kind: lineEscalate}
	case "say":
		return parsedLine{kind: lineSay, text: rest}
	case "wait":
		if rest == "" {
			return parsedLine{kind: lineWait}
		}
		v, err := nums(strings.Fields(strings.TrimSuffix(rest, "ms")))
		if err != nil || len(v) != 1 {
			return bad("wait takes milliseconds")
		}
		return act(Action{Op: "wait", Ms: int(v[0])})
	case "click", "double_click", "right_click", "middle_click", "move":
		v, err := nums(strings.Fields(strings.ReplaceAll(rest, ",", " ")))
		if err != nil || len(v) != 2 {
			return bad("%s takes x y", cmd)
		}
		return act(Action{Op: cmd, X: ptr(v[0]), Y: ptr(v[1])})
	case "drag":
		v, err := nums(strings.Fields(strings.ReplaceAll(rest, ",", " ")))
		if err != nil || len(v) != 4 {
			return bad("drag takes x1 y1 x2 y2")
		}
		return act(Action{Op: "drag", X: ptr(v[0]), Y: ptr(v[1]), EndX: ptr(v[2]), EndY: ptr(v[3])})
	case "scroll":
		f := strings.Fields(strings.ReplaceAll(rest, ",", " "))
		if len(f) == 0 {
			return bad("scroll takes a direction")
		}
		a := Action{Op: "scroll", Direction: strings.ToLower(f[0])}
		switch a.Direction {
		case "up", "down", "left", "right":
		default:
			return bad("scroll direction must be up, down, left or right")
		}
		v, err := nums(f[1:])
		if err != nil {
			return bad("scroll: %v", err)
		}
		switch len(v) {
		case 0:
		case 1:
			a.Amount = int(v[0])
		case 2:
			a.X, a.Y = ptr(v[0]), ptr(v[1])
		case 3:
			a.Amount, a.X, a.Y = int(v[0]), ptr(v[1]), ptr(v[2])
		default:
			return bad("scroll takes direction [notches] [x y]")
		}
		return act(a)
	case "type":
		return needText("type", Action{Text: unescapeText(rest)})
	case "key", "keys", "press":
		return needText("key", Action{Keys: rest})
	case "launch":
		return needText("launch", Action{App: rest})
	case "open", "open_url", "goto":
		return needText("open_url", Action{URL: rest})
	case "nav", "navigate":
		return needText("browser_navigate", Action{URL: rest})
	case "omarchy":
		return needText("omarchy", Action{Command: strings.TrimPrefix(rest, "omarchy ")})
	case "shell":
		return needText("shell", Action{Command: rest})
	case "copy", "clipboard":
		return needText("clipboard", Action{Text: unescapeText(rest)})
	case "elements":
		return act(Action{Op: "browser_elements"})
	case "eval":
		return needText("browser_eval", Action{JS: rest})
	case "bclick":
		v, err := nums(strings.Fields(rest))
		if err != nil || len(v) != 1 {
			return bad("bclick takes an element number")
		}
		return act(Action{Op: "browser_click", Element: ptr(int(v[0]))})
	case "btype", "bsubmit":
		n, text, _ := strings.Cut(rest, " ")
		v, err := nums([]string{n})
		if err != nil || len(v) != 1 {
			return bad("%s takes an element number and text", cmd)
		}
		return act(Action{Op: "browser_type", Element: ptr(int(v[0])), Text: unescapeText(text), Submit: cmd == "bsubmit"})
	}
	return bad("unknown command %q", clip(line, 60))
}

// Line renders an action back as a command line (for logs and the UI).
func (a Action) Line() string {
	f := func(p *float64) string {
		if p == nil {
			return "?"
		}
		return strconv.FormatFloat(*p, 'f', -1, 64)
	}
	switch a.Op {
	case "click", "double_click", "right_click", "middle_click", "move":
		return a.Op + " " + f(a.X) + " " + f(a.Y)
	case "drag":
		return "drag " + f(a.X) + " " + f(a.Y) + " " + f(a.EndX) + " " + f(a.EndY)
	case "type":
		return "type " + strings.ReplaceAll(a.Text, "\n", `\n`)
	case "key":
		return "key " + a.Keys
	case "launch":
		return "launch " + a.App
	case "open_url":
		return "open " + a.URL
	case "browser_navigate":
		return "nav " + a.URL
	case "browser_click":
		if a.Element != nil {
			return fmt.Sprintf("bclick %d", *a.Element)
		}
	case "browser_type":
		if a.Element != nil {
			op := "btype"
			if a.Submit {
				op = "bsubmit"
			}
			return fmt.Sprintf("%s %d %s", op, *a.Element, a.Text)
		}
	case "browser_elements":
		return "elements"
	case "wait":
		return fmt.Sprintf("wait %d", a.Ms)
	}
	return a.Summary()
}

// heldWhileSpeaking reports whether an action could commit something the user
// hasn't finished asking for (send, submit, delete, close, run a command), so
// it must wait until the transcript is final.
func heldWhileSpeaking(a Action) bool {
	switch a.Op {
	case "shell", "omarchy", "browser_eval":
		return true
	case "browser_type":
		return a.Submit
	case "type":
		return strings.Contains(a.Text, "\n")
	case "key":
		combo := normCombo(a.Keys)
		parts := strings.Split(combo, "+")
		switch parts[len(parts)-1] {
		case "return", "enter", "kp_enter", "delete":
			return true
		}
		return riskyCombos[combo]
	}
	return false
}

var riskyCombos = func() map[string]bool {
	m := map[string]bool{}
	for _, c := range []string{"alt+F4", "ctrl+w", "ctrl+q", "super+w", "super+q", "ctrl+shift+w", "ctrl+shift+q", "ctrl+s"} {
		m[normCombo(c)] = true
	}
	return m
}()

// normCombo lower-cases a key combo and sorts its modifiers: "Shift+Ctrl+W"
// and "ctrl+shift+w" compare equal.
func normCombo(c string) string {
	parts := strings.Split(strings.ToLower(strings.ReplaceAll(c, " ", "")), "+")
	key := parts[len(parts)-1]
	mods := parts[:len(parts)-1]
	for i, m := range mods {
		switch m {
		case "control":
			mods[i] = "ctrl"
		case "meta", "win", "mod4":
			mods[i] = "super"
		}
	}
	sort.Strings(mods)
	return strings.Join(append(mods, key), "+")
}
