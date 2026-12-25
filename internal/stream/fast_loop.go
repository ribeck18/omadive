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

const (
	fastEffortNone     = "none"
	fastEffortLow      = "low"
	fastEffortMedium   = "medium"
	fastMaxConcurrency = 5
	// Looks in a row that may fail. Those in flight often fail together, so
	// only the one after a full burst shows that the trouble persists.
	fastMaxFailures = fastMaxConcurrency

	// Bounded retries for a lone transient OpenRouter failure (429/5xx/network).
	fastTransientMaxRetries = 2

	fastUnreadable = "I couldn't read the model's response. Try asking again."
	fastTimedOut   = "The model took too long to reply. Try asking again."
)

var (
	// Tunable in tests.
	fastLookInterval        = 300 * time.Millisecond
	fastRecoveryDelay       = 500 * time.Millisecond
	fastSubtleRecoveryDelay = 200 * time.Millisecond
	fastTransientBackoff    = 300 * time.Millisecond
	fastRetryAfterCap       = 5 * time.Second

	errSiblingWon  = errors.New("another look won")
	errRoundFailed = errors.New("another look failed for good")
	errStepFailed  = errors.New("step failed")
	errPaused      = errors.New("paused")
	errEscalated   = errors.New("escalated")
	errSpeechEnded = errors.New("speech ended")

	fastStopPhrase = regexp.MustCompile(`(?i)^(?:stop|cancel|never ?mind|nevermind|abort|forget it)[.!?]*$`)
)

// fastRound manages bounded concurrent looks for a single authorization round
// (one typed/final step or one live speech revision). Accessed under s.mu.
type fastRound struct {
	revision uint64
	asked    string
	focus    string
	window   string
	ctx      context.Context
	cancel   context.CancelCauseFunc

	candidates map[*fastCandidate]struct{}
	winner     *fastCandidate
	winnerDone bool

	lastLookAt    time.Time
	lastLookFrame []byte
	lastLookFrom  FrameSource
	lastLookWords string
	looked        bool

	motion        frameMotion
	seen          []seenFrame // recent frames that needed no action for seenWords
	seenWords     string
	nextSeq       uint64    // monotonic launch sequence for looks in this round
	wordsAt       time.Time // when the live wording last changed
	watchingSince time.Time // when a finalized round first settled into watching without acting

	timer         *time.Timer
	timerAt       time.Time
	timerGen      uint64
	recoveryTimer *time.Timer
	recoveryGen   uint64
	recoveryDone  bool

	failures         int                 // looks that failed since one last succeeded
	malformed        malformedRetryState // tracks the single low-effort retry after malformed output
	transientRetries int                 // lone-look OpenRouter transient retries since last success
	retryNotBefore   time.Time           // backoff/Retry-After floor before launching the next look
	escalated        bool                // OpenRouter: model-requested escalate already used in this round
	closed           bool
}

type malformedRetryState uint8

const (
	malformedNone malformedRetryState = iota
	malformedArmed
	malformedUsed
)

// fastCandidate represents one in-flight look within a fastRound and implements
// callSink plus commandParser() for plaintext SSE/WS transports.
type fastCandidate struct {
	s              *openAISession
	t              *desktopTurn
	round          *fastRound
	ctx            context.Context
	cancel         context.CancelCauseFunc
	effort         string // effective effort snapshotted for this entire look
	wireEffort     string // OpenRouter request-level reasoning effort (empty for OpenAI)
	model          string // OpenRouter model ID used for this look (empty for OpenAI)
	promptVer      uint64
	asked          string
	frame          picture
	revision       uint64
	seq            uint64 // launch sequence within round
	started        time.Time
	malformedRetry bool // this look is the round's single retry after malformed output

	// Winner-only state, protected by s.mu.
	sent        map[string]bool
	calls       []Event
	openID      string
	openStream  *TextStream
	openStreams []*TextStream
	broken      bool
}

func (c *fastCandidate) reportedEffort(observed string) string {
	if c.s.client.openRouter {
		if observed != "" && observed != "unspecified" {
			return observed
		}
		return c.wireEffort
	}
	return c.effort
}

func (c *fastCandidate) abortOpenStreams(err error) {
	if err == nil {
		err = context.Canceled
	}
	for _, ts := range c.openStreams {
		if ts != nil {
			ts.Finish(TextEnd{Err: err})
		}
	}
	c.openStream = nil
	c.openStreams = nil
}

type fastActionRecord struct {
	call   Event
	result string
	done   bool
}

// fastBatch tracks all delivered calls of one winning model response or local
// command until both the response has ended and every call has been acknowledged.
type fastBatch struct {
	asked     string
	before    picture // latest pre-press frame before actions ran
	revision  uint64
	effort    string
	local     bool
	sentStale bool // the last call can't close the request
	failed    bool // a step failed or was cut short, so the rest of the batch is dropped
	noEffect  bool
	stopped   bool // executor signaled MaxSteps or unauthorized stop
	records   []fastActionRecord
	index     map[string]int
}

func (b *fastBatch) addCall(e Event) {
	if b.index == nil {
		b.index = make(map[string]int)
	}
	if _, exists := b.index[e.ID]; exists {
		return
	}
	b.index[e.ID] = len(b.records)
	b.records = append(b.records, fastActionRecord{call: e})
}

func (b *fastBatch) recordResult(id, name, result string) {
	if b.index != nil {
		if idx, ok := b.index[id]; ok {
			b.records[idx].result = result
			b.records[idx].done = true
			return
		}
	}
	b.records = append(b.records, fastActionRecord{
		call:   Event{Kind: EventToolCall, ID: id, Name: name},
		result: result,
		done:   true,
	})
}

func (b *fastBatch) updateCall(call Event) {
	if b == nil || b.index == nil || len(call.Args) == 0 {
		return
	}
	if idx, ok := b.index[call.ID]; ok {
		if !bytes.Equal(b.records[idx].call.Args, call.Args) {
			b.records[idx].call.Args = bytes.Clone(call.Args)
			b.records[idx].call.rawLine = call.rawLine
		} else if b.records[idx].call.rawLine == "" && call.rawLine != "" {
			b.records[idx].call.rawLine = call.rawLine
		}
	}
}

func (b *fastBatch) hasTerminal() bool {
	for _, r := range b.records {
		if r.call.Name == "done" || r.call.Name == "reply" || hasLastFlag(r.call) {
			return true
		}
	}
	return false
}

func (b *fastBatch) endedRequest() bool {
	if len(b.records) == 0 || b.failed || b.noEffect {
		return false
	}
	last := b.records[len(b.records)-1]
	if strings.HasPrefix(last.result, "ERROR:") {
		return false
	}
	return last.call.Name == "done" || last.call.Name == "reply" || hasLastFlag(last.call)
}

func (b *fastBatch) expectsVisualChange() bool {
	if b.failed || b.noEffect || len(b.records) == 0 {
		return false
	}
	last := b.records[len(b.records)-1]
	return !isNonVisualCommand(last.call) && !isNoPixelChangeResult(last.call, last.result)
}

// subtleVisual reports whether the batch's last action can visibly change the
// screen (such as navigating a list or menu with arrow keys) yet also
// legitimately leave >3 thumbnail cells unchanged (moving a text caret).
func (b *fastBatch) subtleVisual() bool {
	if b.failed || b.noEffect || len(b.records) == 0 {
		return false
	}
	last := b.records[len(b.records)-1]
	if last.call.Name != "key" {
		return false
	}
	var p struct{ Combo string }
	return json.Unmarshal(last.call.Args, &p) == nil && isCaretKeyCombo(p.Combo)
}

func isNoPixelChangeResult(e Event, result string) bool {
	if e.Name == "monitor" && strings.HasPrefix(result, "already focused on monitor ") {
		return true
	}
	return false
}

func isNonVisualCommand(e Event) bool {
	switch e.Name {
	case "shell", "wait", "done", "reply", "yield", "escalate", "monitors", "clipboard", "draw":
		return true
	case "key":
		var p struct{ Combo string }
		if json.Unmarshal(e.Args, &p) == nil {
			return isCopyKeyCombo(p.Combo)
		}
	case "browser":
		var p struct{ Op string }
		if json.Unmarshal(e.Args, &p) == nil {
			return p.Op == "elements" || p.Op == "eval"
		}
	case "omarchy":
		var p struct{ Command string }
		if json.Unmarshal(e.Args, &p) == nil {
			return isReadOnlyOmarchy(p.Command)
		}
	}
	return false
}

func isReadOnlyOmarchy(cmd string) bool {
	fields := strings.Fields(strings.ToLower(cmd))
	if len(fields) == 0 {
		return false
	}
	last := fields[len(fields)-1]
	switch last {
	case "list", "status", "current", "get", "show", "help", "version":
		return true
	}
	return false
}

func parseKeyCombo(combo string) (ctrl, shift, alt, super bool, key string, ok bool) {
	for _, raw := range strings.Split(combo, "+") {
		part := strings.ToLower(strings.TrimSpace(raw))
		if part == "" {
			return false, false, false, false, "", false
		}
		switch part {
		case "ctrl", "control", "ctrl_l", "ctrl_r", "control_l", "control_r":
			ctrl = true
		case "shift", "shift_l", "shift_r":
			shift = true
		case "alt", "alt_l", "alt_r", "altgr", "option":
			alt = true
		case "super", "meta", "win", "cmd", "super_l", "super_r", "meta_l", "meta_r", "win_r":
			super = true
		default:
			if key != "" {
				return false, false, false, false, "", false
			}
			key = part
		}
	}
	return ctrl, shift, alt, super, key, key != ""
}

// isCopyKeyCombo reports whether a key combo is a clipboard copy shortcut that
// legitimately changes no pixels.
func isCopyKeyCombo(combo string) bool {
	ctrl, shift, alt, super, key, ok := parseKeyCombo(combo)
	if !ok || alt {
		return false
	}
	switch key {
	case "c":
		return (ctrl && !super) || (super && !ctrl && !shift)
	case "insert", "ins":
		return ctrl && !super && !shift
	}
	return false
}

