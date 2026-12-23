package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// The final transcriber detects speech. The live transcriber receives
// the same resampled PCM starting from that boundary, without images or tools.
//
// audioMu serializes all state here. Each utterance gets its own cancellable
// connection so that neither late deltas nor a failed setup can contaminate
// the next instruction.
type openAISpeech struct {
	endpoint     string
	workers      sync.WaitGroup
	turn         *openAILiveTurn
	standby      *openAILiveTurn // connected during silence, receives no audio until VAD
	triedStandby bool            // at most one attempt per idle interval
	ready        bool            // start boundary has reached the executor's event queue
	held         Event
	revision     uint64 // last accepted response in this utterance

	// VAD notification arrives after the first audio packets. Retain enough
	// recent audio to start with the beginning of the instruction.
	history    bytes.Buffer
	written    int64 // 24 kHz PCM bytes since connection
	vadSince   int64 // VAD from before the last typed request is stale
	lastCommit int64 // fallback boundary for servers without audio_start_ms

	vadID string

	retiredVAD [64]string
	nextVAD    int
}

type openAILiveTurn struct {
	ctx    context.Context
	cancel context.CancelFunc
	id     string
	pcm    chan []byte
}

func (l *openAISpeech) stop() {
	if l.turn != nil {
		l.turn.cancel()
		l.turn = nil
	}
}

func (l *openAISpeech) retireVAD(id string) {
	l.retiredVAD[l.nextVAD] = id
	l.nextVAD = (l.nextVAD + 1) % len(l.retiredVAD)
}

func (l *openAISpeech) reset() {
	l.stop()
	l.ready, l.held, l.revision = false, Event{}, 0
	if l.vadID != "" {
		l.retireVAD(l.vadID)
		l.vadID = ""
	}
}

func (s *openAISession) closeSpeech() {
	s.audioMu.Lock()
	s.speech.stop()
	if t := s.speech.standby; t != nil {
		t.cancel()
		s.speech.standby = nil
	}
	s.audioMu.Unlock()
	s.speech.workers.Wait()
}

func (s *openAISession) beginVAD(id string, startMS *int64) bool {
	l := &s.speech
	const bytesPerMS = 24000 * 2 / 1000
	if id == "" || id == l.vadID || slices.Contains(l.retiredVAD[:], id) {
		return false
	}
	// A delayed VAD start must not supersede a newer typed request.
	if startMS != nil && *startMS < l.vadSince/bytesPerMS {
		l.retireVAD(id)
		return false
	}
	// audio_start_ms is relative to the start of all audio written to this
	// session, including VAD prefix padding. Never interpret just the tail
	// of an utterance after an unusually late VAD notification.
	l.reset()
	l.vadID = id
	first := l.written - int64(l.history.Len())
	start := max(first, l.lastCommit)
	if startMS != nil {
		start = *startMS * bytesPerMS
		if *startMS < 0 || *startMS > l.written/bytesPerMS || start < first {
			s.publishLive(Event{Kind: EventLiveUnavailable, ID: id, Err: errors.New("speech start outside live transcription buffer")})
			return true
		}
	}
	prefix := bytes.Clone(l.history.Bytes()[start-first:])
	s.beginSpeech(id, prefix)
	return true
}

// Called under audioMu. Never wait for a second handshake on the mic path.
func (s *openAISession) beginSpeech(id string, prefix []byte) {
	l := &s.speech
	l.triedStandby = false
	t := l.standby
	l.standby = nil
	if t == nil {
		t = s.newTranscriber()
	}
	if t == nil {
		return
	}
	l.turn, t.id = t, id
	if len(prefix) != 0 {
		// A newly assigned socket has an empty packet queue. Queue the
		// VAD pre-roll under audioMu, before feeding any new packets.
		t.pcm <- prefix
	}
}

// Under audioMu. Only the assigned turn may publish events. An idle
// connection that times out will be replaced at the next speech boundary.
func (s *openAISession) newTranscriber() *openAILiveTurn {
	l := &s.speech
	if s.ctx.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithCancel(s.ctx)
	t := &openAILiveTurn{ctx: ctx, cancel: cancel, pcm: make(chan []byte, 250)}
	l.workers.Go(func() {
		defer cancel()
		err := t.run(l.endpoint, s.client.key, func(text string) {
			s.audioMu.Lock()
			defer s.audioMu.Unlock()
			if l.turn == t {
				s.heardLive(t.id, text)
				s.publishLive(Event{Kind: EventLiveTranscript, ID: t.id, Text: text})
			}
		})
		s.audioMu.Lock()
		defer s.audioMu.Unlock()
		if l.standby == t {
			l.standby = nil
		}
		if l.turn == t {
			l.stop()
			if err != nil {
				s.publishLive(Event{Kind: EventLiveUnavailable, ID: t.id, Err: redactKey(err, s.client.key)})
			}
		}
	})
	return t
}

