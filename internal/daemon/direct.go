package daemon

import (
	"context"
	"errors"
	"fmt"
	"image"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

// directController serializes listening, typed requests and mic handoff. The owner
// of the tap is always the current run, even while its socket is connecting.
type directController struct {
	d          *Daemon
	ctx        context.Context
	key, model string
	provider   stream.Provider
	memory     *stream.Memory // survives stops, pauses and reconnects
	newScreen  func(context.CancelCauseFunc) screen.Stream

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

func newDirectController(ctx context.Context, d *Daemon) *directController {
	cfg := d.cfg
	p, _ := stream.NewProvider(cfg.Provider) // validated by config.Load
	return &directController{
		ctx: ctx, d: d, key: cfg.ResolveProviderKey(), model: cfg.ProviderModel(), provider: p, always: cfg.AlwaysLive,
		memory: stream.NewMemory(),
		newScreen: func(cancel context.CancelCauseFunc) screen.Stream {
			return screen.NewStream(screen.StreamOptions{
				Options: d.shotOpts, FocusedMonitor: d.hypr.FocusedMonitor,
				FPSMax: stream.FrameRate(cfg.Provider, cfg.StreamFPSMax), FPSIdle: cfg.StreamFPSIdle,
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
	catalog := d.hands.Catalog.Prompt()
	d.agent.SetPrompts(cheats, catalog)
	if c := d.direct; c != nil {
		d.mu.Lock()
		preferences := d.cfg.DesktopContext
		d.mu.Unlock()
		c.mu.Lock()
		defer c.mu.Unlock()
		c.render = func(devTools bool) string {
			return stream.DesktopPrompt(cheats, catalog, preferences, devTools)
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
	c.prompt = prompt
	if r := c.current; r != nil {
		select {
		case <-r.updates:
		default:
		}
		r.updates <- prompt
	}
}

func (c *directController) kick() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.current; r != nil && r.screen != nil {
		r.screen.Kick()
	}
}

func (c *directController) voiceReady(m microphone) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mic = m
	if c.always && c.current == nil {
		if !c.begin("").OK {
			c.always = false
		}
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
		s.AlwaysLive, s.StreamConnected, s.StreamFPS = false, false, 0
	})
}

func (c *directController) stop(cause error) {
	if r := c.current; r != nil {
		r.cancel(cause)
		if c.mic != nil {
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
		if d.cfg.Provider != "openai" {
			log.Print(heardLine(d.cfg.Provider, stream.Heard{Text: text, Typed: true}))
		}
		d.server.Publish(ipc.Event{Type: "transcript", Text: text, Final: true})
		if prev != nil && prev.continuous && prev.ready && len(prev.text) == 0 && prev.ctx.Err() == nil && d.snapshot().StreamConnected {
			prev.ready = false
			prev.text <- text
			d.setState("thinking", func(s *ipc.Status) { s.Transcript, s.Reply, s.Step = text, "", 0 })
			return ipc.Reply{OK: true}
		}
	}
	c.stop(why)
	ctx, cancel := context.WithCancelCause(c.ctx)
	r := &directRun{
		directController: c, ctx: ctx, cancel: cancel, finished: make(chan struct{}),
		continuous: c.always && c.mic != nil, updates: make(chan string, 1),
		lastActivity: time.Now(), ready: text == "",
		text: make(chan string, 1), audio: make(chan agent.AudioChunk, 400),
	}
	c.current = r
	state := "listening"
	if text != "" {
		state = "thinking"
		r.text <- text
	}
	if r.continuous {
		c.mic.AudioTap(r.enqueue)
	}
	d.setState(state, func(s *ipc.Status) {
		s.Transcript, s.Reply, s.Step = text, "", 0
		s.StreamConnected, s.StreamFPS, s.AlwaysLive = false, 0, r.continuous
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
	audio         chan agent.AudioChunk
	text, updates chan string
	frames        atomic.Int64

	// Protected by controller.mu.
	lastActivity    time.Time
	ready, speaking bool
	screen          screen.Stream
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
	if cause := context.Cause(r.ctx); cause != nil {
		err = cause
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
	if r.mic != nil {
		r.mic.AudioTap(nil)
	}
	// Physical takeback ends the task, not the listener. Explicit stop,
	// shutdown and compositor cancellation never take this path.
	if r.always && r.directController.ctx.Err() == nil && !errors.Is(err, screen.ErrCaptureStopped) &&
		(!r.continuous || errors.Is(err, agent.ErrUserMoved) || errors.Is(err, errAudioStalled) || errors.Is(err, agent.ErrVoiceStop)) {
		if r.mic == nil {
			r.idle() // voiceReady will activate the configured listener
		} else if !r.begin("").OK {
			r.always = false
		}
		return
	}
	r.always = false
	r.idle()
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, agent.ErrUserMoved) {
		r.d.fail(friendly(err))
	}
}

// The idle timeout applies only to a single typed request while paused.
func (r *directRun) meter(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			fps := float64(r.frames.Swap(0)) / now.Sub(last).Seconds()
			last = now
			r.mu.Lock()
			if r.current != r || ctx.Err() != nil {
				r.mu.Unlock()
				return
			}
			if !r.continuous && now.Sub(r.lastActivity) >= 30*time.Second {
				r.cancel(errIdle)
			} else {
				r.d.setState("", func(s *ipc.Status) { s.StreamFPS = fps })
			}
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
		if !r.continuous && (resume == "" || attempts >= 4) {
			return fmt.Errorf("stream interrupted: %w", err)
		}
		r.mu.Lock()
		if r.current != r || r.ctx.Err() != nil {
			r.mu.Unlock()
			return context.Canceled
		}
		if r.continuous {
			r.mic.AudioTap(nil)
			r.audio = make(chan agent.AudioChunk, cap(r.audio))
		}
		if r.speaking {
			resume = "" // don't resume a partially heard request
		}
		r.speaking, r.ready = false, len(r.text) == 0
		r.screen = nil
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

	cfg := &r.d.cfg
	devTools := r.d.devToolsUp(ctx)
	r.setDevTools(devTools)
	r.mu.Lock()
	prompt := r.prompt
	select {
	case <-r.updates: // already part of this prompt
	default:
	}
	r.mu.Unlock()
	s, err := r.provider.Connect(ctx, stream.SessionConfig{
		APIKey: r.key, Model: r.model, SystemPrompt: prompt, Tools: stream.DesktopTools(cfg.Provider, devTools),
		ResumeHandle:      *resume,
		LiveTranscription: cfg.Provider == "openai" && r.continuous,
		OpenAIFastMode:    cfg.Provider == "openai" && cfg.OpenAIFastMode,
		Memory:            r.memory,
		OnDecision:        logDecision(cfg.Provider),
		OnHeard:           logHeard(cfg.Provider),
	})
	if err != nil {
		// A rejected handle must not strand an always-live listener.
		// A fresh session will require new input before it can act.
		if r.continuous {
			*resume = ""
		}
		return false, err
	}
	defer s.Close()
	r.connected(true)
	defer r.connected(false)
	log.Printf("stream %s listening microphone=%t devtools=%t", cfg.Provider, r.continuous, devTools)
	go r.watchDevTools(ctx, s, devTools)

	// Only watch the pointer while a task owns the desktop. Moving the
	// mouse during idle listening should never disconnect a warm session.
	var watchMu sync.Mutex
	var stopWatch context.CancelFunc
	disarm := func() {
		watchMu.Lock()
		defer watchMu.Unlock()
		if stopWatch != nil {
			stopWatch()
			stopWatch = nil
		}
	}
	arm := func() {
		watchMu.Lock()
		defer watchMu.Unlock()
		if stopWatch != nil || ctx.Err() != nil {
			return
		}
		watch, stop := context.WithCancel(ctx)
		stopWatch = stop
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
	// OpenAI sessions report every final transcript themselves. Gemini only
	// streams pieces of text, so log what they add up to.
	heard := func() {
		if cfg.Provider != "openai" && transcript != "" {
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
	loop.GroundClicks = cfg.Provider == "openai"
	if loop.GroundClicks && r.d.hypr != nil {
		loop.FocusedWindow = r.d.hypr.ActiveWindow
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
	loop.FrameInterval = time.Duration(float64(time.Second) / stream.FrameRate(cfg.Provider, cfg.StreamFPSMax))
	loop.OnFrame = func(*screen.Shot) { r.frames.Add(1) }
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
				r.d.settleDrive()
				r.d.setState("idle", nil)
			}
			heard()
			if e.Kind == stream.EventSpeechStart {
				r.mu.Lock()
				r.speaking, r.ready = true, false
				r.mu.Unlock()
				r.d.setState("listening", nil)
			}
		case stream.EventSpeechEnd:
			r.mu.Lock()
			r.lastActivity, r.speaking = time.Now(), false
			r.mu.Unlock()
			r.d.setState("thinking", nil)
		case stream.EventLiveUnavailable:
			log.Printf("stream %s live transcription unavailable, waiting for final transcription: %v", cfg.Provider, e.Err)
		case stream.EventLiveTranscript:
			r.d.server.Publish(ipc.Event{Type: "transcript", Text: e.Text})
			r.d.setState("", func(st *ipc.Status) { st.Transcript = e.Text })
		case stream.EventTranscript:
			r.mu.Lock()
			if !r.ready || e.ID == "" && !e.Final {
				r.ready, r.lastActivity = false, time.Now()
			}
			r.mu.Unlock()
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
		completing := e.Kind == "done" && !r.speaking
		if completing {
			r.ready = true
		}
		r.mu.Unlock()
		if completing {
			disarm()
			r.d.settleDrive()
			r.d.setState("idle", nil)
			if !r.continuous {
				completed.Store(true)
				cancel()
			}
			return
		}
		if cfg.StopOnMouseMove && e.Kind == "state" && e.State == "acting" {
			arm()
		}
		r.d.onAgentEvent(e)
	}
	loop.OnTiming = func(t agent.StreamTiming) {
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
	current, err := r.d.hypr.FocusedMonitor()
	if err != nil || current != mon {
		return nil, errors.New("focused output changed during lookup")
	}
	return screen.Snapshot(ctx, mon, screen.Options{MaxWidth: 2560, MaxHeight: 1600})
}

func (r *directRun) connected(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == r && r.ctx.Err() == nil {
		state := ""
		if on && r.continuous {
			r.mic.AudioTap(r.enqueue)
			if r.ready {
				state = "idle"
			} else {
				state = "thinking"
			}
		}
		r.d.setState(state, func(s *ipc.Status) { s.StreamConnected, s.StreamFPS = on, 0 })
	}
}
