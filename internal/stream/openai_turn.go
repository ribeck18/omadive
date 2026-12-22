package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Each turn owns its decisions and complete batches of tool output. A new
// turn cancels inference without resetting transcription.
type desktopTurn struct {
	ctx         context.Context
	cancel      context.CancelFunc
	id          string
	instruction string
	focus       string
	window      string
	progress    string
	started     time.Time
	jpeg        []byte
	link        responseLink
	updates     chan LiveRequest
	latest      LiveRequest // newest input for a stateless retry
	ahead       *preparedStep
	actions     []Event // current batch, visible to the planner until the last result

	committed   bool
	transcribed bool
	handedOff   bool
	finalized   bool

	inflight     context.CancelFunc
	held         *responseOutput // finished after speech ended, awaiting the final words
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
	if s.turn != nil {
		s.turn.discardPlan()
		s.turn.link = responseLink{}
	}
	return ctx.Err()
}

func (s *openAISession) SendFrame(ctx context.Context, jpeg []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	frame := bytes.Clone(jpeg)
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
	s.turn = &desktopTurn{id: id, ctx: ctx, cancel: cancel, started: time.Now()}
	return s.turn
}

func (s *openAISession) SendText(ctx context.Context, text string) error {
	return s.sendText(ctx, text, false)
}

func (s *openAISession) SendTextTurn(ctx context.Context, text string) error {
	return s.sendText(ctx, text, true)
}

func (s *openAISession) sendText(ctx context.Context, text string, ordered bool) error {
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
	if ordered {
		// A second request can supersede this one even before the executor
		// reads the boundary. The boundary itself must still be delivered.
		s.emit(Event{Kind: EventTextStart})
	}
	t.instruction, t.finalized = text, true
	return s.start(t, 0)
}

// These openings alone supply neither a target nor a self-contained command.
// Release the revision locally so "Open my inbox" never queues behind an
// HTTP round trip for "Open". A one-word command like "Undo" still runs.
var speechLeadIn = regexp.MustCompile(`(?i)^(?:(?:hey|okay|ok|omadive|please|can|could|would|will|you|i|want|need|to|go|ahead|and)\b[\s,.!?]*)*` +
	`(?:open(?: up)?|launch|start|click(?: on)?|find|search(?: for)?|show(?: me)?)?` +
	`(?:\s*\b(?:my|the|a|an|a new|the new))?[,.!?]*$`)

var openingDestination = regexp.MustCompile(`(?i)^(?:open|launch|go to)(?: [\p{L}\p{N}]+){1,4}$`)

// SameSpeech reports whether a live proposal also fits the final wording.
func SameSpeech(live, final string) bool {
	// The two transcribers punctuate independently. Only tolerate formatting
	// differences for plain navigation, never dictation, paths or commands.
	if live == final {
		return true
	}
	return openingDestination.MatchString(live) && strings.EqualFold(live, strings.TrimSuffix(final, "."))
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
	t.instruction, t.focus, t.jpeg = req.Text, req.Focus, req.JPEG
	t.window = req.Window
	l.revision = req.Revision
	if t.actionRounds == 0 && speechLeadIn.MatchString(req.Text) {
		s.post(t, Event{Kind: EventTurnEnd, Live: req.Revision})
		return nil
	}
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
		s.prefill(t)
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
		t.discardPlan()
		s.post(t, Event{Kind: EventSpeechEnd, ID: t.id})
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
		live := t.instruction
		if t.held != nil && t.held.applied != "" {
			live = t.held.applied
		}
		t.instruction = strings.TrimSpace(e.Transcript)
		t.focus, t.jpeg = "", nil
		s.post(t, Event{Kind: EventTranscript, ID: t.id, Text: t.instruction, Final: true})
		// Keep the original revision (and its screen) until we know whether
		// the proposal still applies. A correction releases it immediately.
		if t.inflight != nil || t.held != nil {
			if !SameSpeech(live, t.instruction) {
				if t.inflight != nil {
					t.inflight()
					t.inflight = nil
				}
				s.post(t, Event{Kind: EventTurnEnd, Live: t.revision})
			} else if t.held != nil {
				s.deliver(t, t.revision, *t.held)
			}
			t.held = nil
		}
		return s.finishSpeech(t)
	}
	return nil
}

