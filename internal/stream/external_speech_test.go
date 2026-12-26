package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTranscriptSenderLiveCorrectionAndFinal(t *testing.T) {
	s := newFastTestSession(t, SessionConfig{})
	s.externalSpeech = true
	if !s.LiveTranscription() {
		t.Fatal("expected LiveTranscription() == true when externalSpeech is enabled")
	}

	asked := make(chan string, 8)
	s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		asked <- d.words
		if d.words == "email Jake" {
			call := Event{Kind: EventToolCall, ID: "done-jake", Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(call)
			return responseOutput{calls: []Event{call}, begun: []Event{call}}, nil
		}
		<-ctx.Done()
		return responseOutput{}, ctx.Err()
	}

	var sender TranscriptSender = s
	if err := sender.SendTranscript(s.ctx, EventSpeechStart, ""); err != nil {
		t.Fatalf("EventSpeechStart: %v", err)
	}
	start := fastWaitEvent(t, s, EventSpeechStart)
	if start.ID == "" || start.Continues {
		t.Fatalf("unexpected EventSpeechStart: %+v", start)
	}

	// Cumulative interims replace prior wording, and none are dropped in a burst.
	partials := []string{"email", "email Jane", "email Jane no", "email Jake"}
	for _, p := range partials {
		if err := sender.SendTranscript(s.ctx, EventLiveTranscript, p); err != nil {
			t.Fatalf("EventLiveTranscript(%q): %v", p, err)
		}
	}
	for _, want := range partials {
		ev := fastWaitEvent(t, s, EventLiveTranscript)
		if ev.ID != start.ID || ev.Text != want || ev.Words != want {
			t.Fatalf("got interim %+v, want text/words %q", ev, want)
		}
	}

	// RespondLive works on externalSpeech without OpenAI's sidecar socket.
	if err := s.RespondLive(s.ctx, LiveRequest{ID: start.ID, Revision: 1, Text: "email Jane"}); err != nil {
		t.Fatalf("RespondLive rev 1: %v", err)
	}
	if got := <-asked; got != "email Jane" {
		t.Fatalf("live rev 1 asked %q, want email Jane", got)
	}
	// Stale revision rejected.
	if err := s.RespondLive(s.ctx, LiveRequest{ID: start.ID, Revision: 1, Text: "email Jake"}); !errors.Is(err, ErrLiveStale) {
		t.Fatalf("duplicate revision = %v, want ErrLiveStale", err)
	}
	// Superseded UpdateLive cancels rev 1.
	s.UpdateLive(s.ctx, LiveRequest{ID: start.ID, Revision: 1, Text: "email Jake", Superseded: true})
	if te := fastWaitEvent(t, s, EventTurnEnd); te.Live != 1 || te.Decision.Dropped != "wording" {
		t.Fatalf("expected dropped wording TurnEnd for rev 1, got %+v", te)
	}

	// EventTranscript maps to COMMIT + final.
	if err := sender.SendTranscript(s.ctx, EventTranscript, "email Jake"); err != nil {
		t.Fatalf("EventTranscript: %v", err)
	}
	end := fastWaitEvent(t, s, EventSpeechEnd)
	if end.ID != start.ID {
		t.Fatalf("EventSpeechEnd ID = %q, want %q", end.ID, start.ID)
	}
	final := fastWaitEvent(t, s, EventTranscript)
	if !final.Final || final.ID != start.ID || final.Text != "email Jake" || final.Words != "email Jake" {
		t.Fatalf("unexpected final transcript: %+v", final)
	}

	// FinalizeSpeech executes the final corrected wording.
	if err := s.FinalizeSpeech(s.ctx, start.ID, "", ""); err != nil {
		t.Fatalf("FinalizeSpeech: %v", err)
	}
	if got := <-asked; got != "email Jake" {
		t.Fatalf("final look asked %q, want email Jake", got)
	}
	call := fastWaitEvent(t, s, EventToolCall)
	fastWaitEvent(t, s, EventTurnEnd)
	if err := s.SendToolResult(s.ctx, call.ID, call.Name, "ok", true); err != nil {
		t.Fatalf("SendToolResult: %v", err)
	}
}

