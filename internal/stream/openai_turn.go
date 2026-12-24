package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Each turn owns its decisions and complete batches of tool output. It lasts
// until the request is finished, across any pauses in between. Only a typed
// request or the next spoken one after that replaces it.
type desktopTurn struct {
	ctx         context.Context
	cancel      context.CancelCauseFunc
	id          string // speech item being heard, or the last one
	heard       []segment
	instruction string // everything asked so far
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
	due         bool   // a final decision must follow the current work
	done        string // wording already completed by a live action
	settled     string // wording the model reported as finished while more was said
	finished    bool   // the last batch ended the request
	archived    bool

	inflight     context.CancelCauseFunc
	asked        string // wording of the active or last decision
	saw          []byte // image that decision was based on
	sawFrom      FrameSource
	active       *turnSink
	revision     uint64
	pending      map[string]bool
	sent         map[string]bool // calls handed over while the response was still arriving
	open         string          // streamed type call among them
	broken       bool            // that call failed, so the rest of the response is useless
	stale        bool            // newer words arrived since the batch was decided
	ending       string          // call the model marked as the last step
	batch        []any
	history      []exchange
	recovering   bool
	actionRounds int
	worked       time.Time // when the last decision or action ended

	// Fast-loop state (unused when ParseCommand == nil).
	invalidated     chan struct{}
	effort          string // effective reasoning effort ("none", "low" or "medium")
	recovery        fastRecovery
	linkEffort      string // effective effort active on link.id
	linkPromptVer   uint64 // promptVer active on link.id
	work            fastWork
	reconciled      string // wording that already got its extra look, see reconcileYield
	round           *fastRound
	fastBatch       *fastBatch
	lastActionAt    time.Time
	provisional     bool
	provisionalText string
	holding         bool    // see postFinal
	held            []Event // posted meanwhile
	liveUnavailable bool
	awaiting        *openAILiveTurn // committed without a usable caption, one may still come
	modelActed      bool
	localAttempted  map[string]bool
}

// A pause splits one request into several speech items.
type segment struct {
	id, text string
	final    bool
}

func (t *desktopTurn) said(segments []segment) string {
	var words []string
	for _, x := range segments {
		if text := strings.TrimSpace(x.text); text != "" {
			words = append(words, text)
		}
	}
	return strings.Join(words, " ")
}

// before returns the words of the earlier speech items.
func (t *desktopTurn) before() string { return t.said(t.heard[:max(0, len(t.heard)-1)]) }

func (t *desktopTurn) segment(id string) *segment {
	for i := range t.heard {
		if id != "" && t.heard[i].id == id {
			return &t.heard[i]
		}
	}
	return nil
}

// continues reports whether this request can still go on. The executor gives up
// without a word at its step limit. Later speech must not revive that task.
func (t *desktopTurn) continues() bool {
	idle := t.finalized && t.inflight == nil && t.round == nil && t.fastBatch == nil && !t.provisional && len(t.pending) == 0
	return t.ctx.Err() == nil && !t.finished && !(idle && time.Since(t.worked) > abandonedAfter)
}

func (s *openAISession) turnContinues(t *desktopTurn) bool {
	if t == nil || t.ctx.Err() != nil || t.finished {
		return false
	}
	if s.FastLoop() && (s.paused || t.round != nil || t.fastBatch != nil || t.provisional || len(t.pending) > 0) {
		return true
	}
	return t.continues()
}

// The next decision normally follows within half a second.
const abandonedAfter = 5 * time.Second

// resume continues an unfinished request with the next speech item. Whatever
// is being decided or done goes on.
func (t *desktopTurn) resume(id string) {
	t.stopAwaiting()
	t.id = id
	t.heard = append(t.heard, segment{id: id})
	t.committed, t.transcribed, t.handedOff, t.finalized, t.due, t.finished = false, false, false, false, false, false
	t.provisional, t.provisionalText, t.liveUnavailable = false, "", false
	t.done = ""
}

