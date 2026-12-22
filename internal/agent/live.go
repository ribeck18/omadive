package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ribeck18/omadive/internal/llm"
	"github.com/ribeck18/omadive/internal/screen"
)

// The live loop acts while the user is still talking. Three streams feed it:
// the live transcript (Hear), screen frames from a Watcher, and the results
// of the commands it ran. Whenever one of them brings something new, one
// "tick" goes to the model: the conversation only grows, so everything
// before the new text and frame is read from the prompt cache. The model
// answers with command lines that run as they stream in.

// LiveOptions configure a live session.
type LiveOptions struct {
	// First is a frame taken as the session started, if any.
	First *screen.Shot
	// Prewarm caches the system prompt and the first frame while the user
	// is still on their first words, so the first tick only pays for text.
	Prewarm bool
	// Ignore lists screen areas (global logical coordinates) whose changes
	// don't count, e.g. Omadive's animated companion.
	Ignore []image.Rectangle
}

// LiveTiming records when things happened in a session.
type LiveTiming struct {
	Start       time.Time
	FirstWords  time.Time // first transcript text
	Final       time.Time // transcript became final
	FirstAction time.Time
	End         time.Time
	Ticks       int  // model calls started
	Wasted      int  // calls that only said "wait" or were cancelled
	Local       bool // the whole request ran locally, no model
}

func since(a, b time.Time) string {
	if a.IsZero() || b.IsZero() {
		return "-"
	}
	return b.Sub(a).Round(time.Millisecond).String()
}

// String is a one-line summary for logs.
func (t LiveTiming) String() string {
	first := "-"
	if !t.FirstAction.IsZero() && !t.Final.IsZero() {
		d := t.FirstAction.Sub(t.Final).Round(time.Millisecond)
		if d < 0 {
			first = fmt.Sprintf("%s before final (while speaking)", -d)
		} else {
			first = d.String() + " after final"
		}
	}
	return fmt.Sprintf("first words +%s, final +%s, first action %s, done %s after final, %d ticks (%d waited or cancelled)",
		since(t.Start, t.FirstWords), since(t.Start, t.Final), first, since(t.Final, t.End), t.Ticks, t.Wasted)
}

// Session is one live request.
type Session struct {
	a    *Agent
	ctx  context.Context
	opts LiveOptions

	inMu    sync.Mutex
	heard   string
	final   bool
	heardAt time.Time // last transcript update
	inSig   chan struct{}
	timing  LiveTiming

	done chan struct{}
	quit chan struct{} // closed when the loop exits
	res  Result
	err  error

	// Ticks in flight. At most one tick acts: the first to write a command
	// claims the session and every other tick in flight is cancelled, so
	// nothing runs twice.
	ownMu    sync.Mutex
	owner    *tickRun
	claimSig chan struct{}
	tickDone chan tickResult
	screenCh chan lookResult

	// loop goroutine only
	watcher  *screen.Watcher
	system   string
	history  []llm.Message // committed conversation (wait-only ticks leave no trace)
	inflight []*tickRun
	nextID   int
	prevTask string
	prevSay  string
	latest   string
	revision int             // increases on any transcript change, including same-length corrections
	desktop  *desktopRequest // shared by local actions and the one acting tick

	// what the committed history has told the model
	sentRevision int
	sentText     string
	sentFinal    bool
	lastShot     *screen.Shot // last frame in the history
	// what ticks have asked about (in flight, or answered "wait")
	askedRevision  int
	askedFinal     bool
	silentRevision int  // revision answered with "wait" since the last commit
	silentFinal    bool // the final transcript was answered with "wait"

	warmShot atomic.Pointer[screen.Shot] // frame written to the cache by prewarm
	awaiting bool                        // waiting for the screen to respond to actions
	lookGen  int
	lookShot *screen.Shot // the screen responded: look at it next
	actedAt  time.Time
	slowOp   bool // the last batch had an op that takes a while to show (launch, open)
	results  []string
	notes    []string
	localRan bool
	localAct Action
	acted    bool // the model has run actions in this session
	model    string
	deep     bool
	doneFor  string // transcript the model already called done (while speaking)
}

