package agent

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/ribeck18/omadive/internal/stream"
)

// The session may start the next item before it accepts the last item's
// final handoff. Only a genuinely outstanding follow-up or unseen final
// wording must be restored.
func TestSpeechResumeDuringHandoff(t *testing.T) {
	t.Run("after action", func(t *testing.T) {
		for _, needs := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				r := newSpeechRig()
				r.run(t, false)
				r.start("one")
				r.partial("Press Tab")
				req := r.expectRequest(t, "Press Tab")
				r.commit()
				r.respond(req, call("tab", "key", `{"combo":"Tab"}`))
				r.expect(t, "tab true ok")
				streamRead(t, r.writes) // FinalizeSpeech
				r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "two", Words: "Press Tab.", Continues: true, NeedsHandoff: needs}
				synctest.Wait()
				if needs {
					if got := r.expectRequest(t, "Press Tab."); got.ID != "two" {
						t.Fatalf("wrong resumed ID %q", got.ID)
					}
				}
				if len(r.requests) != 0 {
					t.Fatal("duplicate follow-up after handoff")
				}
			})
		}
	})

	t.Run("after yield with matching words does not repeat", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newSpeechRig()
			r.run(t, false)
			r.start("one")
			r.partial("Press Tab")
			req := r.expectRequest(t, "Press Tab")
			r.commit()
			r.respond(req, call("yield", "done", `{}`))
			r.expect(t, "yield true ok")
			streamRead(t, r.writes) // FinalizeSpeech
			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "two", Words: "Press Tab.", Continues: true, NeedsHandoff: true}
			synctest.Wait()
			if len(r.requests) != 0 {
				t.Fatalf("redundant follow-up after yield: %+v", <-r.requests)
			}
		})
	})

	t.Run("after yield with added final words dispatches", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newSpeechRig()
			r.run(t, false)
			r.start("one")
			r.partial("Press Tab")
			req := r.expectRequest(t, "Press Tab")
			r.commit()
			r.respond(req, call("yield", "done", `{}`))
			r.expect(t, "yield true ok")
			streamRead(t, r.writes) // FinalizeSpeech
			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "two", Words: "Press Tab and type orange", Continues: true, NeedsHandoff: true}
			synctest.Wait()
			if got := r.expectRequest(t, "Press Tab and type orange"); got.ID != "two" {
				t.Fatalf("wrong resumed ID %q", got.ID)
			}
			if len(r.requests) != 0 {
				t.Fatal("duplicate follow-up after handoff")
			}
		})
	})

	t.Run("dirty words queued before commit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newSpeechRig()
			r.run(t, false)
			r.start("one")
			r.partial("Press Tab")
			req := r.expectRequest(t, "Press Tab")
			r.partial("Press Tab and type orange")
			r.commit()
			r.respond(req, call("yield", "done", `{}`))
			r.expect(t, "yield true ok")
			streamRead(t, r.writes) // FinalizeSpeech
			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "two", Words: "Press Tab and type orange.", Continues: true, NeedsHandoff: true}
			synctest.Wait()
			if got := r.expectRequest(t, "Press Tab and type orange."); got.ID != "two" {
				t.Fatalf("wrong resumed ID %q", got.ID)
			}
			if len(r.requests) != 0 {
				t.Fatal("duplicate follow-up after handoff")
			}
		})
	})
}

type resumePlanRig struct {
	*speechRig
	release chan struct{}
}

func (r *resumePlanRig) RespondLive(ctx context.Context, req stream.LiveRequest) error {
	r.requests <- req
	if req.ID == "one" {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.release:
			return stream.ErrLiveStale
		}
	}
	return nil
}

func TestStaleLivePlanAfterSpeechResumes(t *testing.T) {
	t.Run("stale after resume with fresh words", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := &resumePlanRig{newSpeechRig(), make(chan struct{})}
			r.s.Session = r
			r.run(t, false)
			r.start("one")
			r.partial("Press Tab")
			r.expectRequest(t, "Press Tab")
			r.commit()
			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "two", Words: "Press Tab.", Continues: true}
			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "two", Text: "and type orange"}
			synctest.Wait()
			close(r.release)
			if got := r.expectRequest(t, "Press Tab. and type orange"); got.ID != "two" {
				t.Fatalf("wrong resumed ID %q", got.ID)
			}
		})
	})

	t.Run("stale after resume without fresh words", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := &resumePlanRig{newSpeechRig(), make(chan struct{})}
			r.s.Session = r
			r.run(t, false)
			r.start("one")
			r.partial("Press Tab")
			r.expectRequest(t, "Press Tab")
			r.commit()
			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "two", Words: "Press Tab.", Continues: true}
			synctest.Wait()
			close(r.release)
			if got := r.expectRequest(t, "Press Tab."); got.ID != "two" {
				t.Fatalf("wrong resumed ID %q", got.ID)
			}
		})
	})

	t.Run("stale before commit carried across handoff", func(t *testing.T) {
		for _, needs := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				r := &resumePlanRig{newSpeechRig(), make(chan struct{})}
				r.s.Session = r
				r.run(t, false)
				r.start("one")
				r.partial("Press Tab")
				r.expectRequest(t, "Press Tab")
				close(r.release)
				synctest.Wait()
				if len(r.requests) != 0 {
					t.Fatal("retried stale plan on the same speech item")
				}
				r.commit()
				streamRead(t, r.writes) // FinalizeSpeech
				r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "two", Words: "Press Tab.", Continues: true, NeedsHandoff: needs}
				synctest.Wait()
				if needs {
					if got := r.expectRequest(t, "Press Tab."); got.ID != "two" {
						t.Fatalf("wrong resumed ID %q", got.ID)
					}
				}
				if len(r.requests) != 0 {
					t.Fatal("duplicate follow-up after handoff")
				}
			})
		}
	})
}
