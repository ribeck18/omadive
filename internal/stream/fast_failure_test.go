package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// scriptedLook is a look in flight. The test decides how it ends.
type scriptedLook struct {
	decision
	ctx    context.Context
	answer chan wireResult
}

type lookScript struct {
	*openAISession
	t      *testing.T
	looks  chan *scriptedLook
	ended  chan DecisionTiming
	frames int
}

func scriptLooks(t *testing.T) *lookScript {
	t.Helper()
	shorten(t, &fastLookInterval, time.Millisecond)
	p := &lookScript{t: t, looks: make(chan *scriptedLook, 32), ended: make(chan DecisionTiming, 64)}
	p.openAISession = newFastTestSession(t, SessionConfig{OnDecision: func(m DecisionTiming) { p.ended <- m }})
	p.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		l := &scriptedLook{decision: d, ctx: ctx, answer: make(chan wireResult, 1)}
		p.looks <- l
		select {
		case a := <-l.answer:
			return a.out, a.err
		case <-ctx.Done():
			return responseOutput{}, ctx.Err()
		}
	}
	return p
}

func (p *lookScript) must(err error) {
	p.t.Helper()
	if err != nil {
		p.t.Fatal(err)
	}
}

func (p *lookScript) moveScreen() {
	p.t.Helper()
	p.frames++
	p.must(p.SendFrame(p.ctx, fmt.Appendf(nil, "frame %d", p.frames)))
}

// next is the look that a changed screen leads to.
func (p *lookScript) next() *scriptedLook {
	p.t.Helper()
	p.moveScreen()
	return receive(p.t, p.looks)
}

// overlap starts a typed request with two looks in flight.
func (p *lookScript) overlap() (first, second *scriptedLook) {
	p.t.Helper()
	p.moveScreen()
	p.must(p.SendText(p.ctx, "click Continue when visible"))
	return receive(p.t, p.looks), p.next()
}

// end returns once the session has dealt with the answer. The diagnostic is
// sent with the session locked, so later calls see what came of it.
func (p *lookScript) end(l *scriptedLook, out responseOutput, err error) {
	p.t.Helper()
	l.answer <- wireResult{out, err}
	if m := receive(p.t, p.ended); err != nil && m.Outcome != "failed" {
		p.t.Fatalf("look ended as %+v, want failed", m)
	}
}

func (p *lookScript) fail(l *scriptedLook, err error) {
	p.t.Helper()
	p.end(l, responseOutput{}, err)
}

func (p *lookScript) yield(l *scriptedLook) {
	p.t.Helper()
	p.end(l, responseOutput{calls: []Event{{Kind: EventToolCall, Name: "yield"}}}, nil)
}

// over checks that a changing screen, or a look that was cancelled too late,
// can no longer cause a request or an input.
func (p *lookScript) over(late ...*scriptedLook) {
	p.t.Helper()
	for i, l := range late {
		<-l.ctx.Done()
		l.sink.call(Event{Kind: EventToolCall, ID: fmt.Sprintf("late-%d", i), Name: "key", Args: json.RawMessage(`{"combo":"Return"}`)})
		if l.sink.typing(fmt.Sprintf("late-text-%d", i)) != nil {
			p.t.Error("a cancelled look may still type")
		}
	}
	for range 5 {
		p.moveScreen()
		time.Sleep(3 * fastLookInterval)
	}
	select {
	case l := <-p.looks:
		p.t.Fatalf("another look at %q", l.jpeg)
	default:
	}
	fastAssertNoEvent(p.t, p.openAISession, 0)
}

var (
	errTransient = errors.New("OpenAI Responses failed: HTTP 503 server_error")
	errMalformed = fmt.Errorf("%w: bad line", errInvalidOutput)
)

func lookEffort(l *scriptedLook) string { return lastConfigEffort(l.request.Input) }

