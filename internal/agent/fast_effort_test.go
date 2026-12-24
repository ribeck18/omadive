package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/stream"
)

// nextFastReq is the next provider request, or nil if none comes in time.
func nextFastReq(h *fastSpeechHarness, wait time.Duration) *fastSSEReq {
	select {
	case r := <-h.requests:
		return r
	case <-time.After(wait):
		return nil
	}
}

// A queued call cut short by a spoken correction was not a failure. The next
// look at the corrected request should not think any harder because of it.
func TestFastLoopCorrectionDoesNotRaiseEffort(t *testing.T) {
	h := newFastSpeechHarness(t, true)
	entered, release := h.keys.gate("Tab")
	l, _ := h.startSpeech(t, "u1")
	h.speakPartial(t, l, "u1", "Press Tab then Return", "Press Tab then Return")
	s := h.nextSSEReq(t).openStream()
	s.delta("key Tab\nkey Return\n")
	streamRead(t, entered)
	h.speakPartial(t, l, "u1", " scratch that press Down", "Press Tab then Return scratch that press Down")
	time.Sleep(50 * time.Millisecond)
	close(release)
	r := nextFastReq(h, time.Second)
	if r == nil {
		t.Fatal("no look at the corrected request")
	}
	if !strings.Contains(r.rawBody, `"effort":"low"`) || strings.Contains(r.rawBody, `"effort":"medium"`) {
		t.Errorf("expected low effort after the correction:\n%s", r.rawBody)
	}
	s.release()
}

// A step that really fails still earns another look at low effort.
func TestFastLoopFailedStepRetriesAtLow(t *testing.T) {
	h := newFastSpeechHarness(t, false)
	h.keys.failOnce("Tab", errors.New("no focus"))
	h.text <- "Press Tab then Return"
	h.nextSSEReq(t).sendDeltas("key Tab\nkey Return\n")
	r := nextFastReq(h, 2*time.Second)
	if r == nil {
		t.Fatal("no look after the failed step")
	}
	if !strings.Contains(r.rawBody, `"effort":"low"`) || strings.Contains(r.rawBody, `"effort":"medium"`) {
		t.Errorf("expected a low-effort retry after the failed step:\n%s", r.rawBody)
	}
}

// What a command prints is data. A search that finds the words of a result
// the executor writes itself must not drop the calls after it.
func TestFastLoopShellOutputIsNotControl(t *testing.T) {
	for _, out := range []string{
		"notes.md:3: scroll did nothing, nothing moved",
		"retry: no effect",
		"Scrolled, but nothing on screen moved. (copied from a doc)",
		"Already performed 3 migrations",
		"ERROR: stopped after 3 actions", stream.ResultAlreadyPerformed, stream.ResultAlreadyTyped,
	} {
		t.Run(out, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newFastRig(true)
				r.s.Hands.Run = func(context.Context, string, ...string) (string, error) { return out, nil }
				r.run(t, false)
				r.text <- "search my notes and press Return"
				r.expect(t, "text search my notes and press Return")
				r.events <- fastCall("s1", "shell", `{"command":"grep -r moved ."}`, nil, nil)
				r.events <- fastCall("k1", "key", `{"combo":"Return"}`, nil, nil)
				r.events <- fastCall("d1", "done", `{}`, nil, nil)
				r.events <- stream.Event{Kind: stream.EventTurnEnd}
				want := out
				if strings.HasPrefix(out, "ERROR:") || out == stream.ResultAlreadyPerformed || out == stream.ResultAlreadyTyped {
					want = "Output: " + out
				}
				r.expect(t, "s1 true "+want, "k1 true ok", "d1 true ok")
			})
		})
	}
}