type lookResult struct {
	gen  int
	shot *screen.Shot
}

// StartLive starts a live session. Feed it with Hear; Wait returns the result.
func (a *Agent) StartLive(ctx context.Context, opts LiveOptions) *Session {
	a.mu.Lock()
	system := a.liveSystem
	if system == "" {
		system = a.system
	}
	s := &Session{
		a: a, ctx: ctx, opts: opts, system: system, desktop: newDesktopRequest(ctx),
		prevTask: a.lastTask, prevSay: a.lastSay,
		inSig: make(chan struct{}, 1), done: make(chan struct{}), quit: make(chan struct{}),
		claimSig: make(chan struct{}, 1), tickDone: make(chan tickResult, 8), screenCh: make(chan lookResult, 1),
		model: a.Settings.Model,
	}
	a.mu.Unlock()
	s.timing.Start = time.Now()
	s.heardAt = s.timing.Start
	go s.run()
	return s
}

// Hear updates the transcript: partial (the user is still talking) or final.
// Partials after the final one are ignored.
func (s *Session) Hear(text string, final bool) {
	text = strings.TrimSpace(text)
	s.inMu.Lock()
	if s.final {
		s.inMu.Unlock()
		return
	}
	s.heardAt = time.Now()
	if text != "" || final {
		if text != "" || s.heard == "" {
			s.heard = text
		}
		if s.timing.FirstWords.IsZero() && text != "" {
			s.timing.FirstWords = time.Now()
		}
		if final {
			s.final = true
			s.timing.Final = time.Now()
		}
	}
	s.inMu.Unlock()
	select {
	case s.inSig <- struct{}{}:
	default:
	}
}

// Transcript is the newest thing heard, and whether it is final.
func (s *Session) Transcript() (string, bool) { return s.input() }

// Done is closed when the session has finished.
func (s *Session) Done() <-chan struct{} { return s.done }

// Wait blocks until the session finishes.
func (s *Session) Wait() (Result, error) {
	<-s.done
	return s.res, s.err
}

// Timing reports the session's milestones (complete after Done).
func (s *Session) Timing() LiveTiming {
	s.inMu.Lock()
	defer s.inMu.Unlock()
	return s.timing
}

func (s *Session) input() (string, bool) {
	s.inMu.Lock()
	defer s.inMu.Unlock()
	return s.heard, s.final
}

func (s *Session) mark(f func(t *LiveTiming)) {
	s.inMu.Lock()
	f(&s.timing)
	s.inMu.Unlock()
}

func (s *Session) cause() error {
	if err := s.ctx.Err(); err != nil {
		if c := context.Cause(s.ctx); c != nil {
			return c
		}
		return err
	}
	return nil
}

func (s *Session) run() {
	defer s.desktop.cancel()
	defer func() {
		for _, t := range s.inflight {
			t.cancel()
		}
		close(s.quit)
		s.mark(func(t *LiveTiming) { t.End = time.Now() })
		heard, _ := s.input()
		s.a.mu.Lock()
		s.a.lastTask, s.a.lastSay = heard, s.res.Say
		s.a.mu.Unlock()
		close(s.done)
	}()
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	s.watcher = screen.NewWatcher(s.a.Shoot, 500*time.Millisecond)
	s.watcher.Seed(s.opts.First)
	go s.watcher.Run(ctx)
	if s.opts.Prewarm {
		go s.prewarm(ctx)
	}
	for {
		if err := s.cause(); err != nil {
			s.err = err
			return
		}
		heard, final := s.input()
		s.absorb(heard, final)
		if s.res.Done || s.err != nil {
			return
		}
		s.maybeStart(ctx, heard, final)
		if s.res.Done || s.err != nil {
			return
		}
		if s.settled(final) {
			if s.res.Say == "" {
				s.res.Done = true
			}
			return
		}

		var timer <-chan time.Time
		var tm *time.Timer
		quietWait := !final && len(s.active()) == 0 && !s.awaiting && s.lookShot == nil
		if quietWait {
			s.inMu.Lock()
			q := liveQuiet - time.Since(s.heardAt)
			s.inMu.Unlock()
			tm = time.NewTimer(q)
			timer = tm.C
		}
		select {
		case <-ctx.Done():
		case <-s.inSig:
		case <-s.claimSig:
			s.ownMu.Lock()
			if s.owner != nil {
				s.cancelOthersLocked()
			}
			s.ownMu.Unlock()
		case r := <-s.tickDone:
			s.finishTick(ctx, r)
		case l := <-s.screenCh:
			if l.gen == s.lookGen && s.awaiting {
				s.awaiting, s.lookShot = false, l.shot
			}
		case <-timer:
			s.inMu.Lock()
			quiet := time.Since(s.heardAt) >= liveQuiet
			s.inMu.Unlock()
			if quiet {
				// The final transcript got lost somewhere: go with what we have.
				if h, _ := s.input(); h != "" {
					s.Hear(h, true)
				} else {
					s.err = errors.New("nothing heard")
				}
			}
		}
		if tm != nil {
			tm.Stop()
		}
	}
}

