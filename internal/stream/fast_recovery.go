package stream

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"time"
)

// The first failure keeps the default low effort. A second failure of the same
// step gets one look at medium. The third ends the request with an explanation.

const (
	fastSpentStep = 3 // failures of one step that end the request
	fastSpentTask = 6 // the same for any steps with no progress in between

	// Points this close (of 1000) are the same target.
	fastSamePoint = 8

	fastRetryNudge = "The same step has failed twice. Do not repeat it as it was. Reach the goal another way, or use say to tell the user what is in the way."
	fastBlocked    = "I tried this several times and it isn't working. Tell me how you'd like to go on."
)

var errStuck = errors.New("same step kept failing")

type failedStep struct {
	call  Event
	times int
}

type lastOutcome uint8

const (
	outcomeOK lastOutcome = iota
	outcomeFailed
	outcomeStalled // the last failure is only a screen that stayed the same
)

// fastRecovery counts what failed for one wording since something last worked.
type fastRecovery struct {
	asked   string
	failed  []failedStep
	lead    []Event // worked before the last failure in the same batch
	outcome lastOutcome

	// The last batch reported success. Until the screen confirms it, this is
	// what to go back to.
	unproven *unprovenStep
}

func (r *fastRecovery) futile() bool  { return r.outcome != outcomeOK }
func (r *fastRecovery) stalled() bool { return r.outcome == outcomeStalled }

type unprovenStep struct {
	before fastRecovery
	asked  string
	lead   []Event
	call   Event
}

// record takes in a finished batch and returns the effort for the next look.
// Steps cut short by the user, or skipped after a failure, count for nothing.
func (r *fastRecovery) record(b *fastBatch) string {
	var worked []Event
	for _, x := range b.records {
		if !x.done || isCutResult(x.result) {
			continue
		}
		if strings.HasPrefix(x.result, "ERROR:") || isNoEffectResult(x.call.Name, x.result) {
			return r.strike(b.asked, worked, x.call)
		}
		if !onlyInspects(x.call) {
			worked = append(worked, x.call)
		}
	}
	if n := len(worked); n != 0 {
		before := *r
		before.unproven = nil
		*r = fastRecovery{unproven: &unprovenStep{before, b.asked, worked[:n-1], worked[n-1]}}
		return fastEffortLow
	}
	r.outcome = outcomeOK
	return fastEffortLow
}

// unmoved is called when the screen did not react to the last batch.
func (r *fastRecovery) unmoved() string {
	effort := fastEffortLow
	if u := r.unproven; u != nil {
		*r = u.before
		effort = r.strike(u.asked, u.lead, u.call)
	}
	r.outcome = outcomeStalled
	return effort
}

func (r *fastRecovery) strike(asked string, worked []Event, call Event) string {
	r.unproven = nil
	// Steps that already led up to the last failure are no progress.
	if !fastWordsMatch(r.asked, asked) || !r.retraces(worked) {
		*r = fastRecovery{asked: asked, lead: worked}
	}
	r.outcome = outcomeFailed
	for i := range r.failed {
		if f := &r.failed[i]; sameStep(f.call, call) {
			f.times++
			if f.times == 2 {
				return fastEffortMedium
			}
			return fastEffortLow
		}
	}
	r.failed = append(r.failed, failedStep{call, 1})
	return fastEffortLow
}

func (r *fastRecovery) retraces(steps []Event) bool {
	for _, e := range steps {
		known := onlyInspects(e)
		for _, l := range r.lead {
			known = known || sameStep(l, e)
		}
		if !known {
			return false
		}
	}
	return true
}

// spent reports whether trying on would only repeat what keeps failing.
func (r *fastRecovery) spent(asked string) bool {
	if !fastWordsMatch(r.asked, asked) {
		return false
	}
	total := 0
	for _, f := range r.failed {
		if f.times >= fastSpentStep {
			return true
		}
		total += f.times
	}
	return total >= fastSpentTask
}

// onlyInspects reports whether a call leaves everything as it was, so that
// its success is no progress.
func onlyInspects(e Event) bool {
	switch e.Name {
	case "shell", "clipboard", "draw", "key":
		return false
	}
	return isNonVisualCommand(e)
}

// sameStep compares what two calls do. The model rarely hits the same pixel
// twice, or gives a target the same description.
func sameStep(a, b Event) bool {
	if a.Name != b.Name {
		return false
	}
	if a.Name == "type" {
		x, y := typedText(a), typedText(b)
		// A failure can cut the text short anywhere.
		return x == y || x != "" && y != "" && (strings.HasPrefix(x, y) || strings.HasPrefix(y, x))
	}
	p, q := stepArgs(a), stepArgs(b)
	_, aimed := p["x"].(float64)
	for _, m := range []map[string]any{p, q} {
		for k := range m {
			v, okV := p[k].(float64)
			w, okW := q[k].(float64)
			switch k {
			case "x", "y", "x1", "y1", "x2", "y2":
				if okV && okW && math.Abs(v-w) <= fastSamePoint {
					continue
				}
			case "label", "target":
				if aimed {
					continue
				}
			}
			if !reflect.DeepEqual(p[k], q[k]) {
				return false
			}
		}
	}
	return true
}

func stepArgs(e Event) (args map[string]any) {
	_ = json.Unmarshal(e.Args, &args)
	return args
}

func typedText(e Event) string {
	if text, ok := stepArgs(e)["text"].(string); ok {
		return text
	}
	if e.Typing != nil {
		return e.Typing.Written()
	}
	return ""
}

// Under s.mu. The screen changed in a way that matters while the round was
// watching it. A step that seemed to do nothing did work after all.
func (t *desktopTurn) screenMoved() {
	if t.recovery.stalled() {
		t.recovery = fastRecovery{}
	}
}

// Under s.mu. Failures belong to one wording. A correction starts afresh.
func (t *desktopTurn) recoverFor(words string) {
	if t.recovery.asked != "" && !fastWordsMatch(t.recovery.asked, words) {
		t.recovery = fastRecovery{}
		t.effort = fastEffortLow
	}
}

// Under s.mu. Ends a request that is stuck instead of paying for another look.
// Before the final transcript, which may still correct it, it only waits.
func (s *openAISession) giveUp(t *desktopTurn, revision uint64) {
	t.closeFastRound(errStuck)
	t.clearLink()
	t.worked = time.Now()
	if revision != 0 {
		s.post(t, Event{Kind: EventTurnEnd, Live: revision, Decision: DecisionTiming{Dropped: "stuck"}})
		return
	}
	if !t.isTranscribed() {
		t.due = true
		return
	}
	t.due = false
	t.finished = true
	t.history = remember(t.history, []any{map[string]string{"role": "assistant", "content": formatFastReply(fastBlocked)}})
	s.post(t, Event{Kind: EventReply, Text: fastBlocked})
	s.post(t, Event{Kind: EventTurnEnd, Final: true, Decision: DecisionTiming{Transport: "skipped", Planning: "none"}})
}
