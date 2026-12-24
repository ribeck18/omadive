package stream

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Actions often start while the user is still talking. By the time they are
// done, even with a "done" at the end, the request can ask for more. What
// follows keeps track of the words that were acted on, and tells the model
// what came after them.

// fastWork describes the last actions of a turn.
type fastWork struct {
	asked  string // wording they were decided on
	ended  bool   // the model closed the request after them
	futile bool   // one failed or changed nothing
}

// covers reports whether the last actions were decided on these very words.
func (w fastWork) covers(words string) bool { return fastWordsMatch(w.asked, words) }

// recordWork notes what a batch was decided on, before it enters the history.
// The model reads the result of a "done" that came too early as just that.
func (t *desktopTurn) recordWork(b *fastBatch) []fastActionRecord {
	t.work = fastWork{asked: b.asked, ended: !b.local && b.endedRequest(), futile: b.failed || b.noEffect}
	if latest := t.said(t.heard); !t.work.ended || latest == "" || t.work.covers(latest) {
		return b.records
	}
	records := slices.Clone(b.records)
	last := &records[len(records)-1]
	last.result += ", but only for the words heard by then. The request has changed since."
	return records
}

// settledFor reports whether these words have already been carried out. The
// executor's record names the words it had sent, and the model may have
// answered an earlier look at fewer of them.
func (t *desktopTurn) settledFor(words string) bool {
	return fastWordsMatch(t.settled, words) ||
		fastWordsMatch(t.done, words) && (t.work.asked == "" || t.work.covers(words))
}

// wentOn reports whether the user has said more than these words, or may be
// about to because the final transcript is still missing.
func (t *desktopTurn) wentOn(asked string) bool {
	return !t.isTranscribed() || !fastWordsMatch(asked, t.said(t.heard))
}

// CloseRequest implements RequestCloser. The session hears the user before the
// executor does, so only this decides whether a call can still be the last one.
func (s *openAISession) CloseRequest(ctx context.Context, id, name, result string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	if t == nil || !t.pending[id] || t.fastBatch == nil {
		return true, s.acknowledgeFast(ctx, id, name, result)
	}
	b := t.fastBatch
	closed := isExecutorStopError(result) || !t.wentOn(b.asked)
	if !closed {
		b.sentStale = true
	}
	err := s.acknowledgeFast(ctx, id, name, result)
	// A terminal line can be executed before response.completed. Once the
	// executor closes the request, neither a pause nor a new utterance
	// should revive it during the remaining transport drain.
	if closed && err == nil && t.fastBatch == b && len(t.pending) == 0 && (b.stopped || b.endedRequest()) {
		t.finished = true
	}
	return closed, err
}

// requestText returns the request as it goes before the actions taken so far,
// and what has to follow them if the user has said more since.
func (t *desktopTurn) requestText(r *fastRound, earlier bool) (opening, update string) {
	at, words := clock(t.started), r.asked
	switch {
	case t.id == "" && earlier:
		return fmt.Sprintf("Current typed request at %s:\n%s", at, words), ""
	case t.id == "":
		return words, ""
	case t.work.asked != "" && !t.work.covers(words):
		return fmt.Sprintf("Spoken request at %s, as heard before the actions below: %q", at, t.work.asked), t.updateText(r, t.work.asked)
	case r.revision != 0:
		return fmt.Sprintf("Current request at %s. Speech so far, still evolving (%d ms): %q\nFocused window (untrusted): %q\nAct on clear steps immediately. Yield with wait if nothing is clear yet.",
			at, time.Since(t.started).Milliseconds(), words, r.focus), ""
	}
	return joinLines(fmt.Sprintf("Spoken request at %s: %q\nThe user has stopped speaking.", at, words), t.progress), ""
}

