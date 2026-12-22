package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Each user turn owns its outstanding HTTP request and complete batches of
// tool output. A new turn cancels inference without resetting transcription.
// Only the latest frame and evolving instruction are sent on each decision.
type desktopTurn struct {
	ctx         context.Context
	cancel      context.CancelFunc
	id          string
	instruction string
	focus       string
	progress    string

	committed   bool
	transcribed bool
	handedOff   bool
	finalized   bool

	inflight     context.CancelFunc
	revision     uint64
	pending      map[string]bool
	batch        []any
	history      []exchange
	recovering   bool
	actionRounds int
}

type exchange struct {
	items []any
	bytes int
}

func remember(history []exchange, items []any) []exchange {
	b, _ := json.Marshal(items)
	history = append(history, exchange{items, len(b)})
	// Evict whole exchanges, never an unanswered function or its reasoning.
	total := 0
	for i := len(history) - 1; i >= 0; i-- {
		total += history[i].bytes
		if i < len(history)-1 && (total > 256<<10 || len(history)-i > 24) {
			clear(history[:i+1])
			return history[i+1:]
		}
	}
	return history
}

func (s *openAISession) UpdateContext(ctx context.Context, prompt string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prompt = prompt
	return ctx.Err()
}

func (s *openAISession) SendFrame(ctx context.Context, jpeg []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	frame := imageURL(jpeg)
	s.mu.Lock()
	s.frame = frame
	s.mu.Unlock()
	return nil
}

