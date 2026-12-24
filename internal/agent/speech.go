package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/stream"
)

// One request spans the rolling transcript and the committed audio. The
// executor owns the action history. The model receives the actual calls and
// their results in its conversation, including actions that failed.
type desktopRequest struct {
	ctx                context.Context
	cancel             context.CancelFunc
	progress           []Action
	lastInstruction    string
	lastRevision       uint64
	doneWith           string // wording a live action completed, executor only
	failures           int
	speechStarted      atomic.Int64 // Unix nanoseconds, zero for typed requests
	handoffPending     atomic.Bool
	handoffFollow      bool          // dispatch only
	handoffText        string        // dispatch only
	moreSpeech         atomic.Bool   // extra words arrived since the active decision
	invalidLive        atomic.Uint64 // superseded through this revision
	heard              atomic.Uint64 // counts anything new the user said
	speechEnded        atomic.Int64  // Unix nanoseconds, zero while speaking
	changedSinceSpeech bool          // an action decided on the final words has run
	provisional        string        // wording of the last action decided before those
	provisionalBatch   *streamBatch  // and the response it came from
	interrupted        []Action      // presses of repeated keys that were cut short
	refused            *streamBatch  // last response that was told not to repeat something
	part               atomic.Uint64 // speech items so far, counting on after a pause
	completed          atomic.Uint64 // part+1 once the request is finished
	progressPart       uint64        // executor only
	speechID           atomic.Value  // latest speech item
	recoveryPending    bool          // give a missed target one recheck before accepting completion
	destination        Action        // last successful launch until a window or tab change
	expectedSite       string
	navigation         Action
	origin             *hypr.Window
	browserWindow      *hypr.Window
	browserTab         tabSelection
	paused             atomic.Bool   // paused while the user is moving the physical pointer
	pauseGen           atomic.Uint64 // incremented on every physical-pointer pause
	doneEmitted        atomic.Uint64 // part+1 once Event{Kind:"done"} has been emitted
	stopHold           stopHold      // pauses fast-loop pending work during a live stop caption
	waitSpent          atomic.Int64  // fast loop: nanoseconds already waited as asked
}

func newDesktopRequest(parent context.Context) *desktopRequest {
	ctx, cancel := context.WithCancel(parent)
	return &desktopRequest{ctx: ctx, cancel: cancel}
}

// Only dispatch mutates a speechTurn. There is one authorized revision
// at a time. Later words and pictures can inform work ahead of it.
type speechTurn struct {
	id, text, sent, committed  string // text and sent cover the whole request
	before                     string // its words from before the last pause
	revision                   uint64
	dirty, follow, unavailable bool
	ready                      <-chan time.Time // only back off if the provider explicitly reports busy
	frame                      *sentFrame
	updated                    *stream.LiveRequest
	updates                    chan stream.LiveRequest
	looks                      int // bounded screen-only retries after new words or a visual action
	stopActions                []context.CancelFunc
	called                     bool // the current revision has produced an action
	typing                     bool // and is writing text
	localSettled               bool // a local fast-loop shortcut settled the words so far
	stop                       bool // latest live caption is an exact stop phrase
}

// Interrupt preflight and any cancellable input already in progress. The
// result channel must remain alive to acknowledge the original tool IDs.
func (r *streamRun) invalidateSpeech() {
	r.request.invalidLive.Store(r.revision)
	for _, stop := range r.speech.stopActions {
		stop()
	}
	r.speech.stopActions = nil
}

func literalAction(a Action) bool {
	switch a.Op {
	case "type", "shell", "omarchy", "browser_type", "browser_eval":
		return true
	}
	return false
}

// corrected reports whether the newer words take back or change the ones
// being worked on. Words added after them never do.
func (t *speechTurn) corrected(text string) bool {
	if t.sent == "" {
		return false
	}
	if t.typing {
		// Text already being written can be edited afterwards. Only stop it
		// if the user takes the request back.
		return stream.RetractsExplicit(t.sent, text)
	}
	if t.called {
		return !stream.StillAsks(t.sent, text)
	}
	// A partial token can still change its meaning, e.g. F1 → F12 or
	// 15 → 150. Don't let a proposal for the shorter token through.
	_, same := stream.WordsAfter(t.sent, text)
	return !same || stream.Retracts(t.sent, text)
}

