package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/maphash"
	"image"
	"log"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
	"github.com/ribeck18/omadive/internal/voice"
)

type fastLoopSession interface {
	FastLoop() bool
}

type fastModeSetter interface {
	SetFastMode(bool)
}

func isFastSession(s stream.Session) bool {
	f, ok := s.(fastLoopSession)
	return ok && f.FastLoop()
}

func newRoutingID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("r-%d", time.Now().UnixNano())
}

func setDirectAlways(s *ipc.Status, provider string, on bool) {
	s.AlwaysLive = on
	if provider == "openrouter" {
		s.AlwaysOn = on
	}
}

func directFPS(cfg config.Config) float64 {
	fps := stream.FrameRate(cfg.Provider, cfg.StreamFPSMax)
	if fps <= 0 {
		fps = stream.FrameRate(cfg.Provider, config.Default().StreamFPSMax)
	}
	return fps
}

// directController serializes listening, typed requests and mic handoff. The owner
// of the tap is always the current run, even while its socket is connecting.
type directController struct {
	d          *Daemon
	ctx        context.Context
	key, model string
	routingID  string // random opaque ID, stable per daemon lifetime for OpenRouter sticky routing
	provider   stream.Provider
	memory     *stream.Memory // survives stops, pauses and reconnects
	newScreen  func(context.CancelCauseFunc) screen.Stream
	fastLoop   bool // production plain-command fast loop (OpenAI and OpenRouter)

	mu      sync.Mutex
	mic     microphone
	prompt  string
	always  bool
	current *directRun

	devTools bool                       // Chromium has its debug port open
	render   func(devTools bool) string // the prompt from its latest inputs, nil until known
}

type microphone interface {
	AudioTap(func([]byte))
}

type alwaysOnController interface {
	SetAlwaysOn(bool)
}

type voiceGenProvider interface {
	ListenGen() uint64
}

func newDirectController(ctx context.Context, d *Daemon) *directController {
	cfg := d.cfg
	p, _ := stream.NewProvider(cfg.Provider) // validated by config.Load
	always := cfg.AlwaysLive
	if cfg.Provider == "openrouter" {
		always = cfg.AlwaysOn
	}
	return &directController{
		ctx: ctx, d: d, key: cfg.ResolveProviderKey(), model: cfg.ProviderModel(), routingID: newRoutingID(),
		provider: p, always: always,
		fastLoop: cfg.Direct(),
		memory:   stream.NewMemory(),
		newScreen: func(cancel context.CancelCauseFunc) screen.Stream {
			return screen.NewStream(screen.StreamOptions{
				Options: d.shotOpts, FocusedMonitor: d.hypr.FocusedMonitor,
				FPSMax: directFPS(cfg), FPSIdle: cfg.StreamFPSIdle,
				Ignore: d.companionOn, OnError: func(err error) {
					if errors.Is(err, screen.ErrCaptureStopped) {
						cancel(err)
					}
					log.Printf("capture: %v", err)
				},
			})
		},
	}
}

func (d *Daemon) setPrompts(cheats string) {
	var catalog, fastCatalog string
	if d.hands != nil {
		catalog = d.hands.Catalog.Prompt()
		fastCatalog = d.hands.Catalog.FastPrompt()
	}
	d.mu.Lock()
	d.cheats, d.haveCheats = cheats, true
	preferences := d.cfg.DesktopContext
	d.mu.Unlock()
	if c := d.direct; c != nil {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.fastLoop {
			c.render = func(bool) string {
				return stream.FastPrompt(cheats, fastCatalog, preferences)
			}
		} else {
			c.render = func(devTools bool) string {
				return stream.DesktopPrompt(cheats, catalog, preferences, devTools)
			}
		}
		c.rebuildPrompt()
	}
}

// Under mu.
func (c *directController) rebuildPrompt() {
	if c.render != nil {
		c.setPrompt(c.render(c.devTools))
	}
}

func (c *directController) update(prompt string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setPrompt(prompt)
}

// Under mu.
func (c *directController) setPrompt(prompt string) {
	if c.fastLoop && prompt == c.prompt {
		return
	}
	c.prompt = prompt
	if r := c.current; r != nil {
		select {
		case <-r.updates:
		default:
		}
		r.updates <- prompt
	}
}

// syncFastMode applies the current openai_fast_mode to the live session.
func (c *directController) syncFastMode() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.current; r != nil {
		c.applyFastModeLocked(r.session)
	}
}

// applyFastModeLocked sets the paid tier on s from the latest d.cfg, which it
// reads itself, in order c.mu then d.mu. Connect and config reload both apply
// the tier here, so applications are serialized and the last one always sees
// the newest setting. A value read before a concurrent reload can never be
// applied after it. Under c.mu. SetFastMode must not block.
func (c *directController) applyFastModeLocked(s stream.Session) {
	setter, ok := s.(fastModeSetter)
	if !ok {
		return
	}
	c.d.mu.Lock()
	openai, fast := c.d.cfg.Provider == "openai", c.d.cfg.OpenAIFastMode
	c.d.mu.Unlock()
	if openai {
		setter.SetFastMode(fast)
	}
}

func (c *directController) kick() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.current; r != nil && r.screen != nil {
		r.screen.Kick()
	}
}

