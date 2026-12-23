package stream

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// doneAfterTab answers any look with one done, and counts the looks.
func doneAfterTab(looks *atomic.Int32) func(context.Context, *desktopTurn, uint64, decision) (responseOutput, error) {
	return func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		looks.Add(1)
		done := Event{Kind: EventToolCall, ID: "done", Name: "done", Args: json.RawMessage(`{}`)}
		d.sink.call(done)
		return responseOutput{calls: []Event{done}, begun: []Event{done}}, nil
	}
}

// committed leaves "press Tab" carried out on its live words, while the final
// transcript of the item is still to come.
func committed(t *testing.T, s *openAISession, looks *atomic.Int32) {
	t.Helper()
	s.inferFn = doneAfterTab(looks)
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
}

// settledOnLiveWords checks that the live words became the final wording once,
// and nothing was done twice or ended the session.
func settledOnLiveWords(t *testing.T, s *openAISession, looks *atomic.Int32, words string) {
	t.Helper()
	if e := nextEvent(t, s); e.Kind != EventTranscript || !e.Final || e.Words != words {
		t.Fatalf("expected the live words %q as the final transcript, got %+v", words, e)
	}
	if e := nextEvent(t, s); e.Kind != EventTurnEnd {
		t.Fatalf("expected the request to end, got %+v", e)
	}
	fastAssertNoEvent(t, s, 100*time.Millisecond)
	s.mu.Lock()
	finished, transcribed := s.turn.finished, s.turn.transcribed
	s.mu.Unlock()
	if looks.Load() != 1 || !finished || !transcribed {
		t.Fatalf("looks %d, finished %t, transcribed %t", looks.Load(), finished, transcribed)
	}
}

func TestFailedTranscriptionKeepsWhatLiveWordsDid(t *testing.T) {
	var looks atomic.Int32
	s := newFastTestSession(t, SessionConfig{})
	committed(t, s, &looks)
	err := s.handle([]byte(`{"type":"conversation.item.input_audio_transcription.failed","item_id":"u1","error":{"type":"server_error","message":"try again"}}`))
	if err != nil {
		t.Fatalf("a failed final transcript ended the session: %v", err)
	}
	settledOnLiveWords(t, s, &looks, "press Tab")
}

func TestTimedOutTranscriptionKeepsWhatLiveWordsDid(t *testing.T) {
	shorten(t, &finalTranscriptWait, 30*time.Millisecond)
	var looks atomic.Int32
	s := newFastTestSession(t, SessionConfig{})
	committed(t, s, &looks)
	settledOnLiveWords(t, s, &looks, "press Tab")
}

func TestTranscriptionFailureWithoutAnyCaptionIsStillAnError(t *testing.T) {
	t.Run("failed", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		fastSpeakStart(t, s, "u1")
		fastSpeakCommit(t, s, "u1")
		err := s.handle([]byte(`{"type":"conversation.item.input_audio_transcription.failed","item_id":"u1","error":{"type":"server_error","message":"try again"}}`))
		if err == nil || !strings.Contains(err.Error(), "try again") {
			t.Fatalf("got %v, want the transcription error", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		shorten(t, &finalTranscriptWait, 30*time.Millisecond)
		s := newFastTestSession(t, SessionConfig{})
		fastSpeakStart(t, s, "u1")
		fastSpeakCommit(t, s, "u1")
		if e := fastWaitEvent(t, s, EventError); e.Err == nil || !strings.Contains(e.Err.Error(), "timed out") {
			t.Fatalf("got %+v", e)
		}
	})
}

// Earlier and later parts of the request keep their place and their wording.
func TestFailedTranscriptionKeepsTheRestOfTheRequest(t *testing.T) {
	var looks atomic.Int32
	s := newFastTestSession(t, SessionConfig{})
	s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		looks.Add(1)
		<-ctx.Done()
		return responseOutput{}, ctx.Err()
	}
	fastSpeakStart(t, s, "u1")
	s.heardLive("u1", "press Tab")
	fastSpeakCommit(t, s, "u1")
	fastSpeakFinal(t, s, "u1", "Press Tab.")
	fastSpeakStart(t, s, "u2")
	s.heardLive("u2", "then Return")
	fastSpeakCommit(t, s, "u2")
	err := s.handle([]byte(`{"type":"conversation.item.input_audio_transcription.failed","item_id":"u2","error":{"type":"server_error","message":"try again"}}`))
	if err != nil {
		t.Fatalf("a failed final transcript ended the session: %v", err)
	}
	var final Event
	for e := range s.Events() {
		if e.Kind == EventTranscript && e.ID == "u2" {
			final = e
			break
		}
	}
	if !final.Final || final.Words != "Press Tab. then Return" {
		t.Fatalf("final transcript %+v", final)
	}
}