func TestRejectionEndsOverlappingLooks(t *testing.T) {
	for detail, hint := range map[string]string{
		"insufficient_quota":            "billing",
		"HTTP 402":                      "billing",
		"invalid_api_key":               "omadive setup",
		"HTTP 401":                      "omadive setup",
		"model_not_found":               "openai_model",
		"HTTP 403 permission_error":     "may use",
		"HTTP 400 unsupported_argument": "unsupported_argument",
	} {
		t.Run(detail, func(t *testing.T) {
			p := scriptLooks(t)
			first, second := p.overlap()
			p.fail(first, fmt.Errorf("%w: %s", errProviderRejected, detail))
			e := fastWaitEvent(t, p.openAISession, EventError)
			if !errors.Is(e.Err, errProviderRejected) || !strings.Contains(e.Err.Error(), detail) || !strings.Contains(e.Err.Error(), hint) {
				t.Fatalf("unclear error: %v", e.Err)
			}
			p.over(second)
			if m := receive(t, p.ended); m.Outcome != "cancelled" || m.Reason != errRoundFailed.Error() {
				t.Fatalf("other look: %+v", m)
			}
		})
	}
}

func TestFailuresOnAMovingScreenAreBounded(t *testing.T) {
	p := scriptLooks(t)
	prev, next := p.overlap()
	for range fastMaxFailures {
		p.fail(prev, errTransient)
		fastAssertNoEvent(t, p.openAISession, 0)
		prev, next = next, p.next()
	}
	p.fail(prev, errTransient)
	if e := fastWaitEvent(t, p.openAISession, EventError); !errors.Is(e.Err, errTransient) {
		t.Fatal(e.Err)
	}
	p.over(next)
}

func TestAnyAnswerEndsARunOfFailures(t *testing.T) {
	p := scriptLooks(t)
	prev, next := p.overlap()
	step := func(end func(*scriptedLook)) {
		t.Helper()
		end(prev)
		fastAssertNoEvent(t, p.openAISession, 0)
		prev, next = next, p.next()
	}
	for range 3 {
		for range fastMaxFailures {
			step(func(l *scriptedLook) { p.fail(l, errTransient) })
		}
		step(p.yield)
	}
	// The same goes for malformed output. Each run has its own retry.
	for range 3 {
		step(func(l *scriptedLook) { p.fail(l, errMalformed) })
		step(p.yield)
	}
}

func TestTransientFailureLeavesTheOtherLookAlone(t *testing.T) {
	p := scriptLooks(t)
	failed, winner := p.overlap()
	p.fail(failed, errTransient)
	fastAssertNoEvent(t, p.openAISession, 0)

	tab := Event{Kind: EventToolCall, ID: "tab", Name: "key", Args: json.RawMessage(`{"combo":"Tab"}`)}
	winner.sink.call(tab)
	if e := fastWaitEvent(t, p.openAISession, EventToolCall); e.ID != "tab" || string(e.Frame) != "frame 2" {
		t.Fatalf("%+v", e)
	}
	// The input is out, so its response failing must not repeat it. Nor can
	// the failed look still add one.
	failed.sink.call(Event{Kind: EventToolCall, ID: "late", Name: "key", Args: tab.Args})
	p.end(winner, responseOutput{begun: []Event{tab}}, errTransient)
	fastWaitEvent(t, p.openAISession, EventTurnEnd)
	p.over()

	p.must(p.SendToolResult(p.ctx, "tab", "key", "pressed", true))
	next := receive(t, p.looks)
	if b, _ := json.Marshal(next.request.Input); !strings.Contains(string(b), "pressed") {
		t.Fatalf("forgot the input: %s", b)
	}
	fastAssertNoEvent(t, p.openAISession, 0)
}