// Under c.mu. Lock order: c.mu -> d.mu.
func (c *directController) usesCloudPCMLocked() bool {
	c.d.mu.Lock()
	cfg := c.d.cfg
	c.d.mu.Unlock()
	return usesCloudPCM(cfg)
}

// Under c.mu.
func (c *directController) setLocalAlwaysOnLocked(on bool) {
	if c.mic == nil {
		return
	}
	if ctrl, ok := c.mic.(alwaysOnController); ok {
		ctrl.SetAlwaysOn(on)
	}
}

func (c *directController) voiceReady(m microphone) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mic = m
	if c.always && c.current == nil {
		if !c.begin("").OK {
			c.always = false
			if !c.usesCloudPCMLocked() {
				c.setLocalAlwaysOnLocked(false)
			}
		}
	} else if !c.usesCloudPCMLocked() {
		c.setLocalAlwaysOnLocked(false)
	}
}

func (c *directController) live(enabled *bool) ipc.Reply {
	c.mu.Lock()
	defer c.mu.Unlock()
	on := !c.always
	if enabled != nil {
		on = *enabled
	}
	if !on {
		c.always = false
		c.stop(errStopped)
		c.idle()
	} else if !c.always || c.current == nil {
		c.always = true
		// The control socket is ready before the audio engine. voiceReady
		// starts a queued listener as soon as there is a microphone.
		if c.mic != nil {
			if reply := c.begin(""); !reply.OK {
				c.always = false
				return reply
			}
		}
	}
	return ipc.Reply{OK: true, Enabled: &on}
}

func (c *directController) idle() {
	c.d.setState("idle", func(s *ipc.Status) {
		setDirectAlways(s, s.Provider, false)
		s.StreamConnected, s.StreamFPS, s.Hearing = false, 0, false
	})
}

func (c *directController) fail(msg string) {
	log.Print(msg)
	c.d.setState("error", func(s *ipc.Status) {
		setDirectAlways(s, s.Provider, false)
		s.StreamConnected, s.StreamFPS, s.Hearing = false, 0, false
		s.Error = msg
	})
	c.d.server.Publish(ipc.Event{Type: "error", Message: msg})
}

func redactSecret(msg, key string) string {
	if key == "" {
		return msg
	}
	msg = strings.ReplaceAll(msg, url.QueryEscape(key), "[redacted]")
	return strings.ReplaceAll(msg, key, "[redacted]")
}

// Under mu. An idle listener is not active, nor is a task the user paused by
// taking the pointer.
func (c *directController) syncUsageLocked() {
	r := c.current
	c.d.usage.setActive(r != nil && !r.ready && !r.paused && r.ctx.Err() == nil, time.Now())
}

func (c *directController) stop(cause error) {
	if r := c.current; r != nil {
		r.cancel(cause)
		c.syncUsageLocked()
		if !r.cloudPCM {
			r.disableLocalVoiceLocked()
		} else if c.mic != nil {
			c.mic.AudioTap(nil)
		}
	}
}

func (c *directController) shutdown() {
	c.mu.Lock()
	c.always = false
	c.stop(errShutdown)
	r := c.current
	c.mu.Unlock()
	if r != nil {
		<-r.finished
	}
}

func (c *directController) ask(text string) ipc.Reply {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.begin(text)
}

// begin starts the always-on listener, or sends one typed command. A typed
// command while paused must never implicitly turn the microphone back on.
func (c *directController) begin(text string) ipc.Reply {
	d := c.d
	if c.ctx.Err() != nil {
		return ipc.Reply{Error: "daemon shutting down"}
	}
	if agent.IsStop(text) {
		c.always = false
		c.stop(errStopped)
		c.idle()
		return ipc.Reply{OK: true}
	}
	hint := d.setupHint()
	if hint == "" && text == "" && c.mic == nil {
		hint = "microphone not ready"
	}
	if hint != "" {
		d.fail(hint)
		return ipc.Reply{Error: hint}
	}

	prev := c.current
	why := errListen
	if text != "" {
		why = errTyped
		if !d.cfg.Direct() {
			log.Print(heardLine(d.cfg.Provider, stream.Heard{Text: text, Typed: true}))
		}
		d.server.Publish(ipc.Event{Type: "transcript", Text: text, Final: true})
		if prev != nil && prev.continuous && prev.ready && !prev.localUtterance && len(prev.text) == 0 && prev.ctx.Err() == nil && d.snapshot().StreamConnected {
			prev.ready = false
			c.syncUsageLocked()
			prev.lastActivity = time.Now()
			if !prev.cloudPCM {
				prev.cycleLocalVoiceLocked()
			}
			if prev.armTask != nil {
				prev.armTask()
			}
			prev.text <- text
			d.setState("thinking", func(s *ipc.Status) { s.Transcript, s.Reply, s.Step, s.Hearing = text, "", 0, false })
			return ipc.Reply{OK: true}
		}
	}
	c.stop(why)
	ctx, cancel := context.WithCancelCause(c.ctx)
	cloudPCM := c.usesCloudPCMLocked()
	r := &directRun{
		directController: c, ctx: ctx, cancel: cancel, finished: make(chan struct{}),
		continuous: c.always && c.mic != nil, cloudPCM: cloudPCM, updates: make(chan string, 1),
		lastActivity: time.Now(), ready: text == "",
		text: make(chan string, 1), audio: make(chan agent.AudioChunk, 400),
	}
	c.current = r
	c.syncUsageLocked()
	state := "listening"
	if text != "" {
		state = "thinking"
		r.text <- text
	}
	if r.continuous && r.cloudPCM {
		c.mic.AudioTap(r.enqueue)
	}
	d.setState(state, func(s *ipc.Status) {
		s.Transcript, s.Reply, s.Step = text, "", 0
		s.StreamConnected, s.StreamFPS, s.Hearing = false, 0, false
		setDirectAlways(s, s.Provider, r.continuous)
	})
	go r.run(prev)
	return ipc.Reply{OK: true}
}