// settled reports whether there is nothing left to do: the final transcript
// has been answered and nothing is running or waiting.
func (s *Session) settled(final bool) bool {
	return final && s.askedFinal && len(s.inflight) == 0 && !s.awaiting && s.lookShot == nil
}

// active returns the ticks in flight that haven't been cancelled.
func (s *Session) active() []*tickRun {
	var out []*tickRun
	for _, t := range s.inflight {
		if !t.cancelled {
			out = append(out, t)
		}
	}
	return out
}

// Ask immediately on the first words and on corrections. At most two
// ticks overlap, and only the winner can act. Keep the newest partial while
// both slots are busy.
func (s *Session) maybeStart(ctx context.Context, heard string, final bool) {
	if s.claimed() != nil || s.awaiting {
		return
	}
	look := s.lookShot != nil
	switch {
	case look:
	case final && !s.askedFinal:
		if s.alreadyDone(heard) || s.localOnly(heard, final) {
			s.res.Done = true
			return
		}
	case !final && s.revision > s.askedRevision:
	default:
		return
	}
	if look || final {
		if !s.cancelSilent() {
			return
		}
	} else if len(s.active()) >= 2 {
		return
	}
	if maxTicks := s.a.Settings.MaxSteps * 3; maxTicks > 0 && s.timing.Ticks >= maxTicks {
		s.err = fmt.Errorf("stopped after %d steps", s.timing.Ticks)
		return
	}
	shot := s.lookShot
	if shot == nil {
		shot = s.frame(ctx)
	}
	s.lookShot = nil
	s.startTick(ctx, shot, heard, final)
}

func (s *Session) claimed() *tickRun {
	s.ownMu.Lock()
	defer s.ownMu.Unlock()
	return s.owner
}

// claim makes t the acting tick; false when another tick got there first.
func (s *Session) claim(t *tickRun) bool {
	s.ownMu.Lock()
	defer s.ownMu.Unlock()
	if t.cancelled {
		return false
	}
	if s.owner == nil {
		s.owner = t
		select {
		case s.claimSig <- struct{}{}:
		default:
		}
		return true
	}
	return s.owner == t
}

// cancelOthersLocked cancels every unclaimed tick before another can act.
func (s *Session) cancelOthersLocked() {
	for _, t := range s.inflight {
		if t != s.owner && !t.cancelled {
			t.cancel()
			t.cancelled = true
		}
	}
}

// cancelSilent cancels the ticks in flight (none has acted): they don't know
// about something that just happened, e.g. a local action.
func (s *Session) cancelSilent() bool {
	s.ownMu.Lock()
	defer s.ownMu.Unlock()
	if s.owner != nil {
		return false
	}
	s.cancelOthersLocked()
	s.recomputeAsked()
	return true
}

// recomputeAsked rolls the "asked" marks back to what the history and the
// ticks still in flight cover, so cancelled ticks' words are asked again.
func (s *Session) recomputeAsked() {
	s.askedRevision, s.askedFinal = max(s.sentRevision, s.silentRevision), s.sentFinal || s.silentFinal
	for _, t := range s.active() {
		s.askedRevision = max(s.askedRevision, t.revision)
		s.askedFinal = s.askedFinal || t.final
	}
}