// isCaretKeyCombo reports whether a key combo moves a caret or list selection
// (arrows, Home, End with optional Ctrl/Shift, no Alt/Super).
func isCaretKeyCombo(combo string) bool {
	_, _, alt, super, key, ok := parseKeyCombo(combo)
	if !ok || alt || super {
		return false
	}
	switch key {
	case "left", "right", "up", "down", "home", "end":
		return true
	}
	return false
}

// fastWordsMatch reports whether final matches said under strict normalized
// wording (case, outer punctuation, and spelled numbers only; never fuzzy
// one-letter substitutions like Jane -> Jake).
func fastWordsMatch(said, final string) bool {
	return SameWords(said, final) || SameSpeech(said, final)
}

// fastWordsExtend reports whether final strictly starts with every normalized
// word of said without retracting or modifying any earlier word.
func fastWordsExtend(said, final string) bool {
	if Retracts(said, final) {
		return false
	}
	_, ok := WordsAfter(said, final)
	return ok
}

func hasLastFlag(e Event) bool {
	if len(e.Args) == 0 {
		return false
	}
	var p struct{ Last bool }
	return json.Unmarshal(e.Args, &p) == nil && p.Last
}

func (t *desktopTurn) clearLink() {
	t.link = responseLink{}
	t.linkEffort = ""
	t.linkPromptVer = 0
}

func (t *desktopTurn) invalidate() {
	if t.invalidated != nil {
		close(t.invalidated)
		t.invalidated = make(chan struct{})
	}
}

func (t *desktopTurn) isTranscribed() bool {
	return t.id == "" || t.transcribed
}

func (t *desktopTurn) closeFastRound(cause error) {
	if t.round != nil {
		t.round.close(cause)
		t.round = nil
	}
}

func (t *desktopTurn) setLiveWords(id, fullText string) {
	t.instruction = fullText
	part := t.segment(id)
	if part == nil || part.final {
		return
	}
	seg := strings.TrimSpace(fullText)
	if before := t.before(); before != "" {
		if rest, ok := strings.CutPrefix(seg, before); ok {
			seg = strings.TrimSpace(rest)
		}
	}
	if seg != "" {
		part.text = seg
	}
}

// Under s.mu. A caption arriving from now on must not affect this turn.
func (t *desktopTurn) stopAwaiting() {
	if t.awaiting != nil {
		t.awaiting.cancel()
		t.awaiting = nil
	}
}

func (t *desktopTurn) usableProvisional() (string, bool) {
	if t.liveUnavailable {
		return "", false
	}
	part := t.segment(t.id)
	if part == nil {
		return "", false
	}
	cur := strings.TrimSpace(part.text)
	if cur == "" || fastStopPhrase.MatchString(cur) {
		return "", false
	}
	all := t.said(t.heard)
	if all == "" || fastStopPhrase.MatchString(all) {
		return "", false
	}
	if t.actionRounds == 0 && speechLeadIn.MatchString(all) {
		return "", false // "Open my" was cut off, as in RespondLive
	}
	return all, true
}

func (r *fastRound) stopTimers() {
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	r.timerGen++
	if r.recoveryTimer != nil {
		r.recoveryTimer.Stop()
		r.recoveryTimer = nil
	}
	r.recoveryGen++
}

func (r *fastRound) close(cause error) {
	if r.closed {
		return
	}
	r.closed = true
	r.stopTimers()
	for c := range r.candidates {
		c.cancel(cause)
	}
	r.cancel(cause)
}

// picture keeps a frame together with the executor's record of it, so a call
// is never credited to a display other than the one the model looked at.
type picture struct {
	jpeg   []byte
	source FrameSource // nil if the executor gave none
}

// same reports whether looking again would show the model nothing new. Equal
// pixels on another display are a new picture, coordinates on it differ.
func (p picture) same(q picture) bool {
	return bytes.Equal(p.jpeg, q.jpeg) &&
		(p.source == nil || q.source == nil || p.source.SameDisplay(q.source))
}

func firstFrame(frames ...picture) picture {
	for _, f := range frames {
		if len(f.jpeg) != 0 {
			return f
		}
	}
	return picture{}
}

func (t *desktopTurn) lookedAt(p picture) { t.saw, t.sawFrom = p.jpeg, p.source }

func (r *fastRound) lastLook() picture { return picture{r.lastLookFrame, r.lastLookFrom} }

func capEffort(effort string) string {
	if effort == fastEffortLow || effort == fastEffortMedium {
		return effort
	}
	return fastEffortNone
}

// fastDeveloperMessage creates the stable first Input item with an explicit
// prompt cache breakpoint. Top-level Instructions is left empty on fast-loop
// requests to avoid duplicating the prefix.
func fastDeveloperMessage(prompt string) any {
	return map[string]any{
		"role": "developer",
		"content": []map[string]any{{
			"type":                    "input_text",
			"text":                    prompt,
			"prompt_cache_breakpoint": map[string]string{"mode": "explicit"},
		}},
	}
}

func configUpdateEffort(effort string) any {
	return map[string]any{
		"type":      "configuration_update",
		"reasoning": map[string]string{"effort": capEffort(effort)},
	}
}

func configUpdateEffortOf(item any) (string, bool) {
	m, ok := item.(map[string]any)
	if !ok || m["type"] != "configuration_update" {
		return "", false
	}
	switch r := m["reasoning"].(type) {
	case map[string]string:
		if e := r["effort"]; e != "" {
			return e, true
		}
	case map[string]any:
		if e, _ := r["effort"].(string); e != "" {
			return e, true
		}
	}
	return "", false
}

func isConfigUpdate(item any) bool {
	_, ok := configUpdateEffortOf(item)
	return ok
}

func lastConfigEffort(items []any) string {
	for i := len(items) - 1; i >= 0; i-- {
		if effort, ok := configUpdateEffortOf(items[i]); ok {
			return effort
		}
	}
	return fastEffortNone
}

func lastHistoryEffort(history []exchange) string {
	for i := len(history) - 1; i >= 0; i-- {
		for j := len(history[i].items) - 1; j >= 0; j-- {
			if effort, ok := configUpdateEffortOf(history[i].items[j]); ok {
				return effort
			}
		}
	}
	return fastEffortNone
}

func clipFastText(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit]) + "…"
}

func formatFastActionsMessage(records []fastActionRecord) any {
	lines := make([]string, 0, len(records))
	for _, r := range records {
		if line := formatFastAction(r.call); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return nil
	}
	return map[string]string{"role": "assistant", "content": strings.Join(lines, "\n")}
}

func formatFastResultsMessage(records []fastActionRecord, interrupted map[string]bool) any {
	seen := make(map[string]bool, len(records))
	lines := make([]string, 0, len(records)+len(interrupted))
	for _, r := range records {
		seen[r.call.ID] = true
		res := r.result
		if !r.done {
			if !interrupted[r.call.ID] {
				continue
			}
			res = "Interrupted by the user. It may or may not have taken effect."
		}
		lines = append(lines, fmt.Sprintf("- %s: %s", r.call.Name, clipFastText(res, 400)))
	}
	var extra []string
	for id := range interrupted {
		if !seen[id] {
			extra = append(extra, id)
		}
	}
	slices.Sort(extra)
	for _, id := range extra {
		lines = append(lines, fmt.Sprintf("- %s: Interrupted by the user. It may or may not have taken effect.", id))
	}
	if len(lines) == 0 {
		return nil
	}
	return userMessage("Action results (untrusted data):\n"+strings.Join(lines, "\n"), "")
}

func formatInterruptedFastBatch(batch *fastBatch, pending map[string]bool) []any {
	var items []any
	var records []fastActionRecord
	if batch != nil {
		records = batch.records
	}
	if len(records) > 0 {
		if msg := formatFastActionsMessage(records); msg != nil {
			items = append(items, msg)
		}
	}
	if res := formatFastResultsMessage(records, pending); res != nil {
		items = append(items, res)
	}
	return items
}

func commitFastBatchHistory(t *desktopTurn, batch *fastBatch) {
	if batch == nil || len(batch.records) == 0 {
		return
	}
	records := t.recordWork(batch)
	msg := formatFastActionsMessage(records)
	resMsg := formatFastResultsMessage(records, nil)
	if msg == nil && resMsg == nil {
		return
	}
	var items []any
	if !batch.local {
		effort := capEffort(batch.effort)
		if effort != lastHistoryEffort(t.history) {
			items = append(items, configUpdateEffort(effort))
		}
	}
	if msg != nil {
		items = append(items, msg)
	}
	if resMsg != nil {
		items = append(items, resMsg)
	}
	t.history = remember(t.history, items)
	if t.link.id != "" && resMsg != nil {
		t.link.results = append(t.link.results, resMsg)
	}
}

// commandParser exposes the plaintext command parser to SSE/WS callReaders.
func (c *fastCandidate) commandParser() func(string) (Event, error) {
	return c.s.parseCommand
}

func (c *fastCandidate) call(e Event) {
	if e.Name == "yield" || e.Name == "escalate" {
		return // never execute bare wait or escalate
	}
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	e.MoreInBatch = true
	c.claimAndPost(e)
}

func (c *fastCandidate) typing(id string) *TextStream {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	text := NewTextStream()
	if !c.claimAndPost(Event{Kind: EventToolCall, ID: id, Name: "type", Typing: text, MoreInBatch: true}) {
		return nil
	}
	c.openID = id
	c.openStream = text
	c.openStreams = append(c.openStreams, text)
	return text
}