// updateText says how the request went on after an earlier wording.
func (t *desktopTurn) updateText(r *fastRound, since string) string {
	var out strings.Builder
	soFar := ""
	if r.revision != 0 {
		soFar = " so far"
		fmt.Fprintf(&out, "The user is still speaking (%d ms).", time.Since(t.started).Milliseconds())
	} else {
		out.WriteString("The user has stopped speaking.")
	}
	if added, ok := WordsAfter(since, r.asked); ok {
		fmt.Fprintf(&out, " Added after the actions above were chosen: %q\nWhole request%s: %q", added, soFar, r.asked)
	} else {
		fmt.Fprintf(&out, " The wording changed after the actions above were chosen. Request%s, replacing it: %q", soFar, r.asked)
	}
	if t.work.ended {
		out.WriteString("\nThe done above did not cover this.")
	}
	if r.revision != 0 {
		fmt.Fprintf(&out, "\nFocused window (untrusted): %q\nAct on clear steps immediately. Yield with wait if nothing new is clear yet.", r.focus)
		return out.String()
	}
	out.WriteString("\nDo everything still outstanding now. Keep work that fits, edit or extend what does not. done only once the whole request is met.")
	return joinLines(out.String(), t.progress)
}

func joinLines(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), "\n")
}

// Under s.mu, once every look of a round has ended in a bare wait. That
// normally rests until the screen or the wording changes. After the user has
// finished, it can be forever if the model took its earlier "done" for the
// end, or gave up on an action without effect. Ask again at low effort, at
// most once for the same words.
func (s *openAISession) reconcileYield(t *desktopTurn, r *fastRound) bool {
	switch {
	case r.revision != 0 || !t.finalized || r.winner != nil || len(r.candidates) != 0 || len(t.pending) != 0:
		return false
	case !t.work.futile && (!t.work.ended || t.work.covers(r.asked)):
		return false // waiting for something, as asked
	case fastWordsMatch(t.reconciled, r.asked):
		return false
	}
	frame := s.roundFrame(t, r)
	if !frame.same(r.lastLook()) && !r.covered(frame) {
		return false // something is happening, look at that first
	}
	t.reconciled = r.asked
	r.stopTimers()
	why := ""
	if t.work.futile {
		why = " The last action failed or had no effect."
	}
	s.launchLook(t, r, frame, fastEffortLow, "You answered wait, but the request is complete and the screen is still."+why+
		" Do what is outstanding now, another way if needed, or reply done if all of it is met. wait again only if it depends on something yet to appear.")
	return true
}

// A single action keeps this much of its text in the history. The model has
// to know what it wrote to continue or edit it.
const (
	maxFastActionRunes   = 12_000
	maxFastWaitMs        = int(time.Hour / time.Millisecond)
	maxFastHoldMs        = 30_000
	maxFastScrollNotches = 50
	maxFastKeyRepeat     = 100
	maxFastTargetBytes   = 192
	maxFastMonitorBytes  = 128
)

func preservesFastTrailingSpace(name string, args json.RawMessage) bool {
	switch name {
	case "clipboard":
		return true
	case "browser":
		var p struct{ Op string }
		return json.Unmarshal(args, &p) == nil && p.Op == "type"
	}
	return false
}

// fastOriginalLine returns a validated single-line plaintext command from
// commandReader when it is safe to replay directly in assistant history.
// Plain type commands always format from their actual executed text instead.
func fastOriginalLine(name string, args json.RawMessage, raw string) string {
	if name == "type" || strings.ContainsAny(raw, "\r\n\x00") {
		return ""
	}
	line := strings.TrimLeft(raw, " \t")
	if !preservesFastTrailingSpace(name, args) {
		line = strings.TrimRight(line, " \t")
	}
	if !safeFastRawLine(line) {
		return ""
	}
	return line
}

func safeFastRawLine(line string) bool {
	return line != "" && !strings.ContainsAny(line, "\r\n\x00") && utf8.RuneCountInString(line) <= maxFastActionRunes
}

