package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

type speechRig struct {
	*streamRig
	requests chan stream.LiveRequest
	planErr  error
}

func newSpeechRig() *speechRig {
	r := &speechRig{streamRig: newStreamRig(), requests: make(chan stream.LiveRequest, 16)}
	r.s.Session = r
	r.s.GroundClicks = true
	r.s.Hands.Start = func(name string, args ...string) error {
		return r.write(name + " " + strings.Join(args, " "))
	}
	r.s.Hands.TypeText = func(_ context.Context, s string) error { return r.write("typed " + s) }
	return r
}

func (r *speechRig) RespondLive(_ context.Context, req stream.LiveRequest) error {
	err := r.planErr
	r.planErr = nil
	r.requests <- req
	return err
}
func (r *speechRig) FinalizeSpeech(_ context.Context, id, progress string) error {
	return r.write(fmt.Sprintf("final %s [%s]", id, progress))
}
func (r *speechRig) start(t *testing.T) {
	r.audio <- AudioChunk{Start: true, PCM: []byte("audio")}
	r.expect(t, "start", "pcm audio")
}
func (r *speechRig) release(t *testing.T, id string, n uint64) {
	r.audio <- AudioChunk{End: true}
	r.expect(t, "end")
	r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: id, Turn: n}
}
func (r *speechRig) partial(text string) {
	r.events <- stream.Event{Kind: stream.EventLiveTranscript, Text: text, Turn: 1}
}
func (r *speechRig) respond(req stream.LiveRequest, calls ...stream.Event) {
	for i, e := range calls {
		e.Live, e.MoreInBatch = req.Revision, i < len(calls)-1
		r.events <- e
	}
	r.events <- stream.Event{Kind: stream.EventTurnEnd, Live: req.Revision}
}
func (r *speechRig) expectRequest(t *testing.T, text string) stream.LiveRequest {
	t.Helper()
	req := streamRead(t, r.requests)
	if req.Text != text || req.Revision == 0 {
		t.Fatalf("live revision %d text length %d, expected %d bytes of latest speech", req.Revision, len(req.Text), len(text))
	}
	return req
}

func TestLiveModelControlsEveryStepDuringContinuousSpeech(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		focus := hypr.Window{Address: "w", Class: "editor", Title: "Notes", Size: [2]int{300, 200}}
		r.s.FocusedWindow = func() (*hypr.Window, error) {
			current := focus
			return &current, nil
		}
		start := r.s.Hands.Start
		r.s.Hands.Start = func(name string, args ...string) error {
			focus.Address, focus.Class, focus.Title = "browser", "chromium", args[len(args)-1]
			return start(name, args...)
		}
		var completed int
		r.s.OnEvent = func(e Event) {
			if e.Kind == "done" {
				completed++
			}
		}
		r.run(t, false)
		r.start(t)
		// Even a familiar command goes through the model, verbatim.
		r.partial("Open Gmail")
		req := r.expectRequest(t, "Open Gmail")
		if req.Turn != 1 || req.Focus != "editor — Notes" || len(r.writes) > 0 {
			t.Fatal("missing focus or local command fired", req, len(r.writes))
		}
		r.partial("Open Gmail, actually")
		words := "Open Gmail, actually keep this in a new browser, then take notes"
		r.partial(words)
		r.audio <- AudioChunk{PCM: []byte("still talking")}
		r.expect(t, "pcm still talking")
		r.respond(req, call("yield", "done", `{}`))
		r.expect(t, "yield true ok")
		req = r.expectRequest(t, words)
		r.respond(req, call("window", "browser", `{"op":"new_window","url":"mail.google.com"}`))
		r.expect(t, "omarchy-launch-browser --new-window https://mail.google.com", "window true requested new browser window")
		// Result + actual post-action pixels trigger another inference without
		// a new word. Input keeps flowing during a slow model response.
		time.Sleep(time.Millisecond)
		shot := *r.Latest()
		shot.StartedAt, shot.TakenAt, shot.JPEG = time.Now(), time.Now(), []byte("B")
		r.frames <- &shot
		r.expect(t, "frame B")
		next := r.expectRequest(t, words)
		if next.Revision <= req.Revision {
			t.Fatal("reused revision")
		}
		r.respond(next, call("site", "open_url", `{"url":"notes.example.org"}`))
		r.expect(t, "xdg-open https://notes.example.org", "site true opened")
		req = r.expectRequest(t, words)
		more := words + ` and write "Wait, don't go"`
		r.partial(more)
		r.respond(req, call("key", "key", `{"combo":"ctrl+n"}`))
		r.expect(t, "key true ok")
		req = r.expectRequest(t, more)
		r.respond(req, call("type", "type", `{"text":"Wait, don't go","submit":true}`), call("return", "key", `{"combo":"Return"}`))
		r.expect(t, "typed Wait, don't go\n", "type true ok", "return true ok")
		req = r.expectRequest(t, more)
		r.respond(req, call("listen", "done", `{}`))
		r.expect(t, "listen true ok")
		time.Sleep(time.Second)
		synctest.Wait()
		if completed != 0 || len(r.requests) != 0 || !slices.Equal(r.keys.log, []string{"combo ctrl+n", "combo Return"}) {
			t.Fatal(completed, len(r.requests), r.keys.log)
		}
		// Yield keeps the microphone and the instruction alive, including
		// dictation far longer than a visual verification prompt.
		more += strings.Repeat(" résumé", 800)
		r.partial(more)
		req = r.expectRequest(t, more)
		r.release(t, "a", 1)
		synctest.Wait()
		if len(r.writes) > 0 {
			t.Fatal("finalization overtook pending inference")
		}
		r.respond(req, call("last", "done", `{}`))
		r.expect(t, "last true ok", "final a [5 live actions succeeded, 0 failed. See preceding calls and results.]")
		r.events <- call("replay", "type", `{"text":"Wait, don't go","submit":true}`)
		if got := streamRead(t, r.writes); !strings.HasPrefix(got, "replay false Already performed") {
			t.Fatal(got)
		}
		r.events <- call("next", "open_url", `{"url":"calendar.example.org"}`)
		r.expect(t, "xdg-open https://calendar.example.org", "next true opened")
		r.events <- call("back", "open_url", `{"url":"notes.example.org"}`)
		r.expect(t, "xdg-open https://notes.example.org", "back true opened")
	})
}

