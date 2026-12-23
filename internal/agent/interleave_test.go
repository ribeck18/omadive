package agent

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/stream"
)

type orderedTextRig struct{ *streamRig }

func (r orderedTextRig) SendTextTurn(ctx context.Context, text string) error {
	return r.SendText(ctx, text)
}

func TestTypedInterruptionDrainsEarlierActionsBeforeActing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newStreamRig()
		r.s.Session = orderedTextRig{r}
		r.run(t, true)
		r.events <- stream.Event{Kind: stream.EventTextStart}
		r.events <- call("first", "key", `{"combo":"Tab"}`)
		r.expect(t, "first true ok")
		for _, task := range []string{"replacement", "supersedes both"} {
			r.text <- task
			r.expect(t, "text "+task)
		}
		for _, id := range []string{"stale", "superseded"} {
			r.events <- call(id, "key", `{"combo":"Return"}`)
			r.events <- stream.Event{Kind: stream.EventTurnEnd}
			r.events <- stream.Event{Kind: stream.EventTextStart}
		}
		r.events <- call("next", "key", `{"combo":"Escape"}`)
		r.expect(t, "next true ok")
		if len(r.keys.log) != 2 || r.keys.log[1] != "combo Escape" {
			t.Fatal(r.keys.log)
		}
	})
}

type updatingRig struct {
	*speechRig
	changes chan stream.LiveRequest
}

func (r *updatingRig) UpdateLive(_ context.Context, req stream.LiveRequest) {
	r.changes <- req
}

func newUpdatingRig(t *testing.T) *updatingRig {
	r := &updatingRig{newSpeechRig(), make(chan stream.LiveRequest, 32)}
	r.s.Session = r
	r.run(t, false)
	r.start("speech")
	return r
}

func (r *updatingRig) show(t *testing.T, frame string) {
	t.Helper()
	shot := *r.Latest()
	shot.JPEG, shot.StartedAt, shot.TakenAt = []byte(frame), time.Now(), time.Now()
	r.latest.Store(&shot)
	r.frames <- &shot
	r.expect(t, "frame "+frame)
	synctest.Wait()
}

func TestLiveVisualWakeIsBoundedAndIgnoresHeartbeats(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newUpdatingRig(t)
		const words = "Show the results when ready"
		r.partial(words)
		req := r.expectRequest(t, words)
		r.respond(req, call("run", "key", `{"combo":"ctrl+r"}`))
		r.expect(t, "run true ok")
		time.Sleep(10 * time.Millisecond)
		r.show(t, "loading")
		for i, frame := range []string{"loading", "results", "complete"} {
			req = r.expectRequest(t, words)
			if string(req.JPEG) != frame {
				t.Fatalf("sent %q instead of %q", req.JPEG, frame)
			}
			id := string(rune('a' + i))
			r.respond(req, call(id, "done", `{}`))
			r.expect(t, id+" true ok")
			synctest.Wait()
			r.show(t, frame)
			if len(r.requests) != 0 {
				t.Fatal("unchanged pixels caused another request")
			}
			r.show(t, []string{"results", "complete", "animation"}[i])
		}
		if len(r.requests) != 0 {
			t.Fatal("animation exhausted the visual retry budget but kept running")
		}
		r.partial(words + " and save the table")
		r.expectRequest(t, words+" and save the table")
	})
}

func TestFirstLiveActionCanWaitForAnIndependentScreenChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newUpdatingRig(t)
		const words = "Once the editor loads, select the text"
		r.partial(words)
		first := r.expectRequest(t, words)
		r.respond(first, call("wait", "done", `{}`))
		r.expect(t, "wait true ok")
		r.show(t, "A")
		if len(r.requests) > 0 {
			t.Fatal("heartbeat woke a waiting decision")
		}
		r.show(t, "editor")
		next := r.expectRequest(t, words)
		if string(next.JPEG) != "editor" {
			t.Fatal("missing loaded editor")
		}
		r.respond(next, call("select", "key", `{"combo":"ctrl+a"}`))
		r.expect(t, "select true ok")
		if len(r.keys.log) != 1 || r.keys.log[0] != "combo ctrl+a" {
			t.Fatal(r.keys.log)
		}
	})
}