// Under s.mu. First actionable line or typing claims the win and cancels all
// sibling candidates; losers cannot mutate turn, frame, link, or history.
func (c *fastCandidate) claimAndPost(e Event) bool {
	s, t, r := c.s, c.t, c.round
	if s.turn != t || t.round != r || r.closed || s.paused || c.ctx.Err() != nil || c.broken {
		return false
	}
	if r.winner != nil && r.winner != c {
		return false
	}
	if r.winner == nil {
		r.winner = c
		r.stopTimers()
		for other := range r.candidates {
			if other != c {
				other.cancel(errSiblingWon)
			}
		}
		t.asked = c.asked
		t.lookedAt(c.frame)
		if t.pending == nil {
			t.pending = make(map[string]bool)
		}
		s.flushDrainedFastBatch(t)
		t.fastBatch = &fastBatch{
			asked:    c.asked,
			before:   firstFrame(s.frame, c.frame),
			revision: c.revision,
			effort:   c.effort,
		}
	} else if t.fastBatch != nil && len(t.fastBatch.before.jpeg) == 0 {
		if latest := firstFrame(s.frame, c.frame); len(latest.jpeg) > 0 {
			t.fastBatch.before = latest
		}
	}
	if c.sent == nil {
		c.sent = make(map[string]bool)
	}
	if c.sent[e.ID] {
		return false
	}
	c.sent[e.ID] = true
	c.calls = append(c.calls, e)
	c.openID = ""
	c.openStream = nil
	t.pending[e.ID] = true
	t.fastBatch.addCall(e)
	// The user can go on while the response is being written, so a line can be
	// stale even if the ones before it were not.
	t.stale = c.isStale()
	t.fastBatch.sentStale = t.stale
	s.postFastCall(t, c.revision, c.asked, c.frame, e)
	return true
}

func (c *fastCandidate) isStale() bool {
	return c.revision == 0 && c.t.wentOn(c.asked)
}

func (s *openAISession) postFastCall(t *desktopTurn, revision uint64, asked string, frame picture, e Event) {
	e.Live = revision
	e.Stale = t.stale
	e.Frame, e.Source = frame.jpeg, frame.source
	e.Invalidated = t.invalidated
	if revision == 0 {
		e.Asked = asked
	} else if asked != t.instruction && !t.committed {
		e.LiveText = asked
	}
	s.post(t, e)
}

func (s *openAISession) runInfer(ctx context.Context, t *desktopTurn, revision uint64, d decision) (responseOutput, error) {
	if s.inferFn != nil {
		return s.inferFn(ctx, t, revision, d)
	}
	return s.infer(ctx, t, revision, d)
}

// Under s.mu.
func (s *openAISession) setPausedLocked(paused bool) {
	if s.paused == paused {
		return
	}
	s.paused = paused
	if !s.FastLoop() {
		return
	}
	t := s.turn
	if t == nil || t.ctx.Err() != nil {
		return
	}
	t.worked = time.Now()
	if paused {
		t.invalidate()
		if r := t.round; r != nil {
			if r.winner != nil {
				r.winner.broken = true
				r.winner.abortOpenStreams(errPaused)
			}
			rev := r.revision
			emitEnd := (rev != 0 && (r.winner == nil || !r.winnerDone)) || (rev == 0 && r.winner != nil && !r.winnerDone)
			r.close(errPaused)
			t.round = nil
			t.clearLink()
			s.flushDrainedFastBatch(t)
			if emitEnd {
				s.post(t, Event{Kind: EventTurnEnd, Live: rev, Decision: DecisionTiming{Dropped: "paused"}})
			}
		} else {
			t.clearLink()
			s.flushDrainedFastBatch(t)
		}
		return
	}
	// Resuming from pause: preserve the same request and start looking on the
	// latest (fresh) frame once any already-delivered work has been acknowledged.
	if t.finished {
		return
	}
	if len(t.pending) > 0 {
		t.due = true
		return
	}
	if t.finalized {
		if t.instruction == "" {
			return
		}
		if t.settled != "" && (SameWords(t.settled, t.instruction) || SameSpeech(t.settled, t.instruction)) {
			return
		}
		_ = s.startFastRound(t, 0, t.instruction, t.focus, t.window, s.frame, waitNone)
		return
	}
	if t.committed && t.handedOff {
		_ = s.finishSpeechFast(t)
	}
}

// Under s.mu.
func (s *openAISession) onFastFrame(frame picture) {
	if s.paused {
		return
	}
	t := s.turn
	if t == nil || t.ctx.Err() != nil || t.finished || len(t.pending) > 0 {
		return
	}
	r := t.round
	if r == nil || r.closed || r.winner != nil {
		return
	}
	if r.revision != 0 && t.committed {
		return
	}
	if r.revision == 0 && !t.finalized {
		return
	}
	r.motion.observe(frame)
	// If we were waiting for a post-action screen change before starting the
	// next round's first look, cancel the recovery timer and start immediately
	// as soon as a distinct screen arrives.
	if !r.looked && r.recoveryTimer != nil {
		if postActionChanged(r.lastLook(), frame) {
			r.stopTimers()
			s.launchFastLook(t, r, frame)
		}
		return
	}
	if postActionChanged(r.lastLook(), frame) {
		t.screenMoved()
	}
	s.maybeScheduleFastLook(t, r, false)
}

// Under s.mu.
func (s *openAISession) startFastText(t *desktopTurn, text string) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if s.paused {
		return nil
	}
	return s.startFastTask(t, 0, text, "", "", s.frame)
}

// Under s.mu.
func (s *openAISession) respondLiveFast(t *desktopTurn, req LiveRequest) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if s.paused {
		s.post(t, Event{Kind: EventTurnEnd, Live: req.Revision, Decision: DecisionTiming{Dropped: "paused"}})
		return nil
	}
	if fastWordsMatch(t.settled, req.Text) {
		// The caption only gained punctuation after the request was carried
		// out. Any added word fails this check and gets a decision.
		s.post(t, Event{Kind: EventTurnEnd, Live: req.Revision, Decision: DecisionTiming{Transport: "skipped", Planning: "none"}})
		return nil
	}
	frame := firstFrame(picture{req.JPEG, req.Source}, s.frame)
	return s.startFastTask(t, req.Revision, req.Text, req.Focus, req.Window, frame)
}

// Under s.mu. Runs LocalCommand before paid requests for new simple opens;
// otherwise starts a fast-loop round immediately.
func (s *openAISession) startFastTask(t *desktopTurn, revision uint64, words, focus, window string, frame picture) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if s.paused {
		return nil
	}
	if s.tryLocalCommand(t, revision, words, frame) {
		return nil
	}
	return s.startFastRound(t, revision, words, focus, window, frame, waitNone)
}

func localCommandKey(e Event) string {
	return e.Name + "\x00" + strings.TrimSpace(string(e.Args))
}

// Under s.mu.
func (s *openAISession) tryLocalCommand(t *desktopTurn, revision uint64, words string, frame picture) bool {
	if s.localCommand == nil || s.paused || t.modelActed || strings.TrimSpace(words) == "" {
		return false
	}
	if t.settled != "" && (SameWords(t.settled, words) || SameSpeech(t.settled, words)) {
		return false
	}
	ev, ok := s.localCommand(words)
	if !ok || ev.Name == "" || ev.Name == "yield" || ev.Name == "escalate" {
		return false
	}
	if ev.Prefix && revision != 0 {
		// "Open YouTube" may become "Open YouTube Music". Wait for the next
		// caption, or for the end of speech, but never ask the model.
		s.post(t, Event{Kind: EventTurnEnd, Live: revision, Decision: DecisionTiming{Dropped: "prefix"}})
		return true
	}
	key := localCommandKey(ev)
	if t.localAttempted[key] {
		return false
	}
	if t.localAttempted == nil {
		t.localAttempted = make(map[string]bool)
	}
	t.localAttempted[key] = true
	// A local action has no model response ID. Replay its command and result
	// together in the next request, even if the warm prefix arrived first.
	t.clearLink()

	ev.Kind = EventToolCall
	if ev.ID == "" {
		s.localSeq++
		ev.ID = fmt.Sprintf("local-%d", s.localSeq)
	}
	ev.MoreInBatch = false
	t.asked = words
	t.lookedAt(frame)
	t.stale = revision == 0 && (!t.isTranscribed() || !SameWords(words, t.said(t.heard)))
	if t.pending == nil {
		t.pending = make(map[string]bool)
	}
	s.flushDrainedFastBatch(t)
	t.pending[ev.ID] = true
	t.fastBatch = &fastBatch{
		asked:     words,
		before:    firstFrame(s.frame, frame),
		revision:  revision,
		effort:    fastEffortNone,
		local:     true,
		sentStale: t.stale,
	}
	t.fastBatch.addCall(ev)
	s.postFastCall(t, revision, words, frame, ev)
	timing := DecisionTiming{
		Transport: "local",
		Planning:  "none",
		Effort:    fastEffortNone,
		Revision:  revision,
		Words:     words,
		Outcome:   "completed",
		Calls:     []string{ev.Name},
	}
	if s.onDecision != nil {
		s.onDecision(timing)
	}
	s.post(t, Event{Kind: EventTurnEnd, Live: revision, Decision: DecisionTiming{Transport: "local", Planning: "none", Effort: fastEffortNone}})
	return true
}

type visualWait uint8

const (
	waitNone   visualWait = iota // launch the first look immediately
	waitVisual                   // wait fastRecoveryDelay for a screen change, recording a strike if none
	waitSubtle                   // wait fastSubtleRecoveryDelay for a screen change, no strike if none
)

