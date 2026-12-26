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
	pcm    chan []byte // closed by awaitCaption once speech has ended
	report func(string, time.Duration)
}

// A short request can end before its first caption arrives. This bounds the
// wait for one. The final transcript normally ends it sooner.
var liveCaptionWait = 2 * time.Second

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
	s.routerSpeech.shutdown()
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

// The microphone can already have recorded speech while the session is still
// connecting. Don't wait for it to connect the first transcriber. If this
// fails, the first packet of audio tries again.
func (s *openAISession) warmTranscriber() {
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	s.speech.standby = s.newTranscriber()
}

// Under audioMu. Only the assigned turn may publish events. An idle
// connection that times out will be replaced at the next speech boundary.
func (s *openAISession) newTranscriber() *openAILiveTurn {
	l := &s.speech
	if s.ctx.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithCancel(s.ctx)
	t := &openAILiveTurn{ctx: ctx, cancel: cancel, pcm: make(chan []byte, 250), report: s.asrUsage.report}
	l.workers.Go(func() {
		defer cancel()
		err := t.run(l.endpoint, s.client.key, func(text string, complete bool) bool {
			s.audioMu.Lock()
			speaking := l.turn == t
			if speaking && !complete {
				s.heardLive(t.id, text)
				s.publishLive(Event{Kind: EventLiveTranscript, ID: t.id, Text: text})
			}
			s.audioMu.Unlock()
			return !speaking && s.lateCaption(t, text, complete)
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
	if !l.ready {
		l.held = e
		return
	}
	l.held = Event{}
	if e.Kind != EventLiveTranscript {
		s.emit(e)
	} else if !s.queue.offer(s.pipe(), e) {
		l.held = e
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

// commitSpeech detaches the live transcriber, so that audio from after the
// utterance can't reach it. The caller has to cancel it or await its caption.
func (s *openAISession) commitSpeech(id string) (live *openAILiveTurn, ok bool) {
	l := &s.speech
	if id == "" || id != l.vadID {
		return nil, false
	}
	live, l.turn = l.turn, nil
	l.retireVAD(id)
	l.vadID = ""
	l.lastCommit = l.written
	return live, true
}

// Under audioMu and mu. The detached transcriber works through the audio it
// already has, even if it is still connecting, and then captions all of it.
func (s *openAISession) awaitCaption(t *desktopTurn, live *openAILiveTurn) {
	t.awaiting = live
	close(live.pcm)
	time.AfterFunc(liveCaptionWait, live.cancel)
}

// lateCaption stands in for the final transcript until that arrives, exactly
// like a caption from before the end of speech. It reports whether the
// transcriber is no longer needed. More speech, another request or the final
// transcript itself stop the wait under mu, so none of them can be overridden.
//
// The words still arrive one by one. A local command is enough to act on, as
// it is during speech. Anything else could be a fragment that the model would
// take for the whole request, so it is only shown until the caption is complete.
func (s *openAISession) lateCaption(live *openAILiveTurn, text string, complete bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	if s.ctx.Err() != nil || t == nil || t.awaiting != live {
		return true
	}
	text = strings.TrimSpace(text)
	words := strings.TrimSpace(t.before() + " " + text)
	e := Event{Kind: EventLiveTranscript, ID: live.id, Text: text, Words: words, Obsolete: t.ctx.Done()}
	if !complete {
		local := false
		if s.localCommand != nil {
			var ev Event
			ev, local = s.localCommand(words)
			local = local && !ev.Prefix
		}
		if !local {
			s.queue.offer(s.pipe(), e)
			return false
		}
	}
	t.awaiting = nil
	if part := t.segment(live.id); part != nil {
		part.text = text
	}
	if text != "" {
		s.emit(e) // the executor has to know these words before the calls for them
	}
	_ = s.finishSpeechFast(t)
	return true
}

// run passes on each cumulative partial, and the complete caption once pcm is
// closed, until heard reports that it needs no more.
func (t *openAILiveTurn) run(endpoint, key string, heard func(text string, complete bool) bool) error {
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
	usage := newLiveSpeechUsage()
	defer usage.finish(t.report)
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
		case "conversation.item.input_audio_transcription.completed":
			usage.completed(b)
			conn.emit(Event{Kind: EventTranscript, Text: e.Transcript, Final: true})
		}
		return nil
	})
	send := func(pcm []byte) error {
		return conn.send(t.ctx, map[string]any{"type": "input_audio_buffer.append", "audio": pcm})
	}
	var text strings.Builder
	audio := t.pcm
	for {
		select {
		case <-t.ctx.Done():
			return t.ctx.Err()
		case pcm, ok := <-audio:
			if !ok {
				audio = nil
				if err := conn.send(t.ctx, map[string]any{"type": "input_audio_buffer.commit"}); err != nil {
					return err
				}
				continue
			}
			if err := send(pcm); err != nil {
				return err
			}
			usage.sent += int64(len(pcm))
		case event, ok := <-conn.Events():
			if !ok {
				return errors.New("live transcription connection closed")
			}
			if event.Err != nil {
				return event.Err
			}
			words := event.Text
			if !event.Final {
				text.WriteString(words)
				words = text.String()
			}
			if heard(words, event.Final) {
				return nil
			}
		}
	}
}