func TestLiveBusyRetryAndContinuousDeltas(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		r.planErr = stream.ErrLiveBusy
		r.run(t, false)
		r.start(t)
		for i := range 24 {
			r.partial(strings.Repeat("a", i+1))
			synctest.Wait()
			time.Sleep(12 * time.Millisecond)
		}
		if len(r.requests) != 2 {
			t.Fatalf("speech starved live inference or queued stale words: %d requests", len(r.requests))
		}
		first, retry := <-r.requests, <-r.requests
		if retry.Revision <= first.Revision || len(retry.Text) < len(first.Text) {
			t.Fatal(first, retry)
		}
		r.respond(retry, call("yield", "done", `{}`))
		r.expect(t, "yield true ok")
		r.expectRequest(t, strings.Repeat("a", 24))
	})
}

func TestLiveVADInterruptAndStaleManualTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		r.run(t, false)
		r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "voice"}
		r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "voice", Text: "My calendar"}
		first := r.expectRequest(t, "My calendar")
		if first.ID != "voice" || first.Turn != 0 {
			t.Fatal(first)
		}
		r.respond(first, call("site", "open_url", `{"url":"calendar.example.org"}`))
		r.expect(t, "xdg-open https://calendar.example.org", "site true opened")
		old := r.expectRequest(t, "My calendar")
		r.start(t)
		r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "voice", Text: "stale"}
		r.respond(old, call("stale", "type", `{"text":"stale"}`))
		r.events <- stream.Event{Kind: stream.EventToolCancel}
		r.partial("Any idea?")
		req := r.expectRequest(t, "Any idea?")
		r.respond(req, call("listen", "done", `{}`))
		r.expect(t, "listen true ok")
		r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "voice"}
		r.release(t, "p1", 1)
		r.expect(t, "final p1 []")
		r.start(t)
		r.partial("stale first press")
		r.events <- stream.Event{Kind: stream.EventLiveTranscript, Turn: 2, Text: "Next instruction"}
		req = r.expectRequest(t, "Next instruction")
		if req.Turn != 2 {
			t.Fatal(req)
		}
		r.respond(req, call("ok", "done", `{}`))
		r.expect(t, "ok true ok")
		r.release(t, "p2", 2)
		r.expect(t, "final p2 []")
	})
}