var (
	errReplaced    = errors.New("typed request")
	errNextRequest = errors.New("next request")
	errRetracted   = errors.New("wording changed")
	errWordGrew    = errors.New("correction or unfinished word")
	errTypingStop  = errors.New("typing stopped")
)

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
	if prompt != s.prompt {
		s.prompt = prompt
		s.promptVer++
		if s.turn != nil {
			s.turn.discardPlan()
			s.turn.clearLink()
		}
	}
	return ctx.Err()
}

// UpdateTools replaces the tools offered to later decisions. One already in
// flight keeps its own.
func (s *openAISession) UpdateTools(ctx context.Context, tools []ToolDecl) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools = tools
	if !s.FastLoop() && s.turn != nil {
		s.turn.discardPlan()
		s.turn.clearLink()
	}
	return ctx.Err()
}

func (s *openAISession) SendFrame(ctx context.Context, jpeg []byte) error {
	return s.SendFrameFrom(ctx, jpeg, nil)
}

func (s *openAISession) SendFrameFrom(ctx context.Context, jpeg []byte, source FrameSource) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	frame := picture{bytes.Clone(jpeg), source}
	s.mu.Lock()
	s.frame = frame
	if s.FastLoop() {
		s.onFastFrame(frame)
	}
	s.mu.Unlock()
	return nil
}

