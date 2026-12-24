package stream

import (
	"encoding/json"
	"testing"
)

func TestResultClassification(t *testing.T) {
	for _, c := range []struct {
		name, result string
		noEffect     bool
	}{
		{"scroll", ResultScrollUnmoved + " Try Page_Down.", true},
		{"key", ResultAlreadyPerformed, true},
		{"type", ResultAlreadyTyped, true},
		// Data that quotes control words is still data.
		{"shell", "build.log: nothing moved, no effect, no visible change", false},
		{"shell", ResultScrollUnmoved + " (copied from a doc)", false},
		{"browser", "link: Nothing on screen moved\nbutton: No effect", false},
		{"shell", "Already performed 3 migrations", false},
		{"clipboard", "Already performed. Continue from the current screen. And more", false},
		{"scroll", "ok", false},
	} {
		if got := isNoEffectResult(c.name, c.result); got != c.noEffect {
			t.Errorf("isNoEffectResult(%q, %q) = %v", c.name, c.result, got)
		}
	}
	for result, want := range map[string]bool{
		"ERROR: stopped after 12 actions":                  true,
		"ERROR: wait for a user request":                   true,
		"ERROR: stopped after 12 files":                    false,
		"ERROR: stopped after 12 actions, then it hung":    false,
		"ERROR: stopped after ":                            false,
		"ERROR: stopped after a crash in the build":        false,
		"ERROR: Save not found":                            false,
		"stopped after 12 actions":                         false,
		"x\nERROR: stopped after 12 actions":               false,
		"ERROR: wait for a user request, said the script":  false,
		"ERROR: " + CutPaused:                              false,
		"ERROR: stopped after 1 actions\nERROR: more text": false,
	} {
		if got := isExecutorStopError(result); got != want {
			t.Errorf("isExecutorStopError(%q) = %v", result, got)
		}
	}
	for result, want := range map[string]bool{
		"ERROR: " + CutSpeechChanged:           true,
		"ERROR: " + CutPaused:                  true,
		"ERROR: " + CutSuperseded:              true,
		"ERROR: " + CutBatchFailed:             true,
		"ERROR: " + CutMonitor:                 true,
		"ERROR: " + CutNoEffect:                true,
		"ERROR: context canceled":              true,
		"ERROR: spoken stop: context canceled": true,
		"ERROR: typing stopped after about 4 characters: " + CutSpeechChanged: true,
		"ERROR: Save not found":                        false,
		"ERROR: context deadline exceeded":             false,
		"ERROR: the click failed because " + CutPaused: false,
		CutPaused: false,
		"ok":      false,
	} {
		if got := isCutResult(result); got != want {
			t.Errorf("isCutResult(%q) = %v", result, got)
		}
	}
}

func call(name, args string) Event {
	return Event{Kind: EventToolCall, Name: name, Args: json.RawMessage(args)}
}

// calls answers a look with the given calls, in one response.
func calls(evs ...Event) func(decision) responseOutput {
	return func(d decision) (out responseOutput) {
		for _, e := range evs {
			e.ID = newCommandCallID()
			d.sink.call(e)
			out.begun = append(out.begun, e)
			out.calls = append(out.calls, e)
		}
		return out
	}
}

// nextEffort asks for the next look, as it follows the last results, and says
// what effort it ran at. The effort of the earlier look is read first.
func (r *fastRig) nextEffort(want string) {
	r.Helper()
	r.look(waits)
	r.effort(want)
}

func shellCall() Event { return call("shell", `{"command":"grep -r thing ."}`) }

