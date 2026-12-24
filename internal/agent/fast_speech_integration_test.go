package agent

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/stream"
)

func TestFastSpeechStopTalkingValidPartialStartsBeforeWithheldFinal(t *testing.T) {
	t.Run("single key matching final does not repeat", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)

		live, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, live, "u1", "Press Tab", "Press Tab")
		h.stopTalking(t, "u1") // Final transcript is intentionally withheld.

		req := h.nextSSEReq(t)
		req.assertFastRequest(t, h.prompt, "Press Tab")
		req.sendDeltas("key ", "Tab\n", "done\n")

		// Action must execute before the withheld final arrives.
		h.waitKey(t, "Tab")
		if tm := h.waitTiming(t, "key"); tm.Err != nil || tm.Replayed {
			t.Fatalf("unexpected key timing: %+v", tm)
		}
		h.waitDecision(t)
		h.assertNoPhantomDone(t, "while final transcript is withheld")

		// Auto-answer any unexpected extra model request so the test fails cleanly rather than timing out.
		h.autoAnswer.Store(true)

		// Release matching final (with ASR punctuation difference).
		h.sendFinal(t, "u1", "Press Tab.")
		h.waitDone(t)
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab"}) {
			t.Fatalf("expected single key Tab, got %v", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 done event, got %d", got)
		}
		if got := h.reqCount.Load(); got != 1 {
			t.Fatalf("matching final triggered %d model requests (want 1); extra=%v", got, h.extraRequestsSnapshot())
		}
	})

	t.Run("key and type matching final does not repeat", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)

		live, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, live, "u1", "Press Tab and type copper sky", "Press Tab and type copper sky")
		h.stopTalking(t, "u1") // Final transcript is intentionally withheld.

		req := h.nextSSEReq(t)
		req.assertFastRequest(t, h.prompt, "Press Tab and type copper sky")
		req.sendDeltas("key Tab\n", "type copper ", "sky\n", "done\n")

		// Both actions must run before the withheld final arrives.
		h.waitKey(t, "Tab")
		h.waitTyped(t, "copper sky")
		if tm := h.waitTiming(t, "type"); tm.Err != nil || tm.Replayed {
			t.Fatalf("unexpected type timing: %+v", tm)
		}
		h.waitDecision(t)
		h.assertNoPhantomDone(t, "while final transcript is withheld")

		h.autoAnswer.Store(true)

		h.sendFinal(t, "u1", "Press Tab and type copper sky")
		h.waitDone(t)
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab"}) {
			t.Fatalf("expected single key Tab, got %v", got)
		}
		if got := h.typedText(); got != "copper sky" {
			t.Fatalf("expected typed text %q once, got %q", "copper sky", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 done event, got %d", got)
		}
		if got := h.reqCount.Load(); got != 1 {
			t.Fatalf("matching final triggered %d model requests (want 1); extra=%v", got, h.extraRequestsSnapshot())
		}
	})

	t.Run("provisional after live yield starts before withheld final", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)

		live, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, live, "u1", "Press Tab", "Press Tab")

		// Live look yields with bare wait; stopping speech must still start the provisional decision before final arrives.
		req1 := h.nextSSEReq(t)
		req1.assertFastRequest(t, h.prompt, "Press Tab")
		req1.sendDeltas("wait\n")
		h.waitDecision(t)
		h.assertNoPhantomDone(t, "after live yield during speech")

		h.stopTalking(t, "u1") // Final transcript is intentionally withheld.

		req2 := h.nextSSEReq(t)
		req2.assertFastRequest(t, h.prompt, "Press Tab")
		req2.sendDeltas("key Tab\n", "done\n")

		h.waitKey(t, "Tab")
		if tm := h.waitTiming(t, "key"); tm.Err != nil || tm.Replayed {
			t.Fatalf("unexpected key timing: %+v", tm)
		}
		h.waitDecision(t)
		h.assertNoPhantomDone(t, "while final transcript is withheld after provisional done")

		h.autoAnswer.Store(true)
		h.sendFinal(t, "u1", "Press Tab.")
		h.waitDone(t)
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab"}) {
			t.Fatalf("expected single key Tab, got %v", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 done event, got %d", got)
		}
		if got := h.reqCount.Load(); got != 2 {
			t.Fatalf("matching final triggered unexpected extra model request (got %d, want 2); extra=%v", got, h.extraRequestsSnapshot())
		}
	})
}