// ---- transcript ----

// liveQuiet is how long a session waits for more of a transcript that never
// became final.
const liveQuiet = 15 * time.Second

var wordRe = regexp.MustCompile(`[\p{L}\p{N}']+`)

func normWords(s string) []string {
	ws := wordRe.FindAllString(strings.ToLower(s), -1)
	return ws
}

// absorb updates the transcript and runs local fast paths.
func (s *Session) absorb(heard string, final bool) {
	if heard != s.latest {
		if s.latest != "" && !strings.HasPrefix(heard, s.latest) {
			s.cancelSilent() // a correction supersedes any unclaimed response
		}
		s.latest = heard
		s.revision++
	}
	if s.localRan || s.acted || heard == "" || s.claimed() != nil {
		return
	}
	// A leading clause handled without a model, the moment it is complete:
	// "open up Gmail in the browser and ..." opens Gmail right away.
	kind, act, whole := matchLocalClause(heard, final, s.a.Hands.Apps)
	switch kind {
	case LocalStop:
		if final {
			s.err = errors.New("stopped")
		}
		return
	case LocalAction:
	default:
		return
	}
	if !s.cancelSilent() {
		return
	}
	s.localRan = true
	s.a.emit(Event{Kind: "state", State: "acting", Step: 0})
	s.a.emit(Event{Kind: "action", Op: act.Op, Summary: act.Summary()})
	s.mark(func(t *LiveTiming) {
		if t.FirstAction.IsZero() {
			t.FirstAction = time.Now()
		}
	})
	revision := uint64(s.revision)
	if final {
		revision = 0
	}
	out, err := s.desktop.execClassic(s.ctx, s.a, act, nil, heard, revision)
	s.slowOp, s.actedAt = true, time.Now()
	s.a.Hands.Rebaseline()
	if err != nil {
		s.notes = append(s.notes, fmt.Sprintf("Omadive already tried %q for you: ERROR %v", act.Line(), err))
		return
	}
	s.localAct = act
	s.notes = append(s.notes, fmt.Sprintf("Already done for you (don't repeat it): %s -> %s", act.Line(), out))
	if whole && final {
		s.res.Done = true
		s.mark(func(t *LiveTiming) { t.Local = true })
	}
}

// localOnly reports whether the whole (final) request was the local action.
func (s *Session) localOnly(heard string, final bool) bool {
	if !final || !s.localRan || s.acted {
		return false
	}
	k, a, whole := matchLocalClause(heard, true, s.a.Hands.Apps)
	if k == LocalAction && whole && a == s.localAct {
		s.res.Done = true
		s.mark(func(t *LiveTiming) { t.Local = true })
		return true
	}
	return false
}

// alreadyDone reports whether the model already finished the request for
// exactly this transcript while the user was still saying it.
func (s *Session) alreadyDone(heard string) bool {
	return s.doneFor != "" && strings.Join(normWords(heard), " ") == s.doneFor && !s.awaiting && s.lookShot == nil
}

var (
	reClause  = regexp.MustCompile(`(?i)^(.+?)(?:\s*[,;]\s*|\s+(?:and then|and|then)\s+)\S`)
	reBrowser = regexp.MustCompile(`(?i)\s+(?:in|on|with|using)\s+(?:the\s+|my\s+)?(?:web\s+)?browser[.!?]*$`)
)

// matchLocalClause runs MatchLocal on the first clause of text. whole says
// the match covers all of text. A clause only counts once something follows
// it (or the text is final), so "open Spotify" isn't acted on while it
// might still become "open Spotify's website".
func matchLocalClause(text string, final bool, apps []App) (LocalKind, Action, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return LocalNone, Action{}, false
	}
	clause, whole := text, true
	if m := reClause.FindStringSubmatch(text); m != nil {
		clause, whole = m[1], false
	} else if !final {
		return LocalNone, Action{}, false
	}
	// A named browser, profile or account needs the model's context.
	// A generic browser request must not launch a same-named desktop app.
	if reBrowser.MatchString(clause) {
		clause = reBrowser.ReplaceAllString(clause, "")
		apps = nil
	}
	k, a := MatchLocal(clause, apps)
	if k == LocalStop && !whole {
		return LocalNone, Action{}, false
	}
	return k, a, whole
}

