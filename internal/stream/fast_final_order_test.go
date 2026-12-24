package stream

import (
	"context"
	"encoding/json"
	"testing"
)

// onRetract runs check while the session is retracting its open round, on the
// goroutine that handles the final transcript.
func onRetract(t *testing.T, s *openAISession, check func()) (ran *bool) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.turn.round
	if r == nil || r.closed {
		t.Fatal("no open round to retract")
	}
	cancel := r.cancel
	ran = new(bool)
	r.cancel = func(cause error) {
		*ran = true
		check()
		cancel(cause)
	}
	return ran
}

func TestFastCorrectionInvalidatesBeforeTheFinalIsPublished(t *testing.T) {
	for _, tc := range []struct {
		name    string
		earlier bool // the user went on speaking before the final arrived
		ended   bool // the response is complete, its calls are still queued
	}{
		{name: "current segment"},
		{name: "current segment, response complete", ended: true},
		{name: "earlier segment", earlier: true},
		{name: "earlier segment, response complete", earlier: true, ended: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newFastTestSession(t, SessionConfig{})
			s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
				if d.words != "send to Jane" {
					<-ctx.Done()
					return responseOutput{}, ctx.Err()
				}
				calls := []Event{
					{Kind: EventToolCall, ID: "type", Name: "type", Args: json.RawMessage(`{"text":"Jane"}`)},
					{Kind: EventToolCall, ID: "send", Name: "key", Args: json.RawMessage(`{"combo":"Return"}`)},
				}
				for _, c := range calls {
					d.sink.call(c)
				}
				if tc.ended {
					return responseOutput{calls: calls, begun: calls}, nil
				}
				<-ctx.Done()
				return responseOutput{begun: calls}, ctx.Err()
			}

			fastSpeakStart(t, s, "u1")
			s.heardLive("u1", "send to Jane")
			fastSpeakCommit(t, s, "u1")
			if err := s.FinalizeSpeech(s.ctx, "u1", "", ""); err != nil {
				t.Fatal(err)
			}
			queued := []Event{fastWaitEvent(t, s, EventToolCall), fastWaitEvent(t, s, EventToolCall)}
			if tc.ended {
				fastWaitEvent(t, s, EventTurnEnd)
			}
			if tc.earlier {
				fastSpeakStart(t, s, "u2")
				if e := fastWaitEvent(t, s, EventSpeechStart); !e.Continues {
					t.Fatalf("speech did not continue the request: %+v", e)
				}
			}

			invalidated := func(when string) {
				t.Helper()
				for _, call := range queued {
					select {
					case <-call.Invalidated:
					default:
						t.Errorf("queued %s could still start %s", call.Name, when)
					}
				}
			}
			ran := onRetract(t, s, func() {
				invalidated("while the round was retracted")
				if n := len(s.events); n != 0 {
					t.Errorf("%d events were published before the correction took effect", n)
				}
			})
			fastSpeakFinal(t, s, "u1", "Send to Jake.")
			if !*ran {
				t.Fatal("Jane → Jake did not retract the round")
			}
			invalidated("after the final transcript")
			if e := nextEvent(t, s); e.Kind != EventTranscript || !e.Final || e.ID != "u1" || e.Text != "Send to Jake." {
				t.Fatalf("the correction was not announced first: %+v", e)
			}
		})
	}
}

func TestFastFinalKeepsContinuedWork(t *testing.T) {
	s := newFastTestSession(t, SessionConfig{})
	s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		d.sink.call(Event{Kind: EventToolCall, ID: "type", Name: "type", Args: json.RawMessage(`{"text":"Jane"}`)})
		<-ctx.Done()
		return responseOutput{}, ctx.Err()
	}
	fastSpeakStart(t, s, "u1")
	s.heardLive("u1", "send to Jane")
	fastSpeakCommit(t, s, "u1")
	if err := s.FinalizeSpeech(s.ctx, "u1", "", ""); err != nil {
		t.Fatal(err)
	}
	call := fastWaitEvent(t, s, EventToolCall)
	fastSpeakFinal(t, s, "u1", "Send to Jane and Bob.")
	if e := nextEvent(t, s); e.Kind != EventTranscript || !e.Final {
		t.Fatalf("expected the final transcript, got %+v", e)
	}
	select {
	case <-call.Invalidated:
		t.Fatal("added words stopped work that still fits")
	default:
	}
}

// The executor tells calls decided on the final words from earlier ones by the
// transcript between them.
func TestFastFinalIsPublishedBeforeTheWorkItAuthorizes(t *testing.T) {
	t.Run("local command", func(t *testing.T) {
		started := make(chan struct{}, 1)
		s := newFastTestSession(t, SessionConfig{LocalCommand: func(text string) (Event, bool) {
			return Event{Kind: EventToolCall, ID: "local", Name: "open_url", Args: json.RawMessage(`{"url":"https://mail.google.com"}`)}, SameWords(text, "open gmail")
		}})
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			started <- struct{}{}
			<-ctx.Done()
			return responseOutput{}, ctx.Err()
		}
		fastSpeakStart(t, s, "u1")
		s.heardLive("u1", "open email")
		fastSpeakCommit(t, s, "u1")
		if err := s.FinalizeSpeech(s.ctx, "u1", "", ""); err != nil {
			t.Fatal(err)
		}
		receive(t, started)
		fastWaitEvent(t, s, EventSpeechEnd)

		ran := onRetract(t, s, func() {
			if n := len(s.events); n != 0 {
				t.Errorf("%d events were published before the correction took effect", n)
			}
		})
		fastSpeakFinal(t, s, "u1", "Open Gmail.")
		if !*ran {
			t.Fatal("the look at the old wording went on")
		}
		if e := nextEvent(t, s); e.Kind != EventTranscript || !e.Final {
			t.Fatalf("work overtook the transcript that authorized it: %+v", e)
		}
		if e := nextEvent(t, s); e.Kind != EventToolCall || e.Name != "open_url" || e.Stale {
			t.Fatalf("expected the local command next, got %+v", e)
		}
	})

	t.Run("completion", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			done := Event{Kind: EventToolCall, ID: "done", Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(done)
			return responseOutput{calls: []Event{done}, begun: []Event{done}}, nil
		}
		fastSpeakStart(t, s, "u1")
		s.heardLive("u1", "press Tab")
		fastSpeakCommit(t, s, "u1")
		if err := s.FinalizeSpeech(s.ctx, "u1", "", ""); err != nil {
			t.Fatal(err)
		}
		done := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)
		if err := s.SendToolResult(s.ctx, done.ID, done.Name, "ok", true); err != nil {
			t.Fatal(err)
		}
		fastSpeakFinal(t, s, "u1", "Press Tab.")
		if e := nextEvent(t, s); e.Kind != EventTranscript || !e.Final {
			t.Fatalf("the request ended before its transcript: %+v", e)
		}
		if e := nextEvent(t, s); e.Kind != EventTurnEnd {
			t.Fatalf("expected the end of the request, got %+v", e)
		}
	})
}