func TestFastSpeechFollowUpReplayDoesNotDuplicateDesktopAction(t *testing.T) {
	const words = "Press Tab and type copper sky"
	// The same words can be acted on by a look during speech or by the
	// provisional decision after it. Each subtest settles which before the
	// actions are sent, rather than leaving it to scheduling.
	replay := func(t *testing.T, provisional bool) {
		h := newFastSpeechHarness(t, true)

		live, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, live, "u1", words, words)
		req1 := h.nextSSEReq(t)
		if provisional {
			req1.sendDeltas("wait\n")
			h.waitDecision(t)
		}
		h.stopTalking(t, "u1")
		if provisional {
			req1 = h.nextSSEReq(t)
		}

		// Emit actions without done so a follow-up decision is genuinely required after final.
		req1.assertFastRequest(t, h.prompt, words)
		req1.sendDeltas("key Tab\n", "type copper sky\n")

		h.waitKey(t, "Tab")
		h.waitTyped(t, "copper sky")
		if tm := h.waitTiming(t, "type"); tm.Err != nil || tm.Early == provisional {
			t.Fatalf("unexpected type timing (provisional=%t): %+v", provisional, tm)
		}
		h.assertNoPhantomDone(t, "before final transcript")

		h.sendFinal(t, "u1", words)

		// Even if the follow-up decision tries to replay the typed text, the desktop must not repeat it.
		req2 := h.nextSSEReq(t)
		req2.assertFastRequest(t, h.prompt, words)
		req2.sendDeltas("type copper sky\n", "done\n")

		h.waitDone(t)
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab"}) {
			t.Fatalf("expected single key Tab, got %v", got)
		}
		if got := h.typedText(); got != "copper sky" {
			t.Fatalf("duplicate typed text slipped through: got %q, want %q", got, "copper sky")
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 done event, got %d", got)
		}
	}

	t.Run("live action", func(t *testing.T) { replay(t, false) })
	t.Run("provisional action", func(t *testing.T) { replay(t, true) })
}

// startProvisional speaks words and returns the request for the decision that
// follows the end of speech. The final transcript is still withheld.
func (h *fastSpeechHarness) startProvisional(t *testing.T, id, words string) *fastSSEReq {
	t.Helper()
	live, _ := h.startSpeech(t, id)
	h.speakPartial(t, live, id, words, words)
	h.nextReqFor(t, words).sendDeltas("wait\n") // leave it to the provisional decision
	h.waitDecision(t)
	h.stopTalking(t, id)
	return h.nextReqFor(t, words)
}