// ---- screen ----

// frame is the newest frame for a tick triggered by speech. Right after a
// local action it waits a moment for a frame that shows it.
func (s *Session) frame(ctx context.Context) *screen.Shot {
	shot := s.watcher.Latest()
	if shot == nil {
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		shot, _ = s.watcher.After(cctx, time.Time{})
		cancel()
	}
	if shot != nil && !s.actedAt.IsZero() && shot.StartedAt.Before(s.actedAt) {
		cctx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
		if fresh, err := s.watcher.After(cctx, s.actedAt); err == nil {
			shot = fresh
		}
		cancel()
	}
	return s.preferWarm(shot)
}

// preferWarm sends the prewarmed frame instead of an identical-looking newer
// one, so the cached image is reused.
func (s *Session) preferWarm(shot *screen.Shot) *screen.Shot {
	if w := s.warmShot.Load(); w != nil && shot != nil && s.lastShot == nil && !screen.Changed(w, shot, s.opts.Ignore...) {
		return w
	}
	return shot
}

// Return the first changed frame or a new instruction. Don't poll an
// unchanged cached frame in a busy loop while a page loads.
func (s *Session) awaitScreen(ctx context.Context, base *screen.Shot, actedAt time.Time, slow, sentFinal bool, sentText string) *screen.Shot {
	limit := 1200 * time.Millisecond
	if slow {
		limit = 2500 * time.Millisecond
	}
	ctx, cancel := context.WithDeadline(ctx, actedAt.Add(limit))
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	after := actedAt
	for {
		shot, err := s.watcher.After(ctx, after)
		if err != nil {
			return s.watcher.Latest()
		}
		heard, final := s.input()
		if heard != sentText || final != sentFinal || screen.Changed(base, shot, s.opts.Ignore...) {
			return shot
		}
		select {
		case <-ctx.Done():
			return shot
		case after = <-ticker.C:
		}
	}
}

// startAwait looks for the screen's response to the last actions in the
// background; the loop gets it on screenCh.
func (s *Session) startAwait(ctx context.Context, t *tickRun) {
	s.lookGen++
	gen, base, at, slow := s.lookGen, t.coords, s.actedAt, s.slowOp
	s.awaiting = true
	go func() {
		shot := s.awaitScreen(ctx, base, at, slow, t.final, t.heard)
		select {
		case s.screenCh <- lookResult{gen, shot}:
		case <-s.quit:
		}
	}()
}

// prewarm writes the system prompt and the first frame into the prompt
// cache, while the user is still saying their first words.
func (s *Session) prewarm(ctx context.Context) {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	shot, err := s.watcher.After(cctx, time.Time{})
	cancel()
	if err != nil || shot == nil {
		return
	}
	s.warmShot.Store(shot)
	msgs := []llm.Message{
		{Role: "system", Content: []llm.Part{{Type: "text", Text: s.system, CacheControl: llm.Ephemeral}}},
		{Role: "user", Content: []llm.Part{imagePart(shot, true)}},
	}
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, _ = s.a.complete(wctx, s.a.Settings.Model, false, msgs, nil, llm.Handler{}, 1)
}

func imagePart(shot *screen.Shot, cache bool) llm.Part {
	p := llm.JPEG(base64.StdEncoding.EncodeToString(shot.JPEG))
	if cache {
		p.CacheControl = llm.Ephemeral
	}
	return p
}

// ---- ticks ----

// tickRun is one model call in flight.
type tickRun struct {
	id        int
	cancel    context.CancelFunc
	cancelled bool // written under ownMu by the loop, checked under ownMu by claim
	heard     string
	final     bool
	revision  int
	model     string
	deep      bool
	shot      *screen.Shot // the new frame it shows (nil: screen unchanged)
	coords    *screen.Shot // frame its coordinates refer to
	user      llm.Message
	nNotes    int // pending notes and results it reported
	nResults  int
}

