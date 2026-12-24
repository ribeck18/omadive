package stream

import (
	"context"
	"fmt"
	"strings"
	"time"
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
	seq             uint64 // monotonic segment ID counter
	activeID        string // currently open (uncommitted) speech segment, "" when idle
	pendingFinalID  string // Inworld segment committed on stop-watchdog, awaiting late isFinal
	revision        uint64 // last accepted RespondLive revision for activeID
	stopped         bool   // speechStopped observed for activeID; rearm watchdog on late partial
	watchdog        *time.Timer
	watchdogGen     uint64
	superseded      bool   // active speech was replaced by SendText; ignore late interims/finals until next start
	supersededID    string // ID of that replaced segment, for late memory/OnHeard recording
	quarantined     bool   // Inworld cumulative utterance replaced by typed turn; ignore VAD restarts until final or timeout
	quarantineTimer *time.Timer
	quarantineGen   uint64
	finalizedLast   bool   // previous segment ended with a final transcript (guards duplicate isFinal)
	lastFinalText   string // text of that final transcript
}

func (r *routerSpeech) stopWatchdogLocked() {
	if r.watchdog != nil {
		r.watchdog.Stop()
		r.watchdog = nil
	}
	r.watchdogGen++
	r.stopped = false
}

func (r *routerSpeech) stopQuarantineLocked() {
	if r.quarantineTimer != nil {
		r.quarantineTimer.Stop()
		r.quarantineTimer = nil
	}
	r.quarantineGen++
	r.quarantined = false
}

// Under s.audioMu. Stops timers and clears active state during session shutdown.
func (r *routerSpeech) shutdown() {
	r.stopWatchdogLocked()
	r.stopQuarantineLocked()
	r.activeID = ""
	r.pendingFinalID = ""
	r.supersededID = ""
	r.superseded = true
	r.revision = 0
	r.finalizedLast = false
	r.lastFinalText = ""
}

func (r *routerSpeech) nextID() string {
	r.seq++
	return fmt.Sprintf("stt-%d", r.seq)
}

// Under s.audioMu. Retires any open external/Inworld speech segment when a
// typed turn replaces it. For Inworld, quarantines the replaced cumulative
// utterance across VAD restarts until its final arrives or a bounded timeout
// elapses, while keeping normal local/Deepgram generation isolation.
func (s *openAISession) resetRouterSpeechLocked() {
	r := &s.routerSpeech
	r.stopWatchdogLocked()
	retired := r.activeID
	if retired == "" {
		retired = r.pendingFinalID
	}
	r.activeID = ""
	r.pendingFinalID = ""
	r.revision = 0
	r.superseded = true
	r.finalizedLast = false
	r.lastFinalText = ""
	if retired != "" {
		r.supersededID = retired
		if s.inworld {
			s.armQuarantineLocked()
		}
	}
}

// Under s.audioMu.
func (s *openAISession) armWatchdogLocked(id string, expectedTurn *desktopTurn) {
	r := &s.routerSpeech
	if r.watchdog != nil {
		r.watchdog.Stop()
	}
	r.watchdogGen++
	gen := r.watchdogGen
	wait := inworldStopWait
	r.watchdog = time.AfterFunc(wait, func() {
		s.onInworldStopTimeout(id, gen, expectedTurn)
	})
}

// Under s.audioMu.
func (s *openAISession) armQuarantineLocked() {
	r := &s.routerSpeech
	if r.quarantineTimer != nil {
		r.quarantineTimer.Stop()
	}
	r.quarantineGen++
	gen := r.quarantineGen
	r.quarantined = true
	wait := inworldQuarantineWait
	r.quarantineTimer = time.AfterFunc(wait, func() {
		s.onInworldQuarantineTimeout(gen)
	})
}