func TestFastSpeechRepeatsOfProvisionalActions(t *testing.T) {
	type lines = []string
	for _, tc := range []struct {
		name   string
		words  string  // live caption
		before []lines // responses carried out before the final transcript
		final  string  // same as words if empty
		after  []lines
		keys   []string
		typed  string
	}{
		// Replays of what has been done.
		{name: "whole plan", words: "Press Tab and type copper sky",
			before: []lines{{"key Tab\n", "type copper sky\n"}},
			after:  []lines{{"key Tab\n", "type copper sky\n", "done\n"}},
			keys:   lines{"combo Tab"}, typed: "copper sky"},
		{name: "submitted message", words: "Type hello and press Enter",
			before: []lines{{"type hello\n", "key Return\n"}},
			after:  []lines{{"type hello\n", "key Return\n", "done\n"}},
			keys:   lines{"combo Return"}, typed: "hello"},
		{name: "insisting on the same text", words: "Type copper sky",
			before: []lines{{"type copper sky\n"}},
			after:  []lines{{"type copper sky\n"}, {"type copper sky\n", "done\n"}},
			typed:  "copper sky"},
		{name: "punctuation in the final", words: "Press Tab and type copper sky", final: "Press tab, and type copper sky.",
			before: []lines{{"key Tab\n", "type copper sky\n"}},
			after:  []lines{{"key Tab\n", "type copper sky\n", "done\n"}},
			keys:   lines{"combo Tab"}, typed: "copper sky"},

		// Only an action the words call for again is repeated.
		{name: "a single key", words: "Press Enter",
			before: []lines{{"key Return\n"}},
			after:  []lines{{"key Return\n", "done\n"}},
			keys:   lines{"combo Return"}},
		{name: "select all and type", words: "Select all and type copper sky",
			before: []lines{{"key ctrl+a\n", "type copper sky\n"}},
			after:  []lines{{"key ctrl+a\n", "type copper sky\n", "done\n"}},
			keys:   lines{"combo ctrl+a"}, typed: "copper sky"},
		{name: "twice already done", words: "Type hello twice",
			before: []lines{{"type hello\n", "type hello\n"}},
			after:  []lines{{"type hello\n", "done\n"}},
			typed:  "hellohello"},
		{name: "twice and then a key", words: "Type hello twice then press Enter",
			before: []lines{{"type hello\n", "type hello\n", "key Return\n"}},
			after:  []lines{{"key Return\n", "done\n"}},
			keys:   lines{"combo Return"}, typed: "hellohello"},
		{name: "refusal of the text only", words: "Type hello and press Enter",
			before: []lines{{"type hello\n", "key Return\n"}},
			after:  []lines{{"type hello\n"}, {"key Return\n", "done\n"}},
			keys:   lines{"combo Return"}, typed: "hello"},

		{name: "same value in the next field", words: "Type copper sky then press Tab and put the same value into the next field",
			before: []lines{{"type copper sky\n", "key Tab\n"}},
			after:  []lines{{"type copper sky\n", "done\n"}},
			keys:   lines{"combo Tab"}, typed: "copper skycopper sky"},
		{name: "same value in the next field before the final", words: "Type copper sky then press Tab and put the same value into the next field",
			before: []lines{{"type copper sky\n", "key Tab\n"}, {"type copper sky\n"}},
			after:  []lines{{"done\n"}},
			keys:   lines{"combo Tab"}, typed: "copper skycopper sky"},
		{name: "not again", words: "Type hello and do not type it again",
			before: []lines{{"type hello\n"}},
			after:  []lines{{"type hello\n", "done\n"}},
			typed:  "hello"},
		{name: "repeat words as text", words: "Type the words once more",
			before: []lines{{"type once more\n"}},
			after:  []lines{{"type once more\n", "done\n"}},
			typed:  "once more"},

		// A continuation only does what was added.
		{name: "added words", words: "Press Tab", final: "Press Tab and type copper sky",
			before: []lines{{"key Tab\n", "done\n"}},
			after:  []lines{{"key Tab\n", "type copper sky\n", "done\n"}},
			keys:   lines{"combo Tab"}, typed: "copper sky"},

		// The same action again, because the request needs it.
		{name: "within one response", words: "Fill in the form",
			before: []lines{{"key Tab\n", "key Tab\n", "type a\n", "key Tab\n", "type a\n"}},
			after:  []lines{{"done\n"}},
			keys:   lines{"combo Tab", "combo Tab", "combo Tab"}, typed: "aa"},
		{name: "steps before the final", words: "Go to the last field",
			before: []lines{{"key Tab\n"}, {"key Tab\n"}},
			after:  []lines{{"done\n"}},
			keys:   lines{"combo Tab", "combo Tab"}},
		{name: "steps across the final", words: "Go to the last field",
			before: []lines{{"key Tab\n"}},
			after:  []lines{{"key Tab\n"}, {"key Tab\n", "done\n"}},
			keys:   lines{"combo Tab", "combo Tab", "combo Tab"}},
		{name: "asked for twice", words: "Type hello twice",
			before: []lines{{"type hello\n"}},
			after:  []lines{{"type hello\n", "done\n"}},
			typed:  "hellohello"},
		{name: "named twice", words: "Type hello", final: "Type hello, press Tab and type hello",
			before: []lines{{"type hello\n"}},
			after:  []lines{{"type hello\n", "done\n"}},
			typed:  "hellohello"},
		{name: "named twice and done twice", words: "Type hello press Tab type hello",
			before: []lines{{"type hello\n", "key Tab\n", "type hello\n"}},
			after:  []lines{{"type hello\n", "done\n"}},
			keys:   lines{"combo Tab"}, typed: "hellohello"},
		{name: "after moving on", words: "Put copper sky into the form",
			before: []lines{{"type copper sky\n"}},
			after:  []lines{{"key Tab\n", "type copper sky\n", "done\n"}},
			keys:   lines{"combo Tab"}, typed: "copper skycopper sky"},
		{name: "insisting on a key", words: "Fill in the column",
			before: []lines{{"key Down\n", "type 0\n"}},
			after:  []lines{{"key Down\n", "type 0\n"}, {"key Down\n", "type 0\n", "done\n"}},
			keys:   lines{"combo Down", "combo Down"}, typed: "00"},

		// Jane → Jake is another target, so its steps are not replays.
		{name: "changed target", words: "Press F6 and type Jane", final: "Press F6 and type Jake",
			before: []lines{{"key F6\n", "type Jane\n"}},
			after:  []lines{{"key F6\n", "type Jake\n", "done\n"}},
			keys:   lines{"combo F6", "combo F6"}, typed: "JaneJake"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFastSpeechHarness(t, true)
			final := tc.final
			if final == "" {
				final = tc.words
			}
			req := h.startProvisional(t, "u1", tc.words)
			for i, response := range tc.before {
				if i > 0 {
					req = h.nextReqFor(t, tc.words)
				}
				req.sendDeltas(response...)
				h.waitActions(t, len(slices.DeleteFunc(slices.Clone(response), func(l string) bool { return l == "done\n" })))
			}
			h.assertNoPhantomDone(t, "before the final transcript")
			h.sendFinal(t, "u1", final)
			for _, response := range tc.after {
				h.nextReqFor(t, final, tc.words).sendDeltas(response...)
			}
			h.waitDone(t)
			h.stop()

			if got := h.keys.snapshot(); !slices.Equal(got, tc.keys) {
				t.Errorf("pressed %v, want %v", got, tc.keys)
			}
			if got := h.typedText(); got != tc.typed {
				t.Errorf("typed %q, want %q", got, tc.typed)
			}
			if got := h.doneCount.Load(); got != 1 {
				t.Errorf("%d done events, want 1", got)
			}
		})
	}
}