type tickOutcome struct {
	acted    int
	failed   bool
	done     bool
	wait     bool
	escalate bool
	say      []string
	opSlow   bool
}

type tickResult struct {
	t       *tickRun
	oc      tickOutcome
	results []string
	reply   string
	out     *llm.Result
	err     error
	claimed bool // it wrote something that needs keeping (it acted, spoke or finished)
	lost    bool // another tick claimed first
}

// userMessage builds a tick's message from the committed history's point of
// view: the frame first (a prewarmed image is then a cached prefix), then
// what the model hasn't been told yet.
func (s *Session) userMessage(ctx context.Context, shot *screen.Shot, heard string, final bool) (llm.Message, *screen.Shot) {
	var parts []llm.Part
	newFrame := shot != nil && (s.lastShot == nil || screen.Changed(s.lastShot, shot, s.opts.Ignore...))
	if newFrame {
		parts = append(parts, imagePart(shot, false))
	}
	var sb strings.Builder
	if len(s.history) <= 1 && s.prevTask != "" {
		fmt.Fprintf(&sb, "Previous request: %q (you said: %q)\n", clip(s.prevTask, 200), clip(s.prevSay, 200))
	}
	switch {
	case final && (!s.sentFinal || heard != s.sentText):
		fmt.Fprintf(&sb, "The user finished speaking. Final request: %q\n", heard)
	case !final && heard != s.sentText:
		fmt.Fprintf(&sb, "Still speaking. Heard so far: %q\n", heard)
	}
	for _, n := range s.notes {
		sb.WriteString(n + "\n")
	}
	if len(s.results) > 0 {
		sb.WriteString("Results:\n" + strings.Join(s.results, "\n") + "\n")
	}
	if newFrame {
		fmt.Fprintf(&sb, "Screen above: %dx%d.", shot.Width, shot.Height)
		if s.a.Describe != nil {
			env := s.a.Describe(ctx)
			if env.ActiveWindow != "" {
				sb.WriteString(" Focused window: " + env.ActiveWindow + ".")
			}
			if env.Browser {
				sb.WriteString(" Browser control: available.")
			}
		}
	} else {
		sb.WriteString("Screen unchanged.")
	}
	sb.WriteString("\nReply with command lines only.")
	parts = append(parts, llm.Part{Type: "text", Text: sb.String(), CacheControl: llm.Ephemeral})
	if !newFrame {
		shot = nil
	}
	return llm.Message{Role: "user", Content: parts}, shot
}

// request is the history plus one new user message, with cache breakpoints
// on the system prompt and the newest two user messages (Anthropic allows
// four), and only the newest screenshot: every image in the context adds
// ~350 ms before the first token on every call, cached or not, while
// re-reading a little text after a removed image costs next to nothing. The
// history itself is left as it is.
func (s *Session) request(user llm.Message) []llm.Message {
	msgs := make([]llm.Message, 0, len(s.history)+1)
	msgs = append(msgs, s.history...)
	msgs = append(msgs, user)
	users, seen := 0, 0
	for i := len(msgs) - 1; i >= 0; i-- {
		parts, ok := msgs[i].Content.([]llm.Part)
		if !ok || msgs[i].Role != "user" {
			continue
		}
		users++
		var cp []llm.Part
		for j := range parts {
			p := parts[j]
			if users > 2 {
				p.CacheControl = nil
			}
			if p.Type == "image_url" {
				seen++
				if seen > 1 {
					p = llm.Text("[earlier screenshot]")
				}
			}
			cp = append(cp, p)
		}
		msgs[i].Content = cp
	}
	return msgs
}

