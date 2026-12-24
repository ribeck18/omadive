package stream

import (
	"context"
	"fmt"
	"strings"
)

// TranscriptSender feeds external speech engine events (such as local Parakeet
// or Deepgram from the daemon) into the session's shared turn, correction, and
// fast-loop state without synthesizing fake OpenAI wire events.
type TranscriptSender interface {
	SendTranscript(ctx context.Context, kind EventKind, text string) error
}

var _ TranscriptSender = (*openAISession)(nil)

// routerSpeech tracks single-stream interim and final speech transcripts
// (Inworld STT-1.5 or local/Deepgram via TranscriptSender) without OpenAI's
// second live-ASR socket. Protected by s.audioMu.
type routerSpeech struct {
	seq           uint64 // monotonic segment ID counter
	activeID      string // currently open (uncommitted) speech segment, "" when idle
	revision      uint64 // last accepted RespondLive revision for activeID
	superseded    bool   // active speech was replaced by SendText; ignore late interims/finals until next start
	supersededID  string // ID of that replaced segment, for late memory/OnHeard recording
	finalizedLast bool   // previous segment ended with a final transcript (guards duplicate isFinal)
	lastFinalText string // text of that final transcript
}

// Under s.audioMu. Retires any open external/Inworld speech segment so late
// partials, finals, or discards from before a replacement typed turn cannot
// hijack it. A subsequent fresh speech start clears superseded.
func (r *routerSpeech) reset() {
	if r.activeID != "" {
		r.supersededID = r.activeID
		r.activeID = ""
	}
	r.superseded = true
	r.revision = 0
	r.finalizedLast = false
	r.lastFinalText = ""
}

func (r *routerSpeech) nextID() string {
	r.seq++
	return fmt.Sprintf("stt-%d", r.seq)
}

// SendTranscript consumes external speech lifecycle events from the daemon:
//   - EventSpeechStart: begin or resume a speech segment
//   - EventLiveTranscript: cumulative interim transcript (replaces prior)
//   - EventTranscript: commit and finalize the speech segment
//   - EventSpeechEnd: discard the open speech segment (e.g. noise) without executing it
func (s *openAISession) SendTranscript(ctx context.Context, kind EventKind, text string) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	switch kind {
	case EventSpeechStart:
		return s.routerSpeechStart()
	case EventLiveTranscript:
		return s.routerSpeechPartial(text, false)
	case EventTranscript:
		return s.routerSpeechFinal(text, false)
	case EventSpeechEnd:
		return s.routerSpeechDiscard()
	default:
		return fmt.Errorf("unsupported transcript event kind %d", kind)
	}
}

func (s *openAISession) routerSpeechStart() error {
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return err
	}
	r := &s.routerSpeech
	r.superseded = false
	r.supersededID = ""
	r.finalizedLast = false
	r.lastFinalText = ""
	if r.activeID != "" {
		// Speech segment is already open (e.g. Inworld silence/speechStopped
		// followed by speechStarted before isFinal). Keep the same segment.
		return nil
	}
	id := r.nextID()
	r.activeID = id
	r.revision = 0
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startSpeechTurnLocked(id)
	return nil
}

func (s *openAISession) routerSpeechPartial(text string, autoStart bool) error {
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return err
	}
	r := &s.routerSpeech
	if r.superseded {
		return nil
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := r.activeID
	if id == "" {
		if !autoStart {
			return nil
		}
		// Never let an orphan interim hijack an active typed turn.
		if s.turn != nil && s.turn.id == "" && !s.turn.finished {
			return nil
		}
		r.finalizedLast = false
		r.lastFinalText = ""
		id = r.nextID()
		r.activeID = id
		r.revision = 0
		s.startSpeechTurnLocked(id)
	}
	t, words, ok := s.heardLiveLocked(id, text)
	if !ok {
		return nil
	}
	// Always deliver cumulative interim updates in order so no correction is dropped.
	s.post(t, Event{Kind: EventLiveTranscript, ID: id, Text: text, Words: words})
	return nil
}

func (s *openAISession) routerSpeechFinal(text string, autoStart bool) error {
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return err
	}
	text = strings.TrimSpace(text)
	r := &s.routerSpeech
	if r.superseded {
		// Late final from a speech segment replaced by SendText: never hijack
		// the typed turn. Record late final for memory/OnHeard at most once.
		if id := r.supersededID; id != "" {
			r.supersededID = ""
			s.mu.Lock()
			_ = s.applyFinalTranscriptLocked(id, text, true, nil)
			s.mu.Unlock()
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := r.activeID
	if id == "" {
		if !autoStart || text == "" {
			return nil
		}
		// Guard against duplicate isFinal:true frames after commit.
		if r.finalizedLast && fastWordsMatch(r.lastFinalText, text) {
			return nil
		}
		// Never let an orphan final hijack an active typed turn.
		if s.turn != nil && s.turn.id == "" && !s.turn.finished {
			return nil
		}
		id = r.nextID()
		r.revision = 0
		s.startSpeechTurnLocked(id)
	} else {
		r.activeID = ""
		r.revision = 0
	}
	r.finalizedLast = true
	r.lastFinalText = text

	t := s.turn
	if t == nil || t.id != id || t.committed {
		return nil
	}
	part := t.segment(id)
	if part == nil {
		return nil
	}
	if text == "" {
		return s.discardSpeechTurnLocked(t, part)
	}
	s.commitSpeechTurnLocked(t)
	return s.applyFinalTranscriptLocked(id, text, true, nil)
}

func (s *openAISession) routerSpeechDiscard() error {
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return err
	}
	r := &s.routerSpeech
	id := r.activeID
	if id == "" {
		return nil
	}
	r.activeID = ""
	r.revision = 0
	r.finalizedLast = false
	r.lastFinalText = ""
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	if t == nil || t.id != id || t.committed {
		return nil
	}
	part := t.segment(id)
	if part == nil {
		return nil
	}
	return s.discardSpeechTurnLocked(t, part)
}

// Under s.mu. Commits a discarded speech segment (e.g. noise / Hearing(0))
// with empty text so speaking clears in order, any live work from its partials
// is invalidated, and nothing is executed as final.
func (s *openAISession) discardSpeechTurnLocked(t *desktopTurn, part *segment) error {
	hadPartial := strings.TrimSpace(part.text) != ""
	part.text = ""
	s.commitSpeechTurnLocked(t)
	remaining := t.said(t.heard)
	if hadPartial || remaining == "" {
		t.invalidate()
		if remaining == "" {
			t.clearLink()
			t.settled = ""
			t.done = ""
		}
	}
	return s.settleTranscript(t, part, "")
}