// A response can begin before the final transcript and end after it. All of it
// was decided on the caption.
func TestFastSpeechFinalDuringProvisionalResponse(t *testing.T) {
	const words = "Press Tab and type copper sky"
	h := newFastSpeechHarness(t, true)
	s := h.startProvisional(t, "u1", words).openStream()
	defer s.release()
	s.delta("key Tab\n")
	h.waitActions(t, 1)
	h.sendFinal(t, "u1", words)
	s.delta("type copper sky\n")
	s.complete()
	h.waitActions(t, 1)

	h.nextReqFor(t, words).sendDeltas("type copper sky\n", "done\n")
	h.waitDone(t)
	h.stop()
	if got := h.typedText(); got != "copper sky" {
		t.Fatalf("typed %q, want it once", got)
	}
}

func TestFastSpeechSameRequestAgain(t *testing.T) {
	h := newFastSpeechHarness(t, true)
	for i, id := range []string{"u1", "u2"} {
		h.startProvisional(t, id, "Type copper sky").sendDeltas("type copper sky\n", "done\n")
		h.waitActions(t, 1)
		h.sendFinal(t, id, "Type copper sky.")
		h.waitDone(t)
		if got, want := h.typedText(), strings.Repeat("copper sky", i+1); got != want {
			t.Fatalf("after request %d: typed %q, want %q", i+1, got, want)
		}
	}
	h.stop()
}