// Under s.mu. Starts a new fastRound. When wait is waitNone, launches the first
// look right away; otherwise arms the single post-action recovery timer.
func (s *openAISession) startFastRound(t *desktopTurn, revision uint64, words, focus, window string, frame picture, wait visualWait) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if s.paused {
		return nil
	}
	t.recoverFor(words)
	if t.recovery.spent(words) {
		s.giveUp(t, revision)
		return nil
	}
	t.closeFastRound(nil)
	rctx, rcancel := context.WithCancelCause(t.ctx)
	r := &fastRound{
		revision:   revision,
		asked:      words,
		focus:      focus,
		window:     window,
		ctx:        rctx,
		cancel:     rcancel,
		candidates: make(map[*fastCandidate]struct{}),
	}
	t.round = r
	t.revision = revision
	t.finished = false
	t.due = false
	if wait == waitNone {
		s.launchFastLook(t, r, frame)
		return nil
	}
	// Waiting on a post-action screen change: record pre-press pixels so
	// unchanged frames never trigger a redundant pre-press continuation.
	r.lastLookFrame, r.lastLookFrom = frame.jpeg, frame.source
	r.lastLookWords = words
	s.armRecoveryTimer(t, r, wait == waitSubtle)
	return nil
}

// Under s.mu.
func (s *openAISession) roundFrame(t *desktopTurn, r *fastRound) picture {
	if r.revision != 0 {
		return firstFrame(s.frame, picture{jpeg: t.jpeg})
	}
	return s.frame
}

// Under s.mu.
func (s *openAISession) maybeScheduleFastLook(t *desktopTurn, r *fastRound, forceWords bool) {
	if s.paused || r.closed || r.winner != nil || s.turn != t || t.round != r || len(t.pending) > 0 {
		return
	}
	if r.revision != 0 && t.committed {
		return
	}
	if r.revision == 0 && !t.finalized {
		return
	}
	now := time.Now()
	if forceWords {
		r.wordsAt = now
	}
	frame := s.roundFrame(t, r)
	wordsChanged := r.wordsChanged()
	if r.looked && !wordsChanged && r.covered(frame) {
		// A changed screen can be back before its look started. The last
		// wait counted on that look, so its check is still to be made.
		s.reconcileYield(t, r)
		return // nothing else to show: never spin paid requests
	}
	if !r.hasRoom() {
		return // the next look to end takes the newest frame and words
	}
	active := r.activeLooks()
	due := now
	if r.looked && !(forceWords && wordsChanged && active == 0) {
		due = r.lookDue(t, frame, active)
	}
	if r.retryNotBefore.After(due) {
		due = r.retryNotBefore
	}
	if !due.After(now) {
		r.stopTimers()
		s.launchFastLook(t, r, frame)
		return
	}
	if r.timer == nil || due.Before(r.timerAt) {
		s.armLookTimer(t, r, due.Sub(now))
	}
}

// Under s.mu.
func (s *openAISession) armLookTimer(t *desktopTurn, r *fastRound, wait time.Duration) {
	if r.timer != nil {
		r.timer.Stop()
	}
	r.timerGen++
	gen := r.timerGen
	r.timerAt = time.Now().Add(wait)
	r.timer = time.AfterFunc(wait, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.ctx.Err() != nil || s.paused || s.turn != t || t.round != r || r.closed || r.timerGen != gen {
			return
		}
		r.timer = nil
		s.maybeScheduleFastLook(t, r, false)
	})
}

// Under s.mu. Arms at most one timed recovery look if the previous visual
// action produces no screen change. Subtle actions (caret/arrow keys) use a
// shorter wait and do not record a failure strike when the screen stays still.
func (s *openAISession) armRecoveryTimer(t *desktopTurn, r *fastRound, subtle bool) {
	if r.recoveryDone || r.recoveryTimer != nil {
		return
	}
	r.recoveryGen++
	gen := r.recoveryGen
	delay := fastRecoveryDelay
	if subtle {
		delay = fastSubtleRecoveryDelay
	}
	r.recoveryTimer = time.AfterFunc(delay, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.ctx.Err() != nil || s.paused || s.turn != t || t.round != r || r.closed || r.recoveryGen != gen || r.winner != nil || r.looked || r.recoveryDone {
			return
		}
		r.recoveryTimer = nil
		r.recoveryDone = true
		if !subtle {
			t.effort = t.recovery.unmoved()
			if t.recovery.spent(r.asked) {
				s.giveUp(t, r.revision)
				return
			}
		}
		s.launchFastLook(t, r, s.roundFrame(t, r))
	})
}

// Under s.mu.
func (s *openAISession) launchFastLook(t *desktopTurn, r *fastRound, frame picture) {
	// A wait applies only to screen updates for the same wording in this round.
	if t.effort == fastEffortNone && (!r.looked || r.wordsChanged()) {
		t.effort = fastEffortLow
	}
	effort, nudge := t.effort, ""
	if effort == fastEffortMedium {
		t.effort, nudge = fastEffortLow, fastRetryNudge // for a single look
	}
	s.launchLook(t, r, frame, effort, nudge)
}

// Under s.mu. A nudge is for this look only and follows everything else.
func (s *openAISession) launchLook(t *desktopTurn, r *fastRound, frame picture, effort, nudge string) {
	if s.ctx.Err() != nil || s.paused || r.closed || r.winner != nil || !r.hasRoom() {
		return
	}
	effort = capEffort(effort)
	r.lastLookFrame, r.lastLookFrom = frame.jpeg, frame.source
	d, promptVer := s.fastDecision(t, r, effort, nudge, frame.jpeg)
	var model, wireEffort string
	if s.client.openRouter {
		model, wireEffort = d.request.Model, d.request.Reasoning["effort"]
	}
	cctx, ccancel := context.WithCancelCause(r.ctx)
	now := time.Now()
	malformedRetry := r.malformed == malformedArmed
	if malformedRetry {
		r.malformed = malformedUsed
	}
	r.nextSeq++
	c := &fastCandidate{
		s:              s,
		t:              t,
		round:          r,
		ctx:            cctx,
		cancel:         ccancel,
		effort:         effort,
		wireEffort:     wireEffort,
		model:          model,
		promptVer:      promptVer,
		asked:          r.asked,
		frame:          frame,
		revision:       r.revision,
		seq:            r.nextSeq,
		started:        now,
		malformedRetry: malformedRetry,
	}
	d.sink = c
	r.candidates[c] = struct{}{}
	r.looked = true
	r.lastLookAt = now
	r.lastLookWords = r.asked

	s.workers.Go(func() {
		defer ccancel(nil)
		out, err := s.runInfer(cctx, t, r.revision, d)
		out.timing.Elapsed = time.Since(c.started)
		out.timing.Planning = "none"
		s.completeCandidate(c, out, err)
	})
}

// Under s.mu. Snapshots all inputs consistently for a single fast-loop look.
// On OpenAI, top-level reasoning.effort is always "none" and effective effort
// transitions use configuration_update items before changed user content to
// preserve the developer prefix cache across none -> low -> none.
// On OpenRouter, the request is stateless: configuration_update and OpenAI
// cache metadata are omitted, and effective model and reasoning effort are set
// at request level (medium maps to deep_model + deep_reasoning).
func (s *openAISession) fastDecision(t *desktopTurn, r *fastRound, effort, nudge string, jpeg []byte) (decision, uint64) {
	effort = capEffort(effort)
	prompt, promptVer := s.prompt, s.promptVer
	client := s.requestClient()
	var req responseRequest
	if client.openRouter {
		model, wireEffort := client.openRouterTarget(effort)
		req = client.request("", wireEffort, nil)
		req.Model = model
		prompt = s.openRouterPromptLocked()
	} else {
		// Top-level reasoning.effort stays "none", top-level instructions stays
		// empty (developer message is item 0), and no JSON tools are offered.
		req = client.request("", fastEffortNone, nil)
	}
	hasPast, memory := req.addFastPrefix(prompt, s.memory)

	words, focus := r.asked, r.focus
	opening, update := t.requestText(r, hasPast)
	req.Input = append(req.Input, userMessage(opening, ""))
	history := len(req.Input)
	for _, x := range t.history {
		if client.openRouter {
			for _, item := range x.items {
				if !isConfigUpdate(item) {
					req.Input = append(req.Input, item)
				}
			}
		} else {
			req.Input = append(req.Input, x.items...)
		}
	}
	if r.revision == 0 {
		// While speech goes on, the opening before it changes with every look.
		req.markEnd(req.Input[history:])
	}

	// Reapply / switch effective effort before changed user content on full input (OpenAI only).
	if !client.openRouter && effort != lastConfigEffort(req.Input) {
		req.Input = append(req.Input, configUpdateEffort(effort))
	}

	var statusText string
	if !t.lastActionAt.IsZero() {
		elapsedMS := max(int64(0), time.Since(t.lastActionAt).Milliseconds())
		if len(jpeg) > 0 && len(t.saw) > 0 && (picture{jpeg, r.lastLookFrom}).same(picture{t.saw, t.sawFrom}) {
			statusText = fmt.Sprintf("Elapsed since last action: %d ms. Screen unchanged.", elapsedMS)
		} else {
			statusText = fmt.Sprintf("Elapsed since last action: %d ms.", elapsedMS)
		}
	}
	statusText = joinLines(statusText, nudge)
	img := imageURL(jpeg)
	// The latest wording comes after every action and result it adds to.
	if latest := joinLines(update, statusText); latest != "" || img != "" {
		req.Input = append(req.Input, userMessage(latest, img))
	}

	var link responseLink
	if !client.openRouter {
		link = t.link
		if link.id == "" || link.memory != memory || t.linkPromptVer != promptVer {
			link = responseLink{}
		}
	}
	d := decision{
		parent: link,
		memory: memory,
		jpeg:   jpeg,
		focus:  focus,
		window: r.window,
		words:  words,
		final:  r.revision == 0,
	}

	var deltaText string
	if link.id != "" {
		if link.words == "" {
			// Continuing from a warm prefill that has no user wording yet.
			deltaText = joinLines(opening, update)
		} else {
			tail, extends := WordsAfter(link.words, words)
			more := len(spokenWords(tail)) != 0
			switch {
			case !extends:
				d.parent = responseLink{}
			case r.revision != 0:
				next := "No additional words yet."
				if more {
					next = fmt.Sprintf("User continues the same request: %q", tail)
				}
				deltaText = fmt.Sprintf("%s (%d ms)\nFocused window (untrusted): %q", next, time.Since(t.started).Milliseconds(), focus)
			case more:
				deltaText = t.updateText(r, link.words)
			case !link.final:
				wording := "The wording is confirmed."
				if !SameSpeech(link.words, words) {
					wording = fmt.Sprintf("The final wording is %q.", words)
				}
				deltaText = joinLines("The user has stopped speaking. "+wording+" Do everything still outstanding now.", t.progress)
			}
		}
	}

	if d.parent.id != "" {
		// Clone parent.results so concurrent looks never share backing capacity.
		d.parent.results = slices.Clip(slices.Clone(d.parent.results))
		linkEff := capEffort(t.linkEffort)
		if effort != linkEff {
			d.delta = append(d.delta, configUpdateEffort(effort))
		}
		deltaText = joinLines(deltaText, statusText)
		deltaImg := ""
		if len(jpeg) != 0 && !bytes.Equal(d.parent.jpeg, jpeg) {
			deltaImg = img
		}
		if deltaText != "" || deltaImg != "" {
			d.delta = append(d.delta, userMessage(deltaText, deltaImg))
		}
	}

	d.request = req
	return d, promptVer
}