// correctedFinal reports whether a final transcript contradicts work started
// from provisional live words. Harmless formatting or minor transcriber
// disagreements are tolerated by StillAsks, while changed targets or
// retractions invalidate pending actions even after speech commit.
func (t *speechTurn) correctedFinal(text string) bool {
	if t.sent == "" || strings.TrimSpace(text) == "" {
		return false
	}
	if t.typing {
		return stream.RetractsExplicit(t.sent, text)
	}
	return !stream.StillAsks(t.sent, text)
}

func correctedInstruction(instruction, text string, typing bool) bool {
	if instruction == "" || strings.TrimSpace(text) == "" {
		return false
	}
	if typing {
		return stream.RetractsExplicit(instruction, text)
	}
	return !stream.StillAsks(instruction, text)
}

// resumeSpeech continues an unfinished request after a pause. The decision
// in flight and every queued or running action stay valid.
func (r *streamRun) resumeSpeech(e stream.Event) {
	d := r.request
	handoffFollow, handoffText := d.handoffFollow, d.handoffText
	d.handoffFollow, d.handoffText = false, ""
	d.part.Add(1)
	if !r.fastLoop() { // there, a start with no words is noise until captions say otherwise
		d.heard.Add(1)
	}
	d.handoffPending.Store(false)
	d.speechEnded.Store(0)
	r.restartSteps()
	old := r.speech
	r.beginSpeech(e.ID)
	t := r.speech
	if t == nil {
		return
	}
	t.before, t.text = e.Words, e.Words
	if old == nil {
		if e.NeedsHandoff {
			t.follow = handoffFollow
			t.dirty = t.text != "" && !IsStop(t.text) && !stream.SameWords(handoffText, t.text)
		}
		return
	}
	t.revision, t.sent, t.frame, t.updated, t.updates = old.revision, old.sent, old.frame, old.updated, old.updates
	t.follow, t.looks, t.stopActions, t.called, t.typing = old.follow, old.looks, old.stopActions, old.called, old.typing
	t.dirty = t.text != "" && !stream.SameWords(t.sent, t.text)
}

func (d *desktopRequest) finished() bool { return d.completed.Load() == d.part.Load()+1 }

// typedBefore lists the texts a streamed type call must not repeat. It
// follows the same rules as repeatedLive and alreadyPerformed, which need
// the complete text.
func (d *desktopRequest) typedBefore(j *streamJob) []string {
	var out []string
	if j.early {
		if n := len(d.progress); n > 0 && d.lastRevision != j.revision && d.progress[n-1].Op == "type" && !asksToRepeat(d.lastInstruction, j.instruction) {
			out = append(out, d.progress[n-1].Text)
		}
		return out
	}
	if d.changedSinceSpeech {
		return nil
	}
	for _, a := range slices.Backward(d.progress) {
		if a.Op == "type" && !d.mayRepeat(j, a) {
			out = append(out, a.Text)
		}
		if navigationAction(a) || switchesWindow(a) || switchesTab(a) || movesField(a) {
			break
		}
	}
	return out
}

// movesField reports whether a takes the cursor to another field, where typing
// the same text again is not a repeat: "type it, press Tab and put the same
// value into the next field".
func movesField(a Action) bool {
	return a.Op == "key" && strings.EqualFold(a.Keys[strings.LastIndexByte(a.Keys, '+')+1:], "tab")
}

func (r *streamRun) beginSpeech(id string) {
	if _, ok := r.Session.(stream.SpeechFinalizer); !ok {
		return
	}
	if state, ok := r.Session.(interface{ LiveTranscription() bool }); ok && !state.LiveTranscription() {
		return
	}
	_, live := r.Session.(stream.LiveResponder)
	r.speech = &speechTurn{id: id, unavailable: !live}
	r.request.speechID.Store(id)
}