type directRun struct {
	loop agent.StreamSession
	*directController
	ctx           context.Context
	cancel        context.CancelCauseFunc
	finished      chan struct{}
	continuous    bool
	cloudPCM      bool // true only for OpenAI or OpenRouter Inworld (or test Gemini); false for local/Deepgram
	audio         chan agent.AudioChunk
	text, updates chan string
	frames        atomic.Int64

	// Protected by controller.mu.
	lastActivity    time.Time
	ready, speaking bool
	paused          bool
	waiting         bool
	waitSince       time.Time
	session         stream.Session
	sessionCtx      context.Context
	localListening  bool
	localUtterance  bool
	voiceGen        uint64
	progress        *progress // of this session, nil between connections
	armTask         func()
	screen          screen.Stream
}

// Under c.mu.
func (r *directRun) enableLocalVoiceLocked() {
	r.localListening = true
	r.localUtterance = false
	r.setLocalAlwaysOnLocked(true)
	if gen, ok := r.mic.(voiceGenProvider); ok {
		r.voiceGen = gen.ListenGen()
	}
}

// Under c.mu.
func (r *directRun) disableLocalVoiceLocked() {
	r.localListening = false
	r.localUtterance = false
	r.setLocalAlwaysOnLocked(false)
	if gen, ok := r.mic.(voiceGenProvider); ok {
		r.voiceGen = gen.ListenGen()
	}
}

// Under c.mu. Cycles local listening to advance ListenGen and discard any
// buffered pre-typed speech while keeping spoken stop/follow-up armed.
func (r *directRun) cycleLocalVoiceLocked() {
	r.localUtterance = false
	r.setLocalAlwaysOnLocked(false)
	if r.localListening {
		r.setLocalAlwaysOnLocked(true)
	}
	if gen, ok := r.mic.(voiceGenProvider); ok {
		r.voiceGen = gen.ListenGen()
	}
}

func (c *directController) onVoice(ev voice.Event) {
	c.mu.Lock()
	r := c.current
	if r == nil || !r.continuous || r.cloudPCM || !r.localListening || r.ctx.Err() != nil {
		c.mu.Unlock()
		return
	}
	if ev.Gen != 0 && r.voiceGen != 0 && ev.Gen != r.voiceGen {
		c.mu.Unlock()
		return
	}
	sender, ok := r.session.(stream.TranscriptSender)
	sctx := r.sessionCtx
	if !ok || sctx == nil || sctx.Err() != nil {
		c.mu.Unlock()
		return
	}
	c.d.mu.Lock()
	liveLoop := c.d.cfg.LiveLoop
	provider := c.d.cfg.Provider
	c.d.mu.Unlock()

	var (
		sendKind stream.EventKind
		sendText string
		doSend   bool
	)
	// Publish UI status/captions while holding c.mu so a stale voice event can
	// never overwrite a concurrent stop, reconnect, or typed ask transcript.
	switch ev.Type {
	case voice.Hearing:
		on := ev.Value > 0
		if on {
			r.localUtterance = true
			sendKind, doSend = stream.EventSpeechStart, true
			c.d.setState("", func(s *ipc.Status) { s.Hearing = s.AlwaysLive })
		} else {
			if r.localUtterance {
				r.localUtterance = false
				sendKind, doSend = stream.EventSpeechEnd, true
			}
			c.d.setState("", func(s *ipc.Status) { s.Hearing = false })
		}
	case voice.Partial:
		text := strings.TrimSpace(ev.Text)
		if text == "" || !r.localUtterance {
			c.mu.Unlock()
			return
		}
		if liveLoop {
			sendKind, sendText, doSend = stream.EventLiveTranscript, text, true
		} else {
			// live_loop=false suppresses partial execution while keeping live
			// captions until the finalized Heard transcript commits.
			c.d.server.Publish(ipc.Event{Type: "transcript", Text: text})
			c.d.setState("", func(s *ipc.Status) { s.Transcript = text })
		}
	case voice.Heard:
		if !r.localUtterance {
			c.mu.Unlock()
			return
		}
		r.localUtterance = false
		c.d.setState("", func(s *ipc.Status) { s.Hearing = false })
		text := strings.TrimSpace(ev.Text)
		if text == "" {
			sendKind, doSend = stream.EventSpeechEnd, true
		} else {
			sendKind, sendText, doSend = stream.EventTranscript, text, true
		}
	}
	c.mu.Unlock()

	if doSend {
		if err := sender.SendTranscript(sctx, sendKind, sendText); err != nil && sctx.Err() == nil {
			log.Printf("stream %s transcript: %v", provider, err)
		}
	}
}

var errAudioStalled = errors.New("audio stream stalled")

func (r *directRun) enqueue(pcm []byte) {
	select {
	case r.audio <- agent.AudioChunk{PCM: pcm}:
	default:
		// Reconnect on a fresh queue rather than splicing fragments of speech.
		r.cancel(errAudioStalled)
	}
}