func TestFastSpeechDifferentFinalCancelsQueuedWorkAndRedecides(t *testing.T) {
	t.Run("Jane to Jake cancels queued type", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)
		tabEntered, releaseTab := h.keys.gate("Tab")

		live, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, live, "u1", "Press Tab and type Jane", "Press Tab and type Jane")
		h.stopTalking(t, "u1")

		req1 := h.nextSSEReq(t)
		req1.assertFastRequest(t, h.prompt, "Press Tab and type Jane")
		req1.sendDeltas("key Tab\n", "type Jane\n", "done\n")

		// Confirm key Tab is running and the stale "type Jane" call is already queued in StreamSession.
		streamRead(t, tabEntered)
		stale := h.waitStreamEvent(t, "queued type call", func(e stream.Event) bool {
			return e.Kind == stream.EventToolCall && e.Name == "type"
		})
		h.assertNoPhantomDone(t, "while first action is blocked and final is withheld")
		if got := h.typedText(); got != "" {
			t.Fatalf("stale text %q typed before Tab finished", got)
		}

		// Deliver the different final transcript ("Jane" -> "Jake") while Tab is still executing.
		h.sendCorrection(t, "u1", "Press Tab and type Jake", stale)
		close(releaseTab)
		h.waitKey(t, "Tab")

		// Session must cancel queued "type Jane" and redecide with "Jake".
		req2 := h.nextSSEReq(t)
		req2.assertFastRequest(t, h.prompt, "Jake")
		if got := h.typedText(); got != "" {
			t.Fatalf("stale queued text %q executed despite different final", got)
		}
		h.assertNoPhantomDone(t, "before redecided final finishes")

		req2.sendDeltas("type Jake\n", "done\n")
		h.waitTyped(t, "Jake")
		h.waitDone(t)
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab"}) {
			t.Fatalf("expected single key Tab, got %v", got)
		}
		if got := h.typedText(); got != "Jake" {
			t.Fatalf("expected typed text %q only, got %q", "Jake", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 done event, got %d", got)
		}
	})

	t.Run("F1 to F12 cancels queued key", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)
		tabEntered, releaseTab := h.keys.gate("Tab")

		live, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, live, "u1", "Press Tab then F1", "Press Tab then F1")
		h.stopTalking(t, "u1")

		req1 := h.nextSSEReq(t)
		req1.assertFastRequest(t, h.prompt, "Press Tab then F1")
		req1.sendDeltas("key Tab\n", "key F1\n", "done\n")

		// Confirm key Tab is running and stale key F1 has already been queued.
		streamRead(t, tabEntered)
		stale := h.waitStreamEvent(t, "queued F1 key call", func(e stream.Event) bool {
			return e.Kind == stream.EventToolCall && e.Name == "key" && strings.Contains(string(e.Args), `"F1"`)
		})
		h.assertNoPhantomDone(t, "while Tab is blocked and final is withheld")

		h.sendCorrection(t, "u1", "Press Tab then F12", stale)
		close(releaseTab)
		h.waitKey(t, "Tab")

		req2 := h.nextSSEReq(t)
		req2.assertFastRequest(t, h.prompt, "F12")
		if got := h.keys.snapshot(); slices.Contains(got, "combo F1") {
			t.Fatalf("stale queued F1 executed despite F12 final: %v", got)
		}
		h.assertNoPhantomDone(t, "before redecided F12 completes")

		req2.sendDeltas("key F12\n", "done\n")
		h.waitKey(t, "F12")
		h.waitDone(t)
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab", "combo F12"}) {
			t.Fatalf("expected [combo Tab, combo F12], got %v", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 done event, got %d", got)
		}
	})

	t.Run("F1 to F12 cancels in-flight SSE response", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)

		live, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, live, "u1", "Press F1", "Press F1")
		h.stopTalking(t, "u1")

		req1 := h.nextSSEReq(t)
		req1.assertFastRequest(t, h.prompt, "Press F1")
		s1 := req1.openStream()
		defer s1.release()

		// Different final arrives before the in-flight model response emits any command.
		h.sendFinal(t, "u1", "Press F12")

		select {
		case <-req1.cancelled():
		case <-time.After(3 * time.Second):
			t.Fatal("in-flight SSE request for F1 was not cancelled when F12 final arrived")
		}
		h.assertNoPhantomDone(t, "after cancelling stale in-flight SSE")

		req2 := h.nextSSEReq(t)
		req2.assertFastRequest(t, h.prompt, "Press F12")
		req2.sendDeltas("key F12\n", "done\n")

		h.waitKey(t, "F12")
		h.waitDone(t)
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo F12"}) {
			t.Fatalf("expected [combo F12] only, got %v", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 done event, got %d", got)
		}
	})

	t.Run("provisional Jane to Jake without done cancels queued type", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)
		tabEntered, releaseTab := h.keys.gate("Tab")

		live, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, live, "u1", "Press Tab and type Jane", "Press Tab and type Jane")

		// Yield during live speech so the action starts specifically as a stop-talking provisional round.
		req1 := h.nextSSEReq(t)
		req1.assertFastRequest(t, h.prompt, "Press Tab and type Jane")
		req1.sendDeltas("wait\n")
		h.waitDecision(t)

		h.stopTalking(t, "u1")

		req2 := h.nextSSEReq(t)
		req2.assertFastRequest(t, h.prompt, "Press Tab and type Jane")
		req2.sendDeltas("key Tab\n", "type Jane\n")

		streamRead(t, tabEntered)
		stale := h.waitStreamEvent(t, "queued provisional type Jane", func(e stream.Event) bool {
			return e.Kind == stream.EventToolCall && e.Name == "type"
		})
		h.assertNoPhantomDone(t, "while provisional Tab is blocked and final is withheld")

		h.sendCorrection(t, "u1", "Press Tab and type Jake", stale)
		close(releaseTab)
		h.waitKey(t, "Tab")

		req3 := h.nextSSEReq(t)
		req3.assertFastRequest(t, h.prompt, "Jake")
		if got := h.typedText(); got != "" {
			t.Fatalf("stale queued provisional text %q executed despite Jake final", got)
		}
		h.assertNoPhantomDone(t, "before redecided Jake finishes")

		req3.sendDeltas("type Jake\n", "done\n")
		h.waitTyped(t, "Jake")
		h.waitDone(t)
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab"}) {
			t.Fatalf("expected single key Tab, got %v", got)
		}
		if got := h.typedText(); got != "Jake" {
			t.Fatalf("expected typed text %q only, got %q", "Jake", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 done event, got %d", got)
		}
	})

	t.Run("provisional send to Jane to Jake aborts open streaming type", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)

		live, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, live, "u1", "send to Jane", "send to Jane")

		// Yield during live speech so the provisional finalization owns the open type stream.
		req1 := h.nextSSEReq(t)
		req1.assertFastRequest(t, h.prompt, "send to Jane")
		req1.sendDeltas("wait\n")
		h.waitDecision(t)

		h.stopTalking(t, "u1")

		req2 := h.nextSSEReq(t)
		req2.assertFastRequest(t, h.prompt, "send to Jane")
		s2 := req2.openStream()
		defer s2.release()

		// Stream the beginning of an open type line without a newline so TextStream is actively open.
		s2.delta("type To: ")
		h.waitTyped(t, "To: ")
		h.assertNoPhantomDone(t, "while provisional streaming type is open")

		// Correction arrives while the provisional type stream is still open.
		h.sendFinal(t, "u1", "send to Jake")

		select {
		case <-req2.cancelled():
		case <-time.After(3 * time.Second):
			t.Fatal("provisional SSE with open streaming type was not cancelled on send to Jane -> send to Jake")
		}
		// Any late delta after cancellation must never land.
		s2.delta("Jane\n")
		s2.delta("key Return\n")
		h.assertNoPhantomDone(t, "after aborting open provisional type stream")

		req3 := h.nextSSEReq(t)
		req3.assertFastRequest(t, h.prompt, "send to Jake")
		if got := h.typedText(); strings.Contains(got, "Jane") {
			t.Fatalf("stale recipient leaked from aborted streaming type: %q", got)
		}
		if got := h.keys.snapshot(); len(got) != 0 {
			t.Fatalf("stale key executed after aborted streaming type: %v", got)
		}

		req3.sendDeltas("type Jake\n", "key Return\n", "done\n")
		h.waitTyped(t, "To: Jake")
		h.waitKey(t, "Return")
		h.waitDone(t)
		h.stop()

		if got := h.typedText(); strings.Contains(got, "Jane") || !strings.Contains(got, "Jake") {
			t.Fatalf("expected Jake without stale Jane, got %q", got)
		}
		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Return"}) {
			t.Fatalf("expected single Return after redecision, got %v", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 done event, got %d", got)
		}
	})

	t.Run("provisional send to Jane to Jake cancels queued Return", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)
		typeEntered, typeAborted := h.blockNextType()

		live, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, live, "u1", "send to Jane", "send to Jane")

		req1 := h.nextSSEReq(t)
		req1.assertFastRequest(t, h.prompt, "send to Jane")
		req1.sendDeltas("wait\n")
		h.waitDecision(t)

		h.stopTalking(t, "u1")

		req2 := h.nextSSEReq(t)
		req2.assertFastRequest(t, h.prompt, "send to Jane")
		req2.sendDeltas("type Jane\n", "key Return\n", "done\n")

		// Confirm type Jane is in flight and Return is already queued behind it.
		streamRead(t, typeEntered)
		stale := h.waitStreamEvent(t, "queued Return after provisional type Jane", func(e stream.Event) bool {
			return e.Kind == stream.EventToolCall && e.Name == "key" && strings.Contains(string(e.Args), `"Return"`)
		})
		h.assertNoPhantomDone(t, "while provisional type Jane is in flight and Return is queued")

		// Correction arrives before Return executes. It must also stop the typing in flight.
		h.sendCorrection(t, "u1", "send to Jake", stale)
		streamRead(t, typeAborted)

		req3 := h.nextSSEReq(t)
		req3.assertFastRequest(t, h.prompt, "send to Jake")
		if got := h.keys.snapshot(); len(got) != 0 {
			t.Fatalf("stale queued Return executed after send to Jane -> send to Jake: %v", got)
		}
		h.assertNoPhantomDone(t, "before redecided send to Jake finishes")

		req3.sendDeltas("type Jake\n", "key Return\n", "done\n")
		h.waitTyped(t, "Jake")
		h.waitKey(t, "Return")
		h.waitDone(t)
		h.stop()

		if got := h.typedText(); strings.Contains(got, "Jane") || got != "Jake" {
			t.Fatalf("expected Jake without stale Jane, got %q", got)
		}
		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Return"}) {
			t.Fatalf("expected single Return from redecision, got %v", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 done event, got %d", got)
		}
	})
}