func (t *speechTurn) partial(text string) {
	text = strings.TrimSpace(text)
	if text == "" || t.committed != "" {
		return
	}
	// "Stop" can be the first word of "stop the music". Leave it to
	// speech end or the final transcript to confirm an isolated cancellation.
	if IsStop(text) {
		t.text, t.dirty, t.stop = t.before, false, true
		return
	}
	t.stop = false
	if text = joinWords(t.before, text); text == t.text {
		return
	}
	// Dispatch the first words immediately. While a response is in flight,
	// overwrite the pending caption so the next turn gets all new words.
	t.text, t.dirty = text, true
}

func joinWords(before, text string) string { return strings.TrimSpace(before + " " + text) }

type planRequest struct {
	ctx     context.Context
	live    stream.LiveRequest
	updates <-chan stream.LiveRequest
}

type planFailure struct {
	id       string
	revision uint64
	err      error
}

// Updates are advisory. Unlike an authorized revision, an update may be
// replaced while a window lookup, model decision or action is still busy.
func (r *streamRun) updateSpeech(t *speechTurn, frame *sentFrame, changed bool) {
	if r.liveUpdater == nil || t.sent == "" || frame == nil || t.committed != "" {
		return
	}
	invalid := r.revision <= r.request.invalidLive.Load()
	// Fast sessions receive frames directly via SendFrame and send their own
	// overlapping looks during the same revision.
	frameUpdate := changed && !r.fastLoop()
	if !invalid && !t.dirty && !frameUpdate {
		return
	}
	req := stream.LiveRequest{ID: t.id, Revision: r.revision, Text: t.text, JPEG: frame.shot.JPEG, Source: frame.source(), Superseded: invalid}
	if u := t.updated; u != nil && u.Text == req.Text && u.Superseded == invalid && bytes.Equal(u.JPEG, req.JPEG) {
		return
	}
	t.updated = &req
	select {
	case <-t.updates:
	default:
	}
	t.updates <- req
}

// A live yield can wake on a changed page as well as new words. Ignore
// heartbeat frames and cap retries on non-fast sessions so animation cannot
// keep a task alive.
func (r *streamRun) advanceSpeech(pending int) <-chan time.Time {
	t := r.speech
	if t == nil {
		return nil
	}
	if r.request.paused.Load() || r.request.stopHold.held() {
		return nil
	}
	frame := r.last.Load()
	changed := frame != nil && t.frame != nil && frame != t.frame &&
		(!bytes.Equal(frame.shot.JPEG, t.frame.shot.JPEG) || r.fastLoop() && !sameFrameOutput(frame.shot, t.frame.shot))
	if pending != 0 || t.revision != 0 {
		r.updateSpeech(t, frame, changed)
		return nil
	}
	if t.committed != "" {
		// All tool outputs have been written, so the final continuation
		// sees the complete conversation and cannot overtake an action.
		select {
		case r.jobs <- &streamJob{request: r.request, ctx: r.request.ctx, finalize: t.committed}:
		case <-r.request.ctx.Done():
			return nil
		}
		r.request.handoffFollow = t.follow || t.dirty
		r.request.handoffText = t.text
		r.speech = nil
		return nil
	}
	fast := r.fastLoop()
	look := r.observed != nil && changed && t.looks > 0
	if t.unavailable || t.text == "" || (!t.dirty && !t.follow && !look) || frame == nil || (r.MaxSteps > 0 && r.spent() >= r.MaxSteps) {
		return nil
	}
	if t.ready != nil {
		return t.ready
	}
	if t.dirty {
		// A first step can depend on an independently loading page. A
		// silent yield must be able to see it arrive before any action.
		t.looks = 2
	} else if !t.follow && !fast {
		t.looks--
	}
	r.revision++
	t.stopActions, t.called, t.typing, t.localSettled = nil, false, false, false
	t.revision, t.frame, t.sent, t.updated = r.revision, frame, t.text, nil
	t.dirty, t.follow = false, false
	r.request.moreSpeech.Store(false)
	req := stream.LiveRequest{Revision: t.revision, ID: t.id, Text: t.text, JPEG: frame.shot.JPEG, Source: frame.source()}
	// Replace a queued write belonging to a superseded speech turn.
	select {
	case <-r.plans:
	default:
	}
	if r.liveUpdater != nil {
		t.updates = make(chan stream.LiveRequest, 1)
	} else {
		t.updates = nil
	}
	r.plans <- planRequest{r.request.ctx, req, t.updates}
	return nil
}