func (r *directRun) run(prev *directRun) {
	defer close(r.finished)
	if prev != nil {
		<-prev.finished // never overlap desktop actions or cursor ownership
	}
	var err error
	if r.ctx.Err() == nil {
		err = r.serve()
	}
	if err == nil && r.ctx.Err() == nil {
		r.d.settleDrive()
	} else {
		r.d.endDrive()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	fatal, rejected := stream.ProviderRejection(r.d.cfg.Provider, err)
	if rejected {
		err = fatal
	}
	if cause := context.Cause(r.ctx); cause != nil && !(rejected && errors.Is(cause, errAudioStalled)) {
		err = cause
		rejected = false
	}
	if errors.Is(err, context.Canceled) && r.directController.ctx.Err() != nil {
		err = errShutdown // the daemon's context can end before shutdown runs
	}
	logStopped(r.d.cfg.Provider, err)
	r.cancel(nil)
	if r.current != r {
		return
	}
	r.current = nil
	r.syncUsageLocked()
	if r.mic != nil {
		if r.cloudPCM {
			r.mic.AudioTap(nil)
		} else {
			r.disableLocalVoiceLocked()
		}
	}
	// Physical takeback ends the task, not the listener. Explicit stop,
	// shutdown, compositor cancellation and permanent provider rejections never
	// take this path.
	if !rejected && r.always && r.directController.ctx.Err() == nil && !errors.Is(err, screen.ErrCaptureStopped) &&
		(!r.continuous || errors.Is(err, agent.ErrUserMoved) || errors.Is(err, errAudioStalled) || errors.Is(err, agent.ErrVoiceStop)) {
		if r.mic == nil {
			r.idle() // voiceReady will activate the configured listener
		} else if !r.begin("").OK {
			r.always = false
		}
		return
	}
	r.always = false
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, agent.ErrUserMoved) {
		r.fail(redactSecret(friendly(err), r.key))
		return
	}
	r.idle()
}

const (
	typedIdleTimeout = 30 * time.Second
	maxWaitIdleGrace = time.Hour + typedIdleTimeout
)

const (
	// A frame is reported just after it was sent, when a look at it may have
	// begun already. The fast loop leaves more time than this between looks.
	frameSlack = 250 * time.Millisecond
	// It skips a change that reverts this soon after a look.
	flickerGap = time.Second
	// Enough to find the frame of the last look once the screen is still.
	frameHistory = 64
)

var frameSeed = maphash.MakeSeed()

// progress tells a typed request that is watching the screen, or still being
// typed out, from one that hangs. Sessions report decisions with their own
// lock held, and the meter asks with the controller locked. So mu is a leaf.
// Nothing that takes another lock of the daemon or session may run under it.
type progress struct {
	mu   sync.Mutex
	last time.Time // latest finished decision or typed piece

	// The model looked and chose to wait. A still screen gets no further
	// looks, so silence is fine for as long as it stays that way. A new
	// screen gets one, and its decision is due.
	watching bool
	due      time.Time // since when a decision is, zero if none
	looked   time.Time // when the newest look that chose to wait began

	began  time.Time // first frame, no look can be older
	frames []sentScreen
	typing map[string]*typedText
}

type sentScreen struct {
	sum uint64
	at  time.Time
}

type typedText struct {
	text *stream.TextStream
	size int
}

// decided takes any report for OnDecision. Only a completed look can end in
// waiting. A cancelled sibling or the usage of a drained lane says nothing
// about the request.
func (p *progress) decided(m stream.DecisionTiming) {
	if m.Revision != 0 {
		return
	}
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	switch m.Outcome {
	case "completed":
	case "failed":
		// Another look is running or about to, or the session ends.
		if p.watching && p.due.IsZero() {
			p.due = now
		}
		return
	default:
		return
	}
	p.last = now
	escalated := len(m.Calls) == 1 && m.Calls[0] == "escalate"
	switch {
	case m.Transport == "preview": // a close-up for an action in progress
	case m.Relaunched:
		p.watching, p.due = true, now // explicit escalate immediately starts another look
	case m.Dropped == "yield", escalated && (m.Effort == "low" || m.Effort == "medium"):
		// Escalating only raises the effort from none. At low or medium that
		// is the same as waiting.
		p.watching = true
		for _, at := range []time.Time{now.Add(-m.Elapsed), p.began} {
			if at.After(p.looked) {
				p.looked = at
			}
		}
		if n := len(p.frames); n == 0 || p.seen(p.frames[n-1].sum) {
			p.due = time.Time{}
		} else {
			p.due = now
		}
	case escalated:
		p.watching, p.due = true, now // looks again right away
	default:
		p.watching = false
	}
}

// Under mu. Reports whether the newest look could have been at this screen.
func (p *progress) seen(sum uint64) bool {
	return slices.ContainsFunc(p.frames, func(f sentScreen) bool {
		return f.sum == sum && f.at.Sub(p.looked) <= frameSlack
	})
}

// frame follows what was sent. Heartbeats repeat the same pixels.
func (p *progress) frame(jpeg []byte) {
	sum, now := maphash.Bytes(frameSeed, jpeg), time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.frames)
	if n == 0 {
		p.began = now
	} else if p.frames[n-1].sum == sum {
		return
	}
	if p.watching {
		if now.Sub(p.looked) < flickerGap && p.seen(sum) {
			p.due = time.Time{}
		} else if p.due.IsZero() {
			p.due = now
		}
	}
	if n == frameHistory {
		p.frames = slices.Delete(p.frames, 0, 1)
	}
	p.frames = append(p.frames, sentScreen{sum, now})
}