func TestFastSpeechLocalOpenGmailBypassesModel(t *testing.T) {
	t.Run("typed bypasses model", func(t *testing.T) {
		h := newFastSpeechHarness(t, false)
		h.autoAnswer.Store(true) // fail loudly if any HTTP model call happens instead of blocking

		h.text <- "open gmail"

		h.waitStart(t, "xdg-open https://mail.google.com")
		h.waitDone(t)
		h.stop()

		if got := h.reqCount.Load(); got != 0 {
			t.Fatalf("local typed 'open gmail' unexpectedly called model %d times: %v", got, h.extraRequestsSnapshot())
		}
		if got := h.startsSnapshot(); !slices.Equal(got, []string{"xdg-open https://mail.google.com"}) {
			t.Fatalf("expected single fake Start launch, got %v", got)
		}
		if got := h.runsSnapshot(); len(got) != 0 {
			t.Fatalf("unexpected Run calls: %v", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 done event, got %d", got)
		}
	})

	t.Run("during speech bypasses model", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)
		h.autoAnswer.Store(true)

		live, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, live, "u1", "open gmail", "open gmail")

		// Local action must fire during speech before stop-talking or final transcript.
		h.waitStart(t, "xdg-open https://mail.google.com")
		if tm := h.waitTiming(t, "open_url"); tm.Err != nil || tm.Replayed {
			t.Fatalf("unexpected local open_url timing: %+v", tm)
		}
		h.assertNoPhantomDone(t, "during ongoing speech after local open gmail")
		if got := h.reqCount.Load(); got != 0 {
			t.Fatalf("local spoken 'open gmail' called model %d times during speech", got)
		}

		h.stopTalking(t, "u1")
		h.assertNoPhantomDone(t, "while final transcript is withheld after local open gmail")

		h.sendFinal(t, "u1", "Open Gmail.")
		h.waitDone(t)
		h.stop()

		if got := h.reqCount.Load(); got != 0 {
			t.Fatalf("local spoken 'open gmail' unexpectedly called model %d times: %v", got, h.extraRequestsSnapshot())
		}
		if got := h.startsSnapshot(); !slices.Equal(got, []string{"xdg-open https://mail.google.com"}) {
			t.Fatalf("expected single fake Start launch, got %v", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 done event, got %d", got)
		}
	})
}

