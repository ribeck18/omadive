package stream

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestOpenAISpeechResumeNeedsHandoffLegacy(t *testing.T) {
	t.Run("resumed before FinalizeSpeech", func(t *testing.T) {
		p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
		p.speechStart("one")
		side := p.transcription(liveAck)
		side.send(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"asr","delta":"Press Tab"}`)
		p.event(EventLiveTranscript)
		p.send(`{"type":"input_audio_buffer.committed","item_id":"one"}`)
		p.event(EventSpeechEnd)
		p.final("one", "Press Tab.")

		// Next speech item wins before FinalizeSpeech("one") runs.
		p.send(`{"type":"input_audio_buffer.speech_started","item_id":"two"}`)
		start := p.event(EventSpeechStart)
		if !start.Continues || !start.NeedsHandoff || start.ID != "two" || start.Words != "Press Tab." {
			t.Fatalf("unexpected resumed start: %+v", start)
		}
		p.transcription(liveAck)

		// A late FinalizeSpeech for the superseded item must not submit a duplicate.
		p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "one", "", ""))
		select {
		case <-p.requests:
			t.Fatal("late FinalizeSpeech triggered duplicate request")
		default:
		}

		// Old live plan is stale, while the resumed item accepts live work.
		if err := p.Session.(LiveResponder).RespondLive(p.ctx, LiveRequest{ID: "one", Revision: 2, Text: "Press Tab"}); !errors.Is(err, ErrLiveStale) {
			t.Fatalf("expected ErrLiveStale for old item, got %v", err)
		}
		p.must(p.Session.(LiveResponder).RespondLive(p.ctx, LiveRequest{ID: "two", Revision: 3, Text: start.Words}))
		r := p.next()
		r.respond <- emptyResponse
		p.event(EventTurnEnd)
	})

	t.Run("resumed after FinalizeSpeech before final transcript", func(t *testing.T) {
		p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
		p.speechStart("one")
		side := p.transcription(liveAck)
		side.send(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"asr","delta":"Press Tab"}`)
		p.event(EventLiveTranscript)
		p.send(`{"type":"input_audio_buffer.committed","item_id":"one"}`)
		p.event(EventSpeechEnd)
		p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "one", "", ""))

		// FinalizeSpeech handed off, but the turn is not finalized without the final transcript.
		p.send(`{"type":"input_audio_buffer.speech_started","item_id":"two"}`)
		start := p.event(EventSpeechStart)
		if !start.Continues || !start.NeedsHandoff || start.ID != "two" {
			t.Fatalf("expected NeedsHandoff when resumed before finalization: %+v", start)
		}
	})

	t.Run("resumed after finalized turn", func(t *testing.T) {
		p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
		p.speechStart("one")
		side := p.transcription(liveAck)
		side.send(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"asr","delta":"Press Tab"}`)
		p.event(EventLiveTranscript)
		p.send(`{"type":"input_audio_buffer.committed","item_id":"one"}`)
		p.event(EventSpeechEnd)
		p.final("one", "Press Tab.")
		p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "one", "", ""))
		r := p.next()

		p.send(`{"type":"input_audio_buffer.speech_started","item_id":"two"}`)
		start := p.event(EventSpeechStart)
		if !start.Continues || start.NeedsHandoff || start.ID != "two" {
			t.Fatalf("expected NeedsHandoff=false after finalization: %+v", start)
		}
		r.respond <- emptyResponse
	})
}

func TestOpenAISpeechResumeNeedsHandoffFast(t *testing.T) {
	t.Run("resumed before FinalizeSpeech", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		looks := make(chan decision, 4)
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			looks <- d
			<-ctx.Done()
			return responseOutput{}, ctx.Err()
		}

		fastSpeakStart(t, s, "one")
		fastWaitEvent(t, s, EventSpeechStart)
		s.heardLive("one", "Press Tab")
		fastSpeakCommit(t, s, "one")
		fastWaitEvent(t, s, EventSpeechEnd)
		fastSpeakFinal(t, s, "one", "Press Tab.")
		fastWaitEvent(t, s, EventTranscript)

		fastSpeakStart(t, s, "two")
		start := fastWaitEvent(t, s, EventSpeechStart)
		if !start.Continues || !start.NeedsHandoff || start.ID != "two" || start.Words != "Press Tab." {
			t.Fatalf("unexpected resumed start: %+v", start)
		}

		// Late FinalizeSpeech for superseded item must not start a decision.
		if err := s.FinalizeSpeech(s.ctx, "one", "", ""); err != nil {
			t.Fatal(err)
		}
		select {
		case d := <-looks:
			t.Fatalf("late FinalizeSpeech started unexpected look: %+v", d.words)
		default:
		}
	})

	t.Run("resumed after FinalizeSpeech without usable caption", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		fastSpeakStart(t, s, "one")
		fastWaitEvent(t, s, EventSpeechStart)
		fastSpeakCommit(t, s, "one")
		fastWaitEvent(t, s, EventSpeechEnd)
		if err := s.FinalizeSpeech(s.ctx, "one", "", ""); err != nil {
			t.Fatal(err)
		}

		fastSpeakStart(t, s, "two")
		start := fastWaitEvent(t, s, EventSpeechStart)
		if !start.Continues || !start.NeedsHandoff || start.ID != "two" {
			t.Fatalf("expected NeedsHandoff=true without provisional finalization: %+v", start)
		}
	})

	t.Run("resumed after provisional finalization", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		looks := make(chan decision, 4)
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			looks <- d
			d.sink.call(Event{Kind: EventToolCall, ID: "k1", Name: "key", Args: json.RawMessage(`{"combo":"Tab"}`)})
			<-ctx.Done()
			return responseOutput{}, ctx.Err()
		}

		fastSpeakStart(t, s, "one")
		fastWaitEvent(t, s, EventSpeechStart)
		s.heardLive("one", "Press Tab")
		fastSpeakCommit(t, s, "one")
		fastWaitEvent(t, s, EventSpeechEnd)
		if err := s.FinalizeSpeech(s.ctx, "one", "", ""); err != nil {
			t.Fatal(err)
		}
		<-looks
		fastWaitEvent(t, s, EventToolCall)

		fastSpeakStart(t, s, "two")
		start := fastWaitEvent(t, s, EventSpeechStart)
		if !start.Continues || start.NeedsHandoff || start.ID != "two" {
			t.Fatalf("expected NeedsHandoff=false after provisional finalization: %+v", start)
		}
	})
}