// acting ends the watch, before the action runs and so before any look that
// follows it.
func (p *progress) acting(id string, text *stream.TextStream) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.watching = false
	if text != nil {
		if p.typing == nil {
			p.typing = make(map[string]*typedText)
		}
		p.typing[id] = &typedText{text: text}
	}
}

func (p *progress) acted(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.typing, id)
}

// piece is called before each piece of a streamed text is typed. That can
// take longer than writing it did.
func (p *progress) piece() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.typing) > 0 {
		p.last = time.Now()
	}
}

// interrupted forgets the watch. The next look decides again.
func (p *progress) interrupted() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.watching = false
}

// activity returns when the request last made progress, now if it is fine as
// it is, and zero if there is nothing to go by.
func (p *progress) activity(now time.Time) time.Time {
	if p == nil {
		return time.Time{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, t := range p.typing {
		if n := len(t.text.Written()); n > t.size {
			t.size, p.last = n, now
		}
	}
	switch {
	case !p.watching || p.last.After(p.due) && !p.due.IsZero():
		return p.last
	case p.due.IsZero():
		return now
	}
	return p.due
}

// The idle timeout applies only to a single typed request while paused.
// Intentional timed waits (up to 1h), holds, and user mouse pauses suspend
// the 30s idle cutoff until control returns. Watching the screen and typing
// out a long text go on for as long as progress sees them do so.
func (r *directRun) meter(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			dt := now.Sub(last)
			fps := float64(r.frames.Swap(0)) / dt.Seconds()
			last = now
			r.mu.Lock()
			if r.current != r || ctx.Err() != nil {
				r.mu.Unlock()
				return
			}
			if !r.continuous {
				if at := r.progress.activity(now); at.After(r.lastActivity) {
					r.lastActivity = at
				}
				switch {
				case r.paused:
					r.lastActivity = now
					if r.waiting {
						r.waitSince = r.waitSince.Add(dt)
					}
				case r.waiting && now.Sub(r.waitSince) < maxWaitIdleGrace:
					r.lastActivity = now
				case now.Sub(r.lastActivity) >= typedIdleTimeout:
					r.cancel(errIdle)
					r.mu.Unlock()
					return
				}
			}
			r.d.setState("", func(s *ipc.Status) { s.StreamFPS = fps })
			r.mu.Unlock()
		}
	}
}

// serve reconnects the listener even after a long outage. A disconnected
// microphone must never queue a stale command for the next session.
func (r *directRun) serve() error {
	go r.meter(r.ctx)
	var resume string
	var attempts int
	for {
		if err := context.Cause(r.ctx); err != nil {
			return err
		}
		start := time.Now()
		rotated, err := r.connect(&resume)
		if err == nil {
			r.d.settleDrive()
		} else {
			r.d.endDrive()
		}
		if r.ctx.Err() != nil || errors.Is(err, agent.ErrVoiceStop) || errors.Is(err, agent.ErrUserMoved) || errors.Is(err, screen.ErrCaptureStopped) || err == nil {
			return err
		}
		if fatal, ok := stream.ProviderRejection(r.d.cfg.Provider, err); ok {
			return fatal
		}
		if !r.continuous && (resume == "" || attempts >= 4) {
			return fmt.Errorf("stream interrupted: %w", err)
		}
		r.mu.Lock()
		if r.current != r || r.ctx.Err() != nil {
			r.mu.Unlock()
			return context.Canceled
		}
		if r.continuous {
			if r.cloudPCM {
				r.mic.AudioTap(nil)
				r.audio = make(chan agent.AudioChunk, cap(r.audio))
			} else {
				r.disableLocalVoiceLocked()
			}
		}
		if r.speaking {
			resume = "" // don't resume a partially heard request
		}
		r.speaking, r.ready = false, len(r.text) == 0
		r.paused, r.waiting = false, false
		r.screen = nil
		r.syncUsageLocked()
		if time.Since(start) > 30*time.Second {
			attempts = 0
		}
		wait := 250 * time.Millisecond << min(attempts, 6)
		if rotated && attempts == 0 {
			wait = 0
		}
		attempts++
		if !rotated {
			logStopped(r.d.cfg.Provider, err)
		}
		log.Printf("stream reconnect in %s: %v", wait, err)
		if !rotated {
			r.d.setState("error", func(s *ipc.Status) { s.Error = "Reconnecting: " + friendly(err) })
		}
		r.mu.Unlock()
		select {
		case <-time.After(wait):
		case <-r.ctx.Done():
			return context.Cause(r.ctx)
		}
	}
}