func TestFastSpeechContinuedSpeechPreservesProgress(t *testing.T) {
	t.Run("across pause", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)
		tabEntered, releaseTab := h.keys.gate("Tab")

		live1, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, live1, "u1", "Press Tab", "Press Tab")
		h.stopTalking(t, "u1")

		// Part 1 leaves the request unfinished (no done line) and blocks inside key Tab.
		req1 := h.nextSSEReq(t)
		req1.assertFastRequest(t, h.prompt, "Press Tab")
		req1.sendDeltas("key Tab\n")

		streamRead(t, tabEntered)
		h.waitDecision(t)
		h.assertNoPhantomDone(t, "during unfinished part 1")

		h.sendFinal(t, "u1", "Press Tab")

		// User resumes speaking before part 1 finishes; progress and active action must be preserved.
		live2, start2 := h.startSpeech(t, "u2")
		if !start2.Continues {
			t.Fatalf("expected continued speech EventSpeechStart.Continues=true, got %+v", start2)
		}
		if !strings.Contains(start2.Words, "Press Tab") {
			t.Fatalf("expected continued speech Words to include prior request, got %q", start2.Words)
		}

		h.speakPartial(t, live2, "u2", "and type copper sky", "and type copper sky")
		h.stopTalking(t, "u2")

		// Release Tab: it must succeed (not be cancelled) and carry its progress into part 2.
		close(releaseTab)
		h.waitKey(t, "Tab")
		if tm := h.waitTiming(t, "key"); tm.Err != nil {
			t.Fatalf("part 1 key Tab failed after speech continued: %+v", tm)
		}

		req2 := h.nextSSEReq(t)
		req2.assertFastRequest(t, h.prompt, "Press Tab", "and type copper sky")
		if input := req2.inputText(); !strings.Contains(input, "Tab") && !strings.Contains(input, "ok") {
			t.Fatalf("continued speech request lost prior progress:\n%s", input)
		}
		req2.sendDeltas("type copper sky\n", "done\n")

		h.waitTyped(t, "copper sky")
		h.waitTiming(t, "type")
		h.waitDecision(t)
		h.assertNoPhantomDone(t, "while part 2 final transcript is withheld")

		h.autoAnswer.Store(true)
		h.sendFinal(t, "u2", "and type copper sky")
		h.waitDone(t)
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab"}) {
			t.Fatalf("expected key Tab once, got %v", got)
		}
		if got := h.typedText(); got != "copper sky" {
			t.Fatalf("expected typed text %q once, got %q", "copper sky", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 done event, got %d", got)
		}
		if got := h.reqCount.Load(); got != 2 {
			t.Fatalf("expected 2 model requests total, got %d (extra=%v)", got, h.extraRequestsSnapshot())
		}
	})

	t.Run("growing within utterance", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)

		live, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, live, "u1", "Press Tab", "Press Tab")

		req1 := h.nextSSEReq(t)
		req1.assertFastRequest(t, h.prompt, "Press Tab")
		req1.sendDeltas("key Tab\n", "done\n")

		h.waitKey(t, "Tab")
		if tm := h.waitTiming(t, "key"); tm.Err != nil {
			t.Fatalf("unexpected key timing: %+v", tm)
		}
		h.waitDecision(t)
		h.assertNoPhantomDone(t, "while user is still speaking")

		// User adds more words in the same utterance.
		h.feedAudio()
		h.speakPartial(t, live, "u1", " and type copper sky", "Press Tab and type copper sky")
		h.stopTalking(t, "u1")

		req2 := h.nextSSEReq(t)
		req2.assertFastRequest(t, h.prompt, "Press Tab and type copper sky")
		req2.sendDeltas("type copper sky\n", "done\n")

		h.waitTyped(t, "copper sky")
		h.waitTiming(t, "type")
		h.waitDecision(t)
		h.assertNoPhantomDone(t, "while final transcript is withheld")

		h.autoAnswer.Store(true)
		h.sendFinal(t, "u1", "Press Tab and type copper sky")
		h.waitDone(t)
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab"}) {
			t.Fatalf("expected key Tab once, got %v", got)
		}
		if got := h.typedText(); got != "copper sky" {
			t.Fatalf("expected typed text %q once, got %q", "copper sky", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected exactly 1 done event, got %d", got)
		}
		if got := h.reqCount.Load(); got != 2 {
			t.Fatalf("expected 2 model requests total, got %d (extra=%v)", got, h.extraRequestsSnapshot())
		}
	})
}