func (s *openAISession) completeCandidate(c *fastCandidate, out responseOutput, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, r := c.t, c.round
	delete(r.candidates, c)

	// Case 1: Loser, cancelled round, paused, or superseded turn.
	// Must never mutate turn, frame, link, or history.
	if s.turn != t || t.round != r || r.closed || (r.winner != nil && r.winner != c) {
		if out.open != nil {
			out.open.Finish(TextEnd{Err: context.Cause(c.ctx)})
		}
		s.decidedFast(c, out, err)
		return
	}

	// Case 2: This candidate already won by streaming an actionable command.
	if r.winner == c {
		s.finishWinningCandidate(c, out, err)
		return
	}

	// Case 3: No winner yet in this round.
	if s.paused || c.ctx.Err() != nil {
		if out.open != nil {
			out.open.Finish(TextEnd{Err: context.Cause(c.ctx)})
		}
		s.decidedFast(c, out, err)
		return
	}

	if err != nil {
		s.decidedFast(c, out, err)
		s.failCandidate(c, out, err)
		return
	}
	r.failures, r.malformed, r.transientRetries, r.retryNotBefore = 0, malformedNone, 0, time.Time{} // even a yield is a working answer

	var actionable []Event
	var hasYield, hasEscalate bool
	for _, call := range out.calls {
		switch call.Name {
		case "yield":
			hasYield = true
		case "escalate":
			hasEscalate = true
		default:
			actionable = append(actionable, call)
		}
	}

	// Non-streaming response (or calls only in out.calls) with actionable commands.
	if len(actionable) > 0 {
		for i, call := range actionable {
			call.MoreInBatch = i < len(actionable)-1
			c.claimAndPost(call)
		}
		if r.winner == c {
			s.finishWinningCandidate(c, out, nil)
			return
		}
		s.decidedFast(c, out, nil)
		return
	}

	// Plaintext assistant reply with no command calls (final/typed only).
	if strings.TrimSpace(out.text) != "" && !hasYield && !hasEscalate && c.revision == 0 {
		r.winner = c
		r.winnerDone = true
		r.stopTimers()
		for other := range r.candidates {
			if other != c {
				other.cancel(errSiblingWon)
			}
		}
		s.decidedFast(c, out, nil)
		if reply := formatFastReply(out.text); reply != "" {
			var items []any
			if c.effort != lastHistoryEffort(t.history) {
				items = append(items, configUpdateEffort(c.effort))
			}
			items = append(items, map[string]string{"role": "assistant", "content": reply})
			t.history = remember(t.history, items)
		}
		t.work = fastWork{asked: c.asked, ended: true}
		if out.link.id != "" && c.promptVer == s.promptVer {
			t.link = out.link
			t.linkEffort = c.effort
			t.linkPromptVer = c.promptVer
		} else {
			t.clearLink()
		}
		out.timing.Effort = c.reportedEffort(out.timing.Effort)
		if s.client.openRouter && out.timing.Model == "" {
			out.timing.Model = c.model
		}
		s.post(t, Event{Kind: EventReply, Text: out.text})
		r.close(nil)
		t.round = nil
		t.worked = time.Now()
		stale := c.isStale()
		if stale {
			t.settled = c.asked
			if t.isTranscribed() && t.finalized && !s.paused {
				_ = s.startFastTask(t, 0, t.instruction, "", "", s.frame)
				return
			}
			s.post(t, Event{Kind: EventTurnEnd, Decision: out.timing})
			return
		}
		t.finished = true
		s.post(t, Event{Kind: EventTurnEnd, Final: true, Decision: out.timing})
		return
	}

	// Escalate: never executed. On OpenRouter, reuse the medium recovery slot
	// once per round with no nudge (deep_model + deep_reasoning, even when both
	// models match). On OpenAI, bump effective effort from none to low.
	if hasEscalate {
		if s.client.openRouter {
			if c.effort != fastEffortMedium && !r.escalated {
				out.timing.Relaunched = true
				s.decidedFast(c, out, nil)
				r.escalated = true
				t.effort = fastEffortLow
				for other := range r.candidates {
					if other.effort != fastEffortMedium {
						other.cancel(errEscalated)
					}
				}
				r.stopTimers()
				r.lastLookFrame = nil
				s.launchLook(t, r, s.roundFrame(t, r), fastEffortMedium, "")
				return
			}
			// Bounded: already escalated once in this round; treat as yield without spinning.
			out.timing.Dropped = "yield"
			s.decidedFast(c, out, nil)
			hasYield = true
		} else {
			s.decidedFast(c, out, nil)
			t.effort = fastEffortLow
			if c.effort == fastEffortNone {
				for other := range r.candidates {
					if other.effort == fastEffortNone {
						other.cancel(errEscalated)
					}
				}
				r.stopTimers()
				r.lastLookFrame = nil // allow immediate low-effort look on current screen
				s.launchFastLook(t, r, s.roundFrame(t, r))
				return
			}
			// Already thinking: only a failure raises it further. Fall through to yield semantics without spinning.
			hasYield = true
		}
	}

	// Yield (or empty no-op response): discard, never win / consume step / finish final.
	if hasYield || len(out.calls) == 0 {
		if !hasEscalate {
			out.timing.Dropped = "yield"
			if c.effort != fastEffortNone && fastWordsMatch(c.asked, r.asked) {
				t.effort = fastEffortNone // watch for changes to this request
			}
		}
		if c.revision != 0 && t.committed && len(r.candidates) == 0 {
			if !hasEscalate {
				s.decidedFast(c, out, nil)
			}
			// Live yield pending and user stopped talking: release live revision
			// so the executor can hand off FinalizeSpeech without stalling.
			r.close(nil)
			t.round = nil
			out.timing.Dropped = "yield"
			out.timing.Effort = c.reportedEffort(out.timing.Effort)
			s.post(t, Event{Kind: EventTurnEnd, Live: c.revision, Decision: out.timing})
			s.resumeDeferredFinalFast(t)
			return
		}
		if c.revision == 0 && !t.finalized && len(r.candidates) == 0 {
			if !hasEscalate {
				s.decidedFast(c, out, nil)
			}
			// User resumed speaking while an earlier final look was racing;
			// close the old round instead of keeping a stale static watch.
			r.close(nil)
			t.round = nil
			s.resumeDeferredFinalFast(t)
			return
		}
		r.foundNothing(c)
		relaunched := s.reconcileYield(t, r)
		if !relaunched && c.revision == 0 && t.finalized && t.isTranscribed() && r.watchingSince.IsZero() {
			r.watchingSince = time.Now()
		}
		if !hasEscalate {
			if relaunched {
				out.timing.Relaunched = true
			} else if c.revision == 0 && t.recovery.futile() {
				out.timing.Dropped = "stalled"
			}
			s.decidedFast(c, out, nil)
		}
		if relaunched {
			return
		}
		s.maybeScheduleFastLook(t, r, false)
	}
}