// What a command printed is data. Quoting the words of a result the executor
// itself writes must neither raise the effort nor stop the request.
func TestFastLoopDataIsNotControl(t *testing.T) {
	for name, data := range map[string]string{
		"nothing moved":     "docs/scroll.md:12: warn: nothing moved after the scroll",
		"no effect":         "no effect",
		"scroll sentence":   ResultScrollUnmoved + " The page may already be at its end.",
		"already performed": ResultAlreadyPerformed + " (from a log)",
	} {
		t.Run(name, func(t *testing.T) {
			r := newFastRig(t)
			if err := r.s.SendText(r.s.ctx, "search the repo"); err != nil {
				t.Fatal(err)
			}
			r.look(calls(shellCall()))
			r.effort("none")
			e := fastWaitEvent(t, r.s, EventToolCall)
			r.ack(e, data)
			r.nextEffort("none")
			if r.finished() {
				t.Fatal("data stopped the request")
			}
		})
	}
}

// Output that begins with the failure marker is still taken for a failed step,
// but only the executor's exact stop text ends the request.
func TestFastLoopDataBeginningWithErrorDoesNotStop(t *testing.T) {
	r := newFastRig(t)
	if err := r.s.SendText(r.s.ctx, "search the repo"); err != nil {
		t.Fatal(err)
	}
	r.look(calls(shellCall()))
	r.effort("none")
	r.ack(fastWaitEvent(t, r.s, EventToolCall), "ERROR: stopped after 3 files")
	r.nextEffort("low") // a step that failed, but still not the executor's stop
	if r.finished() {
		t.Fatal("output stopped the request")
	}
}

// The executor's own words keep their effect.
func TestFastLoopControlResultsStillCount(t *testing.T) {
	for _, c := range []struct {
		name, args, result, effort string
	}{
		{"scroll", `{"direction":"down"}`, ResultScrollUnmoved + " Try Page_Down.", "low"},
		{"key", `{"combo":"Tab"}`, ResultAlreadyPerformed, "low"},
		{"type", `{"text":"hi"}`, ResultAlreadyTyped, "low"},
		{"key", `{"combo":"Tab"}`, "ERROR: Save not found", "low"},
		{"key", `{"combo":"Tab"}`, "ok", "none"},
	} {
		t.Run(c.name+" "+c.result, func(t *testing.T) {
			r := newFastRig(t)
			if err := r.s.SendText(r.s.ctx, "do it"); err != nil {
				t.Fatal(err)
			}
			r.look(calls(call(c.name, c.args)))
			r.effort("none")
			r.ran(c.name, c.result)
			if c.effort == "none" {
				return // a plain success waits for the screen, see TestFastLoopAdaptiveReasoning
			}
			r.nextEffort(c.effort)
		})
	}
}

// A call cut short by a correction, a pause or a cancellation did not fail, so
// the look that follows is no reason to think harder. A real failure still is.
func TestFastLoopCutStepsDoNotRaiseEffort(t *testing.T) {
	for name, tail := range map[string]string{
		"corrected":     "ERROR: " + CutSpeechChanged,
		"superseded":    "ERROR: " + CutSuperseded,
		"paused":        "ERROR: " + CutPaused,
		"cancelled":     "ERROR: context canceled",
		"voice stop":    "ERROR: spoken stop: context canceled",
		"cut typing":    "ERROR: typing stopped after about 4 characters, ending in \"hi\": " + CutSpeechChanged,
		"batch tail":    "ERROR: " + CutBatchFailed,
		"after monitor": "ERROR: " + CutMonitor,
	} {
		t.Run(name, func(t *testing.T) {
			r := newFastRig(t)
			if err := r.s.SendText(r.s.ctx, "search twice"); err != nil {
				t.Fatal(err)
			}
			r.look(calls(shellCall(), shellCall()))
			r.effort("none")
			r.ran("shell", "ok")
			r.ran("shell", tail)
			r.nextEffort("none")
		})
		t.Run(name+" after a failure", func(t *testing.T) {
			r := newFastRig(t)
			if err := r.s.SendText(r.s.ctx, "search twice"); err != nil {
				t.Fatal(err)
			}
			r.look(calls(shellCall(), shellCall()))
			r.effort("none")
			r.ran("shell", "ERROR: grep: no such directory")
			r.ran("shell", tail)
			r.nextEffort("low")
		})
	}
}