func TestLiveOutageAndStaleWritesRetainCompleteAudio(t *testing.T) {
	for _, mode := range []string{"outage", "stale"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newSpeechRig()
				if mode == "stale" {
					r.planErr = stream.ErrLiveStale
				}
				r.run(t, false)
				r.start(t)
				if mode == "outage" {
					r.events <- stream.Event{Kind: stream.EventLiveUnavailable, Turn: 1, Err: errors.New("disconnected")}
				}
				r.partial("open github")
				time.Sleep(time.Second)
				if mode == "stale" {
					r.expectRequest(t, "open github")
				}
				if len(r.requests) != 0 {
					t.Fatal("unexpected retry")
				}
				r.audio <- AudioChunk{PCM: []byte("remaining audio")}
				r.expect(t, "pcm remaining audio")
				r.release(t, "a", 1)
				r.expect(t, "final a []")
				r.events <- call("final", "open_url", `{"url":"github.com"}`)
				r.expect(t, "xdg-open https://github.com", "final true opened")
			})
		})
	}
}

func TestLiveLookupDoesNotBlockMicOrTakeback(t *testing.T) {
	r := newSpeechRig()
	r.s.CaptureLabel = func(ctx context.Context, _ hypr.Monitor) (*screen.Shot, error) {
		r.write("looking")
		<-ctx.Done()
		return nil, ctx.Err()
	}
	_, done := r.run(t, false)
	r.start(t)
	r.partial("The second graph")
	req := r.expectRequest(t, "The second graph")
	r.respond(req, call("click", "click", `{"label":"Zoom"}`))
	r.expect(t, "looking")
	r.audio <- AudioChunk{PCM: []byte("still listening")}
	r.expect(t, "pcm still listening")
	r.partial("stop")
	if err := streamRead(t, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestFailedLiveBatchAbortsDependentInputAndFeedsResultBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		r.s.Hands.Start = func(string, ...string) error { return errors.New("launch failed") }
		r.run(t, false)
		r.start(t)
		r.partial("My research")
		req := r.expectRequest(t, "My research")
		r.respond(req, call("open", "open_url", `{"url":"example.org"}`), call("danger", "type", `{"text":"private"}`))
		r.expect(t, "open true ERROR", "danger true ERROR")
		req = r.expectRequest(t, "My research")
		r.respond(req, call("explain", "reply", `{"text":"Could not open the site."}`))
		r.expect(t, "explain true ok")
		r.release(t, "full", 1)
		r.expect(t, "final full [0 live actions succeeded, 2 failed. See preceding calls and results.]")
	})
}

func TestNewInputCanInterruptOutstandingCommittedSpeech(t *testing.T) {
	for _, mode := range []string{"stop", "new voice"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newSpeechRig()
				_, done := r.run(t, false)
				r.start(t)
				r.partial("Press return")
				req := r.expectRequest(t, "Press return")
				r.release(t, "voice1", 1)
				if mode == "stop" {
					r.events <- stream.Event{Kind: stream.EventTranscript, ID: "voice1", Text: "Stop", Final: true}
					r.respond(req, call("old", "key", `{"combo":"Return"}`))
					if err := streamRead(t, done); !errors.Is(err, context.Canceled) || len(r.keys.log) != 0 {
						t.Fatal("final takeback was ignored", err, r.keys.log)
					}
					return
				}
				// An interrupted response may never publish its turn end.
				r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "voice2"}
				r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "voice2", Text: "Open notes"}
				if next := r.expectRequest(t, "Open notes"); next.ID != "voice2" || next.Revision <= req.Revision {
					t.Fatal(next)
				}
			})
		})
	}
}

func TestLiveReplacementAndOutageInvalidateQueuedInput(t *testing.T) {
	for _, mode := range []string{"replacement", "lost transcript", "lost during action"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newSpeechRig()
				block := make(chan struct{})
				r.s.Hands.Start = func(string, ...string) error { r.write("launching"); <-block; return nil }
				r.run(t, false)
				r.start(t)
				r.partial("Open my notes and submit")
				req := r.expectRequest(t, "Open my notes and submit")
				submit := call("old", "key", `{"combo":"Return"}`)
				if mode == "lost during action" {
					r.respond(req, call("open", "open_url", `{"url":"notes.example.com"}`), submit)
					r.expect(t, "launching")
				}
				if mode == "replacement" {
					r.partial("Open my photos")
				} else {
					r.events <- stream.Event{Kind: stream.EventLiveUnavailable, Turn: 1, Err: errors.New("lost ASR")}
				}
				synctest.Wait()
				if mode == "lost during action" {
					close(block)
					r.expect(t, "open true opened")
				} else {
					r.respond(req, submit)
				}
				r.expect(t, "old true ERROR")
				if len(r.keys.log) != 0 {
					t.Fatal("submitted obsolete input", r.keys.log)
				}
				if mode == "replacement" {
					r.expectRequest(t, "Open my photos")
				}
			})
		})
	}
}