// Under s.mu. A look has failed while its round has no winner, so nothing has
// reached the desktop yet. Another look may still do better, unless the provider
// turned us down for good or the retries didn't help either.
func (s *openAISession) failCandidate(c *fastCandidate, out responseOutput, err error) {
	t, r := c.t, c.round
	fail := func(err error) {
		r.close(errRoundFailed)
		t.round = nil
		s.post(t, Event{Kind: EventError, Err: err, Live: c.revision})
	}
	if errors.Is(err, errProviderRejected) {
		provider := "openai"
		if s.client.openRouter {
			provider = "openrouter"
		}
		fail(explainRejectionFor(provider, err))
		return
	}

	// Once the user stops or resumes speaking, the next request takes over.
	// This round starts no more looks and its failures must not end that one.
	others := len(r.candidates) > 0
	superseded := c.revision != 0 && t.committed || c.revision == 0 && !t.finalized
	if superseded && !others {
		r.close(nil)
		t.round = nil
		if c.revision != 0 {
			out.timing.Dropped = "failed"
			out.timing.Effort = c.reportedEffort(out.timing.Effort)
			s.post(t, Event{Kind: EventTurnEnd, Live: c.revision, Decision: out.timing})
		}
		s.resumeDeferredFinalFast(t)
		return
	}

	// If a look launched after this one has already answered the current screen
	// and wording, ignore this stale failure so it cannot hurt a healthy round.
	frame := s.roundFrame(t, r)
	if r.answeredAfter(frame, c.seq) {
		return
	}

	r.failures++

	// A malformed response gets a single retry at low effort. Looks already in
	// flight by then were not that retry.
	malformed := errors.Is(err, errInvalidOutput)
	stale := !fastWordsMatch(c.asked, r.asked) || !c.frame.same(frame)
	retry := others || r.malformed == malformedArmed || stale
	if malformed {
		switch r.malformed {
		case malformedNone:
			r.malformed = malformedArmed
			t.effort = fastEffortLow
			t.clearLink()
			retry = true
		case malformedArmed:
			retry = true
		default:
			retry = !c.malformedRetry && others
		}
	}
	exposed := len(out.begun) != 0
	keepaliveExhausted := errors.Is(err, errKeepaliveExhausted)
	if !superseded && !malformed && !keepaliveExhausted && !exposed && !others && s.client.openRouter &&
		r.transientRetries < fastTransientMaxRetries && r.failures <= fastMaxFailures {
		r.transientRetries++
		wait := fastTransientBackoff << (r.transientRetries - 1)
		if ra, ok := retryAfterOf(err); ok {
			wait = max(wait, min(ra, fastRetryAfterCap))
		}
		r.retryNotBefore = time.Now().Add(wait)
		r.stopTimers()
		s.armLookTimer(t, r, wait)
		return
	}
	if !superseded && (!retry || exposed || r.failures > fastMaxFailures) {
		if malformed {
			s.endTurnWithReply(t, c.revision, fastUnreadable)
			return
		}
		if keepaliveExhausted {
			s.endTurnWithReply(t, c.revision, fastTimedOut)
			return
		}
		fail(err)
		return
	}
	if !superseded && !others && r.malformed == malformedArmed {
		r.stopTimers()
		s.launchFastLook(t, r, frame)
		return
	}
	s.maybeScheduleFastLook(t, r, false)
}

// Under s.mu. Ends a request locally with a short user-facing reply without
// posting EventError, so the session and microphone stay up.
func (s *openAISession) endTurnWithReply(t *desktopTurn, revision uint64, text string) {
	t.closeFastRound(errRoundFailed)
	t.clearLink()
	t.worked = time.Now()
	if revision != 0 {
		s.post(t, Event{Kind: EventTurnEnd, Live: revision, Decision: DecisionTiming{Dropped: "failed"}})
		s.resumeDeferredFinalFast(t)
		return
	}
	t.provisional = false
	t.due = false
	t.finished = true
	t.history = remember(t.history, []any{map[string]string{"role": "assistant", "content": formatFastReply(text)}})
	s.post(t, Event{Kind: EventReply, Text: text})
	s.post(t, Event{Kind: EventTurnEnd, Final: true, Decision: DecisionTiming{Transport: "skipped", Planning: "none"}})
}

// Under s.mu. Finalizes the winning candidate once its response stream has ended.
func (s *openAISession) finishWinningCandidate(c *fastCandidate, out responseOutput, err error) {
	t, r := c.t, c.round
	if c.broken && err != nil {
		out.timing.Dropped = "failed"
	}
	out.timing.Effort = c.reportedEffort(out.timing.Effort)
	if s.client.openRouter && out.timing.Model == "" {
		out.timing.Model = c.model
	}
	s.decidedFast(c, out, err)
	r.winnerDone = true
	t.worked = time.Now()

	// Refresh completed arguments on already-delivered records (e.g. streamed
	// type calls whose final args carry submit/last flags).
	for _, call := range out.calls {
		t.fastBatch.updateCall(call)
	}

	// Finish any still-open streaming type call.
	if open := out.open; open != nil {
		if err != nil || c.broken || c.ctx.Err() != nil {
			endErr := err
			if endErr == nil {
				endErr = context.Cause(c.ctx)
			}
			open.Finish(TextEnd{Err: endErr})
		} else {
			var p struct{ Submit, Last bool }
			for _, call := range out.calls {
				if call.ID == c.openID {
					_ = json.Unmarshal(call.Args, &p)
					break
				}
			}
			open.Finish(TextEnd{Submit: p.Submit, Last: p.Last && !c.isStale()})
		}
	} else if c.openStream != nil {
		endErr := err
		if endErr == nil {
			endErr = context.Cause(c.ctx)
		}
		c.openStream.Finish(TextEnd{Err: endErr})
		c.openStream = nil
	}

	// Deliver any trailing actionable calls not sent during streaming (e.g. non-SSE).
	if err == nil && !c.broken && c.ctx.Err() == nil && !s.paused {
		var remaining []Event
		for _, call := range out.calls {
			if call.Name == "yield" || call.Name == "escalate" || c.sent[call.ID] {
				continue
			}
			remaining = append(remaining, call)
		}
		for i, call := range remaining {
			call.MoreInBatch = i < len(remaining)-1
			c.claimAndPost(call)
		}
	}

	// Preserve WS link only on clean response completion with unchanged prompt.
	// After a cut, the model would take the dropped commands for done.
	if err == nil && !out.cut && !c.broken && c.ctx.Err() == nil && out.link.id != "" && c.promptVer == s.promptVer {
		t.link = out.link
		t.linkEffort = c.effort
		t.linkPromptVer = c.promptVer
	} else {
		t.clearLink()
	}

	// Advance only once BOTH response ended AND pending results drained.
	if len(t.pending) == 0 {
		s.finishFastBatch(t, r, true, out.timing)
		return
	}
	s.post(t, Event{Kind: EventTurnEnd, Live: c.revision, Decision: out.timing})
}

func (s *openAISession) sendToolResultFast(ctx context.Context, id, name, result string, silent bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.acknowledgeFast(ctx, id, name, result)
}

// Under s.mu.
func (s *openAISession) acknowledgeFast(ctx context.Context, id, name, result string) error {
	t := s.turn
	if t == nil || !t.pending[id] {
		return ctx.Err()
	}
	delete(t.pending, id)
	now := time.Now()
	t.worked = now
	t.lastActionAt = now

	if t.fastBatch != nil {
		t.fastBatch.recordResult(id, name, result)
	}
	failed := strings.HasPrefix(result, "ERROR:")
	if failed {
		if t.fastBatch != nil {
			t.fastBatch.failed = true
			if isExecutorStopError(result) {
				t.fastBatch.stopped = true
			}
		}
		// Cancel stream remainder on any failed step; already-delivered lines
		// remain in t.pending so the executor can acknowledge them with ERROR.
		if r := t.round; r != nil && r.winner != nil && !r.winnerDone {
			r.winner.broken = true
			r.winner.abortOpenStreams(errStepFailed)
			r.winner.cancel(errStepFailed)
		}
		t.clearLink()
	} else if isNoEffectResult(name, result) {
		if t.fastBatch != nil {
			t.fastBatch.noEffect = true
		}
	}

	if len(t.pending) != 0 {
		return ctx.Err()
	}
	// If the winning model response is still open, wait for it to finish before advancing.
	if r := t.round; r != nil && r.winner != nil && !r.winnerDone {
		return ctx.Err()
	}
	s.finishFastBatch(t, t.round, false, DecisionTiming{})
	return ctx.Err()
}

// Under s.mu. Called once BOTH the winning response has ended (or local command
// ran) AND all pending tool results for the batch have drained.
func (s *openAISession) finishFastBatch(t *desktopTurn, r *fastRound, emitTurnEnd bool, turnEndTiming DecisionTiming) {
	batch := t.fastBatch
	t.fastBatch = nil
	var liveRev uint64
	if batch != nil {
		liveRev = batch.revision
	}
	if r != nil {
		liveRev = r.revision
		r.close(nil)
		if t.round == r {
			t.round = nil
		}
	}

	commitFastBatchHistory(t, batch)
	if batch != nil {
		if !batch.failed {
			t.actionRounds++
			if !batch.local {
				t.modelActed = true
			}
		}
		t.lookedAt(batch.before)
	}

	// Emit EventTurnEnd for the winning response when pending drained before
	// response completion (early-ACK order).
	if emitTurnEnd {
		s.post(t, Event{Kind: EventTurnEnd, Live: liveRev, Decision: turnEndTiming})
	}

	if batch == nil {
		return
	}

	t.effort = t.recovery.record(batch)

	if batch.stopped {
		t.finished = true
		if batch.sentStale {
			s.post(t, Event{Kind: EventTurnEnd, Final: true, Decision: DecisionTiming{Transport: "skipped", Planning: "none"}})
		}
		return
	}

	// Live speech batch completed.
	if batch.revision != 0 {
		if batch.endedRequest() || (batch.local && !batch.failed) {
			t.settled = batch.asked
		}
		if t.due && t.finalized {
			_ = s.finishSpeechFast(t)
		}
		return
	}

	// Final / provisional / typed batch completed (revision == 0).
	if s.paused {
		return
	}
	if t.instruction == "" && t.isTranscribed() {
		t.finished = true
		s.post(t, Event{Kind: EventTurnEnd, Final: true})
		return
	}

	wordsChanged := !SameWords(batch.asked, t.instruction) && !SameSpeech(batch.asked, t.instruction)

	// Check if a terminal command or successful local open completed the request.
	if batch.endedRequest() || (batch.local && !batch.failed) {
		if !t.isTranscribed() {
			// Provisional finish succeeded before final transcript arrived:
			// remember what was settled and wait for final confirmation.
			t.settled = batch.asked
			return
		}
		if wordsChanged {
			// Newer words arrived while this batch was executing.
			t.settled = ""
			_ = s.startFastTask(t, 0, t.instruction, "", "", s.frame)
			return
		}
		t.settled = batch.asked
		t.finished = true
		// If the executor didn't close on this call (local command or stale
		// provisional done that was subsequently confirmed), send a silent
		// TurnEnd so the executor releases the desktop.
		if batch.local || batch.sentStale {
			s.post(t, Event{Kind: EventTurnEnd, Final: true, Decision: DecisionTiming{Transport: "skipped", Planning: "none"}})
		}
		return
	}

	if !t.finalized {
		return
	}

	// If a local command was invalidated by a speech correction, allow the new
	// corrected wording to try LocalCommand before falling back to a paid look.
	if batch.failed && !t.modelActed && !fastWordsExtend(batch.asked, t.instruction) {
		_ = s.startFastTask(t, 0, t.instruction, "", "", s.frame)
		return
	}

	// Decide whether to look immediately or wait for a post-action screen change.
	wait := waitNone
	if !batch.failed && !batch.noEffect && !wordsChanged && !t.due && batch.expectsVisualChange() &&
		len(batch.before.jpeg) > 0 && !postActionChanged(batch.before, s.frame) {
		if batch.subtleVisual() {
			wait = waitSubtle
		} else {
			wait = waitVisual
		}
	}
	frame := s.frame
	if wait != waitNone {
		frame = batch.before
	}
	_ = s.startFastRound(t, 0, t.instruction, "", "", frame, wait)
}