func TestMalformedOutputIsRetriedOnce(t *testing.T) {
	t.Run("moving screen", func(t *testing.T) {
		p := scriptLooks(t)
		first, second := p.overlap()
		p.fail(first, errMalformed)
		retry := p.next()
		if lookEffort(second) != fastEffortLow || lookEffort(retry) != fastEffortLow {
			t.Fatalf("effort %s, then %s", lookEffort(second), lookEffort(retry))
		}
		p.fail(second, errMalformed) // was in flight already
		fastAssertNoEvent(t, p.openAISession, 0)
		last := p.next()
		p.fail(retry, errMalformed)
		if e := fastWaitEvent(t, p.openAISession, EventReply); e.Text != fastUnreadable {
			t.Fatalf("reply %q, want %q", e.Text, fastUnreadable)
		}
		if e := fastWaitEvent(t, p.openAISession, EventTurnEnd); !e.Final {
			t.Fatalf("expected final TurnEnd, got %+v", e)
		}
		p.over(last)
	})

	t.Run("still screen", func(t *testing.T) {
		p := scriptLooks(t)
		first, second := p.overlap()
		p.fail(first, errMalformed)
		p.fail(second, errMalformed)
		retry := receive(t, p.looks)
		if lookEffort(retry) != fastEffortLow || string(retry.jpeg) != "frame 2" {
			t.Fatalf("retried %q at %s", retry.jpeg, lookEffort(retry))
		}
		p.fail(retry, errMalformed)
		if e := fastWaitEvent(t, p.openAISession, EventReply); e.Text != fastUnreadable {
			t.Fatalf("reply %q, want %q", e.Text, fastUnreadable)
		}
		if e := fastWaitEvent(t, p.openAISession, EventTurnEnd); !e.Final {
			t.Fatalf("expected final TurnEnd, got %+v", e)
		}
		p.over()
	})
}

func TestFailuresAroundTheEndOfSpeech(t *testing.T) {
	speak := func(t *testing.T) (*lookScript, *scriptedLook) {
		p := scriptLooks(t)
		p.moveScreen()
		fastSpeakStart(t, p.openAISession, "u1")
		p.heardLive("u1", "click continue")
		p.must(p.RespondLive(p.ctx, LiveRequest{ID: "u1", Revision: 1, Text: "click continue"}))
		live := receive(t, p.looks)
		fastSpeakCommit(t, p.openAISession, "u1")
		p.must(p.FinalizeSpeech(p.ctx, "u1", "", ""))
		fastWaitEvent(t, p.openAISession, EventSpeechEnd)
		return p, live
	}

	t.Run("transient", func(t *testing.T) {
		p, live := speak(t)
		p.fail(live, errTransient)
		if e := fastWaitEvent(t, p.openAISession, EventTurnEnd); e.Live != 1 || e.Decision.Dropped != "failed" {
			t.Fatalf("%+v", e)
		}
		if final := receive(t, p.looks); !final.final {
			t.Fatal("no final look")
		}
	})

	t.Run("rejected", func(t *testing.T) {
		p, live := speak(t)
		p.fail(live, fmt.Errorf("%w: insufficient_quota", errProviderRejected))
		if e := fastWaitEvent(t, p.openAISession, EventError); e.Live != 1 || !errors.Is(e.Err, errProviderRejected) {
			t.Fatalf("%+v", e)
		}
		p.over()
	})

	for name, failure := range map[string]error{"transient": errTransient, "malformed": errMalformed} {
		t.Run(name+" after speech resumed", func(t *testing.T) {
			p, live := speak(t)
			p.fail(live, errTransient)
			fastWaitEvent(t, p.openAISession, EventTurnEnd)
			stale := receive(t, p.looks)
			fastSpeakStart(t, p.openAISession, "u2")
			if e := fastWaitEvent(t, p.openAISession, EventSpeechStart); !e.Continues {
				t.Fatalf("%+v", e)
			}
			p.fail(stale, failure)
			p.over() // neither an error nor a retry of the earlier words

			fastSpeakFinal(t, p.openAISession, "u1", "click continue")
			p.heardLive("u2", "and then save")
			fastSpeakCommit(t, p.openAISession, "u2")
			p.must(p.FinalizeSpeech(p.ctx, "u2", "", ""))
			if l := receive(t, p.looks); !strings.Contains(l.words, "save") {
				t.Fatalf("next look has %q", l.words)
			}
		})
	}
}