// Focus lookup and writes must never block dispatch of a cancellation.
// Events for an accepted request arrive on the ordinary session channel.
func (r *streamRun) plan(ctx context.Context) error {
	var p planRequest
	for {
		var req stream.LiveRequest
		var update bool
		// The update channel belongs to one revision and is invisible to
		// this worker until its corresponding plan is received.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case p = <-r.plans:
			req = p.live
		case req = <-p.updates:
			update = true
		}
		if p.ctx.Err() != nil {
			continue
		}
		if !req.Superseded {
			if w, err := r.window(); err == nil && w != nil {
				req.Focus = w.Class + " — " + clip(w.Title, 512)
				req.Window = fmt.Sprintf("%s/%d", w.Address, w.PID)
			}
		}
		if update {
			if r.liveUpdater != nil {
				r.liveUpdater.UpdateLive(p.ctx, req)
			}
			continue
		}
		if err := r.Session.(stream.LiveResponder).RespondLive(p.ctx, req); err != nil {
			select {
			case r.failures <- planFailure{req.ID, req.Revision, err}:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

func (r *streamRun) planFailed(p planFailure) error {
	t := r.speech
	if t == nil || t.revision != p.revision {
		return nil
	}
	t.revision = 0
	switch {
	case errors.Is(p.err, stream.ErrLiveBusy):
		t.dirty, t.ready = true, time.After(20*time.Millisecond)
	case errors.Is(p.err, stream.ErrLiveStale):
		t.follow = true // an unaccepted plan still needs a turn, possibly after a pause
		if t.id == p.id {
			t.unavailable = true
		}
	default:
		return p.err
	}
	return nil
}

func (r *streamRun) handoff(ctx context.Context, j *streamJob) error {
	d := j.request
	if id, _ := d.speechID.Load().(string); id != j.finalize {
		return nil // the user went on speaking
	}
	var progress string
	if len(d.progress) > 0 || d.failures > 0 {
		progress = fmt.Sprintf("%d live actions succeeded, %d failed. See preceding calls and results.", len(d.progress), d.failures)
	}
	d.handoffPending.Store(false)
	return r.Session.(stream.SpeechFinalizer).FinalizeSpeech(ctx, j.finalize, progress, d.doneWith)
}

func actionIdentity(a Action) string {
	switch a.Op {
	case "click":
		if a.Label != "" {
			return "label " + strings.ToLower(strings.Join(strings.Fields(a.Label), " "))
		}
		if a.Icon != "" {
			return "icon " + strings.ToLower(strings.Join(strings.Fields(a.Icon), " "))
		}
	case "browser_navigate", "browser_new_window", "open_url":
		if a.Op == "browser_new_window" && a.URL == "" {
			return a.Op
		}
		target, err := normalizeURL(a.URL)
		if err != nil {
			return ""
		}
		u, err := url.Parse(target)
		if err != nil {
			return ""
		}
		u.Host = strings.ToLower(u.Host)
		if u.Path == "/" {
			u.Path = ""
		}
		return "navigate " + u.String()
	case "launch":
		return "app " + normalize(a.App)
	case "type":
		return fmt.Sprintf("type %t %s", a.Submit, a.Text)
	case "key":
		if strings.EqualFold(a.Keys, "Enter") {
			return "key return"
		}
		return "key " + strings.ToLower(a.Keys)
	case "shell", "omarchy":
		return a.Op + " " + a.Command
	}
	return ""
}

// Only successful desktop changes enter the history. A failed click or a
// read-only look at the page cannot undo an earlier launch. An explicit
// switch, another destination or a closed tab makes the old one available
// again. Keep this separate from the live action history sent at handoff.
func (d *desktopRequest) recordAction(a Action) {
	if a.Op == "browser_navigate" && d.destination.Op == "browser_new_window" {
		// Keep the fact that we created this particular window, including
		// its private mode, when later words supply its destination.
		d.destination.URL = a.URL
	} else if navigationAction(a) {
		d.destination = a
	} else if switchesWindow(a) || switchesTab(a) {
		d.forgetDestination()
	}
	if !d.changedSinceSpeech {
		d.progress = append(d.progress, a)
	}
}

func (d *desktopRequest) forgetDestination() {
	d.destination = Action{}
}

// "Open a new window ... at example.org" can produce two new_window
// requests. Fill the blank window that was just opened for this request.
func (d *desktopRequest) continueBrowser(a Action) Action {
	if a.Op != "browser_new_window" || a.URL == "" {
		return a
	}
	prev := d.destination
	if prev.Op == "browser_new_window" && prev.privateBrowser == a.privateBrowser &&
		(prev.URL == "" || prev.URL == "about:blank") {
		a.Op = "browser_navigate"
	}
	return a
}

func (d *desktopRequest) repeatedDestination(a Action) bool {
	prev := d.destination
	if prev.Op == "" || a.Op == "browser_new_window" && prev.privateBrowser != a.privateBrowser {
		return false
	}
	// A fresh window already opened at the destination also satisfies a
	// stale open-window action which arrived without the URL.
	if a.Op == "browser_new_window" && a.URL == "" && prev.Op == a.Op {
		return true
	}
	key := actionIdentity(a)
	return key != "" && key == actionIdentity(prev)
}

// Only count a repeat direction in a new clause added since the successful
// action. "Don't repeat" or an earlier "again" cannot authorize another
// copy on every live revision.
var repeatInstruction = regexp.MustCompile(`(?i)(?:^|\b(?:and|then|now|please)\s+|[,.!?—]\s*)(?:repeat|again|twice|once more|one more time|do (?:it|that) again)\b`)

func asksToRepeat(previous, current string) bool {
	if previous == "" || len(current) <= len(previous) || !strings.EqualFold(previous, current[:len(previous)]) {
		return false
	}
	return repeatInstruction.MatchString(strings.TrimLeft(current[len(previous):], " \t\n.,!?—-"))
}

func sameEffect(a, previous Action) bool {
	key := actionIdentity(a)
	if key == "key return" && previous.Op == "type" && strings.HasSuffix(previous.Text, "\n") {
		return true // submit:true appends the Return to the typed text
	}
	return key != "" && key == actionIdentity(previous)
}

// A caption can keep growing while the model proposes the same action.
// Ordered repeats in a single response and an explicit request to repeat
// a prior effect are distinct from replay across live revisions.
func (d *desktopRequest) repeatedLive(a Action, text string, revision uint64) bool {
	if len(d.progress) == 0 {
		return false
	}
	if navigationAction(a) {
		return d.repeatedDestination(a)
	}
	if d.lastRevision == revision {
		return false
	}
	switch a.Op {
	case "type", "omarchy", "shell":
	case "key":
		again := a.Count > 1 && a.Count == d.progress[len(d.progress)-1].Count // the same repeat, proposed anew
		if !again && !strings.EqualFold(a.Keys, "Return") && !strings.EqualFold(a.Keys, "Enter") {
			return false
		}
	default:
		return false
	}
	return sameEffect(a, d.progress[len(d.progress)-1]) && !asksToRepeat(d.lastInstruction, text)
}

// Guard the transition from partial text to complete audio only. The same
// action can be intentional later, e.g. Tab in two successive form fields.
func (d *desktopRequest) alreadyPerformed(a Action) bool {
	if navigationAction(a) {
		return d.repeatedDestination(a)
	}
	if d.changedSinceSpeech || a.Op == "key" && (switchesTab(a) || switchesWindow(a)) {
		return false
	}
	for _, done := range slices.Backward(d.progress) {
		if sameEffect(a, done) {
			return true
		}
		// A label or typed value may be the same in two different tabs.
		if navigationAction(done) || switchesWindow(done) || switchesTab(done) || movesField(done) {
			break
		}
	}
	return false
}

// mayRepeat reports whether j can do a again although it was done before the
// final transcript. Captions are often complete by the end of speech, so an
// action decided on them can be all that was asked for. The next response must
// not carry it out twice, but a request can also need the same step repeatedly.
func (d *desktopRequest) mayRepeat(j *streamJob, a Action) bool {
	if d.provisional == "" {
		return false // only live actions so far
	}
	if j.batch == d.provisionalBatch {
		return true // ordered steps of one response
	}
	if _, ok := stream.WordsAfter(d.provisional, j.instruction); !ok || stream.Retracts(d.provisional, j.instruction) {
		return true // a different target, e.g. Jane → Jake, needs its own steps
	}
	asks, named := d.asksForMore(j.instruction, a)
	if asks {
		return true
	}
	if named {
		return false // asked for as often as it has been done
	}
	// Without a mention of it, it is one step after another: "go to the last field"
	if stream.SameWords(d.provisional, j.instruction) && !slices.ContainsFunc(d.progress, literalAction) {
		return true
	}
	// Insisting after a refusal is deliberate. Text still needs something else
	// to happen first, such as a move to another field.
	return !literalAction(a) && d.refused != nil && d.refused != j.batch
}

// asksForMore reports whether the wording calls for a more often than it has
// been done, and whether the wording names a at all. Words such as "twice" or
// "again" only count next to the name they belong to, so that "type hello twice
// then press Enter" asks for one Return. An action the words do not name, like
// the Tab of "fill in every field", can only be told apart by such words alone.
func (d *desktopRequest) asksForMore(words string, a Action) (asks, named bool) {
	expected, named, rest := timesNamed(plainWords(words), a)
	for _, done := range d.progress {
		if sameEffect(a, done) {
			if done.Op == "key" {
				expected -= max(1, done.Count)
			} else {
				expected--
			}
		}
	}
	if expected > 0 || repeatInstruction.MatchString(strings.Join(rest, " ")) {
		return true, named
	}
	return !named && slices.ContainsFunc(rest, func(w string) bool { return repeatWords[w] }), named
}

// timesNamed adds up how often the words ask for a by name. It also returns
// the words that do not belong to it.
func timesNamed(said []string, a Action) (times int, named bool, rest []string) {
	var name string
	switch a.Op {
	case "type":
		name = a.Text
	case "click":
		name = a.Label
	case "key":
		name = a.Keys[strings.LastIndexByte(a.Keys, '+')+1:]
	}
	nameWords := plainWords(name)
	if a.Op == "key" {
		for i, w := range said {
			if w == "enter" {
				said[i] = "return"
			}
		}
		if len(nameWords) == 1 && nameWords[0] == "enter" {
			nameWords[0] = "return"
		}
	}
	for len(said) > 0 {
		if len(nameWords) > 0 && len(said) >= len(nameWords) && slices.Equal(said[:len(nameWords)], nameWords) {
			said = said[len(nameWords):]
			n, used := repeatsAfter(said)
			times, said = times+n, said[used:]
			named = true
			continue
		}
		rest, said = append(rest, said[0]), said[1:]
	}
	return times, named, rest
}

// repeatsAfter reads how often the words just named are asked for, and how
// many of the words that follow say so. Without a quantity, it is once.
func repeatsAfter(words []string) (times, used int) {
	if len(words) == 0 {
		return 1, 0
	}
	switch words[0] {
	case "twice", "again":
		return 2, 1
	case "thrice":
		return 3, 1
	case "until":
		return 1 << 20, 1
	case "once", "one":
		if len(words) > 1 && words[1] == "more" {
			return 2, 2
		}
	}
	if n, ok := spokenCount(words[0]); ok && len(words) > 1 && (words[1] == "times" || words[1] == "time") {
		return n, 2
	}
	return 1, 0
}

func spokenCount(w string) (int, bool) {
	if n, err := strconv.Atoi(w); err == nil && n > 0 {
		return n, true
	}
	n, ok := map[string]int{"two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8, "nine": 9, "ten": 10}[w]
	return n, ok
}

// Words that ask for any step to be taken more than once, when the step
// is not named: "fill in every field".
var repeatWords = map[string]bool{"again": true, "twice": true, "thrice": true, "times": true, "another": true,
	"each": true, "every": true, "until": true}

func plainWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}
