package stream

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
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
const maxFastActionRunes = 12_000

// formatFastAction writes an action down for the history. Typed text appears
// the way the model has to write it.
func formatFastAction(e Event) string {
	args := strings.TrimSpace(string(e.Args))
	if e.Name == "type" {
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
		return plainTypePrefix + escapeTyped(clipMiddle(text, maxFastActionRunes))
	}
	if args == "" || args == "{}" {
		return e.Name
	}
	return e.Name + " " + clipMiddle(args, maxFastActionRunes)
}

var typedEscapes = strings.NewReplacer(`\`, `\\`, "\r\n", `\n`, "\n", `\n`, "\r", `\n`, "\t", `\t`)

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