func TestOnlyLiveSpeechWaitsOnAPrefix(t *testing.T) {
	var looks atomic.Int32
	local := func(words string) (Event, bool) {
		if !strings.EqualFold(strings.TrimRight(words, "."), "open youtube") {
			return Event{}, false
		}
		return Event{Kind: EventToolCall, Name: "open_url", Args: json.RawMessage(`{"url":"youtube.com"}`), Prefix: true}, true
	}
	newSession := func(t *testing.T) *openAISession {
		s := newFastTestSession(t, SessionConfig{LocalCommand: local})
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			looks.Add(1)
			<-ctx.Done()
			return responseOutput{}, ctx.Err()
		}
		looks.Store(0)
		return s
	}

	t.Run("live words wait without asking the model, then the longer name goes to it", func(t *testing.T) {
		s := newSession(t)
		fastSpeakStart(t, s, "u1")
		fastWaitEvent(t, s, EventSpeechStart)
		s.heardLive("u1", "Open YouTube")
		if err := s.RespondLive(s.ctx, LiveRequest{ID: "u1", Revision: 1, Text: "Open YouTube"}); err != nil {
			t.Fatal(err)
		}
		if e := fastWaitEvent(t, s, EventTurnEnd); e.Live != 1 || e.Decision.Dropped != "prefix" {
			t.Fatalf("got %+v", e)
		}
		fastAssertNoEvent(t, s, 50*time.Millisecond)
		if looks.Load() != 0 {
			t.Fatal("asked the model about a prefix")
		}
		s.heardLive("u1", "Open YouTube Music")
		if err := s.RespondLive(s.ctx, LiveRequest{ID: "u1", Revision: 2, Text: "Open YouTube Music"}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for looks.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if looks.Load() == 0 {
			t.Fatal("the full name never reached the model")
		}
	})

	t.Run("the end of speech opens it once, without the final transcript or the model", func(t *testing.T) {
		s := newSession(t)
		fastSpeakStart(t, s, "u1")
		fastWaitEvent(t, s, EventSpeechStart)
		s.heardLive("u1", "Open YouTube")
		if err := s.RespondLive(s.ctx, LiveRequest{ID: "u1", Revision: 1, Text: "Open YouTube"}); err != nil {
			t.Fatal(err)
		}
		fastWaitEvent(t, s, EventTurnEnd)
		fastSpeakCommit(t, s, "u1")
		fastWaitEvent(t, s, EventSpeechEnd)
		if err := s.FinalizeSpeech(s.ctx, "u1", "", ""); err != nil {
			t.Fatal(err)
		}
		open := fastWaitEvent(t, s, EventToolCall)
		if open.Name != "open_url" {
			t.Fatalf("got %+v", open)
		}
		fastWaitEvent(t, s, EventTurnEnd)
		if err := s.SendToolResult(s.ctx, open.ID, open.Name, "ok", true); err != nil {
			t.Fatal(err)
		}
		fastSpeakFinal(t, s, "u1", "Open YouTube.")
		fastWaitEvent(t, s, EventTranscript)
		fastWaitEvent(t, s, EventTurnEnd)
		fastAssertNoEvent(t, s, 100*time.Millisecond)
		if looks.Load() != 0 {
			t.Fatal("asked the model for an exact local open")
		}
	})

	t.Run("a typed request does not wait", func(t *testing.T) {
		s := newSession(t)
		if err := s.SendText(s.ctx, "Open YouTube"); err != nil {
			t.Fatal(err)
		}
		if e := fastWaitEvent(t, s, EventToolCall); e.Name != "open_url" {
			t.Fatalf("got %+v", e)
		}
	})

	t.Run("a late caption acts only when it is complete", func(t *testing.T) {
		s := newSession(t)
		fastSpeakStart(t, s, "u1")
		fastSpeakCommit(t, s, "u1")
		if err := s.FinalizeSpeech(s.ctx, "u1", "", ""); err != nil {
			t.Fatal(err)
		}
		live := s.turn.awaiting
		if live == nil {
			t.Fatal("not waiting for a caption")
		}
		if s.lateCaption(live, "Open YouTube", false) {
			t.Fatal("acted on a caption that may still grow")
		}
		for len(s.events) > 0 {
			if e := <-s.events; e.Kind == EventToolCall {
				t.Fatalf("opened early: %+v", e)
			}
		}
		if !s.lateCaption(live, "Open YouTube.", true) {
			t.Fatal("still waiting for a complete caption")
		}
		if e := fastWaitEvent(t, s, EventToolCall); e.Name != "open_url" {
			t.Fatalf("got %+v", e)
		}
	})
}