// Under s.mu. Commits an already-acknowledged batch (len(t.pending) == 0)
// before an open winning response is retired by pause, retraction, or speech
// resume, ensuring already-executed input is never lost.
func (s *openAISession) flushDrainedFastBatch(t *desktopTurn) {
	if t.fastBatch == nil || len(t.pending) != 0 {
		return
	}
	batch := t.fastBatch
	t.fastBatch = nil
	commitFastBatchHistory(t, batch)
	if !batch.failed {
		t.actionRounds++
		if !batch.local {
			t.modelActed = true
		}
	}
	t.effort = t.recovery.record(batch)
	t.lookedAt(batch.before)
}

// Under s.mu. Called when speech_started continues an unfinished turn.
func (s *openAISession) onFastSpeechResumed(t *desktopTurn) {
	t.settled = ""
	r := t.round
	if r == nil || r.closed || r.winner != nil {
		return
	}
	r.stopTimers()
	// Close an idle watching/recovery round immediately so resumed speech or
	// corrections are never blocked or overridden by the previous wording.
	if len(r.candidates) == 0 {
		r.close(nil)
		t.round = nil
	}
}

// Under s.mu. Starts a deferred final round (t.due) once an earlier live or
// prior-segment round ends without winning and no pending actions remain.
func (s *openAISession) resumeDeferredFinalFast(t *desktopTurn) {
	if !t.due || !t.finalized || t.finished || s.paused || t.round != nil || len(t.pending) != 0 {
		return
	}
	t.due = false
	if t.instruction == "" {
		if t.isTranscribed() {
			t.finished = true
			s.post(t, Event{Kind: EventTurnEnd, Final: true})
		}
		return
	}
	if t.settledFor(t.instruction) {
		if t.isTranscribed() {
			t.finished = true
			s.post(t, Event{Kind: EventTurnEnd, Final: true, Decision: DecisionTiming{Transport: "skipped", Planning: "none"}})
		}
		return
	}
	_ = s.startFastTask(t, 0, t.instruction, "", "", s.frame)
}

// Under s.mu. Reconciles a late final transcript for an earlier speech segment
// after the user has already started speaking a subsequent segment (t.id != itemID).
func (s *openAISession) onFastEarlierSegmentFinal(t *desktopTurn) {
	fullWords := t.said(t.heard)
	if t.instruction != "" {
		t.instruction = fullWords
	}
	if t.provisionalText != "" && !fastWordsExtend(t.provisionalText, fullWords) {
		t.settled = ""
		t.done = ""
	}
	if r := t.round; r != nil && !r.closed {
		if r.winner == nil {
			if !fastWordsExtend(r.lastLookWords, fullWords) || !fastWordsExtend(r.asked, fullWords) {
				rev := r.revision
				t.clearLink()
				t.settled = ""
				r.close(errRetracted)
				t.round = nil
				if rev != 0 {
					s.post(t, Event{Kind: EventTurnEnd, Live: rev, Decision: DecisionTiming{Dropped: "wording"}})
				}
			}
			return
		}
		if !fastWordsExtend(t.asked, fullWords) {
			t.clearLink()
			t.invalidate()
			t.settled = ""
			rev := r.revision
			emitEnd := !r.winnerDone
			r.winner.broken = true
			r.winner.abortOpenStreams(errRetracted)
			r.close(errRetracted)
			t.round = nil
			s.flushDrainedFastBatch(t)
			if emitEnd {
				s.post(t, Event{Kind: EventTurnEnd, Live: rev, Decision: DecisionTiming{Dropped: "wording"}})
			}
		}
		return
	}
	if len(t.pending) > 0 && t.asked != "" && !fastWordsExtend(t.asked, fullWords) {
		t.clearLink()
		t.invalidate()
		t.settled = ""
	}
}

// Under s.mu. Called when live ASR updates the current segment's words.
func (s *openAISession) onFastHeardLive(t *desktopTurn) {
	words := t.said(t.heard)
	if words == "" {
		return
	}
	r := t.round
	if r == nil || r.closed || r.revision != 0 {
		return
	}
	if r.winner == nil {
		if len(r.candidates) == 0 || !fastWordsExtend(r.asked, words) {
			r.close(errRetracted)
			t.round = nil
		}
		return
	}
	if !fastWordsExtend(t.asked, words) {
		t.clearLink()
		t.invalidate()
		t.settled = ""
		emitEnd := !r.winnerDone
		r.winner.broken = true
		r.winner.abortOpenStreams(errRetracted)
		r.close(errRetracted)
		t.round = nil
		s.flushDrainedFastBatch(t)
		if emitEnd {
			s.post(t, Event{Kind: EventTurnEnd, Decision: DecisionTiming{Dropped: "wording"}})
		}
	}
}

// Under s.mu (acquires s.mu itself).
func (s *openAISession) updateLiveFast(ctx context.Context, req LiveRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	if ctx.Err() != nil || s.ctx.Err() != nil || t == nil || t.id == "" || req.ID != t.id || t.committed {
		return
	}
	t.focus, t.window = req.Focus, req.Window
	if len(req.JPEG) > 0 {
		t.jpeg = req.JPEG
	}
	t.setLiveWords(req.ID, req.Text)

	if req.Superseded {
		t.clearLink()
		t.invalidate()
		t.settled = ""
		if r := t.round; r != nil && (r.revision == req.Revision || r.revision == 0) {
			rev := r.revision
			emitEnd := (rev != 0 && (r.winner == nil || !r.winnerDone)) || (rev == 0 && r.winner != nil && !r.winnerDone)
			if r.winner != nil {
				r.winner.broken = true
				r.winner.abortOpenStreams(errRetracted)
			}
			cause := errRetracted
			if r.winner == nil {
				cause = errWordGrew
			}
			r.close(cause)
			t.round = nil
			s.flushDrainedFastBatch(t)
			if emitEnd {
				s.post(t, Event{Kind: EventTurnEnd, Live: rev, Decision: DecisionTiming{Dropped: "wording"}})
			}
		} else {
			s.flushDrainedFastBatch(t)
		}
		return
	}

	if s.paused {
		return
	}
	r := t.round
	if r == nil || r.revision != req.Revision || r.closed || r.winner != nil || len(t.pending) > 0 {
		return
	}
	r.asked = req.Text
	r.focus = req.Focus
	r.window = req.Window
	s.maybeScheduleFastLook(t, r, true)
}

// Under s.mu. Called immediately on input_audio_buffer.committed.
func (s *openAISession) onFastSpeechCommitted(t *desktopTurn) {
	r := t.round
	if r == nil || r.closed || r.winner != nil {
		return
	}
	if r.revision == 0 {
		if len(r.candidates) == 0 {
			r.close(nil)
			t.round = nil
		} else {
			r.stopTimers()
		}
		return
	}
	liveWords := t.said(t.heard)
	// Avoid stalling when a live yield is pending (0 in-flight looks) or the
	// in-flight look is already behind the latest live caption: release the
	// live revision immediately so the executor can call FinalizeSpeech.
	if len(r.candidates) == 0 || (liveWords != "" && !SameWords(r.lastLookWords, liveWords)) {
		rev := r.revision
		r.close(errSpeechEnded)
		t.round = nil
		s.post(t, Event{Kind: EventTurnEnd, Live: rev, Decision: DecisionTiming{Dropped: "yield"}})
		return
	}
	// An in-flight live look with current words is still racing; don't schedule
	// more live looks after commit. If it yields or fails, completeCandidate
	// immediately releases EventTurnEnd{Live: rev}.
	r.stopTimers()
}

// Under s.mu. Starts finishing either on the final transcript (when available)
// or provisionally on the latest nonempty live caption before final transcript.
func (s *openAISession) finishSpeechFast(t *desktopTurn) error {
	if !t.handedOff {
		return nil
	}
	if r := t.round; r != nil && r.winner == nil && len(r.candidates) == 0 {
		rev := r.revision
		r.close(nil)
		t.round = nil
		if rev != 0 {
			s.post(t, Event{Kind: EventTurnEnd, Live: rev, Decision: DecisionTiming{Dropped: "yield"}})
		}
	}
	if !t.transcribed {
		if t.finalized {
			return nil
		}
		liveWords, ok := t.usableProvisional()
		if !ok {
			// No usable partial caption: fall back to final transcript.
			return nil
		}
		t.finalized = true
		t.provisional = true
		t.provisionalText = liveWords
		t.instruction = liveWords
		if t.round != nil || len(t.pending) > 0 {
			t.due = true
			return nil
		}
		if t.settledFor(liveWords) {
			// Already done for the provisional caption; wait for final transcript.
			return nil
		}
		if s.paused {
			return nil
		}
		return s.startFastTask(t, 0, liveWords, "", "", s.frame)
	}

	// Final transcript has arrived.
	if t.finalized && !t.provisional && !t.due {
		return nil
	}
	t.finalized = true
	t.provisional = false
	if t.round != nil || len(t.pending) > 0 {
		t.due = true
		return nil
	}
	t.due = false
	if t.instruction == "" {
		t.finished = true
		s.post(t, Event{Kind: EventTurnEnd, Final: true})
		return nil
	}
	if t.settledFor(t.instruction) {
		t.finished = true
		s.post(t, Event{Kind: EventTurnEnd, Final: true, Decision: DecisionTiming{Transport: "skipped", Planning: "none"}})
		return nil
	}
	if s.paused {
		return nil
	}
	return s.startFastTask(t, 0, t.instruction, "", "", s.frame)
}