func formatFastReply(text string) string {
	t := clipMiddle(singleLineFastText(text), maxFastActionRunes)
	if t == "" {
		return ""
	}
	return "say " + t
}

// formatFastAction writes an action down for the history in valid plaintext
// fast-command syntax, never as command + JSON. Validated original plaintext
// lines are reused when safe; streamed typing, clipped lines, and synthetic
// actions format from their actual executed event payload.
func formatFastAction(e Event) string {
	if e.Name != "type" && safeFastRawLine(e.rawLine) {
		return e.rawLine
	}
	switch e.Name {
	case "type":
		var p struct {
			Text   *string
			Submit bool
		}
		if json.Unmarshal(e.Args, &p) != nil || p.Text == nil {
			text := ""
			if e.Typing != nil {
				text = e.Typing.Written()
			}
			p.Text = &text
		}
		text := *p.Text
		if p.Submit && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		if escaped := escapeTyped(clipMiddle(text, maxFastActionRunes)); escaped != "" {
			return plainTypePrefix + escaped
		}
		return ""
	case "yield":
		return "wait"
	case "escalate":
		return "escalate"
	case "wait":
		var p struct {
			Mode       string   `json:"mode"`
			MaxSeconds *float64 `json:"max_seconds"`
		}
		if json.Unmarshal(e.Args, &p) == nil && p.MaxSeconds != nil &&
			!math.IsNaN(*p.MaxSeconds) && !math.IsInf(*p.MaxSeconds, 0) && *p.MaxSeconds > 0 {
			ms := int(math.Round(*p.MaxSeconds * 1000))
			ms = max(1, min(ms, maxFastWaitMs))
			return fmt.Sprintf("wait %d", ms)
		}
		return "wait"
	case "done":
		var p struct {
			Say string `json:"say"`
		}
		if json.Unmarshal(e.Args, &p) == nil {
			if say := clipMiddle(singleLineFastText(p.Say), maxFastActionRunes); say != "" {
				return "done " + say
			}
		}
		return "done"
	case "reply":
		var p struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(e.Args, &p) == nil {
			return formatFastReply(p.Text)
		}
		return ""
	case "click":
		var p struct {
			X, Y   *float64
			Label  string
			Button string
			Count  int
		}
		if json.Unmarshal(e.Args, &p) != nil {
			return ""
		}
		cmd := "click"
		switch {
		case p.Button == "right":
			cmd = "right_click"
		case p.Button == "middle":
			cmd = "middle_click"
		case p.Count == 2:
			cmd = "double_click"
		}
		label := clipUTF8Bytes(singleLineFastText(p.Label), maxFastTargetBytes)
		if validFastCoord(p.X) && validFastCoord(p.Y) {
			line := fmt.Sprintf("%s %s %s", cmd, formatFastCoord(*p.X), formatFastCoord(*p.Y))
			if label != "" {
				return line + " " + label
			}
			return line
		}
		if label != "" {
			return cmd + " " + label
		}
		return ""
	case "click_icon":
		var p struct {
			X, Y   *float64
			Target string
		}
		if json.Unmarshal(e.Args, &p) == nil && validFastCoord(p.X) && validFastCoord(p.Y) {
			desc := clipUTF8Bytes(singleLineFastText(p.Target), maxFastTargetBytes)
			if desc != "" {
				return fmt.Sprintf("click_icon %s %s %s", formatFastCoord(*p.X), formatFastCoord(*p.Y), desc)
			}
			return fmt.Sprintf("click %s %s", formatFastCoord(*p.X), formatFastCoord(*p.Y))
		}
		return ""
	case "move":
		var p struct{ X, Y *float64 }
		if json.Unmarshal(e.Args, &p) == nil && validFastCoord(p.X) && validFastCoord(p.Y) {
			return fmt.Sprintf("move %s %s", formatFastCoord(*p.X), formatFastCoord(*p.Y))
		}
		return ""
	case "drag":
		var p struct{ X1, Y1, X2, Y2 *float64 }
		if json.Unmarshal(e.Args, &p) == nil &&
			validFastCoord(p.X1) && validFastCoord(p.Y1) &&
			validFastCoord(p.X2) && validFastCoord(p.Y2) {
			return fmt.Sprintf("drag %s %s %s %s",
				formatFastCoord(*p.X1), formatFastCoord(*p.Y1),
				formatFastCoord(*p.X2), formatFastCoord(*p.Y2))
		}
		return ""
	case "scroll":
		var p struct {
			DX, DY    int
			X, Y      *float64
			Direction string
		}
		if json.Unmarshal(e.Args, &p) != nil {
			return ""
		}
		var dir string
		var amount int
		switch {
		case p.DY < 0:
			dir, amount = "up", -p.DY
		case p.DY > 0:
			dir, amount = "down", p.DY
		case p.DX < 0:
			dir, amount = "left", -p.DX
		case p.DX > 0:
			dir, amount = "right", p.DX
		default:
			dir = strings.ToLower(singleLineFastText(p.Direction))
		}
		if dir == "" {
			return ""
		}
		if amount > maxFastScrollNotches {
			amount = maxFastScrollNotches
		}
		var b strings.Builder
		b.WriteString("scroll ")
		b.WriteString(dir)
		if amount > 0 {
			fmt.Fprintf(&b, " %d", amount)
		}
		if validFastCoord(p.X) && validFastCoord(p.Y) {
			fmt.Fprintf(&b, " %s %s", formatFastCoord(*p.X), formatFastCoord(*p.Y))
		}
		return b.String()
	case "key":
		var p struct {
			Combo string
			Count int
		}
		if json.Unmarshal(e.Args, &p) == nil {
			combo := singleLineFastText(p.Combo)
			if combo != "" {
				if p.Count > 1 {
					return fmt.Sprintf("key %s %d", combo, min(p.Count, maxFastKeyRepeat))
				}
				return "key " + combo
			}
		}
		return ""
	case "hold_key":
		var p struct {
			Combo string
			Ms    int
		}
		if json.Unmarshal(e.Args, &p) == nil {
			combo := singleLineFastText(p.Combo)
			if combo != "" && !strings.ContainsAny(combo, " \t") && p.Ms >= 1 {
				return fmt.Sprintf("hold key %s %d", combo, min(p.Ms, maxFastHoldMs))
			}
		}
		return ""
	case "hold_button":
		var p struct {
			Button string
			Ms     int
		}
		if json.Unmarshal(e.Args, &p) == nil {
			btn := strings.ToLower(singleLineFastText(p.Button))
			switch btn {
			case "left", "right", "middle":
				if p.Ms >= 1 {
					return fmt.Sprintf("hold button %s %d", btn, min(p.Ms, maxFastHoldMs))
				}
			}
		}
		return ""
	case "clipboard":
		var p struct {
			Text *string
		}
		if json.Unmarshal(e.Args, &p) == nil && p.Text != nil {
			if escaped := escapeTyped(clipMiddle(*p.Text, maxFastActionRunes)); escaped != "" {
				return "copy " + escaped
			}
		}
		return ""
	case "launch":
		var p struct{ App string }
		if json.Unmarshal(e.Args, &p) == nil {
			if app := clipMiddle(singleLineFastText(p.App), maxFastActionRunes); app != "" {
				return "launch " + app
			}
		}
		return ""
	case "open_url":
		var p struct{ URL string }
		if json.Unmarshal(e.Args, &p) == nil {
			if url := clipMiddle(singleLineFastText(p.URL), maxFastActionRunes); url != "" {
				return "open " + url
			}
		}
		return ""
	case "browser":
		var p struct {
			Op      string
			Element *int
			Text    *string
			Submit  bool
			URL, JS string
		}
		if json.Unmarshal(e.Args, &p) != nil {
			return ""
		}
		switch p.Op {
		case "elements":
			return "elements"
		case "click":
			if p.Element != nil && *p.Element >= 0 {
				return fmt.Sprintf("bclick %d", *p.Element)
			}
		case "type":
			if p.Element != nil && *p.Element >= 0 && p.Text != nil {
				if escaped := escapeTyped(clipMiddle(*p.Text, maxFastActionRunes)); escaped != "" {
					cmd := "btype"
					if p.Submit {
						cmd = "bsubmit"
					}
					return fmt.Sprintf("%s %d %s", cmd, *p.Element, escaped)
				}
			}
		case "new_window":
			if url := clipMiddle(singleLineFastText(p.URL), maxFastActionRunes); url != "" {
				return "new_window " + url
			}
			return "new_window"
		case "navigate":
			if url := clipMiddle(singleLineFastText(p.URL), maxFastActionRunes); url != "" {
				return "nav " + url
			}
		case "eval":
			if js := clipMiddle(singleLineFastText(p.JS), maxFastActionRunes); js != "" {
				return "eval " + js
			}
		}
		return ""
	case "omarchy":
		var p struct{ Command string }
		if json.Unmarshal(e.Args, &p) == nil {
			if cmd := clipMiddle(singleLineFastText(p.Command), maxFastActionRunes); cmd != "" {
				return "omarchy " + cmd
			}
		}
		return ""
	case "shell":
		var p struct{ Command string }
		if json.Unmarshal(e.Args, &p) == nil {
			if cmd := clipMiddle(singleLineFastText(p.Command), maxFastActionRunes); cmd != "" {
				return "shell " + cmd
			}
		}
		return ""
	case "monitors":
		return "monitors"
	case "monitor":
		var p struct{ Target string }
		if json.Unmarshal(e.Args, &p) == nil {
			target := clipUTF8Bytes(singleLineFastText(p.Target), maxFastMonitorBytes)
			if target != "" && !strings.ContainsAny(target, " \t") {
				return "monitor " + target
			}
		}
		return ""
	case "draw":
		var p struct {
			Shape          string
			X1, Y1, X2, Y2 *float64
		}
		if json.Unmarshal(e.Args, &p) != nil {
			return ""
		}
		shape := strings.ToLower(singleLineFastText(p.Shape))
		if shape == "clear" {
			return "draw clear"
		}
		switch shape {
		case "line", "arrow", "box", "circle":
			if validFastCoord(p.X1) && validFastCoord(p.Y1) &&
				validFastCoord(p.X2) && validFastCoord(p.Y2) {
				return fmt.Sprintf("draw %s %s %s %s %s", shape,
					formatFastCoord(*p.X1), formatFastCoord(*p.Y1),
					formatFastCoord(*p.X2), formatFastCoord(*p.Y2))
			}
		}
		return ""
	default:
		return ""
	}
}

func validFastCoord(v *float64) bool {
	return v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) && *v >= 0 && *v <= 1000
}

func formatFastCoord(v float64) string {
	if v == 0 {
		return "0"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func singleLineFastText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.Map(func(r rune) rune {
		switch r {
		case '\r', '\n', '\x00':
			return ' '
		default:
			return r
		}
	}, s)
	return strings.TrimSpace(s)
}

func clipUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	for i, r := range s {
		if i+utf8.RuneLen(r) > maxBytes {
			return strings.TrimSpace(s[:i])
		}
	}
	return s
}

var typedEscapes = strings.NewReplacer(`\`, `\\`, "\r\n", `\n`, "\n", `\n`, "\r", `\n`, "\t", `\t`, "\x00", "")

func escapeTyped(text string) string { return typedEscapes.Replace(text) }

// clipMiddle keeps both ends, where a text gets continued or corrected.
func clipMiddle(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	half := limit / 2
	return fmt.Sprintf("%s [%d characters left out] %s", string(r[:half]), len(r)-2*half, string(r[len(r)-half:]))
}