// ASR can return before the main reader has finished interrupting an old
// response. Release the latest cumulative update only after SpeechStart.
func (s *openAISession) speechReady() {
	l := &s.speech
	l.ready = true
	if l.held.Kind != 0 {
		s.publishLive(l.held)
	}
}

// Under audioMu, so the end boundary cannot overtake a provisional event.
// Coalesce cumulative partials if the executor is already saturated.
// Blocking here could stall the main audio stream or the final handoff.
func (s *openAISession) publishLive(e Event) {
	if s.ctx.Err() != nil {
		return
	}
	l := &s.speech
	// Leave room for an ASR failure even during a flood of partials.
	if !l.ready || e.Kind == EventLiveTranscript && len(s.events) >= cap(s.events)-1 {
		l.held = e
		return
	}
	l.held = Event{}
	select {
	case s.events <- e:
	default:
		if e.Kind == EventLiveTranscript {
			l.held = e
		} else {
			// Primary events filled the channel. Deliver the tagged failure
			// without holding up the microphone, even if the turn has ended.
			l.workers.Go(func() { s.emit(e) })
		}
	}
}

// feedSpeech receives newly allocated 24 kHz PCM packets under audioMu.
func (s *openAISession) feedSpeech(data []byte) {
	l := &s.speech
	l.written += int64(len(data))
	// Hide the transcription handshake in the silence before the
	// first and subsequent spoken requests. Typed-only sessions
	// never send audio and never create this connection.
	if l.vadID == "" && l.standby == nil && !l.triedStandby {
		l.triedStandby = true
		l.standby = s.newTranscriber()
	}
	// Keep recording even during an active VAD turn. The next utterance
	// may already be in flight when the previous commit reaches us.
	const maxBytes = 2 * 24000 * 2
	packet := data[max(0, len(data)-maxBytes):]
	if extra := l.history.Len() + len(packet) - maxBytes; extra > 0 {
		l.history.Next(extra)
	}
	l.history.Write(packet)

	if t := l.turn; t != nil {
		// The latest correction may be the last ASR delta for this
		// instruction. Retry it on the mic clock as the queue drains.
		if l.ready && l.held.Kind == EventLiveTranscript {
			s.publishLive(l.held)
		}
		select {
		case t.pcm <- data:
		default:
			// Losing a word can invert an instruction. Keep the full audio
			// path intact if live transcription falls behind.
			l.stop()
			s.publishLive(Event{Kind: EventLiveUnavailable, ID: t.id, Err: errors.New("live transcription stalled")})
		}
	}
}

func (s *openAISession) commitSpeech(id string) bool {
	l := &s.speech
	if id == "" || id != l.vadID {
		return false
	}
	l.stop()
	l.retireVAD(id)
	l.vadID = ""
	l.lastCommit = l.written
	return true
}

func (t *openAILiveTurn) run(endpoint, key string, publish func(string)) error {
	conn, err := dial(t.ctx, endpoint, http.Header{"Authorization": {"Bearer " + key}})
	if err != nil {
		return err
	}
	defer conn.Close()
	setup, cancel := context.WithTimeout(t.ctx, 5*time.Second)
	defer cancel()
	err = configureOpenAI(setup, conn, transcriptionConfig(true))
	if err != nil {
		return err
	}
	conn.run(func(b []byte) error {
		var e openAIEvent
		if err := json.Unmarshal(b, &e); err != nil {
			return err
		}
		switch e.Type {
		case "error", "conversation.item.input_audio_transcription.failed":
			return e.Error
		case "conversation.item.input_audio_transcription.delta":
			if e.Delta != "" {
				conn.emit(Event{Kind: EventTranscript, Text: e.Delta})
			}
		}
		return nil
	})
	send := func(pcm []byte) error {
		return conn.send(t.ctx, map[string]any{"type": "input_audio_buffer.append", "audio": pcm})
	}
	var text strings.Builder
	for {
		select {
		case <-t.ctx.Done():
			return t.ctx.Err()
		case pcm := <-t.pcm:
			if err := send(pcm); err != nil {
				return err
			}
		case event, ok := <-conn.Events():
			if !ok {
				return errors.New("live transcription connection closed")
			}
			if event.Err != nil {
				return event.Err
			}
			text.WriteString(event.Text)
			publish(text.String())
		}
	}
}