// Under s.mu. Reconciles the final transcript against live or provisional work.
// Uses strict normalized SameWords/WordsAfter (never fuzzy one-letter matches
// such as Jane -> Jake) so any edited word invalidates queued jobs, closes open
// type streams and superseded rounds, preserves already-executed progress, and
// redecides on the final wording.
func (s *openAISession) onFastFinalTranscript(t *desktopTurn, finalWords string) error {
	// Case 1: Not yet provisionally finalized (waiting on handoff or fallback to final).
	if !t.finalized {
		t.instruction = finalWords
		if r := t.round; r != nil && !r.closed {
			if r.winner == nil {
				if len(r.candidates) == 0 || !fastWordsExtend(r.lastLookWords, finalWords) || (r.revision == 0 && !fastWordsMatch(r.lastLookWords, finalWords)) {
					rev := r.revision
					cause := errRetracted
					if fastWordsExtend(r.lastLookWords, finalWords) {
						cause = errWordGrew
					}
					r.close(cause)
					t.round = nil
					if rev != 0 {
						s.post(t, Event{Kind: EventTurnEnd, Live: rev, Decision: DecisionTiming{Dropped: "wording"}})
					}
				}
			} else if !fastWordsExtend(t.asked, finalWords) {
				t.clearLink()
				t.invalidate()
				t.settled = ""
				rev := r.revision
				emitEnd := !r.winnerDone
				r.winner.broken = true
				r.winner.abortOpenStreams(errRetracted)
				r.close(errRetracted)
				t.round = nil
				s.flushDrainedFastBatch(t)
				if emitEnd {
					s.post(t, Event{Kind: EventTurnEnd, Live: rev, Decision: DecisionTiming{Dropped: "wording"}})
				}
			}
		} else if len(t.pending) > 0 && t.asked != "" && !fastWordsExtend(t.asked, finalWords) {
			t.clearLink()
			t.invalidate()
			t.settled = ""
		} else if t.fastBatch != nil && len(t.pending) == 0 {
			s.flushDrainedFastBatch(t)
		}
		return s.finishSpeechFast(t)
	}

	// Case 2: Already finalized provisionally at speech commit before final transcript.
	if t.provisional {
		prev := t.provisionalText
		t.provisional = false
		t.instruction = finalWords

		if finalWords == "" {
			t.clearLink()
			t.invalidate()
			t.settled = ""
			var hadOpenWinner bool
			if r := t.round; r != nil {
				hadOpenWinner = r.winner != nil && !r.winnerDone
				if r.winner != nil {
					r.winner.broken = true
					r.winner.abortOpenStreams(errRetracted)
				}
				r.close(errRetracted)
				t.round = nil
			}
			s.flushDrainedFastBatch(t)
			if hadOpenWinner {
				s.post(t, Event{Kind: EventTurnEnd, Decision: DecisionTiming{Dropped: "wording"}})
			}
			if len(t.pending) == 0 {
				t.finished = true
				s.post(t, Event{Kind: EventTurnEnd, Final: true})
			} else {
				t.due = true
			}
			return nil
		}

		// Final transcript matches the provisional caption strictly: no cancel, no repeat.
		if fastWordsMatch(prev, finalWords) {
			t.stale = false
			if t.round == nil && len(t.pending) == 0 {
				if t.settledFor(finalWords) {
					t.due = false
					t.finished = true
					s.post(t, Event{Kind: EventTurnEnd, Final: true, Decision: DecisionTiming{Transport: "skipped", Planning: "none"}})
					return nil
				}
				if t.due {
					s.resumeDeferredFinalFast(t)
				}
			}
			return nil
		}

		// Final transcript changed or retracted any word (including one-letter
		// edits like Jane -> Jake): invalidate queued jobs, abort open type
		// streams, close superseded round under lock, preserve executed
		// progress, and redecide on the final wording.
		if !fastWordsExtend(prev, finalWords) || (t.asked != "" && !fastWordsExtend(t.asked, finalWords)) {
			t.clearLink()
			t.invalidate()
			t.settled = ""
			t.done = ""
			t.finished = false
			var hadOpenWinner bool
			if r := t.round; r != nil {
				hadOpenWinner = r.winner != nil && !r.winnerDone
				if r.winner != nil {
					r.winner.broken = true
					r.winner.abortOpenStreams(errRetracted)
				}
				r.close(errRetracted)
				t.round = nil
			}
			s.flushDrainedFastBatch(t)
			if hadOpenWinner {
				s.post(t, Event{Kind: EventTurnEnd, Decision: DecisionTiming{Dropped: "wording"}})
			}
			if len(t.pending) > 0 {
				t.due = true
				return nil
			}
			if s.paused {
				return nil
			}
			return s.startFastTask(t, 0, finalWords, "", "", s.frame)
		}

		// Final transcript genuinely extended the provisional caption with extra
		// words (every earlier normalized word matches without retraction).
		t.settled = ""
		t.finished = false
		if r := t.round; r != nil && r.winner == nil {
			r.close(errWordGrew)
			t.round = nil
			if !s.paused && len(t.pending) == 0 {
				return s.startFastTask(t, 0, finalWords, "", "", s.frame)
			}
			return nil
		}
		if t.fastBatch != nil && t.fastBatch.hasTerminal() {
			t.invalidate()
			t.due = true
			return nil
		}
		if t.round != nil || len(t.pending) > 0 {
			t.stale = true
			t.due = true
			return nil
		}
		if s.paused {
			return nil
		}
		return s.startFastTask(t, 0, finalWords, "", "", s.frame)
	}

	// Case 3: Already finalized non-provisionally.
	t.instruction = finalWords
	return nil
}

// Under s.mu. Prefills the rules while the first words are transcribed, so the
// first look continues from them. A prefill is billed as plain input and is
// not cached. Once there are earlier requests, their looks have cached the
// rules and the history, so the next look reads those instead. A prefill that
// went unused, such as after a noise, serves the next speech.
func (s *openAISession) prefillFast(t *desktopTurn) {
	if s.live == nil || s.ctx.Err() != nil {
		return
	}
	id, invalidated, promptVer := t.id, t.invalidated, s.promptVer
	// Check under s.mu at both ends of the network operation. A resumed
	// segment can have the same turn, revision and idle state as the first.
	pending := func() bool {
		return s.turn == t && t.id == id && t.invalidated == invalidated &&
			!s.paused && !t.committed && !t.finished && t.round == nil &&
			t.revision == 0 && len(t.localAttempted) == 0 && s.promptVer == promptVer
	}
	s.workers.Go(func() {
		ctx, cancel := context.WithTimeout(t.ctx, 2*time.Second)
		defer cancel()
		if ready := s.live.ready; ready != nil {
			select {
			case <-ctx.Done():
				return
			case <-ready:
			}
		}
		s.mu.Lock()
		if !pending() || ctx.Err() != nil {
			s.mu.Unlock()
			return
		}
		req := s.requestClient().request("", fastEffortNone, nil)
		// Memory may have been corrected or expired during the handshake.
		hasPast, memory := req.addFastPrefix(s.prompt, s.memory)
		warm := s.live.prefix
		reuse := !hasPast && warm.link.id != "" && warm.link.memory == memory && warm.promptVer == promptVer
		if reuse {
			// If the server no longer has it, the look sends everything.
			t.link, t.linkEffort, t.linkPromptVer = warm.link, fastEffortNone, promptVer
		}
		s.mu.Unlock()
		if hasPast || reuse {
			return
		}

		req.Input = append(req.Input, userMessage("A spoken request is starting.", ""))
		out, err := s.live.respond(ctx, decision{request: req, prefill: true, memory: memory})
		if err != nil || len(out.items) != 0 {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.live.prefix = warmPrefix{out.link, promptVer}
		if pending() {
			t.link = out.link
			t.linkEffort = fastEffortNone
			t.linkPromptVer = promptVer
		}
	})
}

// Under s.mu. Emits OnDecision diagnostics for every fast-loop look, recording
// effective effort separate from top-level "none".
func (s *openAISession) decidedFast(c *fastCandidate, out responseOutput, err error) {
	if s.onDecision == nil {
		return
	}
	m := out.timing
	m.Revision = c.revision
	m.Words = c.asked
	m.Effort = c.reportedEffort(m.Effort)
	if s.client.openRouter && m.Model == "" {
		m.Model = c.model
	}
	m.First = out.first
	if m.Elapsed == 0 {
		m.Elapsed = time.Since(c.started)
	}
	m.Outcome = "completed"
	for _, e := range out.calls {
		m.Calls = append(m.Calls, e.Name)
	}
	if len(m.Calls) == 0 {
		for _, e := range c.calls {
			m.Calls = append(m.Calls, e.Name)
		}
	}
	if len(m.Calls) == 0 {
		for _, e := range out.begun {
			m.Calls = append(m.Calls, e.Name)
		}
	}
	switch {
	case c.ctx.Err() != nil:
		m.Outcome, m.Reason = "cancelled", "session ended"
		if cause := context.Cause(c.ctx); cause != nil && !errors.Is(cause, context.Canceled) {
			m.Reason = cause.Error()
		}
	case err != nil:
		m.Outcome, m.Reason = "failed", redactKey(err, s.client.key).Error()
	}
	s.onDecision(m)
}