// connect owns the media resources for exactly one socket. Capture warms
// concurrently with setup, and is restarted on reconnect even on a static UI.
func (r *directRun) connect(resume *string) (rotated bool, err error) {
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	capture := r.newScreen(r.cancel)
	if err := capture.Start(ctx); err != nil {
		return false, err
	}
	defer capture.Close()
	r.mu.Lock()
	r.screen = capture
	r.mu.Unlock()

	r.d.mu.Lock()
	cfg := r.d.cfg
	r.d.mu.Unlock()

	var devTools bool
	if !r.fastLoop {
		devTools = r.d.devToolsUp(ctx)
		r.setDevTools(devTools)
	}
	r.mu.Lock()
	prompt := r.prompt
	select {
	case <-r.updates: // already part of this prompt
	default:
	}
	r.mu.Unlock()
	if r.fastLoop && prompt == "" {
		var fastCatalog string
		if r.d.hands != nil {
			fastCatalog = r.d.hands.Catalog.FastPrompt()
		}
		prompt = stream.FastPrompt("", fastCatalog, cfg.DesktopContext)
	}
	live, logged := new(progress), logDecision(cfg.Provider)
	stt := cfg.STTProviderName()
	liveTranscription := r.continuous && (cfg.Provider == "openai" || (cfg.Provider == "openrouter" && stt == "inworld"))
	scfg := stream.SessionConfig{
		APIKey:            r.key,
		Model:             r.model,
		SystemPrompt:      prompt,
		ResumeHandle:      *resume,
		LiveTranscription: liveTranscription,
		OpenAIFastMode:    cfg.Provider == "openai" && cfg.OpenAIFastMode,
		Memory:            r.memory,
		OnDecision: func(m stream.DecisionTiming) {
			live.decided(m)
			r.d.usage.decision(m)
			logged(m)
		},
		OnHeard:       logHeard(cfg.Provider),
		OnSpeechUsage: r.d.usage.speech,
	}
	if cfg.Provider == "openrouter" {
		scfg.BaseURL = cfg.BaseURL
		scfg.STTProvider = stt
		scfg.DeepModel = cfg.DeepModel
		scfg.Reasoning = cfg.Reasoning
		scfg.DeepReasoning = cfg.DeepEffort
		scfg.ProviderSort = cfg.ProviderSort
		scfg.RoutingID = r.routingID
		scfg.ProviderOrder = slices.Clone(cfg.ProviderOrder)
	}
	if r.fastLoop {
		scfg.ParseCommand = agent.ParseFastCommand
		scfg.LocalCommand = func(text string) (stream.Event, bool) {
			var apps []agent.App
			if r.d.hands != nil {
				apps = r.d.hands.Apps
			}
			return agent.LocalFastCommand(text, apps)
		}
	} else {
		scfg.Tools = stream.DesktopTools(cfg.Provider, devTools)
	}
	s, err := r.provider.Connect(ctx, scfg)
	if err != nil {
		// A rejected handle must not strand an always-live listener.
		// A fresh session will require new input before it can act.
		if r.continuous {
			*resume = ""
		}
		return false, err
	}
	defer func() {
		s.Close()
		// The last charges can follow. Nothing waits for them, but status
		// has no ticker once a run has ended.
		if w, ok := s.(interface{ WaitClosed() }); ok {
			go func() {
				w.WaitClosed()
				r.d.setState("", nil)
			}()
		}
	}()
	r.mu.Lock()
	r.session, r.sessionCtx, r.progress = s, ctx, live
	r.applyFastModeLocked(s) // the latest setting, not the one read before dialing
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		if r.session == s {
			r.session, r.sessionCtx, r.progress = nil, nil, nil
		}
		r.mu.Unlock()
	}()
	fastSession := isFastSession(s)
	r.connected(true)
	defer r.connected(false)
	log.Printf("stream %s listening microphone=%t devtools=%t", cfg.Provider, r.continuous, devTools)
	if !r.fastLoop && !fastSession {
		go r.watchDevTools(ctx, s, devTools)
	}

	// Only watch the pointer while a task owns the desktop. Moving the
	// mouse during idle listening must never disconnect or pause a warm session.
	var pointerActivity chan struct{}
	if fastSession {
		pointerActivity = make(chan struct{}, 1)
	}
	drainActivity := func() {
		if pointerActivity == nil {
			return
		}
		select {
		case <-pointerActivity:
		default:
		}
	}
	var watchMu sync.Mutex
	var stopWatch context.CancelFunc
	disarm := func() {
		watchMu.Lock()
		stop := stopWatch
		stopWatch = nil
		watchMu.Unlock()
		if stop != nil {
			stop()
		}
		drainActivity()
	}
	arm := func() {
		watchMu.Lock()
		if stopWatch != nil || ctx.Err() != nil {
			watchMu.Unlock()
			return
		}
		watch, stop := context.WithCancel(ctx)
		stopWatch = stop
		watchMu.Unlock()
		if fastSession {
			drainActivity()
			ch := r.d.watchPointerActivity(watch)
			go func() {
				for {
					select {
					case <-watch.Done():
						return
					case _, ok := <-ch:
						if !ok {
							return
						}
						select {
						case pointerActivity <- struct{}{}:
						default:
						}
					}
				}
			}()
			return
		}
		go r.d.watchMouse(watch, func(cause error) {
			watchMu.Lock()
			defer watchMu.Unlock()
			if watch.Err() == nil {
				r.cancel(cause)
			}
		})
	}
	defer disarm()
	var transcript, captionID string
	// OpenAI and OpenRouter sessions report every final transcript themselves.
	// Gemini only streams pieces of text, so log what they add up to.
	heard := func() {
		if !cfg.Direct() && transcript != "" {
			log.Print(heardLine(cfg.Provider, stream.Heard{ID: captionID, Text: transcript}))
		}
		transcript = ""
	}
	loop := &r.loop
	if *resume == "" {
		loop.ResumeActive = false
	}
	loop.Session, loop.Screen, loop.Hands = s, capture, r.d.hands
	loop.Audio, loop.Text, loop.Updates = r.audio, r.text, r.updates
	loop.MaxSteps = cfg.MaxSteps
	loop.GroundClicks = cfg.Direct()
	loop.PointerActivity = nil
	loop.OnPause = nil
	loop.CapturePoint = nil
	loop.FreshFrame = nil
	if loop.GroundClicks && r.d.hypr != nil {
		loop.FocusedWindow = func() (*hypr.Window, error) {
			live.piece()
			return r.d.hypr.ActiveWindow()
		}
		loop.CaptureLabel = r.captureLabel
		loop.OwnAreas = r.d.companionOn
		loop.IgnoreTarget = func(shot *screen.Shot, x, y float64) bool {
			for _, box := range r.d.companionOn(shot.Monitor) {
				if image.Pt(int(x), int(y)).In(box) {
					return true
				}
			}
			return false
		}
	}
	if fastSession {
		loop.PointerActivity = pointerActivity
		loop.OnPause = func(paused bool) {
			if ctx.Err() != nil {
				return
			}
			r.mu.Lock()
			if paused && r.ready {
				r.mu.Unlock()
				return
			}
			r.paused = paused
			if !r.ready { // or a resumed task, which never pauses here
				r.syncUsageLocked()
			}
			r.lastActivity = time.Now()
			speaking, ready := r.speaking, r.ready
			r.mu.Unlock()
			if paused {
				live.interrupted()
				r.d.endDrive()
				r.d.setState("paused", nil)
				return
			}
			if r.d.hands != nil && r.d.hands.Pointer != nil {
				r.d.hands.Rebaseline()
			}
			if !ready {
				state := "thinking"
				if speaking {
					state = "listening"
				}
				r.d.setState(state, nil)
			}
		}
		if r.d.hypr != nil || r.d.focusedMon != nil {
			loop.CapturePoint = r.capturePoint
			loop.FreshFrame = r.freshFrame
		}
		r.mu.Lock()
		r.armTask = arm
		taskActive := !r.ready || len(r.text) > 0 || loop.ResumeActive
		if taskActive && r.current == r && ctx.Err() == nil {
			r.d.usage.setActive(true, time.Now()) // a resumed task may be marked ready
		}
		r.mu.Unlock()
		defer func() {
			r.mu.Lock()
			r.armTask = nil
			r.mu.Unlock()
		}()
		if taskActive {
			arm()
		}
	}
	loop.FrameInterval = time.Duration(float64(time.Second) / directFPS(cfg))
	loop.OnFrame = func(shot *screen.Shot) {
		r.frames.Add(1)
		if !r.continuous {
			live.frame(shot.JPEG)
		}
	}
	loop.OnStream = func(e stream.Event) {
		if ctx.Err() != nil {
			return
		}
		switch e.Kind {
		case stream.EventGoAway, stream.EventResume:
			*resume = e.ResumeHandle
			rotated = e.Kind == stream.EventGoAway
		case stream.EventSpeechStart, stream.EventToolCancel:
			if len(e.IDs) > 0 {
				return
			}
			if !e.Continues {
				// Work that goes on after a pause must stay under the
				// user's control, so keep watching the pointer for it.
				disarm()
				r.mu.Lock()
				r.paused, r.waiting = false, false
				r.mu.Unlock()
				r.d.settleDrive()
				if e.Kind != stream.EventSpeechStart {
					r.d.setState("idle", nil)
				}
			}
			heard()
			if e.Kind == stream.EventSpeechStart {
				r.mu.Lock()
				r.speaking, r.ready, r.lastActivity = true, false, time.Now()
				r.syncUsageLocked()
				paused := r.paused
				r.mu.Unlock()
				if fastSession {
					arm()
				}
				if !paused {
					r.d.setState("listening", nil)
				}
			}
		case stream.EventSpeechEnd:
			r.mu.Lock()
			r.lastActivity, r.speaking = time.Now(), false
			paused := r.paused
			r.mu.Unlock()
			if !paused {
				r.d.setState("thinking", nil)
			}
		case stream.EventLiveUnavailable:
			log.Printf("stream %s live transcription unavailable, waiting for final transcription: %v", cfg.Provider, e.Err)
		case stream.EventLiveTranscript:
			r.d.server.Publish(ipc.Event{Type: "transcript", Text: e.Text})
			r.d.setState("", func(st *ipc.Status) { st.Transcript = e.Text })
		case stream.EventTranscript:
			r.mu.Lock()
			if !r.ready || e.ID == "" && !e.Final {
				r.ready, r.lastActivity = false, time.Now()
				r.syncUsageLocked()
			}
			active := !r.ready
			r.mu.Unlock()
			if fastSession && active {
				arm()
			}
			if e.Final || e.ID != captionID {
				transcript = e.Text
			} else {
				transcript += e.Text
			}
			captionID = e.ID
			r.d.server.Publish(ipc.Event{Type: "transcript", Text: transcript, Final: e.Final})
			r.d.setState("", func(st *ipc.Status) { st.Transcript = transcript })
			if e.Final {
				heard()
			}
		case stream.EventToolCall:
			live.acting(e.ID, e.Typing)
		case stream.EventTurnEnd:
			if e.Live == 0 {
				heard()
			}
		}
	}
	completed := atomic.Bool{}
	loop.OnEvent = func(e agent.Event) {
		if ctx.Err() != nil {
			return
		}
		r.mu.Lock()
		if !r.ready {
			r.lastActivity = time.Now()
		}
		if e.Kind == "action" && (e.Op == "wait" || e.Op == "hold_key" || e.Op == "hold_button") {
			r.waiting = true
			r.waitSince = time.Now()
		}
		completing := e.Kind == "done" && !r.speaking
		if completing {
			// Ready, the watch and idle change together under the controller
			// lock. A typed begin that sees ready reuses the session and arms
			// its own watch, so a late disarm must never undo that, and idle
			// must never overwrite its thinking. Lock order is controller,
			// then watch; the watch callback only cancels the context.
			r.ready = true
			r.paused = false
			r.syncUsageLocked()
			r.waiting = false
			disarm()
			r.d.setState("idle", nil)
		}
		r.mu.Unlock()
		if completing {
			r.d.settleDrive()
			if !r.continuous {
				completed.Store(true)
				cancel()
			}
			return
		}
		if e.Kind == "state" && e.State == "acting" && (fastSession || cfg.StopOnMouseMove) {
			arm()
		}
		r.d.onAgentEvent(e)
	}
	loop.OnTiming = func(t agent.StreamTiming) {
		live.acted(t.ID)
		r.mu.Lock()
		r.waiting = false
		if !r.ready {
			r.lastActivity = time.Now()
		}
		r.mu.Unlock()
		var capture, inference time.Duration
		if !t.FrameSent.IsZero() {
			capture, inference = t.FrameSent.Sub(t.FrameStarted), t.Received.Sub(t.FrameSent)
		}
		var speech string
		if t.SpeechToAction > 0 {
			speech = fmt.Sprintf(" speech-to-action=%s during-speech=%t", t.SpeechToAction.Round(time.Millisecond), t.DuringSpeech)
			if t.AfterSpeech > 0 {
				speech += fmt.Sprintf(" after-speech=%s", t.AfterSpeech.Round(time.Millisecond))
			}
		}
		log.Printf("stream %s tool=%q op=%s args=%q capture-to-send=%s frame-to-call=%s exec=%s success=%t early=%t method=%s failure=%s duplicate=%t%s%s",
			cfg.Provider, t.Name, t.Operation, t.Arguments, capture.Round(time.Millisecond), inference.Round(time.Millisecond),
			t.Executed.Sub(t.Received).Round(time.Microsecond), t.Err == nil, t.Early, t.Targeting, t.Failure, t.Replayed, speech, waitFields(t.Wait))
	}
	err = loop.Run(ctx)
	heard()
	if completed.Load() {
		return false, nil
	}
	return rotated, err
}