func TestFastSpeechNoPhantomDoneOnFailedBatch(t *testing.T) {
	h := newFastSpeechHarness(t, false)
	h.keys.failOnce("Tab", errors.New("temporary focus error"))

	h.text <- "Press Tab"

	req1 := h.nextSSEReq(t)
	req1.assertFastRequest(t, h.prompt, "Press Tab")
	req1.sendDeltas("key Tab\n", "done\n")

	if tm := h.waitTiming(t, "key"); tm.Err == nil {
		t.Fatalf("expected first key Tab to fail, got %+v", tm)
	}
	h.assertNoPhantomDone(t, "after failed batch with trailing done")

	// Session must continue and ask the model to recover instead of finishing.
	req2 := h.nextSSEReq(t)
	req2.assertFastRequest(t, h.prompt, "temporary focus error")
	req2.sendDeltas("key Tab\n", "done\n")

	h.waitKey(t, "Tab")
	h.waitDone(t)
	h.stop()

	if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab"}) {
		t.Fatalf("expected single successful key Tab, got %v", got)
	}
	if got := h.doneCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 done event after recovery, got %d", got)
	}
}

// The final transcript of an earlier speech item can arrive after the user has
// resumed. It must not cancel work decided on the words of the later item.
func TestFastSpeechEarlierFinalAfterResumeKeepsQueuedWork(t *testing.T) {
	h := newFastSpeechHarness(t, true)
	h.startProvisional(t, "u1", "Press Tab").sendDeltas("key Tab\n", "done\n")
	h.waitActions(t, 1)
	h.waitDecision(t)

	live2, started := h.startSpeech(t, "u2")
	if !started.Continues {
		t.Fatal("second speech item did not continue the request")
	}
	const more = "then press F6 and F12"
	h.speakPartial(t, live2, "u2", more, more)
	h.nextReqFor(t, more).sendDeltas("wait\n")
	h.waitDecision(t)
	h.stopTalking(t, "u2")

	entered, release := h.keys.gate("F6")
	h.nextReqFor(t, more).sendDeltas("key F6\n", "key F12\n", "done\n")
	streamRead(t, entered)
	queued := h.waitStreamEvent(t, "queued F12", func(e stream.Event) bool {
		return e.Kind == stream.EventToolCall && strings.Contains(string(e.Args), "F12")
	})

	// u1's final arrives late, then the matching final of u2.
	// The session does not report the final of an earlier item, so the one
	// of u2 behind it settles that both were handled.
	h.primary.send(t, map[string]any{
		"type":       "conversation.item.input_audio_transcription.completed",
		"item_id":    "u1",
		"transcript": "Press Tab.",
	})
	h.sendFinal(t, "u2", more)
	select {
	case <-queued.Invalidated:
		t.Fatal("matching finals invalidated the queued F12")
	default:
	}
	close(release)
	h.waitDone(t)
	h.stop()
	if got, want := h.keys.snapshot(), []string{"combo Tab", "combo F6", "combo F12"}; !slices.Equal(got, want) {
		t.Fatalf("pressed %v, want %v", got, want)
	}
}

// A late final of an earlier item that changes what was asked still cancels the
// work decided on the old words.
func TestFastSpeechEarlierFinalCorrectionAfterResumeCancelsQueuedWork(t *testing.T) {
	h := newFastSpeechHarness(t, true)
	h.startProvisional(t, "u1", "Press Tab").sendDeltas("key Tab\n", "done\n")
	h.waitActions(t, 1)
	h.waitDecision(t)

	live2, _ := h.startSpeech(t, "u2")
	const more = "then press F6 and F12"
	h.speakPartial(t, live2, "u2", more, more)
	h.nextReqFor(t, more).sendDeltas("wait\n")
	h.waitDecision(t)
	h.stopTalking(t, "u2")

	entered, release := h.keys.gate("F6")
	h.nextReqFor(t, more).sendDeltas("key F6\n", "key F12\n", "done\n")
	streamRead(t, entered)
	queued := h.waitStreamEvent(t, "queued F12", func(e stream.Event) bool {
		return e.Kind == stream.EventToolCall && strings.Contains(string(e.Args), "F12")
	})

	h.primary.send(t, map[string]any{
		"type":       "conversation.item.input_audio_transcription.completed",
		"item_id":    "u1",
		"transcript": "Press Escape.",
	})
	select {
	case <-queued.Invalidated:
	case <-time.After(3 * time.Second):
		t.Fatal("a corrected earlier item did not cancel the queued F12")
	}
	close(release)
	h.waitKey(t, "Tab")
	h.waitKey(t, "F6")
	time.Sleep(100 * time.Millisecond)
	h.stop()
	if got := h.keys.snapshot(); slices.Contains(got, "combo F12") {
		t.Fatalf("F12 was pressed after the correction: %v", got)
	}
}