func (s *openAISession) onInworldQuarantineTimeout(gen uint64) {
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	r := &s.routerSpeech
	if s.ctx.Err() != nil || !r.quarantined || r.quarantineGen != gen {
		return
	}
	r.quarantined = false
	r.supersededID = ""
	r.quarantineTimer = nil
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
		return s.routerSpeechStart(false)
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

func (s *openAISession) routerSpeechStart(inworld bool) error {
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return err
	}
	r := &s.routerSpeech
	if inworld && r.quarantined {
		// Ignore Inworld VAD restarts while a typed-replaced cumulative
		// utterance is still draining.
		return nil
	}
	r.stopQuarantineLocked()
	r.stopWatchdogLocked()
	r.superseded = false
	r.supersededID = ""
	r.pendingFinalID = ""
	r.finalizedLast = false
	r.lastFinalText = ""
	if r.activeID != "" {
		// Speech segment is already open (e.g. Inworld quick pause:
		// speechStopped followed by speechStarted before isFinal). Keep the
		// same segment; its stop watchdog was just cancelled above.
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

// routerSpeechStopped handles Inworld's silence boundary. It never finalizes
// immediately on silence; instead it arms a bounded per-segment watchdog so
// noise without isFinal cannot strand a running task, and partial speech with
// a lost final falls back through OpenAI's finalTranscriptWait / liveStandsIn.
func (s *openAISession) routerSpeechStopped() error {
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return err
	}
	r := &s.routerSpeech
	if r.quarantined || r.superseded || r.activeID == "" {
		return nil
	}
	id := r.activeID
	s.mu.Lock()
	t := s.turn
	valid := t != nil && t.ctx.Err() == nil && t.id == id && !t.committed
	s.mu.Unlock()
	if !valid {
		return nil
	}
	r.stopped = true
	s.armWatchdogLocked(id, t)
	return nil
}

func (s *openAISession) onInworldStopTimeout(id string, gen uint64, expectedTurn *desktopTurn) {
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	r := &s.routerSpeech
	if s.ctx.Err() != nil || r.superseded || r.quarantined || r.watchdogGen != gen || r.activeID != id {
		return
	}
	r.watchdog = nil
	r.stopped = false

	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	if t == nil || t != expectedTurn || t.ctx.Err() != nil || t.id != id || t.committed {
		return
	}
	part := t.segment(id)
	if part == nil {
		return
	}
	r.activeID = ""
	r.revision = 0
	if strings.TrimSpace(part.text) == "" {
		// Noise / empty speech without isFinal: discard via existing path so
		// speaking clears and any interrupted previous task can resume.
		r.finalizedLast = false
		r.lastFinalText = ""
		_ = s.discardSpeechTurnLocked(t, part)
		return
	}
	// Partial speech with no isFinal after speechStopped: commit now and follow
	// OpenAI's finalTranscriptWait -> liveStandsIn / timeout error behavior.
	r.pendingFinalID = id
	s.commitSpeechTurnLocked(t)
	s.startFinalTranscriptWaitLocked(t, id)
}

func (s *openAISession) routerSpeechPartial(text string, autoStart bool) error {
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return err
	}
	r := &s.routerSpeech
	if r.superseded || r.quarantined {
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
		if !autoStart || r.pendingFinalID != "" {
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
	if r.stopped {
		// A late partial arrived after speechStopped without a fresh start:
		// rearm the watchdog so a missing final still recovers cleanly.
		s.armWatchdogLocked(id, t)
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
		r.stopWatchdogLocked()
		// Late final from a speech segment replaced by SendText: never hijack
		// the typed turn. Record late final for memory/OnHeard at most once
		// and release any Inworld cumulative quarantine.
		if id := r.supersededID; id != "" {
			r.supersededID = ""
			r.stopQuarantineLocked()
			r.finalizedLast = true
			r.lastFinalText = text
			s.mu.Lock()
			_ = s.applyFinalTranscriptLocked(id, text, true, nil)
			s.mu.Unlock()
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := r.activeID
	alreadyCommitted := false
	if id == "" && r.pendingFinalID != "" {
		id = r.pendingFinalID
		r.pendingFinalID = ""
		alreadyCommitted = true
	}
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
		r.stopWatchdogLocked()
	}
	r.finalizedLast = true
	r.lastFinalText = text

	t := s.turn
	if t == nil || t.id != id {
		return nil
	}
	if !alreadyCommitted && t.committed {
		return nil
	}
	part := t.segment(id)
	if part == nil {
		return nil
	}
	if alreadyCommitted {
		return s.applyFinalTranscriptLocked(id, text, true, nil)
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
	r.stopWatchdogLocked()
	id := r.activeID
	if id == "" {
		return nil
	}
	r.activeID = ""
	r.pendingFinalID = ""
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