func (s *Session) startTick(ctx context.Context, shot *screen.Shot, heard string, final bool) {
	if len(s.history) == 0 {
		s.history = []llm.Message{{Role: "system", Content: []llm.Part{{Type: "text", Text: s.system, CacheControl: llm.Ephemeral}}}}
	}
	user, newShot := s.userMessage(ctx, shot, heard, final)
	coords := s.lastShot
	if newShot != nil {
		coords = newShot
	}
	tctx, cancel := context.WithCancel(ctx)
	s.nextID++
	t := &tickRun{
		id: s.nextID, cancel: cancel, model: s.model, deep: s.deep,
		heard: heard, final: final, revision: s.revision,
		shot: newShot, coords: coords, user: user,
		nNotes: len(s.notes), nResults: len(s.results),
	}
	s.inflight = append(s.inflight, t)
	s.askedRevision, s.askedFinal = max(s.askedRevision, s.revision), s.askedFinal || final
	s.mark(func(tm *LiveTiming) { tm.Ticks++ })
	step := s.timing.Ticks
	s.a.emit(Event{Kind: "step", Step: step, Model: s.model})
	if s.claimed() == nil && !s.acted {
		s.a.emit(Event{Kind: "state", State: "thinking", Step: step})
	}
	go s.runTick(tctx, t, s.request(user), step)
}

// runTick streams one model call, running its commands as they arrive once
// it has claimed the session.
func (s *Session) runTick(ctx context.Context, t *tickRun, msgs []llm.Message, step int) {
	r := tickResult{t: t}
	defer func() {
		t.cancel()
		select {
		case s.tickDone <- r:
		case <-s.quit:
		}
	}()
	oc := &r.oc
	// "wait MS" only runs between two commands of a reply, at most a
	// second: a reply that starts or ends with one is waiting for the
	// screen, which the loop does anyway as soon as anything changes.
	var pause time.Duration
	queue := make(chan parsedLine, 64)
	execDone := make(chan struct{})
	go func() {
		defer close(execDone)
		for pl := range queue {
			if r.lost || oc.failed || ctx.Err() != nil {
				continue
			}
			switch pl.kind {
			case lineNone, lineWait:
				oc.wait = oc.wait || pl.kind == lineWait
				continue
			case lineAction:
				if pl.act.Op == "wait" {
					if oc.acted > 0 {
						pause = min(time.Duration(pl.act.Ms)*time.Millisecond, time.Second)
					} else {
						oc.wait = true
					}
					continue
				}
			}
			// Anything else is acting on the session: claim it first.
			if !r.claimed {
				if !s.claim(t) {
					r.lost = true
					t.cancel()
					continue
				}
				r.claimed = true
			}
			switch pl.kind {
			case lineBad:
				oc.failed = true
				r.results = append(r.results, "ERROR: "+pl.text)
				continue
			case lineDone:
				oc.done = true
				continue
			case lineEscalate:
				oc.escalate = true
				continue
			case lineSay:
				if pl.text != "" {
					oc.say = append(oc.say, pl.text)
					s.a.emit(Event{Kind: "reply", Text: pl.text})
				}
				continue
			}
			act := pl.act
			if pause > 0 {
				select {
				case <-time.After(pause):
				case <-ctx.Done():
				}
				pause = 0
			}
			if oc.acted == 0 {
				s.a.emit(Event{Kind: "state", State: "acting", Step: step})
				s.mark(func(tm *LiveTiming) {
					if tm.FirstAction.IsZero() {
						tm.FirstAction = time.Now()
					}
				})
			}
			oc.acted++
			ev := Event{Kind: "action", Op: act.Op, Summary: act.Summary()}
			if gx, gy, ok := PointerTarget(act, t.coords); ok {
				ev.X, ev.Y = &gx, &gy
			}
			s.a.emit(ev)
			revision := uint64(t.id)
			if t.final {
				revision = 0
			}
			out, err := s.desktop.execClassic(ctx, s.a, act, t.coords, t.heard, revision)
			if err != nil {
				oc.failed = true
				r.results = append(r.results, fmt.Sprintf("%s: ERROR %v", act.Line(), err))
			} else {
				r.results = append(r.results, fmt.Sprintf("%s: %s", act.Line(), out))
			}
			switch act.Op {
			case "launch", "open_url", "browser_navigate", "browser_new_window", "omarchy":
				oc.opSlow = true
			}
			switch act.Op {
			case "key", "launch", "omarchy", "open_url", "browser_navigate", "browser_new_window", "shell":
				s.a.Hands.Rebaseline()
			}
		}
	}()

	var split lineSplitter
	h := llm.Handler{OnText: func(d string) {
		for _, l := range split.Feed(d) {
			queue <- parseLine(l)
		}
	}}
	out, err := s.a.complete(ctx, t.model, t.deep, msgs, nil, h, 1024)
	if err == nil {
		if l := split.Flush(); l != "" {
			queue <- parseLine(l)
		}
	}
	close(queue)
	<-execDone
	r.out, r.err = out, err
	if out != nil {
		r.reply = strings.TrimSpace(out.Content)
	}
}

