package agent

import (
	"slices"
	"strings"
	"testing"

	"github.com/ribeck18/omadive/internal/stream"
)

// A queued Return behind a gated Tab, then more words before the final
// transcript. Spoken retractions must drop the queued line even though the
// batch is already in flight; additions must leave it alone.
func TestFastSpeechSpokenCorrectionsOfInFlightBatch(t *testing.T) {
	const said = "Press Tab then Return"
	for _, c := range []struct {
		tail    string
		dropped bool
	}{
		{" no wait don't", true},
		{", wait, don't", true},
		{", actually, make that Down", true},
		{" I mean Down", true},
		{" scratch that", true},
		{" and make him brave", false},
		{" and then wait ten seconds", false},
	} {
		t.Run(c.tail, func(t *testing.T) {
			h := newFastSpeechHarness(t, true)
			entered, release := h.keys.gate("Tab")
			live, _ := h.startSpeech(t, "u1")
			h.speakPartial(t, live, "u1", said, said)
			s := h.nextSSEReq(t).openStream()
			defer s.release()
			s.delta("key Tab\nkey Return\n")
			streamRead(t, entered)
			h.waitStreamEvent(t, "queued Return", func(e stream.Event) bool {
				return e.Kind == stream.EventToolCall && strings.Contains(string(e.Args), `"Return"`)
			})
			h.speakPartial(t, live, "u1", c.tail, said+c.tail)
			h.stopTalking(t, "u1")
			h.sendFinal(t, "u1", said+c.tail)
			close(release)
			h.waitKey(t, "Tab")
			if tm := h.waitTiming(t, "key"); tm.Err != nil {
				t.Fatalf("unexpected Tab timing: %+v", tm)
			}
			tm := h.waitTiming(t, "key")
			if c.dropped {
				if tm.Err == nil {
					t.Fatalf("queued Return ran after %q", c.tail)
				}
				s.complete()
				h.stop()
				if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab"}) {
					t.Fatalf("pressed %v, want only Tab", got)
				}
				return
			}
			if tm.Err != nil {
				t.Fatalf("queued Return dropped by an addition %q: %+v", c.tail, tm)
			}
			s.complete()
			h.stop()
			if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab", "combo Return"}) {
				t.Fatalf("pressed %v, want Tab and Return", got)
			}
		})
	}
}