func TestLiveSteeringWhileThinkingAndActing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newUpdatingRig(t)
		r.partial("Select all")
		req := r.expectRequest(t, "Select all")
		r.partial("Select all and copy")
		update := streamRead(t, r.changes)
		if update.Revision != req.Revision || update.Text != "Select all and copy" || update.Superseded {
			t.Fatal(update)
		}
		r.show(t, "editor")
		if got := streamRead(t, r.changes); string(got.JPEG) != "editor" || got.Revision != req.Revision {
			t.Fatal(got)
		}
		r.partial("Select all and copy, actually just select the title")
		if got := streamRead(t, r.changes); !got.Superseded {
			t.Fatal("correction did not supersede the running proposal")
		}
		r.respond(req, call("copy", "key", `{"combo":"ctrl+c"}`))
		r.expect(t, "copy true ERROR")
		req = r.expectRequest(t, "Select all and copy, actually just select the title")
		if len(r.keys.log) != 0 {
			t.Fatal("superseded key executed")
		}
		r.respond(req, call("select", "key", `{"combo":"Home"}`))
		r.expect(t, "select true ok")
		// An update first seen during the old request must not cause an
		// unsolicited repeated action after the new one.
		synctest.Wait()
		if len(r.keys.log) != 1 || len(r.requests) != 0 {
			t.Fatal(r.keys.log, len(r.requests))
		}
	})
}

func TestCorrectionDoesNotSpendLastStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newUpdatingRig(t)
		r.s.MaxSteps = 1
		r.partial("Press F1")
		old := r.expectRequest(t, "Press F1")
		r.partial("Press F12")
		if !streamRead(t, r.changes).Superseded {
			t.Fatal("extended key name did not supersede its prefix")
		}
		r.respond(old, call("old", "key", `{"combo":"F1"}`))
		r.expect(t, "old true ERROR")
		next := r.expectRequest(t, "Press F12")
		r.respond(next, call("right", "key", `{"combo":"F12"}`))
		r.expect(t, "right true ok")
		if len(r.keys.log) != 1 || r.keys.log[0] != "combo F12" {
			t.Fatal(r.keys.log)
		}
	})
}

func TestGrowingSpeechDoesNotPayFullStaticScreenTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newUpdatingRig(t)
		r.partial("Press Tab")
		req := r.expectRequest(t, "Press Tab")
		r.partial("Press Tab then shift Tab")
		synctest.Wait()
		start := time.Now()
		r.respond(req, call("tab", "key", `{"combo":"Tab"}`))
		r.expect(t, "tab true ok")
		r.expectRequest(t, "Press Tab then shift Tab")
		if elapsed := time.Since(start); elapsed > 60*time.Millisecond {
			t.Fatalf("waited %s on an eligible but still desktop", elapsed)
		}
	})
}

func TestNewSpeechShortensAnActiveVisualWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newUpdatingRig(t)
		r.partial("Press Tab")
		req := r.expectRequest(t, "Press Tab")
		start := time.Now()
		r.respond(req, call("tab", "key", `{"combo":"Tab"}`))
		r.expect(t, "tab true ok")
		// The result writer is already waiting for a post-action frame.
		time.Sleep(20 * time.Millisecond)
		r.partial("Press Tab then shift Tab")
		synctest.Wait()
		if len(r.requests) != 0 {
			t.Fatal("new speech skipped the presentation grace period")
		}
		r.expectRequest(t, "Press Tab then shift Tab")
		if elapsed := time.Since(start); elapsed != 50*time.Millisecond {
			t.Fatalf("expected the original action's 50ms presentation deadline, got %s", elapsed)
		}
	})
}