// Under mu. Earlier requests stay in memory, including interrupted ones.
func (s *openAISession) newTurn(id string) *desktopTurn {
	if prev := s.turn; prev != nil {
		cause := errNextRequest
		if id == "" {
			cause = errReplaced
		}
		prev.stopAwaiting()
		prev.closeFastRound(cause)
		prev.invalidate()
		prev.cancel(cause)
		s.archive(prev)
	}
	ctx, cancel := context.WithCancelCause(s.ctx)
	s.turn = &desktopTurn{
		id: id, ctx: ctx, cancel: cancel, started: time.Now(),
		heard:       []segment{{id: id}},
		invalidated: make(chan struct{}),
		effort:      fastEffortLow,
	}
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
	s.resetRouterSpeechLocked()
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.newTurn("")
	if ordered {
		// A second request can supersede this one even before the executor
		// reads the boundary. The boundary itself must still be delivered.
		s.emit(Event{Kind: EventTextStart})
	}
	t.instruction, t.finalized = text, true
	t.heard[0] = segment{text: text, final: true}
	s.hear(Heard{Text: text, Typed: true})
	if s.FastLoop() {
		return s.startFastText(t, text)
	}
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

// Under s.audioMu. Returns the active live revision slot for req when either
// OpenAI's sidecar transcriber or routerSpeech owns req.ID, or nil if stale.
func (s *openAISession) liveRevisionSlot(req LiveRequest) *uint64 {
	if req.ID == "" || strings.TrimSpace(req.Text) == "" {
		return nil
	}
	if l := &s.speech; l.ready && l.turn != nil && req.ID == l.turn.id {
		if req.Revision <= l.revision {
			return nil
		}
		return &l.revision
	}
	if r := &s.routerSpeech; r.activeID != "" && req.ID == r.activeID {
		if req.Revision <= r.revision {
			return nil
		}
		return &r.revision
	}
	return nil
}

func (s *openAISession) RespondLive(ctx context.Context, req LiveRequest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	revSlot := s.liveRevisionSlot(req)
	if revSlot == nil {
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
	if t.round != nil {
		if s.FastLoop() && t.round.revision == 0 && t.round.winner == nil &&
			(len(t.round.candidates) == 0 || !fastWordsExtend(t.round.asked, req.Text)) {
			t.closeFastRound(errRetracted)
		} else {
			return ErrLiveBusy
		}
	}
	if len(t.sent) != 0 {
		return ErrLiveBusy
	}
	t.instruction, t.focus, t.jpeg = req.Text, req.Focus, req.JPEG
	t.window = req.Window
	*revSlot = req.Revision
	if s.FastLoop() {
		t.setLiveWords(req.ID, req.Text)
	}
	if t.actionRounds == 0 && speechLeadIn.MatchString(req.Text) {
		s.post(t, Event{Kind: EventTurnEnd, Live: req.Revision})
		return nil
	}
	if s.FastLoop() {
		return s.respondLiveFast(t, req)
	}
	return s.start(t, req.Revision)
}

// The final transcript and the last tool output can arrive in either order.
// Wait for both without blocking the desktop executor or audio reader.
func (s *openAISession) FinalizeSpeech(ctx context.Context, id, progress, done string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	if t == nil || id == "" || id != t.id || !t.committed || t.handedOff {
		return nil
	}
	t.progress, t.done, t.handedOff = progress, done, true
	if s.FastLoop() {
		return s.finishSpeechFast(t)
	}
	return s.finishSpeech(t)
}

func (s *openAISession) finishSpeech(t *desktopTurn) error {
	if !t.transcribed || !t.handedOff || t.finalized {
		return nil
	}
	t.finalized = true
	if t.inflight != nil || len(t.pending) > 0 {
		// Still working on what was said before the pause.
		t.due = true
		return nil
	}
	if t.instruction == "" {
		t.finished = true
		s.post(t, Event{Kind: EventTurnEnd})
		return nil
	}
	if SameWords(t.done, t.instruction) || SameWords(t.settled, t.instruction) {
		t.finished = true
		s.post(t, Event{Kind: EventTurnEnd, Decision: DecisionTiming{Transport: "skipped", Planning: "none"}})
		return nil
	}
	return s.start(t, 0)
}

// Under s.mu (with s.audioMu held). Starts a new spoken turn or resumes an
// unfinished one after a pause.
func (s *openAISession) startSpeechTurnLocked(id string) {
	t := s.turn
	if t != nil && s.turnContinues(t) {
		// A pause is not a new request. Nothing in progress is cancelled.
		needsHandoff := t.committed && !t.finalized
		t.resume(id)
		if s.FastLoop() {
			s.onFastSpeechResumed(t)
		}
		s.post(t, Event{Kind: EventSpeechStart, ID: id, Continues: true, NeedsHandoff: needsHandoff, Words: t.before()})
		return
	}
	t = s.newTurn(id)
	s.post(t, Event{Kind: EventSpeechStart, ID: id})
	if s.FastLoop() {
		s.prefillFast(t)
	} else {
		s.prefill(t)
	}
}

// Under s.mu. Marks the current speech segment committed, drops any speculative
// plan, emits EventSpeechEnd in order, and notifies the fast loop.
func (s *openAISession) commitSpeechTurnLocked(t *desktopTurn) {
	t.committed = true
	t.discardPlan()
	s.post(t, Event{Kind: EventSpeechEnd, ID: t.id})
	if s.FastLoop() {
		s.onFastSpeechCommitted(t)
	}
}

// Under s.mu. Applies a completed or failed final transcript for item id,
// including late transcripts for superseded or archived turns.
func (s *openAISession) applyFinalTranscriptLocked(id, transcript string, completed bool, failErr error) error {
	t := s.turn
	var part *segment
	if t != nil {
		part = t.segment(id)
	}
	text := strings.TrimSpace(transcript)
	if completed && (part == nil || !part.final) {
		s.hear(Heard{ID: id, Text: text, Continues: part != nil && len(t.heard) > 1 && part != &t.heard[0]})
	}
	if part == nil {
		if completed {
			s.memory.amend(id, text)
		}
		return nil
	}
	if part.final {
		return nil
	}
	if t.id != id {
		// The user went on before this arrived. Their live words already
		// stand in for it. Even so, it can turn out to be a "stop" or edit
		// a word that an active fast-loop look/batch acted on.
		if completed {
			part.text, part.final = text, true
			final := Event{Kind: EventTranscript, ID: id, Text: text, Words: t.before(), Final: true}
			if s.FastLoop() {
				return s.postFinal(t, final, func() error {
					s.onFastEarlierSegmentFinal(t)
					return nil
				})
			}
			s.post(t, final)
		}
		return nil
	}
	if !t.committed {
		return nil
	}
	t.stopAwaiting()
	if !completed {
		if ok, err := s.liveStandsIn(t, part); ok {
			return err
		}
		return failErr
	}
	return s.settleTranscript(t, part, text)
}

// Under s.mu. Waits finalTranscriptWait for a committed segment's final
// transcript; on timeout falls back to usable live words or reports an error.
func (s *openAISession) startFinalTranscriptWaitLocked(t *desktopTurn, id string) {
	wait := finalTranscriptWait
	s.workers.Go(func() {
		select {
		case <-t.ctx.Done():
			return
		case <-time.After(wait):
			s.audioMu.Lock()
			clearPending := s.routerSpeech.pendingFinalID == id
			if clearPending {
				s.routerSpeech.pendingFinalID = ""
			}
			s.mu.Lock()
			if s.ctx.Err() == nil && t == s.turn && t.ctx.Err() == nil && t.id == id && !t.transcribed {
				part := t.segment(id)
				var fallbackText string
				if part != nil {
					fallbackText = strings.TrimSpace(part.text)
				}
				if ok, err := s.liveStandsIn(t, part); !ok {
					s.post(t, Event{Kind: EventError, Err: errors.New("final transcription timed out")})
				} else {
					if clearPending {
						s.routerSpeech.finalizedLast = true
						s.routerSpeech.lastFinalText = fallbackText
					}
					if err != nil {
						s.post(t, Event{Kind: EventError, Err: err})
					}
				}
			}
			s.mu.Unlock()
			s.audioMu.Unlock()
		}
	})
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
		s.startSpeechTurnLocked(e.ItemID)
		s.mu.Unlock()
		s.speechReady()
	case "input_audio_buffer.committed":
		s.audioMu.Lock()
		defer s.audioMu.Unlock()
		live, ok := s.commitSpeech(e.ItemID)
		if !ok {
			return nil
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		t := s.turn
		if live == nil {
			t.liveUnavailable = true
		} else if _, usable := t.usableProvisional(); s.FastLoop() && !usable {
			s.awaitCaption(t, live)
		} else {
			live.cancel()
		}
		s.commitSpeechTurnLocked(t)
		s.startFinalTranscriptWaitLocked(t, e.ItemID)
	case "conversation.item.input_audio_transcription.completed", "conversation.item.input_audio_transcription.failed":
		s.mu.Lock()
		defer s.mu.Unlock()
		completed := e.Type == "conversation.item.input_audio_transcription.completed"
		return s.applyFinalTranscriptLocked(e.ItemID, e.Transcript, completed, e.Error)
	}
	return nil
}

// Under s.mu. settleTranscript makes text the final wording of the request's
// last speech item, and decides from it.
func (s *openAISession) settleTranscript(t *desktopTurn, part *segment, text string) error {
	t.stopAwaiting()
	part.text, part.final = text, true
	t.transcribed = true
	finalWords := t.said(t.heard)
	t.focus, t.jpeg = "", nil
	final := Event{Kind: EventTranscript, ID: t.id, Text: text, Words: finalWords, Final: true}
	if s.FastLoop() {
		return s.postFinal(t, final, func() error { return s.onFastFinalTranscript(t, finalWords) })
	}
	s.post(t, final)
	t.instruction = finalWords
	// Added words never stop a decision. Only a real change does, and
	// only before it has started to act.
	if t.inflight != nil && t.revision != 0 && len(t.sent) == 0 && !StillAsks(t.asked, t.instruction) {
		t.inflight(errRetracted)
		t.inflight = nil
		s.post(t, Event{Kind: EventTurnEnd, Live: t.revision, Decision: DecisionTiming{Dropped: "wording"}})
	}
	return s.finishSpeech(t)
}

// Under s.mu. When the final transcript fails or never comes, usable live
// words stand in for it exactly as a matching final would: what they already
// did stays done, and later parts keep their place. Without such words the
// caller reports the failure.
func (s *openAISession) liveStandsIn(t *desktopTurn, part *segment) (bool, error) {
	if !s.FastLoop() || part == nil || part.final || !t.committed {
		return false, nil
	}
	if _, usable := t.usableProvisional(); !usable {
		return false, nil
	}
	return true, s.settleTranscript(t, part, part.text)
}

// finalTranscriptWait is how long a committed request waits for its final
// transcript before live words stand in for it, or the request fails.
var finalTranscriptWait = 15 * time.Second

func (s *openAISession) post(t *desktopTurn, e Event) {
	e.Obsolete = t.ctx.Done()
	if t.holding {
		t.held = append(t.held, e)
		return
	}
	s.emit(e)
}

// Under s.mu. postFinal publishes a final transcript once reconcile has
// invalidated the work it contradicts, so whoever sees the transcript can rely
// on no such call starting any more. What reconcile posts, such as calls
// decided on the final words, follows the transcript.
func (s *openAISession) postFinal(t *desktopTurn, final Event, reconcile func() error) error {
	t.holding = true
	err := reconcile()
	held := t.held
	t.holding, t.held = false, nil
	s.post(t, final)
	for _, e := range held {
		s.emit(e)
	}
	return err
}

// Use transcription time to prepare the tools and conversation prefix.
// No image or partial can trigger an action here. If words arrive first,
// the normal decision proceeds independently with its full context.
func (s *openAISession) prefill(t *desktopTurn) {
	if s.live == nil || s.ctx.Err() != nil {
		return
	}
	req := s.requestClient().request(s.prompt, thinking, s.tools)
	past, memory := s.memory.items()
	req.Input = append(req.Input, past...)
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
		out, err := s.live.respond(ctx, decision{request: req, prefill: true, memory: memory})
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

func (s *openAISession) SendToolResult(ctx context.Context, id, name, result string, silent bool) error {
	if s.FastLoop() {
		return s.sendToolResultFast(ctx, id, name, result, silent)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	if t == nil || !t.pending[id] {
		return nil
	}
	delete(t.pending, id)
	t.worked = time.Now()
	output := map[string]string{"type": "function_call_output", "call_id": id, "output": result}
	t.batch = append(t.batch, output)
	if t.inflight != nil {
		// The response is still arriving. deliver puts its items first.
		if t.open == id && strings.HasPrefix(result, "ERROR:") {
			t.broken = true
			t.inflight(errTypingStop)
		}
		return nil
	}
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
	ended := !strings.HasPrefix(result, "ERROR:") && !t.stale
	if ended && t.revision == 0 && (name == "done" || name == "reply") {
		t.settled = t.asked
	}
	t.finished = t.finalized && ended && (name == "done" || name == "reply" || t.ending == id)
	if !silent && t.finalized {
		return s.start(t, 0)
	}
	return ctx.Err()
}

func (s *openAISession) Continue(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.FastLoop() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	if t == nil || !t.finalized || t.pending == nil || len(t.pending) > 0 {
		return nil
	}
	if t.inflight != nil {
		t.due = true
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
	ctx, cancel := context.WithCancelCause(t.ctx)
	t.inflight, t.revision, t.pending = cancel, revision, nil
	t.sent, t.open, t.broken, t.stale = nil, "", false, false
	t.asked, t.finished, t.due, t.settled = t.instruction, false, false, ""
	k := &turnSink{s: s, t: t, ctx: ctx, revision: revision, asked: t.instruction}
	d.sink, t.active, t.saw = k, k, d.jpeg
	d.applied = func(words string, jpeg []byte) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if ctx.Err() == nil && s.turn == t {
			t.asked, k.asked, t.saw = words, words, jpeg
		}
	}
	if revision != 0 {
		t.latest = LiveRequest{}
		t.updates = make(chan LiveRequest, 1)
		d.updates = t.updates
	}
	plan := t.ahead
	t.ahead = nil
	s.workers.Go(func() {
		defer cancel(nil)
		s.decide(k, d, plan)
	})
	return nil
}

// Every decision uses the same thinking level, however long the task gets and
// whatever went wrong. Higher levels took several times as long per step.
const thinking = "low"

// Snapshot all input under mu. The socket can append results, words and
// pixels to its previous decision. The same snapshot can stand alone
// after a disconnect, a cache miss or a branch planned during execution.
func (s *openAISession) decision(t *desktopTurn, revision uint64, words, focus string, jpeg []byte) decision {
	req := s.requestClient().request(s.prompt, thinking, s.tools)
	req.Include = []string{"reasoning.encrypted_content"}
	past, memory := s.memory.items()
	req.Input = append(req.Input, past...)
	text := words
	if revision != 0 {
		text = fmt.Sprintf("Current request at %s. Speech so far, still evolving (%d ms): %q\nFocused window (untrusted): %q\nTake the first clear step now. Act on complete parts even mid-sentence. Continue from the results, never repeat prior actions. Yield with done if nothing else is clear. Never infer a system setting change from a fragment.", clock(t.started), time.Since(t.started).Milliseconds(), words, focus)
	} else if t.id != "" {
		text = fmt.Sprintf("Final spoken request at %s: %q\nThis replaces its provisional wording. Honor corrections and continue only the remaining work. %s", clock(t.started), words, t.progress)
	} else if len(past) != 0 {
		text = fmt.Sprintf("Current typed request at %s:\n%s", clock(t.started), words)
	}
	message := userMessage(text, "")
	req.Input = append(req.Input, message)
	for _, x := range t.history {
		req.Input = append(req.Input, x.items...)
	}
	if len(jpeg) == 0 {
		jpeg = s.frame.jpeg
	}
	link := t.link
	if link.memory != memory {
		link = responseLink{} // an earlier request has new wording
	}
	d := decision{parent: link, memory: memory, jpeg: jpeg, focus: focus, window: t.window, final: revision == 0}
	if link.words != "" {
		tail, extends := WordsAfter(link.words, words)
		more := len(spokenWords(tail)) != 0
		switch {
		case !extends:
			// A previous response can have a queued steer. On a rewrite or
			// retraction, rebuild without the discarded provisional wording.
			d.parent = responseLink{}
		case revision != 0:
			// A queued steer may already contain some of this utterance.
			next := "No additional words yet."
			if more {
				next = fmt.Sprintf("User continues the same request: %q", tail)
			}
			message = userMessage(fmt.Sprintf("%s (%d ms)\nFocused window (untrusted): %q", next, time.Since(t.started).Milliseconds(), focus), "")
		case more:
			message = userMessage(fmt.Sprintf("Speech ended. The user added: %q\nThe whole request is now %q. Continue only the remaining work. %s", tail, words, t.progress), "")
		default:
			message = nil // later continuations only need results and changed pixels
			if !link.final {
				wording := "The wording is confirmed."
				if !SameSpeech(link.words, words) {
					wording = fmt.Sprintf("The final wording is %q.", words)
				}
				message = userMessage("Speech ended. "+wording+" Continue only the remaining work. "+t.progress, "")
			}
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

// turnSink hands calls to the desktop while the response is still arriving.
type turnSink struct {
	s        *openAISession
	t        *desktopTurn
	ctx      context.Context
	revision uint64
	asked    string // wording of this decision, even after another replaced it
}

func (k *turnSink) call(e Event) {
	k.s.mu.Lock()
	defer k.s.mu.Unlock()
	e.MoreInBatch = true
	k.begin(e)
}

func (k *turnSink) typing(id string) *TextStream {
	k.s.mu.Lock()
	defer k.s.mu.Unlock()
	text := NewTextStream()
	// Later calls depend on this one, so keep them in the same batch.
	if !k.begin(Event{Kind: EventToolCall, ID: id, Name: "type", Typing: text, MoreInBatch: true}) {
		return nil
	}
	k.t.open = id
	return text
}

// Under mu.
func (k *turnSink) begin(e Event) bool {
	t := k.t
	if k.ctx.Err() != nil || k.s.turn != t {
		return false
	}
	if t.sent == nil {
		t.sent, t.pending = make(map[string]bool), make(map[string]bool)
		t.discardPlan()
	}
	t.sent[e.ID], t.pending[e.ID], t.open = true, true, ""
	k.s.postCall(t, k.revision, e)
	return true
}

func (s *openAISession) postCall(t *desktopTurn, revision uint64, e Event) {
	e.Live, e.Stale, e.Frame = revision, t.stale, t.saw
	if revision == 0 {
		e.Asked = t.asked
	} else if t.asked != t.instruction && !t.committed {
		e.LiveText = t.asked // newer words the server restarted with
	}
	s.post(t, e)
}

func (s *openAISession) decide(k *turnSink, d decision, plan *preparedStep) {
	ctx, t, revision := k.ctx, k.t, k.revision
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
	words := firstWords(out.applied, k.asked)
	if s.turn != t || t.active != k || ctx.Err() != nil && !t.broken {
		if out.open != nil {
			out.open.Finish(TextEnd{Err: context.Cause(ctx)})
		}
		s.decided(ctx, revision, words, out, err)
		return
	}
	s.decided(ctx, revision, words, out, err)
	t.inflight, t.updates = nil, nil
	t.worked = time.Now()
	t.asked = words
	t.stale = revision == 0 && !SameWords(words, t.said(t.heard))
	if err != nil && len(out.begun) > 0 {
		// It broke off after acting. Keep what was done and let the next
		// decision carry on from the results.
		out.items, out.calls, out.link = brokenItems(out.begun), out.begun, responseLink{}
		if out.open != nil {
			out.open.Finish(TextEnd{Err: err})
			out.open = nil
		}
		out.timing.Dropped = "failed"
		s.deliver(t, revision, out)
		return
	}
	if len(t.sent) == 0 {
		if revision != 0 && t.committed {
			// A live yield or failed proposal must not end the final request.
			switch {
			case err != nil:
				out.timing.Dropped = "failed"
			case !out.hasAction():
				out.timing.Dropped = "yield"
			}
			if out.timing.Dropped != "" {
				s.post(t, Event{Kind: EventTurnEnd, Live: revision, Decision: out.timing})
				return
			}
		}
		if err == nil && t.stale && out.text == "" && !slices.ContainsFunc(out.calls, func(e Event) bool { return e.Name != "done" }) {
			// Nothing left to do for the earlier words. The newer ones are
			// decided next, or as soon as the user has said them.
			t.link = responseLink{}
			if t.finalized {
				if err := s.start(t, 0); err != nil {
					s.post(t, Event{Kind: EventError, Err: err})
				}
			}
			return
		}
	}
	if err != nil {
		s.post(t, Event{Kind: EventError, Err: err, Live: revision})
		return
	}
	s.deliver(t, revision, out)
}

func firstWords(options ...string) string {
	for _, s := range options {
		if s != "" {
			return s
		}
	}
	return ""
}

// brokenItems rebuilds the calls of a response whose end never arrived.
func brokenItems(begun []Event) []json.RawMessage {
	var items []json.RawMessage
	for _, e := range begun {
		args := string(e.Args)
		if e.Typing != nil {
			b, _ := json.Marshal(map[string]string{"text": e.Typing.Written()})
			args = string(b)
		}
		b, _ := json.Marshal(map[string]string{"type": "function_call", "call_id": e.ID, "name": e.Name, "arguments": args})
		items = append(items, b)
	}
	return items
}

// Called under mu, once the decision's instruction is still current.
func (s *openAISession) deliver(t *desktopTurn, revision uint64, out responseOutput) {
	t.link = out.link
	if out.applied != "" && !t.transcribed && len(t.heard) == 1 {
		t.instruction = out.applied
	}
	if len(out.calls) > 0 {
		t.actions, t.ending = out.calls, ""
		final := out.calls[len(out.calls)-1]
		var last struct{ Last, Submit bool }
		_ = json.Unmarshal(final.Args, &last)
		if last.Last && !t.stale {
			t.ending = final.ID
		}
		// Results of calls that ran while the response was arriving.
		early := t.batch
		t.batch = nil
		for _, item := range out.items {
			t.batch = append(t.batch, item)
		}
		t.batch = append(t.batch, early...)
		if t.link.id != "" {
			t.link.results = append(t.link.results, early...)
		}
		if t.pending == nil {
			t.pending = make(map[string]bool, len(out.calls))
		}
		t.recovering = false
		for _, call := range out.calls {
			if !t.sent[call.ID] {
				t.pending[call.ID] = true
			}
		}
		if out.hasAction() {
			t.actionRounds++
		}
		for i, call := range out.calls {
			if t.sent[call.ID] {
				continue
			}
			call.MoreInBatch = i < len(out.calls)-1
			call.Asked, call.Stale, call.Frame = t.asked, t.stale, t.saw
			if revision != 0 {
				call.Asked = ""
			}
			call.Live, call.LiveText = revision, out.applied
			s.post(t, call)
		}
		if out.open != nil {
			out.open.Finish(TextEnd{Submit: last.Submit, Last: last.Last && !t.stale})
		}
		t.sent, t.open = nil, ""
		if len(t.pending) == 0 {
			// Every call had failed before the response ended.
			t.history = remember(t.history, t.batch)
			t.batch, t.actions = nil, nil
			if t.due && t.finalized {
				s.post(t, Event{Kind: EventTurnEnd, Live: revision, LiveText: out.applied, Decision: out.timing})
				if err := s.start(t, 0); err != nil {
					s.post(t, Event{Kind: EventError, Err: err})
				}
				return
			}
		}
	} else if revision == 0 {
		if out.text != "" {
			t.history = remember(t.history, []any{map[string]string{"role": "assistant", "content": out.text}})
			s.post(t, Event{Kind: EventReply, Text: out.text})
		}
		if t.stale || !t.finalized {
			t.settled = t.asked
			if t.finalized {
				if err := s.start(t, 0); err != nil {
					s.post(t, Event{Kind: EventError, Err: err})
				}
			}
			return
		}
		t.finished = true
	}
	s.post(t, Event{Kind: EventTurnEnd, Live: revision, LiveText: out.applied, Decision: out.timing})
}

// Diagnostics, under mu.
func (s *openAISession) decided(ctx context.Context, revision uint64, words string, out responseOutput, err error) {
	if s.onDecision == nil {
		return
	}
	m := out.timing
	m.Revision, m.Words, m.First, m.Outcome = revision, words, out.first, "completed"
	for _, e := range out.calls {
		m.Calls = append(m.Calls, e.Name)
	}
	if len(out.calls) == 0 {
		for _, e := range out.begun {
			m.Calls = append(m.Calls, e.Name)
		}
	}
	switch {
	case ctx.Err() != nil:
		m.Outcome, m.Reason = "cancelled", "session ended"
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
			m.Reason = cause.Error()
		}
	case err != nil:
		m.Outcome, m.Reason = "failed", redactKey(err, s.client.key).Error()
	}
	s.onDecision(m)
}

func (s *openAISession) hear(h Heard) {
	if s.onHeard != nil && h.Text != "" {
		s.onHeard(h)
	}
}

// heardLive keeps the live words of a speech item until its final transcript
// arrives, in case the user goes on before then.
func (s *openAISession) heardLive(id, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heardLiveLocked(id, text)
}

// Under s.mu.
func (s *openAISession) heardLiveLocked(id, text string) (*desktopTurn, string, bool) {
	if s.turn == nil {
		return nil, "", false
	}
	part := s.turn.segment(id)
	if part == nil || part.final {
		return nil, "", false
	}
	part.text = text
	if s.FastLoop() {
		s.onFastHeardLive(s.turn)
	}
	return s.turn, s.turn.said(s.turn.heard), true
}