func (s *openAISession) post(t *desktopTurn, e Event) {
	e.Obsolete = t.ctx.Done()
	s.emit(e)
}

// Use transcription time to prepare the tools and conversation prefix.
// No image or partial can trigger an action here. If words arrive first,
// the normal decision proceeds independently with its full context.
func (s *openAISession) prefill(t *desktopTurn) {
	if s.live == nil || s.ctx.Err() != nil {
		return
	}
	req := s.client.request(s.prompt, "low", s.tools)
	for _, x := range s.history {
		req.Input = append(req.Input, x.items...)
	}
	req.Input = append(req.Input, userMessage("A spoken request is starting.", ""))
	s.workers.Go(func() {
		ctx, cancel := context.WithTimeout(t.ctx, 2*time.Second)
		defer cancel()
		// Voice activity may beat the initial WebSocket handshake. Only
		// prefill waits for it. A real decision can use HTTP immediately.
		if ready := s.live.ready; ready != nil {
			select {
			case <-ctx.Done():
				return
			case <-ready:
			}
			s.mu.Lock()
			pending := s.turn == t && t.revision == 0 && !t.committed && s.prompt == req.Instructions
			s.mu.Unlock()
			if !pending {
				return
			}
		}
		out, err := s.live.respond(ctx, decision{request: req, prefill: true})
		if err != nil || len(out.items) != 0 {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.turn == t && t.inflight == nil && t.revision == 0 && !t.committed && s.prompt == req.Instructions {
			t.link = out.link
		}
	})
}

func (s *openAISession) SendToolResult(ctx context.Context, id, _, result string, silent bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	if t == nil || !t.pending[id] {
		return nil
	}
	delete(t.pending, id)
	output := map[string]string{"type": "function_call_output", "call_id": id, "output": result}
	t.batch = append(t.batch, output)
	if t.link.id != "" {
		t.link.results = append(t.link.results, output)
	}
	if strings.HasPrefix(result, "ERROR:") {
		t.recovering = true
		t.discardPlan()
	} else if strings.HasPrefix(result, "Already performed") {
		t.discardPlan()
	}
	if len(t.pending) != 0 {
		return nil
	}
	if t.ahead != nil && !t.ahead.started {
		t.discardPlan()
	}
	t.history = remember(t.history, t.batch)
	t.batch, t.actions = nil, nil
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
	d := s.decision(t, revision, t.instruction, t.focus, t.jpeg)
	ctx, cancel := context.WithCancel(t.ctx)
	t.inflight, t.revision, t.pending = cancel, revision, nil
	if revision != 0 {
		t.latest = LiveRequest{}
		t.updates = make(chan LiveRequest, 1)
		d.updates = t.updates
	}
	plan := t.ahead
	t.ahead = nil
	s.workers.Go(func() {
		defer cancel()
		s.decide(ctx, t, revision, d, plan)
	})
	return nil
}

// Snapshot all input under mu. The socket can append results, words and
// pixels to its previous decision. The same snapshot can stand alone
// after a disconnect, a cache miss or a branch planned during execution.
func (s *openAISession) decision(t *desktopTurn, revision uint64, words, focus string, jpeg []byte) decision {
	effort := "low"
	if t.recovering || t.actionRounds >= 3 {
		effort = "medium"
	} else if revision != 0 && t.actionRounds == 0 && s.client.model == terraModel && openingDestination.MatchString(words) {
		effort = "none"
	}
	req := s.client.request(s.prompt, effort, s.tools)
	req.Include = []string{"reasoning.encrypted_content"}
	for _, x := range s.history {
		req.Input = append(req.Input, x.items...)
	}
	text := words
	if revision != 0 {
		text = fmt.Sprintf("Speech so far, still evolving (%d ms): %q\nFocused window (untrusted): %q\nTake the first clear step now. Act on complete parts even mid-sentence. Continue from the results, never repeat prior actions. Yield with done if nothing else is clear. Never infer a system setting change from a fragment.", time.Since(t.started).Milliseconds(), words, focus)
	} else if t.id != "" {
		text = fmt.Sprintf("Final spoken request: %q\nThis replaces its provisional wording. Honor corrections and continue only the remaining work. %s", words, t.progress)
	}
	message := userMessage(text, "")
	req.Input = append(req.Input, message)
	for _, x := range t.history {
		req.Input = append(req.Input, x.items...)
	}
	if len(jpeg) == 0 {
		jpeg = s.frame
	}
	d := decision{parent: t.link, jpeg: jpeg, focus: focus, window: t.window, final: revision == 0}
	if t.link.words != "" {
		switch {
		case revision != 0 && strings.HasPrefix(words, t.link.words):
			// A queued steer may already contain some of this utterance.
			next := "No additional words yet."
			if tail := words[len(t.link.words):]; tail != "" {
				next = fmt.Sprintf("User continues the same utterance: %q", tail)
			}
			message = userMessage(fmt.Sprintf("%s (%d ms)\nFocused window (untrusted): %q", next, time.Since(t.started).Milliseconds(), focus), "")
		case revision == 0 && SameSpeech(t.link.words, words):
			message = nil // later continuations only need results and changed pixels
			if !t.link.final {
				message = userMessage("Speech ended. The wording is confirmed. Continue only the remaining work. "+t.progress, "")
			}
		default:
			// A previous response can have a queued steer. On a rewrite or
			// retraction, rebuild without the discarded provisional wording.
			d.parent = responseLink{}
		}
	}
	if message != nil {
		d.delta = []any{message}
	}
	if t.id != "" {
		d.words = words
	}
	if len(jpeg) != 0 {
		image := userMessage("", imageURL(jpeg))
		req.Input = append(req.Input, image)
		if !bytes.Equal(d.parent.jpeg, jpeg) {
			d.delta = append(d.delta, image)
		}
	}
	d.request = req
	return d
}

func (out responseOutput) hasAction() bool {
	for _, call := range out.calls {
		if call.Name != "done" && call.Name != "reply" {
			return true
		}
	}
	return false
}

func (s *openAISession) decide(ctx context.Context, t *desktopTurn, revision uint64, d decision, plan *preparedStep) {
	start := time.Now()
	out, ok := plan.take(ctx, d)
	var err error
	if ok {
		out.timing.Transport = "prepared"
	} else if ctx.Err() == nil {
		out, err = s.infer(ctx, t, revision, d)
		out.timing.Elapsed = time.Since(start)
	}
	out.timing.Planning = "none"
	if plan != nil && plan.started {
		switch {
		case ok:
			out.timing.Planning = "used"
		case plan.discarded:
			out.timing.Planning = "cancelled"
		default:
			out.timing.Planning = "miss"
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || s.turn != t {
		return
	}
	t.inflight, t.updates = nil, nil
	if revision != 0 && t.committed {
		// A live yield or failed proposal must not end the final request.
		if err != nil || !out.hasAction() || t.transcribed && out.applied != "" && !SameSpeech(out.applied, t.instruction) {
			s.post(t, Event{Kind: EventTurnEnd, Live: revision})
			return
		}
		if !t.transcribed {
			t.held = &out
			return
		}
	}
	if err != nil {
		s.post(t, Event{Kind: EventError, Err: err, Live: revision})
		return
	}
	s.deliver(t, revision, out)
}

// Called under mu, once the decision's instruction is still current.
func (s *openAISession) deliver(t *desktopTurn, revision uint64, out responseOutput) {
	t.link = out.link
	if out.applied != "" && !t.transcribed {
		t.instruction = out.applied
	}
	if len(out.calls) > 0 {
		t.actions = out.calls
		t.pending = make(map[string]bool, len(out.calls))
		t.recovering = false
		for _, item := range out.items {
			t.batch = append(t.batch, item)
		}
		for _, call := range out.calls {
			t.pending[call.ID] = true
		}
		if out.hasAction() {
			t.actionRounds++
		}
		for i, call := range out.calls {
			call.MoreInBatch = i < len(out.calls)-1
			call.Live = revision
			call.LiveText = out.applied
			s.post(t, call)
		}
	} else if revision == 0 && out.text != "" {
		t.history = remember(t.history, []any{map[string]string{"role": "assistant", "content": out.text}})
		s.post(t, Event{Kind: EventReply, Text: out.text})
	}
	s.post(t, Event{Kind: EventTurnEnd, Live: revision, LiveText: out.applied, Decision: out.timing})
}
