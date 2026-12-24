package stream

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// newStalledSession has nothing reading its events until the test does.
func newStalledSession(t *testing.T) *openAISession {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	s := &openAISession{
		ctx: ctx, cancel: cancel, events: make(chan Event, 32), memory: NewMemory(),
		frame:        picture{jpeg: []byte("first")},
		parseCommand: func(string) (Event, error) { return Event{}, nil },
	}
	go s.run()
	t.Cleanup(func() { s.Close() })
	return s
}

// within fails instead of hanging if f waits for the executor.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal(what + " blocked on the event channel")
	}
}

func nextEvent(t *testing.T, s *openAISession) Event {
	t.Helper()
	select {
	case e, ok := <-s.Events():
		if !ok {
			t.Fatal("events closed")
		}
		return e
	case <-time.After(2 * time.Second):
		t.Fatal("missing event")
		return Event{}
	}
}

// fillWithCalls streams a legal response of n commands to a typed request and
// returns once the response has ended, with nothing read from the session.
func fillWithCalls(t *testing.T, s *openAISession, n int) {
	t.Helper()
	ended := make(chan struct{})
	s.onDecision = func(DecisionTiming) { close(ended) }
	s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		for i := range n {
			d.sink.call(Event{Kind: EventToolCall, ID: fmt.Sprint(i), Name: "key"})
		}
		return responseOutput{}, nil
	}
	within(t, "a full response", func() {
		if err := s.SendText(t.Context(), "press the keys"); err != nil {
			t.Error(err)
		}
		<-ended
	})
}

// The largest legal command response fills the channel, and its turn end no
// longer fits. Taking over the mouse must still cancel all of it.
func TestSaturatedSessionCanBePaused(t *testing.T) {
	s := newStalledSession(t)
	fillWithCalls(t, s, maxCommandBatch)
	within(t, "SetPaused", func() { s.SetPaused(true) })
	for i := range maxCommandBatch {
		e := nextEvent(t, s)
		if e.Kind != EventToolCall || e.ID != fmt.Sprint(i) {
			t.Fatalf("call %d out of order: %+v", i, e)
		}
		select {
		case <-e.Invalidated:
		default:
			t.Fatalf("call %d still allowed to run after the pause", i)
		}
	}
	if e := nextEvent(t, s); e.Kind != EventTurnEnd {
		t.Fatalf("lost the end of the response: %+v", e)
	}
}

func TestSaturatedSessionAcceptsOtherWork(t *testing.T) {
	s := newStalledSession(t)
	fillWithCalls(t, s, maxCommandBatch)
	within(t, "session", func() {
		s.SendFrame(t.Context(), []byte("second"))
		s.UpdateContext(t.Context(), "new prompt")
		s.SendToolResult(t.Context(), "0", "key", "ok", true)
		s.handle([]byte(`{"type":"input_audio_buffer.speech_started","item_id":"more"}`))
		s.handle([]byte(`{"type":"input_audio_buffer.committed","item_id":"more"}`))
	})
	for range maxCommandBatch {
		if e := nextEvent(t, s); e.Kind != EventToolCall {
			t.Fatalf("speech overtook a call: %+v", e)
		}
	}
	for _, kind := range []EventKind{EventTurnEnd, EventSpeechStart, EventSpeechEnd} {
		e := nextEvent(t, s)
		if e.Kind == EventLiveUnavailable && kind == EventSpeechEnd {
			e = nextEvent(t, s) // there is no transcription socket here
		}
		if e.Kind != kind {
			t.Fatalf("expected event kind %d, got %+v", kind, e)
		}
	}
}

func TestSaturatedSessionCanBeReplaced(t *testing.T) {
	s := newStalledSession(t)
	fillWithCalls(t, s, maxCommandBatch)
	s.onDecision = nil
	s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		d.sink.call(Event{Kind: EventToolCall, ID: "new", Name: "key"})
		return responseOutput{}, nil
	}
	within(t, "SendTextTurn", func() { s.SendTextTurn(t.Context(), "do this instead") })
	var started bool
	for {
		e := nextEvent(t, s)
		switch {
		case e.Kind == EventTextStart:
			started = true
		case e.ID == "new":
			if !started {
				t.Fatal("new call arrived before its boundary")
			}
			return
		case started || !e.obsolete():
			t.Fatalf("old event still valid: %+v", e)
		}
	}
}

func TestSaturatedSessionCloses(t *testing.T) {
	s := newStalledSession(t)
	fillWithCalls(t, s, maxCommandBatch)
	within(t, "Close", func() {
		s.Close()
		for range s.Events() { // ends only after the channel is closed
		}
	})
	s.emit(Event{Kind: EventTurnEnd}) // a late event must not panic
	s.queue.pump.Wait()
}

func TestSaturatedSessionReportsTranscriptionError(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	s := p.Session.(*openAISession)
	const backlog = 40
	for i := range backlog {
		s.emit(Event{Kind: EventToolCall, ID: fmt.Sprint(i)})
	}
	p.send(`{"type":"error","error":{"code":"server_error","message":"failed for test-key"}}`)
	for i := range backlog {
		if e := p.event(EventToolCall); e.ID != fmt.Sprint(i) {
			t.Fatalf("call %d out of order: %+v", i, e)
		}
	}
	e := p.event(EventError)
	if e.Err == nil || !strings.Contains(e.Err.Error(), "server_error") || strings.Contains(e.Err.Error(), "test-key") {
		t.Fatalf("expected the redacted error, got %v", e.Err)
	}
	select {
	case e, ok := <-p.Events():
		if ok {
			t.Fatalf("event after the error: %+v", e)
		}
	case <-p.ctx.Done():
		t.Fatal("session outlived its transcription")
	}
}

// Captions are cumulative, so only the latest matters. The notice that they
// stopped has to arrive, and neither may pass the start of their utterance.
func TestSaturatedSessionCoalescesCaptions(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	s := p.Session.(*openAISession)
	const backlog = 40
	for i := range backlog {
		s.emit(Event{Kind: EventToolCall, ID: fmt.Sprint(i)})
	}
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"a"}`)
	p.transcription(liveAck)
	for {
		s.audioMu.Lock()
		ready := s.speech.ready
		s.audioMu.Unlock()
		if ready {
			break
		}
		time.Sleep(time.Millisecond)
	}
	s.audioMu.Lock()
	for i := range 1000 {
		s.publishLive(Event{Kind: EventLiveTranscript, ID: "a", Text: fmt.Sprint("caption ", i)})
	}
	s.audioMu.Unlock()
	for range backlog {
		p.event(EventToolCall)
	}
	if e := p.event(EventSpeechStart); e.ID != "a" {
		t.Fatal(e)
	}
	s.queue.pump.Wait()
	p.must(p.SendAudio(p.ctx, make([]byte, 640))) // the mic clock retries it
	if e := p.event(EventLiveTranscript); e.Text != "caption 999" {
		t.Fatalf("lost the latest caption: %+v", e)
	}

	for i := range backlog {
		s.emit(Event{Kind: EventToolCall, ID: fmt.Sprint(i)})
	}
	s.audioMu.Lock()
	s.publishLive(Event{Kind: EventLiveTranscript, ID: "a", Text: "too late"})
	s.publishLive(Event{Kind: EventLiveUnavailable, ID: "a", Err: context.DeadlineExceeded})
	s.audioMu.Unlock()
	for range backlog {
		p.event(EventToolCall)
	}
	if e := p.event(EventLiveUnavailable); e.ID != "a" || e.Err == nil {
		t.Fatalf("lost the caption failure: %+v", e)
	}
}
