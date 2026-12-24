package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/stream"
)

// The model answers the complete request so far with a long text and a done.
// While it is still writing, the user adds to the request. The done only
// reaches the desktop after that and must not end anything: the text goes on
// undisturbed, and the added words get an answer of their own.
func TestFastSpeechDoneWrittenBeforeMoreSpeech(t *testing.T) {
	const added = "and sign it with love"
	for _, tc := range []struct {
		name  string
		heard int // steps of the added speech before the done arrives
	}{
		{"speech only just started", 0},
		{"still speaking", 1},
		{"final transcript pending", 2},
		{"after the final transcript", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFastSpeechHarness(t, true)
			live, _ := h.startSpeech(t, "u1")
			h.speakPartial(t, live, "u1", "Write a letter", "Write a letter")
			h.nextSSEReq(t).sendDeltas("wait\n")
			h.waitDecision(t)
			h.stopTalking(t, "u1")
			h.sendFinal(t, "u1", "Write a letter")

			// A current decision on final words, unlike a provisional one.
			first := h.nextSSEReq(t)
			first.assertFastRequest(t, h.prompt, "Write a letter", "The user has stopped speaking.")
			s := first.openStream()
			s.delta("type Dear Mara, ")
			h.waitTyped(t, "Dear Mara, ")

			live, start := h.startSpeech(t, "u2")
			if !start.Continues {
				t.Fatal("the added speech started a new request")
			}
			steps := []func(){
				func() { h.speakPartial(t, live, "u2", added, added) },
				func() { h.stopTalking(t, "u2") },
				func() { h.sendFinal(t, "u2", added+".") },
			}
			for _, step := range steps[:tc.heard] {
				step()
			}

			s.delta("how are you?")
			h.waitTyped(t, "Dear Mara, how are you?")
			s.delta("\ndone\n")
			s.complete()
			if tm := h.waitTiming(t, "type"); tm.Err != nil {
				t.Fatalf("added words stopped the text: %v", tm.Err)
			}
			h.waitTiming(t, "done")
			select {
			case <-h.doneCh:
				t.Fatal("a done for fewer words ended the request")
			case <-time.After(60 * time.Millisecond):
			}

			for _, step := range steps[tc.heard:] {
				step()
			}
			// A live look may come before the final one. It has the same words.
			next := h.nextSSEReq(t)
			next.assertFastRequest(t, h.prompt, added, "Dear Mara, how are you?", "The done above did not cover this.")
			next.sendDeltas("type  Love, Riley\n", "done\n")
			h.waitTyped(t, "Dear Mara, how are you? Love, Riley")
			h.waitDone(t)
			h.stop()

			if got := h.doneCount.Load(); got != 1 {
				t.Errorf("%d done events", got)
			}
			if got := h.reqCount.Load(); got != 3 {
				t.Errorf("%d model requests, want 3: %s", got, strings.Join(h.extraRequestsSnapshot(), "\n---\n"))
			}
		})
	}
}

// closerRig is a session that knows about newer words before the executor.
type closerRig struct {
	*fastRig
	refuse atomic.Bool
}

func (r *closerRig) CloseRequest(ctx context.Context, id, name, result string) (bool, error) {
	closed := !r.refuse.Load()
	return closed, r.write(fmt.Sprintf("close %s %s %t", id, result, closed))
}

func TestFastLoopRefusedDoneKeepsTheRequestOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &closerRig{fastRig: newFastRig(true)}
		r.s.Session = r
		r.s.FrameInterval = 200 * time.Millisecond
		var done atomic.Int32
		r.s.OnEvent = func(e Event) {
			if e.Kind == "done" {
				done.Add(1)
			}
		}
		r.refuse.Store(true)
		r.run(t, true)

		r.events <- fastCall("a", "key", `{"combo":"Tab"}`, nil, nil)
		r.events <- fastCall("b", "done", `{}`, nil, nil)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		r.expect(t, "a true ok", "close b ok false")
		synctest.Wait()
		if n := done.Load(); n != 0 {
			t.Fatalf("%d done events after the session refused", n)
		}

		// The next decision answers the newer words of the same request.
		r.refuse.Store(false)
		r.events <- fastCall("c", "key", `{"combo":"Escape"}`, nil, nil)
		r.events <- fastCall("d", "done", `{}`, nil, nil)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		r.expect(t, "c true ok", "close d ok true")
		synctest.Wait()
		if n := done.Load(); n != 1 {
			t.Fatalf("%d done events, want 1", n)
		}
		if got := r.skeys.snapshot(); !slices.Equal(got, []string{"combo Tab", "combo Escape"}) {
			t.Fatalf("keys %v", got)
		}
	})
}