// The same over the real transport, where each look is its own HTTP request.
func TestHTTPRejectionEndsOverlappingLooks(t *testing.T) {
	shorten(t, &fastLookInterval, time.Millisecond)
	posts, cancelled := make(chan struct{}, 8), make(chan struct{}, 8)
	turnDown, stop := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server only notices a cancelled request once it has read all of it.
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			return
		}
		posts <- struct{}{}
		select {
		case <-turnDown:
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"code":"insufficient_quota","message":"private words test-key"}}`)
		case <-r.Context().Done():
			cancelled <- struct{}{}
		case <-stop:
		}
	}))
	t.Cleanup(server.Close) // waits for the handlers
	t.Cleanup(func() { close(stop) })
	s := newFastTestSession(t, SessionConfig{})
	s.client = newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"})
	_ = s.SendFrame(s.ctx, []byte("frame 1"))
	_ = s.SendText(s.ctx, "click Continue when visible")
	receive(t, posts)
	_ = s.SendFrame(s.ctx, []byte("frame 2"))
	receive(t, posts)
	turnDown <- struct{}{} // only one of them
	e := fastWaitEvent(t, s, EventError)
	if !errors.Is(e.Err, errProviderRejected) || !strings.Contains(e.Err.Error(), "insufficient_quota") ||
		strings.Contains(e.Err.Error(), "private") || strings.Contains(e.Err.Error(), "test-key") {
		t.Fatal(e.Err)
	}
	receive(t, cancelled) // the other one
	_ = s.SendFrame(s.ctx, []byte("frame 3"))
	fastAssertNoEvent(t, s, 10*time.Millisecond)
	if len(posts) != 0 {
		t.Fatal("another request after the rejection")
	}
}

func TestFailedNewestLookDoesNotBlockRetryOnSameFrame(t *testing.T) {
	for name, failure := range map[string]error{"transient": errTransient, "malformed": errMalformed} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := scriptLooks(t)
				first, second := p.overlap()
				// Newest look on frame 2 fails while older look on frame 1 is still running.
				p.fail(second, failure)
				// Older look on frame 1 then yields. Frame 2 has still never been answered.
				p.yield(first)
				time.Sleep(4 * fastLookInterval)
				synctest.Wait()
				select {
				case retry := <-p.looks:
					if string(retry.jpeg) != "frame 2" {
						t.Fatalf("retried %q, want frame 2", retry.jpeg)
					}
					p.yield(retry)
				default:
					t.Fatal("stopped looking after newest look failed and older look yielded")
				}
			})
		})
	}
}

func TestStaleLookFailureIgnoredAfterNewerYields(t *testing.T) {
	t.Run("newer frame yielded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := scriptLooks(t)
			first, second := p.overlap()
			p.yield(second)
			p.fail(first, errTransient)
			synctest.Wait()
			fastAssertNoEvent(t, p.openAISession, 0)
			p.mu.Lock()
			open := p.turn.round != nil
			failures := 0
			if open {
				failures = p.turn.round.failures
			}
			p.mu.Unlock()
			if !open || failures != 0 {
				t.Fatalf("stale failure hurt healthy round: open=%v failures=%d", open, failures)
			}
			// Round stays alive and wakes on a new frame.
			next := p.next()
			p.yield(next)
		})
	})

	t.Run("newer live words yielded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := scriptLooks(t)
			p.moveScreen()
			fastSpeakStart(t, p.openAISession, "u1")
			fastWaitEvent(t, p.openAISession, EventSpeechStart)
			p.heardLive("u1", "click continue")
			p.must(p.RespondLive(p.ctx, LiveRequest{ID: "u1", Revision: 1, Text: "click continue"}))
			older := receive(t, p.looks)
			p.heardLive("u1", "click continue when ready")
			p.UpdateLive(p.ctx, LiveRequest{ID: "u1", Revision: 1, Text: "click continue when ready"})
			newer := receive(t, p.looks)
			p.yield(newer)
			p.fail(older, errTransient)
			synctest.Wait()
			fastAssertNoEvent(t, p.openAISession, 0)
			p.mu.Lock()
			open := p.turn.round != nil
			p.mu.Unlock()
			if !open {
				t.Fatal("stale live look failure killed healthy round")
			}
		})
	})

	t.Run("malformed then transient still runs armed malformed retry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := scriptLooks(t)
			first, second := p.overlap()
			p.fail(first, errMalformed)
			p.fail(second, errTransient)
			synctest.Wait()
			fastAssertNoEvent(t, p.openAISession, 0)
			retry := receive(t, p.looks)
			if string(retry.jpeg) != "frame 2" || lookEffort(retry) != fastEffortLow {
				t.Fatalf("unexpected retry: frame=%q effort=%q", retry.jpeg, lookEffort(retry))
			}
			p.yield(retry)
		})
	})
}

func TestUnreadableOutputKeepsSessionAndNextRequestWorking(t *testing.T) {
	t.Run("final request ends with reply and next spoken request works", func(t *testing.T) {
		p := scriptLooks(t)
		p.moveScreen()
		fastSpeakStart(t, p.openAISession, "u1")
		fastWaitEvent(t, p.openAISession, EventSpeechStart)
		fastSpeakCommit(t, p.openAISession, "u1")
		fastWaitEvent(t, p.openAISession, EventSpeechEnd)
		fastSpeakFinal(t, p.openAISession, "u1", "is it done")
		p.must(p.FinalizeSpeech(p.ctx, "u1", "", ""))

		first := receive(t, p.looks)
		p.fail(first, errMalformed)
		retry := receive(t, p.looks)
		p.fail(retry, errMalformed)

		rep := fastWaitEvent(t, p.openAISession, EventReply)
		if strings.TrimSpace(rep.Text) == "" {
			t.Fatal("empty user-facing reply after unreadable output")
		}
		end := fastWaitEvent(t, p.openAISession, EventTurnEnd)
		if !end.Final {
			t.Fatalf("expected Final EventTurnEnd, got %+v", end)
		}
		if p.ctx.Err() != nil {
			t.Fatalf("session closed after unreadable output: %v", p.ctx.Err())
		}
		p.over()

		// Next spoken request works on the same session without reconnecting.
		fastSpeakStart(t, p.openAISession, "u2")
		start := fastWaitEvent(t, p.openAISession, EventSpeechStart)
		if start.Continues {
			t.Fatalf("new request after unreadable turn should not continue: %+v", start)
		}
		fastSpeakCommit(t, p.openAISession, "u2")
		fastWaitEvent(t, p.openAISession, EventSpeechEnd)
		fastSpeakFinal(t, p.openAISession, "u2", "open terminal")
		p.must(p.FinalizeSpeech(p.ctx, "u2", "", ""))
		next := receive(t, p.looks)
		if next.words != "open terminal" {
			t.Fatalf("next request words = %q, want open terminal", next.words)
		}
		p.yield(next)
	})

	t.Run("live revision ends without EventError", func(t *testing.T) {
		p := scriptLooks(t)
		p.moveScreen()
		fastSpeakStart(t, p.openAISession, "u1")
		fastWaitEvent(t, p.openAISession, EventSpeechStart)
		p.heardLive("u1", "open settings")
		p.must(p.RespondLive(p.ctx, LiveRequest{ID: "u1", Revision: 1, Text: "open settings"}))

		first := receive(t, p.looks)
		p.fail(first, errMalformed)
		retry := receive(t, p.looks)
		p.fail(retry, errMalformed)

		end := fastWaitEvent(t, p.openAISession, EventTurnEnd)
		if end.Live != 1 || end.Decision.Dropped != "failed" {
			t.Fatalf("unexpected live TurnEnd: %+v", end)
		}
		if p.ctx.Err() != nil {
			t.Fatalf("session closed after live unreadable output: %v", p.ctx.Err())
		}
	})
}