func TestTranscriptSenderDiscardedSegmentInvalidatesAndNeverExecutes(t *testing.T) {
	t.Run("pure noise clears speaking without executing", func(t *testing.T) {
		var looks atomic.Int32
		s := newFastTestSession(t, SessionConfig{})
		s.externalSpeech = true
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, _ decision) (responseOutput, error) {
			looks.Add(1)
			<-ctx.Done()
			return responseOutput{}, ctx.Err()
		}

		if err := s.SendTranscript(s.ctx, EventSpeechStart, ""); err != nil {
			t.Fatal(err)
		}
		start := fastWaitEvent(t, s, EventSpeechStart)
		if err := s.SendTranscript(s.ctx, EventSpeechEnd, ""); err != nil {
			t.Fatal(err)
		}
		end := fastWaitEvent(t, s, EventSpeechEnd)
		final := fastWaitEvent(t, s, EventTranscript)
		if end.ID != start.ID || final.ID != start.ID || !final.Final || final.Text != "" || final.Words != "" {
			t.Fatalf("unexpected discard events: end=%+v final=%+v", end, final)
		}
		if err := s.FinalizeSpeech(s.ctx, start.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		te := fastWaitEvent(t, s, EventTurnEnd)
		if !te.Final {
			t.Fatalf("expected final TurnEnd, got %+v", te)
		}
		if looks.Load() != 0 {
			t.Fatalf("discarded noise executed %d looks", looks.Load())
		}
	})

	t.Run("discarded segment invalidates live partial and pending call without executing as final", func(t *testing.T) {
		var looks atomic.Int32
		s := newFastTestSession(t, SessionConfig{})
		s.externalSpeech = true
		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			looks.Add(1)
			call := Event{Kind: EventToolCall, ID: "bad-1", Name: "click", Args: json.RawMessage(`{"label":"Delete"}`)}
			d.sink.call(call)
			return responseOutput{calls: []Event{call}, begun: []Event{call}}, nil
		}

		if err := s.SendTranscript(s.ctx, EventSpeechStart, ""); err != nil {
			t.Fatal(err)
		}
		start := fastWaitEvent(t, s, EventSpeechStart)
		if err := s.SendTranscript(s.ctx, EventLiveTranscript, "click Delete"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)
		if err := s.RespondLive(s.ctx, LiveRequest{ID: start.ID, Revision: 1, Text: "click Delete"}); err != nil {
			t.Fatal(err)
		}
		liveCall := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)

		// Local Parakeet Hearing(0) discards the segment.
		if err := s.SendTranscript(s.ctx, EventSpeechEnd, ""); err != nil {
			t.Fatal(err)
		}
		end := fastWaitEvent(t, s, EventSpeechEnd)
		final := fastWaitEvent(t, s, EventTranscript)
		if end.ID != start.ID || !final.Final || final.Text != "" || final.Words != "" {
			t.Fatalf("unexpected discard events: end=%+v final=%+v", end, final)
		}
		select {
		case <-liveCall.Invalidated:
		default:
			t.Fatal("pending live call was not invalidated on discarded segment")
		}
		if err := s.SendToolResult(s.ctx, liveCall.ID, liveCall.Name, "ERROR: invalidated", true); err != nil {
			t.Fatal(err)
		}
		if err := s.FinalizeSpeech(s.ctx, start.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		te := fastWaitEvent(t, s, EventTurnEnd)
		if !te.Final {
			t.Fatalf("expected final TurnEnd, got %+v", te)
		}
		if looks.Load() != 1 {
			t.Fatalf("expected no final look after discard, got %d total looks", looks.Load())
		}
	})

	t.Run("discarded segment cancels in-flight live look without executing", func(t *testing.T) {
		var looks atomic.Int32
		cancelled := make(chan error, 1)
		s := newFastTestSession(t, SessionConfig{})
		s.externalSpeech = true
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, _ decision) (responseOutput, error) {
			looks.Add(1)
			<-ctx.Done()
			cancelled <- context.Cause(ctx)
			return responseOutput{}, ctx.Err()
		}

		if err := s.SendTranscript(s.ctx, EventSpeechStart, ""); err != nil {
			t.Fatal(err)
		}
		start := fastWaitEvent(t, s, EventSpeechStart)
		if err := s.SendTranscript(s.ctx, EventLiveTranscript, "open mail"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)
		if err := s.RespondLive(s.ctx, LiveRequest{ID: start.ID, Revision: 1, Text: "open mail"}); err != nil {
			t.Fatal(err)
		}

		if err := s.SendTranscript(s.ctx, EventSpeechEnd, ""); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechEnd)
		final := fastWaitEvent(t, s, EventTranscript)
		if !final.Final || final.Text != "" {
			t.Fatalf("unexpected final on discard: %+v", final)
		}
		if liveEnd := fastWaitEvent(t, s, EventTurnEnd); liveEnd.Live != 1 || liveEnd.Decision.Dropped != "wording" {
			t.Fatalf("expected cancelled live TurnEnd, got %+v", liveEnd)
		}
		select {
		case cause := <-cancelled:
			if !errors.Is(cause, errRetracted) {
				t.Fatalf("live look cancel cause = %v, want errRetracted", cause)
			}
		case <-time.After(time.Second):
			t.Fatal("in-flight live look was not cancelled on discard")
		}
		if err := s.FinalizeSpeech(s.ctx, start.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		te := fastWaitEvent(t, s, EventTurnEnd)
		if !te.Final || looks.Load() != 1 {
			t.Fatalf("te=%+v looks=%d", te, looks.Load())
		}
	})

	t.Run("discard followed by late partial and late final before next SpeechStart never executes", func(t *testing.T) {
		var looks atomic.Int32
		asked := make(chan string, 4)
		s := newFastTestSession(t, SessionConfig{})
		s.externalSpeech = true
		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			looks.Add(1)
			asked <- d.words
			call := Event{Kind: EventToolCall, ID: "done-next", Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(call)
			return responseOutput{calls: []Event{call}, begun: []Event{call}}, nil
		}

		if err := s.SendTranscript(s.ctx, EventSpeechStart, ""); err != nil {
			t.Fatal(err)
		}
		start := fastWaitEvent(t, s, EventSpeechStart)
		if err := s.SendTranscript(s.ctx, EventLiveTranscript, "delete files"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)
		if err := s.SendTranscript(s.ctx, EventSpeechEnd, ""); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechEnd)
		fastWaitEvent(t, s, EventTranscript)
		if err := s.FinalizeSpeech(s.ctx, start.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		if te := fastWaitEvent(t, s, EventTurnEnd); !te.Final {
			t.Fatalf("expected final TurnEnd on discard, got %+v", te)
		}

		// Stray late partial and late final after discard with no new EventSpeechStart must be ignored.
		if err := s.SendTranscript(s.ctx, EventLiveTranscript, "delete files now"); err != nil {
			t.Fatal(err)
		}
		if err := s.SendTranscript(s.ctx, EventTranscript, "delete files now"); err != nil {
			t.Fatal(err)
		}
		fastAssertNoEvent(t, s, 50*time.Millisecond)
		if looks.Load() != 0 {
			t.Fatalf("stray post-discard events executed %d looks", looks.Load())
		}

		// A fresh EventSpeechStart starts cleanly and executes normally.
		if err := s.SendTranscript(s.ctx, EventSpeechStart, ""); err != nil {
			t.Fatal(err)
		}
		next := fastWaitEvent(t, s, EventSpeechStart)
		if next.ID == "" || next.ID == start.ID || next.Continues {
			t.Fatalf("unexpected fresh start after discard: %+v", next)
		}
		if err := s.SendTranscript(s.ctx, EventTranscript, "click save"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechEnd)
		fastWaitEvent(t, s, EventTranscript)
		if err := s.FinalizeSpeech(s.ctx, next.ID, "", ""); err != nil {
			t.Fatal(err)
		}
		if got := <-asked; got != "click save" {
			t.Fatalf("fresh turn asked %q, want click save", got)
		}
		call := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)
		if err := s.SendToolResult(s.ctx, call.ID, call.Name, "ok", true); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("multi-segment noise discard preserves earlier segment words", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		s.externalSpeech = true
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, _ decision) (responseOutput, error) {
			<-ctx.Done()
			return responseOutput{}, ctx.Err()
		}

		// Segment 1: real words.
		if err := s.SendTranscript(s.ctx, EventSpeechStart, ""); err != nil {
			t.Fatal(err)
		}
		s1 := fastWaitEvent(t, s, EventSpeechStart)
		if err := s.SendTranscript(s.ctx, EventTranscript, "open mail"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechEnd)
		fastWaitEvent(t, s, EventTranscript)
		if err := s.FinalizeSpeech(s.ctx, s1.ID, "", ""); err != nil {
			t.Fatal(err)
		}

		// Segment 2: background noise starts and is discarded.
		if err := s.SendTranscript(s.ctx, EventSpeechStart, ""); err != nil {
			t.Fatal(err)
		}
		s2 := fastWaitEvent(t, s, EventSpeechStart)
		if !s2.Continues || s2.Words != "open mail" {
			t.Fatalf("unexpected resumed start: %+v", s2)
		}
		if err := s.SendTranscript(s.ctx, EventSpeechEnd, ""); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechEnd)
		final2 := fastWaitEvent(t, s, EventTranscript)
		if final2.ID != s2.ID || !final2.Final || final2.Text != "" || final2.Words != "open mail" {
			t.Fatalf("expected earlier words preserved on segment 2 discard, got %+v", final2)
		}
	})
}