func TestFailedLaunchFocusKeepsDataOutOfPreviousWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		r.s.FocusedWindow = func() (*hypr.Window, error) {
			return &hypr.Window{Address: "term", Class: "terminal", Size: [2]int{2560, 1440}}, nil
		}
		r.run(t, false)
		r.start(t)
		r.partial("Look up my notes")
		req := r.expectRequest(t, "Look up my notes")
		r.respond(req, call("nav", "open_url", `{"url":"search.example.org"}`), call("field", "type", `{"text":"private","submit":true}`))
		r.expect(t, "xdg-open https://search.example.org", "nav true opened", "field true ERROR")
	})
}

func TestMalformedLiveCallsConsumeStepBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		r.s.MaxSteps = 1
		r.run(t, false)
		r.start(t)
		r.partial("Press return")
		req := r.expectRequest(t, "Press return")
		r.respond(req, call("bad", "key", `{}`))
		r.expect(t, "bad true ERROR")
		time.Sleep(time.Second)
		synctest.Wait()
		if len(r.requests) != 0 {
			t.Fatal("retry loop after malformed call")
		}
	})
}

func TestSameLiveSubmissionIsNotReplayedOnUnchangedWords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		r.run(t, false)
		r.start(t)
		words := "Submit the search"
		r.partial(words)
		req := r.expectRequest(t, words)
		submit := func(id string) stream.Event { return call(id, "type", `{"text":"search","submit":true}`) }
		r.respond(req, submit("one"))
		r.expect(t, "typed search\n", "one true ok")
		req = r.expectRequest(t, words)
		r.respond(req, submit("retry"))
		if got := streamRead(t, r.writes); !strings.HasPrefix(got, "retry true Already performed") {
			t.Fatal(got)
		}
		// The result feeds back into the same conversation even when a
		// replay was suppressed and speech has not changed.
		req = r.expectRequest(t, words)
		r.respond(req, call("yield", "done", `{}`))
		r.expect(t, "yield true ok")
		words += " and repeat it once"
		r.partial(words)
		req = r.expectRequest(t, words)
		r.respond(req, submit("intentional"))
		r.expect(t, "typed search\n", "intentional true ok")
	})
}

func TestOrderedKeyRepetitionWithinOneLiveBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		r.run(t, false)
		r.start(t)
		r.partial("Insert two blank lines")
		req := r.expectRequest(t, "Insert two blank lines")
		r.respond(req, call("first", "key", `{"combo":"Return"}`), call("second", "key", `{"combo":"Return"}`), call("listen", "done", `{}`))
		r.expect(t, "first true ok", "second true ok", "listen true ok")
		if !slices.Equal(r.keys.log, []string{"combo Return", "combo Return"}) {
			t.Fatal(r.keys.log)
		}
		r.release(t, "voice", 1)
		synctest.Wait()
		if len(r.writes) != 0 {
			t.Fatal("final response requested before the new screen was available")
		}
		r.expect(t, "final voice [2 live actions succeeded, 0 failed. See preceding calls and results.]")
	})
}

func TestAudioContinuationKeepsEditsWhenURLWasPartOfNewWindow(t *testing.T) {
	d := desktopRequest{progress: []Action{{Op: "browser_new_window", URL: "example.org"}, {Op: "type", Text: "an edit"}}}
	for _, op := range []string{"browser_navigate", "open_url"} {
		if !d.alreadyPerformed(Action{Op: op, URL: "https://example.org/"}) {
			t.Errorf("%s would reload a completed destination", op)
		}
		if d.alreadyPerformed(Action{Op: op, URL: "https://example.org/next"}) {
			t.Errorf("%s blocked a different page", op)
		}
	}
}