// Keep the regular video stream compact. Small text on HiDPI monitors
// needs extra detail only during a local lookup and its pre-press check.
func (r *directRun) captureLabel(ctx context.Context, mon hypr.Monitor) (*screen.Shot, error) {
	current, err := r.d.focusedMonitor()
	if err != nil || current != mon {
		return nil, errors.New("focused output changed during lookup")
	}
	return screen.Snapshot(ctx, mon, screen.Options{MaxWidth: 2560, MaxHeight: 1600})
}

// capturePoint captures a fresh JPEG frame matching the stream codec and
// dimensions for direct point checks, validating monitor focus before and after.
func (r *directRun) capturePoint(ctx context.Context, mon hypr.Monitor) (*screen.Shot, error) {
	current, err := r.d.focusedMonitor()
	if err != nil || current != mon {
		return nil, errors.New("focused output changed during point capture")
	}
	shot, err := r.d.snapshotJPEG(ctx, mon, r.d.shotOpts)
	if err != nil {
		return nil, err
	}
	after, err := r.d.focusedMonitor()
	if err != nil || after != mon {
		return nil, errors.New("focused output changed during point capture")
	}
	return shot, nil
}

// freshFrame captures a fresh JPEG snapshot of the currently focused monitor
// (used on pause resume and monitor switch). Retries once if focus switched
// mid-capture.
func (r *directRun) freshFrame(ctx context.Context) (*screen.Shot, error) {
	for range 2 {
		mon, err := r.d.focusedMonitor()
		if err != nil {
			return nil, err
		}
		shot, err := r.d.snapshotJPEG(ctx, mon, r.d.shotOpts)
		if err != nil {
			return nil, err
		}
		after, err := r.d.focusedMonitor()
		if err != nil {
			return nil, err
		}
		if after == mon {
			return shot, nil
		}
	}
	return nil, errors.New("focused output changed during frame capture")
}

func (r *directRun) connected(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == r && r.ctx.Err() == nil {
		state := ""
		if on && r.continuous {
			if r.cloudPCM {
				r.mic.AudioTap(r.enqueue)
			} else {
				r.enableLocalVoiceLocked()
			}
			if r.ready {
				state = "idle"
			} else {
				state = "thinking"
			}
		} else if !on && !r.cloudPCM {
			r.disableLocalVoiceLocked()
		}
		r.d.setState(state, func(s *ipc.Status) {
			s.StreamConnected, s.StreamFPS = on, 0
			if !on {
				s.Hearing = false
			}
		})
	} else if !on && !r.cloudPCM {
		r.localListening = false
		r.localUtterance = false
	}
}
