package agent

import (
	"context"
	"encoding/base64"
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
	Ticks       int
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
	return fmt.Sprintf("first words +%s, final +%s, first action %s, done %s after final, %d ticks",
		since(t.Start, t.FirstWords), since(t.Start, t.Final), first, since(t.Final, t.End), t.Ticks)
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
	res  Result
	err  error

	// loop goroutine only
	watcher   *screen.Watcher
	system    string
	msgs      []llm.Message
	prevTask  string
	prevSay   string
	prev      []string // previous partial's words, for the stable prefix
	stableN   int      // words both of the last two partials agree on
	sentN     int
	sentText  string
	sentFinal bool
	lastShot  *screen.Shot                // last frame the model saw
	warmShot  atomic.Pointer[screen.Shot] // frame written to the cache by prewarm
	needLook  bool                        // the model acted and is waiting to see the result
	actedAt   time.Time
	slowOp    bool // the last batch had an op that takes a while to show (launch, open)
	results   []string
	notes     []string
	localRan  bool
	localAct  Action
	acted     bool // the model has run actions in this session
	model     string
	deep      bool
	idle      int    // ticks after final with nothing done
	doneFor   string // transcript the model already called done (while speaking)
}

// StartLive starts a live session. Feed it with Hear; Wait returns the result.
func (a *Agent) StartLive(ctx context.Context, opts LiveOptions) *Session {
	a.mu.Lock()
	system := a.liveSystem
	if system == "" {
		system = a.system
	}
	s := &Session{
		a: a, ctx: ctx, opts: opts, system: system,
		prevTask: a.lastTask, prevSay: a.lastSay,
		inSig: make(chan struct{}, 1), done: make(chan struct{}),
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
	defer func() {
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
	maxTicks := s.a.Settings.MaxSteps * 2
	if maxTicks <= 0 {
		maxTicks = 50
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
		switch {
		case s.needLook:
			s.tick(ctx, s.awaitScreen(ctx), heard, final)
		case final && !s.sentFinal:
			if s.alreadyDone(heard) || s.localOnly(heard, final) {
				s.res.Done = true
				return
			}
			s.tick(ctx, s.frame(ctx), heard, final)
		case !final && s.stableN > s.sentN && s.stableN >= 2:
			s.tick(ctx, s.frame(ctx), heard, final)
		case final:
			s.res.Done = true
			return
		default:
			// Waiting for more words. If none come for a long while the
			// final transcript got lost somewhere: go with what we have.
			s.inMu.Lock()
			quiet := liveQuiet - time.Since(s.heardAt)
			s.inMu.Unlock()
			t := time.NewTimer(max(quiet, 0))
			select {
			case <-ctx.Done():
			case <-s.inSig:
			case <-t.C:
				if h, _ := s.input(); h != "" {
					s.Hear(h, true)
				} else {
					s.err = errors.New("nothing heard")
				}
			}
			t.Stop()
			if s.err != nil {
				return
			}
			continue
		}
		if s.err != nil || s.finished() {
			return
		}
		if s.timing.Ticks >= maxTicks {
			s.err = fmt.Errorf("stopped after %d steps", s.timing.Ticks)
			return
		}
	}
}

func (s *Session) finished() bool {
	return s.res.Done || (s.res.Say != "" && s.sentFinal && !s.needLook)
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

// absorb updates the stable prefix and runs local fast paths.
func (s *Session) absorb(heard string, final bool) {
	words := normWords(heard)
	if final {
		s.stableN = len(words)
	} else {
		n := 0
		for n < len(words) && n < len(s.prev) && words[n] == s.prev[n] {
			n++
		}
		if n > s.stableN {
			s.stableN = n
		}
		s.prev = words
	}
	if s.localRan || s.acted || heard == "" {
		return
	}
	// A leading clause handled without a model, the moment it is complete:
	// "open up Gmail in Chrome and ..." opens Gmail right away.
	stable := stablePrefix(heard, s.stableN)
	kind, act, whole := matchLocalClause(stable, final, s.a.Hands.Apps)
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
	s.localRan, s.localAct = true, act
	s.a.emit(Event{Kind: "state", State: "acting", Step: 0})
	s.a.emit(Event{Kind: "action", Op: act.Op, Summary: act.Summary()})
	s.mark(func(t *LiveTiming) {
		if t.FirstAction.IsZero() {
			t.FirstAction = time.Now()
		}
	})
	out, err := s.a.Hands.Exec(s.ctx, act, nil)
	s.slowOp, s.actedAt = true, time.Now()
	s.a.Hands.Rebaseline()
	if err != nil {
		s.notes = append(s.notes, fmt.Sprintf("Omadive already tried %q for you: ERROR %v", act.Line(), err))
		return
	}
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
	return s.doneFor != "" && strings.Join(normWords(heard), " ") == s.doneFor && !s.needLook
}

// stablePrefix returns heard cut to its first n words (keeping the text).
func stablePrefix(heard string, n int) string {
	locs := wordRe.FindAllStringIndex(heard, -1)
	if n >= len(locs) {
		return heard
	}
	if n <= 0 {
		return ""
	}
	return heard[:locs[n-1][1]]
}

var (
	reClause  = regexp.MustCompile(`(?i)^(.+?)(?:\s*[,;]\s*|\s+(?:and then|and|then)\s+)\S`)
	reBrowser = regexp.MustCompile(`(?i)\s+(?:in|on|with|using)\s+(?:the\s+|my\s+)?(?:google\s+)?(?:chrome|chromium|browser|brave|firefox)\b.*$`)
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
	clause = reBrowser.ReplaceAllString(clause, "")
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

// awaitScreen waits for the screen to respond to the last actions: the
// first frame that differs from what the model saw, once it stops changing.
// It gives up after a while (some actions show nothing).
func (s *Session) awaitScreen(ctx context.Context) *screen.Shot {
	limit := 1200 * time.Millisecond
	if s.slowOp {
		limit = 2500 * time.Millisecond
	}
	deadline := s.actedAt.Add(limit)
	base := s.lastShot
	var changed *screen.Shot
	settleBy := time.Time{}
	for {
		cctx, cancel := context.WithDeadline(ctx, time.Now().Add(2*time.Second))
		after := s.actedAt
		if changed != nil {
			after = changed.StartedAt.Add(time.Millisecond)
		}
		shot, err := s.watcher.After(cctx, after)
		cancel()
		if err != nil {
			return s.watcher.Latest()
		}
		now := time.Now()
		switch {
		case changed == nil && screen.Changed(base, shot, s.opts.Ignore...):
			changed, settleBy = shot, now.Add(600*time.Millisecond)
		case changed != nil && !screen.Changed(changed, shot, s.opts.Ignore...):
			return shot // stopped changing
		case changed != nil:
			changed = shot
			if now.After(settleBy) {
				return shot
			}
		case now.After(deadline):
			return shot
		}
		if _, final := s.input(); changed == nil && final != s.sentFinal && now.After(s.actedAt.Add(300*time.Millisecond)) {
			return shot // the user finished talking: tell the model now
		}
	}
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
	_, _ = s.a.complete(wctx, s.model, false, msgs, nil, llm.Handler{}, 1)
}

func imagePart(shot *screen.Shot, cache bool) llm.Part {
	p := llm.JPEG(base64.StdEncoding.EncodeToString(shot.JPEG))
	if cache {
		p.CacheControl = llm.Ephemeral
	}
	return p
}

// ---- ticks ----

// userMessage builds this tick's message: the frame first (so a prewarmed
// image is a cached prefix), then what's new in words and results.
func (s *Session) userMessage(ctx context.Context, shot *screen.Shot, heard string, final bool) llm.Message {
	var parts []llm.Part
	newFrame := shot != nil && (s.lastShot == nil || screen.Changed(s.lastShot, shot, s.opts.Ignore...))
	if newFrame {
		parts = append(parts, imagePart(shot, false))
	}
	var sb strings.Builder
	if s.timing.Ticks == 0 && s.prevTask != "" {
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
	s.notes, s.results = nil, nil
	s.sentText, s.sentFinal, s.sentN = heard, final, s.stableN
	if newFrame {
		s.lastShot = shot
	}
	parts = append(parts, llm.Part{Type: "text", Text: sb.String(), CacheControl: llm.Ephemeral})
	return llm.Message{Role: "user", Content: parts}
}

// rollCache keeps cache breakpoints on the system prompt and the newest two
// user messages (Anthropic allows four), and keeps only the newest
// screenshot: every image in the context adds ~350 ms before the first
// token on every call, cached or not, while re-reading a little text after
// a removed image costs next to nothing.
func (s *Session) rollCache() {
	users := 0
	seen := 0
	for i := len(s.msgs) - 1; i >= 0; i-- {
		parts, ok := s.msgs[i].Content.([]llm.Part)
		if !ok || s.msgs[i].Role != "user" {
			continue
		}
		users++
		for j := range parts {
			if users > 2 {
				parts[j].CacheControl = nil
			}
			if parts[j].Type == "image_url" {
				seen++
				if seen > 1 {
					parts[j] = llm.Text("[earlier screenshot]")
				}
			}
		}
	}
}

type tickOutcome struct {
	acted    int
	held     []string
	done     bool
	wait     bool
	escalate bool
	say      []string
	opSlow   bool
}

func (s *Session) tick(ctx context.Context, shot *screen.Shot, heard string, final bool) {
	if len(s.msgs) == 0 {
		s.msgs = []llm.Message{{Role: "system", Content: []llm.Part{{Type: "text", Text: s.system, CacheControl: llm.Ephemeral}}}}
	}
	s.msgs = append(s.msgs, s.userMessage(ctx, shot, heard, final))
	s.rollCache()
	s.mark(func(t *LiveTiming) { t.Ticks++ })
	step := s.timing.Ticks
	s.a.emit(Event{Kind: "step", Step: step, Model: s.model})
	s.a.emit(Event{Kind: "state", State: "thinking", Step: step})

	coords := s.lastShot
	queue := make(chan parsedLine, 64)
	var oc tickOutcome
	var results []string
	execDone := make(chan struct{})
	go func() {
		defer close(execDone)
		n := 0
		for pl := range queue {
			switch pl.kind {
			case lineDone:
				oc.done = true
				continue
			case lineWait:
				oc.wait = true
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
			case lineBad:
				results = append(results, "ignored line: "+pl.text)
				continue
			case lineAction:
			default:
				continue
			}
			act := pl.act
			if len(oc.held) > 0 || (!final && heldWhileSpeaking(act)) {
				oc.held = append(oc.held, act.Line())
				continue
			}
			if ctx.Err() != nil {
				continue
			}
			n++
			if oc.acted == 0 {
				s.a.emit(Event{Kind: "state", State: "acting", Step: step})
				s.mark(func(t *LiveTiming) {
					if t.FirstAction.IsZero() {
						t.FirstAction = time.Now()
					}
				})
			}
			oc.acted++
			ev := Event{Kind: "action", Op: act.Op, Summary: act.Summary()}
			if gx, gy, ok := PointerTarget(act, coords); ok {
				ev.X, ev.Y = &gx, &gy
			}
			s.a.emit(ev)
			out, err := s.a.Hands.Exec(ctx, act, coords)
			if err != nil {
				results = append(results, fmt.Sprintf("%s: ERROR %v", act.Line(), err))
			} else {
				results = append(results, fmt.Sprintf("%s: %s", act.Line(), out))
			}
			switch act.Op {
			case "launch", "open_url", "browser_navigate", "omarchy":
				oc.opSlow = true
			}
			switch act.Op {
			case "key", "launch", "omarchy", "open_url", "browser_navigate", "shell":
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
	out, err := s.a.complete(ctx, s.model, s.deep, s.msgs, nil, h, 1024)
	if err == nil {
		if l := split.Flush(); l != "" {
			queue <- parseLine(l)
		}
	}
	close(queue)
	<-execDone
	if err != nil {
		s.err = err
		return
	}
	if c := s.cause(); c != nil {
		s.err = c
		return
	}
	reply := strings.TrimSpace(out.Content)
	if reply == "" {
		reply = "wait"
	}
	s.msgs = append(s.msgs, llm.Message{Role: "assistant", Content: reply, ReasoningDetails: out.ReasoningDetails})

	if len(oc.held) > 0 {
		results = append(results, fmt.Sprintf("HELD until the user finishes speaking (write them again then if still wanted): %s", strings.Join(oc.held, "; ")))
	}
	s.results = results
	if len(oc.say) > 0 {
		s.res.Say = strings.Join(oc.say, " ")
	}
	if oc.escalate && !s.deep && s.a.Settings.DeepModel != "" {
		s.deep, s.model = true, s.a.Settings.DeepModel
	}
	if oc.acted > 0 {
		s.actedAt, s.slowOp, s.acted = time.Now(), oc.opSlow, true
	}
	acted := oc.acted > 0 || oc.escalate
	switch {
	case oc.done && final:
		s.res.Done = true
		s.needLook = false
	case oc.done:
		s.doneFor = strings.Join(normWords(heard), " ")
		s.needLook = false
	case acted:
		s.needLook = true
		s.idle = 0
	case final && oc.wait:
		s.idle++
		s.needLook = s.idle < 3
		if !s.needLook {
			s.res.Done = true
		}
		s.actedAt = time.Now()
	case final:
		// Nothing to do after the final transcript: an answer, a question,
		// or the model has nothing to add.
		s.needLook = false
		if len(oc.say) == 0 {
			s.res.Done = true
		}
	default:
		s.needLook = false // waiting for more words
	}
	if len(oc.held) > 0 {
		s.needLook = false // nothing new to see until the user finishes
	}
}