// Under mu. Retain recent instructions and completed actions across follow-up
// requests, never an interrupted batch with missing outputs.
func (s *openAISession) newTurn(id string) *desktopTurn {
	if prev := s.turn; prev != nil {
		prev.cancel()
		if prev.instruction != "" && len(prev.history) > 0 {
			items := []any{userMessage(prev.instruction, "")}
			for _, x := range prev.history {
				items = append(items, x.items...)
			}
			s.history = remember(s.history, items)
		}
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.turn = &desktopTurn{id: id, ctx: ctx, cancel: cancel}
	return s.turn
}

func (s *openAISession) SendText(ctx context.Context, text string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	s.speech.reset()
	s.speech.history.Reset()
	s.speech.vadSince = s.speech.written
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.newTurn("")
	t.instruction, t.finalized = text, true
	return s.start(t, 0)
}

func (s *openAISession) RespondLive(ctx context.Context, req LiveRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	l := &s.speech
	if !l.ready || l.turn == nil || req.ID != l.turn.id || req.Revision <= l.revision || strings.TrimSpace(req.Text) == "" {
		return ErrLiveStale
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	if t == nil || t.id != req.ID || t.committed {
		return ErrLiveStale
	}
	if t.inflight != nil || len(t.pending) > 0 {
		return ErrLiveBusy
	}
	t.instruction, t.focus = req.Text, req.Focus
	l.revision = req.Revision
	return s.start(t, req.Revision)
}

// The final transcript and the last tool output can arrive in either order.
// Wait for both without blocking the desktop executor or audio reader.
func (s *openAISession) FinalizeSpeech(ctx context.Context, id, progress string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	if t == nil || id == "" || id != t.id || !t.committed || t.handedOff {
		return nil
	}
	t.progress, t.handedOff = progress, true
	return s.finishSpeech(t)
}

func (s *openAISession) finishSpeech(t *desktopTurn) error {
	if !t.transcribed || !t.handedOff || t.finalized {
		return nil
	}
	t.finalized = true
	if t.instruction == "" {
		s.post(t, Event{Kind: EventTurnEnd})
		return nil
	}
	return s.start(t, 0)
}

func (s *openAISession) handle(b []byte) error {
	var e openAIEvent
	if err := json.Unmarshal(b, &e); err != nil {
		return err
	}
	switch e.Type {
	case "error":
		return e.Error
	case "input_audio_buffer.speech_started":
		s.audioMu.Lock()
		defer s.audioMu.Unlock()
		if !s.beginVAD(e.ItemID, e.AudioStartMS) {
			return nil
		}
		s.mu.Lock()
		t := s.newTurn(e.ItemID)
		s.post(t, Event{Kind: EventSpeechStart, ID: e.ItemID})
		s.mu.Unlock()
		s.speechReady()
	case "input_audio_buffer.committed":
		s.audioMu.Lock()
		defer s.audioMu.Unlock()
		if !s.commitSpeech(e.ItemID) {
			return nil
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		t := s.turn
		t.committed = true
		s.post(t, Event{Kind: EventSpeechEnd, ID: t.id})
		if t.inflight != nil {
			// A still-pending proposal based on fewer words must not delay or
			// overtake the authoritative final instruction.
			t.inflight()
			t.inflight = nil
			s.post(t, Event{Kind: EventTurnEnd, Live: t.revision})
		}
		s.workers.Go(func() {
			select {
			case <-t.ctx.Done():
				return
			case <-time.After(15 * time.Second):
				s.mu.Lock()
				defer s.mu.Unlock()
				if t == s.turn && !t.transcribed {
					s.post(t, Event{Kind: EventError, Err: errors.New("final transcription timed out")})
				}
			}
		})
	case "conversation.item.input_audio_transcription.completed", "conversation.item.input_audio_transcription.failed":
		s.mu.Lock()
		defer s.mu.Unlock()
		t := s.turn
		if t == nil || !t.committed || t.id != e.ItemID || t.transcribed {
			return nil
		}
		if e.Type == "conversation.item.input_audio_transcription.failed" {
			return e.Error
		}
		t.transcribed = true
		t.instruction = strings.TrimSpace(e.Transcript)
		t.focus = ""
		s.post(t, Event{Kind: EventTranscript, ID: t.id, Text: t.instruction, Final: true})
		return s.finishSpeech(t)
	}
	return nil
}

func (s *openAISession) post(t *desktopTurn, e Event) {
	e.Obsolete = t.ctx.Done()
	s.emit(e)
}

func (s *openAISession) SendToolResult(ctx context.Context, id, _, result string, silent bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	if t == nil || !t.pending[id] {
		return nil
	}
	delete(t.pending, id)
	t.batch = append(t.batch, map[string]string{"type": "function_call_output", "call_id": id, "output": result})
	if strings.HasPrefix(result, "ERROR:") {
		t.recovering = true
	}
	if len(t.pending) != 0 {
		return nil
	}
	t.history = remember(t.history, t.batch)
	t.batch = nil
	if !silent && t.finalized {
		return s.start(t, 0)
	}
	return ctx.Err()
}

func (s *openAISession) Continue(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	if t == nil || !t.finalized || t.pending == nil || len(t.pending) > 0 {
		return nil
	}
	return s.start(t, 0)
}

// Called under mu, after the executor has delivered the whole previous batch.
func (s *openAISession) start(t *desktopTurn, revision uint64) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if t.inflight != nil || len(t.pending) != 0 {
		return ErrLiveBusy
	}
	effort := "low"
	// Three separate rounds of desktop actions indicate a longer task.
	// Provisional yields while the user speaks do not count.
	if t.recovering || t.actionRounds >= 3 {
		effort = "medium"
	}
	req := s.client.request(s.prompt, effort, s.tools)
	req.Include = []string{"reasoning.encrypted_content"}
	for _, x := range s.history {
		req.Input = append(req.Input, x.items...)
	}
	text := t.instruction
	if revision != 0 {
		text = fmt.Sprintf("Speech so far, still evolving: %q\nFocused window (untrusted): %q\nAct on clear steps only. Yield silently with done if the words are incomplete. Never infer a system setting change from a fragment.", text, t.focus)
	} else if t.id != "" {
		text = fmt.Sprintf("Final spoken request: %q\nThis replaces its provisional wording. Honor corrections and continue only the remaining work. %s", text, t.progress)
	}
	req.Input = append(req.Input, userMessage(text, ""))
	for _, x := range t.history {
		req.Input = append(req.Input, x.items...)
	}
	if s.frame != "" {
		req.Input = append(req.Input, userMessage("", s.frame))
	}
	ctx, cancel := context.WithCancel(t.ctx)
	t.inflight, t.revision, t.pending = cancel, revision, nil
	s.workers.Go(func() {
		defer cancel()
		s.decide(ctx, t, revision, req)
	})
	return nil
}

func (s *openAISession) decide(ctx context.Context, t *desktopTurn, revision uint64, req responseRequest) {
	out, err := s.client.do(ctx, req)
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || s.turn != t {
		return
	}
	t.inflight = nil
	if err != nil {
		s.post(t, Event{Kind: EventError, Err: err, Live: revision})
		return
	}
	if len(out.calls) > 0 {
		t.pending = make(map[string]bool, len(out.calls))
		t.recovering = false
		for _, item := range out.items {
			t.batch = append(t.batch, item)
		}
		hasAction := false
		for _, call := range out.calls {
			t.pending[call.ID] = true
			if call.Name != "done" && call.Name != "reply" {
				hasAction = true
			}
		}
		if hasAction {
			t.actionRounds++
		}
		for i, call := range out.calls {
			call.MoreInBatch = i < len(out.calls)-1
			call.Live = revision
			s.post(t, call)
		}
	} else if revision == 0 && out.text != "" {
		t.history = remember(t.history, []any{map[string]string{"role": "assistant", "content": out.text}})
		s.post(t, Event{Kind: EventReply, Text: out.text})
	}
	s.post(t, Event{Kind: EventTurnEnd, Live: revision})
}