func TestTranscriptSenderMultipleSegmentsAndMemory(t *testing.T) {
	s := newFastTestSession(t, SessionConfig{})
	s.externalSpeech = true
	asked := make(chan decision, 8)
	s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		asked <- d
		call := Event{Kind: EventToolCall, ID: "done-" + d.words, Name: "done", Args: json.RawMessage(`{}`)}
		d.sink.call(call)
		return responseOutput{calls: []Event{call}, begun: []Event{call}}, nil
	}

	// Turn 1 with two segments (pause before FinalizeSpeech).
	if err := s.SendTranscript(s.ctx, EventSpeechStart, ""); err != nil {
		t.Fatal(err)
	}
	seg1 := fastWaitEvent(t, s, EventSpeechStart)
	if err := s.SendTranscript(s.ctx, EventTranscript, "press Tab"); err != nil {
		t.Fatal(err)
	}
	fastWaitEvent(t, s, EventSpeechEnd)
	fastWaitEvent(t, s, EventTranscript)

	if err := s.SendTranscript(s.ctx, EventSpeechStart, ""); err != nil {
		t.Fatal(err)
	}
	seg2 := fastWaitEvent(t, s, EventSpeechStart)
	if !seg2.Continues || !seg2.NeedsHandoff || seg2.Words != "press Tab" {
		t.Fatalf("unexpected resumed segment: %+v", seg2)
	}
	if err := s.SendTranscript(s.ctx, EventTranscript, "then Return"); err != nil {
		t.Fatal(err)
	}
	fastWaitEvent(t, s, EventSpeechEnd)
	final2 := fastWaitEvent(t, s, EventTranscript)
	if final2.Words != "press Tab then Return" {
		t.Fatalf("combined words = %q", final2.Words)
	}
	// Late FinalizeSpeech for seg1 is ignored.
	if err := s.FinalizeSpeech(s.ctx, seg1.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.FinalizeSpeech(s.ctx, seg2.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	d1 := <-asked
	if d1.words != "press Tab then Return" {
		t.Fatalf("turn 1 words = %q", d1.words)
	}
	c1 := fastWaitEvent(t, s, EventToolCall)
	fastWaitEvent(t, s, EventTurnEnd)
	if err := s.SendToolResult(s.ctx, c1.ID, c1.Name, "ok", true); err != nil {
		t.Fatal(err)
	}

	// Turn 2 starts fresh and inherits Turn 1 in memory.
	if err := s.SendTranscript(s.ctx, EventSpeechStart, ""); err != nil {
		t.Fatal(err)
	}
	seg3 := fastWaitEvent(t, s, EventSpeechStart)
	if seg3.Continues {
		t.Fatalf("expected fresh turn after turn 1 finished, got %+v", seg3)
	}
	if err := s.SendTranscript(s.ctx, EventTranscript, "scroll down"); err != nil {
		t.Fatal(err)
	}
	fastWaitEvent(t, s, EventSpeechEnd)
	fastWaitEvent(t, s, EventTranscript)
	if err := s.FinalizeSpeech(s.ctx, seg3.ID, "", ""); err != nil {
		t.Fatal(err)
	}
	d2 := <-asked
	if d2.words != "scroll down" {
		t.Fatalf("turn 2 words = %q", d2.words)
	}
	raw, _ := json.Marshal(d2.request.Input)
	if !containsAll(string(raw), "press Tab then Return", "scroll down") {
		t.Fatalf("expected turn 1 in memory for turn 2: %s", raw)
	}
}

func TestTranscriptSenderTypedSupersessionAndConcurrentRaces(t *testing.T) {
	t.Run("typed turn retires active speech and blocks late partials, finals, and discards", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		s.externalSpeech = true
		asked := make(chan string, 4)
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			asked <- d.words
			if d.words == "open settings" {
				call := Event{Kind: EventToolCall, ID: "done-typed", Name: "done", Args: json.RawMessage(`{}`)}
				d.sink.call(call)
				return responseOutput{calls: []Event{call}, begun: []Event{call}}, nil
			}
			<-ctx.Done()
			return responseOutput{}, ctx.Err()
		}

		if err := s.SendTranscript(s.ctx, EventSpeechStart, ""); err != nil {
			t.Fatal(err)
		}
		start := fastWaitEvent(t, s, EventSpeechStart)
		if err := s.SendTranscript(s.ctx, EventLiveTranscript, "delete file"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventLiveTranscript)

		if err := s.SendTextTurn(s.ctx, "open settings"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventTextStart)
		if got := <-asked; got != "open settings" {
			t.Fatalf("typed turn asked %q", got)
		}

		// Late speech events from before SendTextTurn must not hijack or discard typed turn.
		if err := s.SendTranscript(s.ctx, EventLiveTranscript, "delete file now"); err != nil {
			t.Fatal(err)
		}
		if err := s.SendTranscript(s.ctx, EventTranscript, "delete file now"); err != nil {
			t.Fatal(err)
		}
		if err := s.SendTranscript(s.ctx, EventTranscript, "another late final"); err != nil {
			t.Fatal(err)
		}
		if err := s.SendTranscript(s.ctx, EventSpeechEnd, ""); err != nil {
			t.Fatal(err)
		}
		if err := s.RespondLive(s.ctx, LiveRequest{ID: start.ID, Revision: 1, Text: "delete file now"}); !errors.Is(err, ErrLiveStale) {
			t.Fatalf("RespondLive for superseded utterance = %v, want ErrLiveStale", err)
		}

		call := fastWaitEvent(t, s, EventToolCall)
		if call.ID != "done-typed" {
			t.Fatalf("unexpected call %+v", call)
		}
		select {
		case <-call.Invalidated:
			t.Fatal("typed turn call was invalidated by late speech events")
		default:
		}
		fastWaitEvent(t, s, EventTurnEnd)
		if err := s.SendToolResult(s.ctx, call.ID, call.Name, "ok", true); err != nil {
			t.Fatal(err)
		}

		// A fresh EventSpeechStart works immediately after the typed turn
		// (normal local/Deepgram generation isolation, never quarantined).
		if err := s.SendTranscript(s.ctx, EventSpeechStart, ""); err != nil {
			t.Fatal(err)
		}
		next := fastWaitEvent(t, s, EventSpeechStart)
		if next.ID == "" || next.ID == start.ID || next.Continues {
			t.Fatalf("unexpected fresh start after typed turn: %+v", next)
		}
		if err := s.SendTranscript(s.ctx, EventTranscript, "scroll down"); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventSpeechEnd)
		nextFinal := fastWaitEvent(t, s, EventTranscript)
		if !nextFinal.Final || nextFinal.Words != "scroll down" {
			t.Fatalf("unexpected fresh local final after typed turn: %+v", nextFinal)
		}
	})

	t.Run("orphan partial or final without start is ignored", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		s.externalSpeech = true
		if err := s.SendTranscript(s.ctx, EventLiveTranscript, "orphan partial"); err != nil {
			t.Fatal(err)
		}
		if err := s.SendTranscript(s.ctx, EventTranscript, "orphan final"); err != nil {
			t.Fatal(err)
		}
		fastAssertNoEvent(t, s, 40*time.Millisecond)
	})

	t.Run("final after explicit start without prior partial does not panic", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		s.externalSpeech = true
		if err := s.SendTranscript(s.ctx, EventSpeechStart, ""); err != nil {
			t.Fatal(err)
		}
		start := fastWaitEvent(t, s, EventSpeechStart)
		if err := s.SendTranscript(s.ctx, EventTranscript, "stop"); err != nil {
			t.Fatal(err)
		}
		end := fastWaitEvent(t, s, EventSpeechEnd)
		final := fastWaitEvent(t, s, EventTranscript)
		if start.ID == "" || end.ID != start.ID || final.ID != start.ID || !final.Final || final.Text != "stop" {
			t.Fatalf("unexpected events: start=%+v end=%+v final=%+v", start, end, final)
		}
	})

	t.Run("concurrent speech, typed turns, and shutdown have no races or panics", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		s.externalSpeech = true
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, _ decision) (responseOutput, error) {
			<-ctx.Done()
			return responseOutput{}, ctx.Err()
		}

		// Drain events concurrently.
		drainDone := make(chan struct{})
		go func() {
			defer close(drainDone)
			for {
				select {
				case <-s.Events():
				case <-s.ctx.Done():
					return
				}
			}
		}()

		var wg sync.WaitGroup
		wg.Go(func() {
			for i := range 30 {
				_ = s.SendTranscript(s.ctx, EventSpeechStart, "")
				_ = s.SendTranscript(s.ctx, EventLiveTranscript, fmt.Sprintf("open item %d", i))
				if i%3 == 0 {
					_ = s.SendTranscript(s.ctx, EventSpeechEnd, "")
				} else {
					_ = s.SendTranscript(s.ctx, EventTranscript, fmt.Sprintf("open item %d final", i))
				}
			}
		})
		wg.Go(func() {
			for i := range 20 {
				_ = s.SendTextTurn(s.ctx, fmt.Sprintf("typed %d", i))
				time.Sleep(time.Millisecond)
			}
		})
		wg.Wait()
		_ = s.Close()
		<-drainDone
	})
}

func TestTranscriptSenderShutdownCancelAndInvalidKind(t *testing.T) {
	s := newFastTestSession(t, SessionConfig{})
	s.externalSpeech = true

	cancelled, cancel := context.WithCancel(s.ctx)
	cancel()
	if err := s.SendTranscript(cancelled, EventSpeechStart, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx err = %v, want context.Canceled", err)
	}
	if err := s.SendTranscript(s.ctx, EventKind(999), ""); err == nil {
		t.Fatal("expected error for unsupported EventKind")
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.SendTranscript(context.Background(), EventSpeechStart, ""); err == nil {
		t.Fatal("expected error after Close")
	}
}

func containsAll(haystack string, needles ...string) bool {
	for _, n := range needles {
		if !containsSubstring(haystack, n) {
			return false
		}
	}
	return true
}

func containsSubstring(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexString(s, sub) >= 0)
}

func indexString(s, sub string) int {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