// finishTick handles a tick that ended: a tick that acted (or spoke) joins
// the history; one that only waited, or lost the claim, leaves no trace.
func (s *Session) finishTick(ctx context.Context, r tickResult) {
	t := r.t
	for i, x := range s.inflight {
		if x == t {
			s.inflight = append(s.inflight[:i], s.inflight[i+1:]...)
			break
		}
	}
	s.ownMu.Lock()
	if s.owner == t {
		// A fast response can finish before the claim notification arrives.
		s.cancelOthersLocked()
		s.owner = nil
	}
	s.ownMu.Unlock()
	if c := s.cause(); c != nil {
		s.err = c
		return
	}
	if r.lost || (t.cancelled && !r.claimed) {
		s.mark(func(tm *LiveTiming) { tm.Wasted++ })
		s.recomputeAsked()
		return
	}
	if r.err != nil {
		if !errors.Is(r.err, context.Canceled) {
			s.err = r.err
		}
		s.recomputeAsked()
		return
	}
	if !r.claimed {
		// Only "wait" (or nothing usable): drop it, so the history and the
		// prompt cache stay as they were.
		s.mark(func(tm *LiveTiming) { tm.Wasted++ })
		s.silentRevision = max(s.silentRevision, t.revision)
		s.silentFinal = s.silentFinal || t.final
		s.recomputeAsked()
		if len(s.active()) == 0 {
			// Ignore ambient speech that never caused an action. Once
			// working, wait for a page rather than giving up mid-task.
			if !r.oc.wait || (!s.acted && !s.localRan) || s.awaiting {
				return
			}
			s.actedAt = time.Now()
			s.startAwait(ctx, t)
		}
		return
	}

	// Commit: the tick's message and reply join the history.
	reply := r.reply
	if reply == "" {
		reply = "wait"
	}
	var reasoning []json.RawMessage
	if r.out != nil {
		reasoning = r.out.ReasoningDetails
	}
	s.history = append(s.history, t.user, llm.Message{Role: "assistant", Content: reply, ReasoningDetails: reasoning})
	s.notes = s.notes[min(t.nNotes, len(s.notes)):]
	s.results = s.results[min(t.nResults, len(s.results)):]
	s.sentText, s.sentFinal, s.sentRevision = t.heard, t.final, t.revision
	if t.shot != nil {
		s.lastShot = t.shot
	}
	s.silentRevision, s.silentFinal = 0, false
	s.recomputeAsked()

	oc := r.oc
	results := r.results
	if oc.failed {
		results = append(results, "The batch stopped at the first error. Inspect this screen and recover the remaining steps.")
	}
	s.results = append(s.results, results...)
	if len(oc.say) > 0 {
		s.res.Say = strings.Join(oc.say, " ")
	}
	if oc.escalate && !s.deep && s.a.Settings.DeepModel != "" {
		s.deep, s.model = true, s.a.Settings.DeepModel
	}
	if oc.acted > 0 {
		s.actedAt, s.slowOp, s.acted = time.Now(), oc.opSlow, true
	}
	switch {
	case oc.failed:
		s.doneFor = ""
		s.lookShot = s.frame(ctx) // use the latest state even if no pixels changed
	case oc.done && t.final:
		s.res.Done = true // finished: no need to look at the result
	case oc.done:
		s.doneFor = strings.Join(normWords(t.heard), " ")
	case oc.acted > 0 || oc.escalate:
		s.startAwait(ctx, t)
	}
}
