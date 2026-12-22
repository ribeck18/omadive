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
	"github.com/ribeck18/omadive/internal/voice"
)

// directController serializes triggers, takeback, and mic handoff. The owner
// of the tap is always the current run, even while its socket is connecting.
type directController struct {
	d          *Daemon
	ctx        context.Context
	key, model string
	provider   stream.Provider
	newScreen  func(context.CancelCauseFunc) screen.Stream

	mu      sync.Mutex
	mic     microphone
	prompt  string
	always  bool
	current *directRun
}

type microphone interface {
	AudioTap(func([]byte))
	AudioTapWithPreRoll(func([]byte))
}

func newDirectController(ctx context.Context, d *Daemon) *directController {
	cfg := d.cfg
	p, _ := stream.NewProvider(cfg.Provider) // validated by config.Load
	return &directController{
		ctx: ctx, d: d, key: cfg.ResolveProviderKey(), model: cfg.ProviderModel(), provider: p, always: cfg.AlwaysLive,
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
		c.update(stream.DesktopPrompt(cheats, catalog, preferences))
	}
}

func (c *directController) update(prompt string) {
	c.mu.Lock()
	defer c.mu.Unlock()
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
		if !c.begin("live", "").OK {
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
		c.stop()
		c.idle()
	} else if !c.always || c.current == nil {
		c.always = true
		if reply := c.begin("live", ""); !reply.OK {
			c.always = false
			return reply
		}
	}
	return ipc.Reply{OK: true, Wake: &on}
}

func (c *directController) idle() {
	c.d.setState("idle", func(s *ipc.Status) {
		s.AlwaysLive, s.StreamConnected, s.StreamFPS = false, false, 0
	})
}

func (c *directController) stop() {
	if r := c.current; r != nil {
		r.cancel(nil)
		if c.mic != nil {
			c.mic.AudioTap(nil)
		}
	}
}

func (c *directController) shutdown() {
	c.mu.Lock()
	c.always = false
	c.stop()
	r := c.current
	c.mu.Unlock()
	if r != nil {
		<-r.finished
	}
}

func (c *directController) start(source, text string) ipc.Reply {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.begin(source, text)
}

func (c *directController) begin(source, text string) ipc.Reply {
	d := c.d
	if c.ctx.Err() != nil {
		return ipc.Reply{Error: "daemon shutting down"}
	}
	if agent.IsStop(text) {
		c.always = false
		c.stop()
		c.idle()
		return ipc.Reply{OK: true}
	}
	if source == "wake" && (!d.snapshot().Wake || c.current != nil) {
		return ipc.Reply{OK: true} // ignore a queued detection after a trigger
	}
	// OpenAI always gets the full instruction in its desktop conversation.
	// A fuzzy installed-app match can otherwise discard a navigation clause.
	var kind agent.LocalKind
	var act agent.Action
	if d.cfg.Provider != "openai" && source == "typed" {
		kind, act = agent.MatchLocal(text, d.hands.Apps)
	}
	if kind != agent.LocalAction {
		hint := d.setupHint()
		if hint == "" && source != "typed" && c.mic == nil {
			hint = "microphone not ready"
		}
		if hint != "" {
			d.fail(hint)
			return ipc.Reply{Error: hint}
		}
	}

	prev := c.current
	// A second request can reuse the live model's conversation and screen.
	// A typed command alone never extends mic sharing in triggered mode.
	if kind != agent.LocalAction && prev != nil && prev.canFollow(source) {
		prev.follow(source, text)
		return ipc.Reply{OK: true}
	}
	c.stop()
	ctx, cancel := context.WithCancelCause(c.ctx)
	r := &directRun{
		directController: c, ctx: ctx, cancel: cancel, finished: make(chan struct{}),
		source: source, continuous: c.always && c.mic != nil, updates: make(chan string, 1),
		lastActivity: time.Now(), ready: source == "live",
		text: make(chan string, 1), audio: make(chan agent.AudioChunk, 400),
	}
	c.current = r
	if kind == agent.LocalAction {
		r.local = &act
	} else if text != "" {
		r.text <- text
	}
	state := "listening"
	if text != "" {
		state = "thinking"
		d.server.Publish(ipc.Event{Type: "transcript", Text: text, Final: true})
	}
	if source == "ptt" {
		r.pressed = time.Now()
		r.audio <- agent.AudioChunk{Start: true}
	}
	if r.local == nil && (source != "typed" || r.continuous) {
		if source == "ptt" || source == "wake" {
			c.mic.AudioTapWithPreRoll(r.enqueue)
		} else {
			c.mic.AudioTap(r.enqueue)
		}
	} else if c.mic != nil {
		c.mic.AudioTap(localStopOnly)
	}
	d.setState(state, func(s *ipc.Status) {
		s.Transcript, s.Reply, s.Step = text, "", 0
		s.StreamConnected, s.StreamFPS, s.AlwaysLive = false, 0, r.continuous
	})
	go r.run(prev)
	return ipc.Reply{OK: true}
}

func (c *directController) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.current
	if r == nil || r.pressed.IsZero() || r.ctx.Err() != nil {
		return
	}
	// Detach synchronously so the end marker follows the final held chunk.
	c.mic.AudioTap(nil)
	r.push(agent.AudioChunk{End: true})
	if r.continuous || c.d.cfg.FollowUpSeconds > 0 {
		c.mic.AudioTap(r.enqueue)
	} else {
		c.mic.AudioTap(localStopOnly)
	}
	r.pressed = time.Time{}
	r.lastActivity = time.Now()
	c.d.setState("thinking", nil)
}

// A non-nil tap tells the keyword spotter to recognize stop instead of
// wake. For typed requests and strict PTT, discard the audio locally.
func localStopOnly([]byte) {}

type directRun struct {
	loop agent.StreamSession
	*directController
	ctx           context.Context
	cancel        context.CancelCauseFunc
	finished      chan struct{}
	source        string
	continuous    bool
	local         *agent.Action
	audio         chan agent.AudioChunk
	text, updates chan string
	frames        atomic.Int64

	// Protected by controller.mu. Speech and PTT have separate boundaries:
	// the VAD can fire more than once while the user holds the key.
	lastActivity, pressed, speech time.Time
	ready                         bool
	screen                        screen.Stream
}

func (r *directRun) canFollow(source string) bool {
	if !r.ready || r.ctx.Err() != nil || !r.pressed.IsZero() || !r.speech.IsZero() || !r.d.snapshot().StreamConnected {
		return false
	}
	switch source {
	case "typed":
		return r.continuous && len(r.text) == 0
	case "ptt":
		return r.continuous || r.source != "typed" && r.d.cfg.FollowUpSeconds > 0
	}
	return false
}

func (r *directRun) follow(source, text string) {
	r.ready = false
	r.lastActivity = time.Now()
	state := "thinking"
	if source == "ptt" {
		state = "listening"
		r.pressed = r.lastActivity
		r.mic.AudioTap(nil)
		r.push(agent.AudioChunk{Start: true})
		// OpenAI clears uncommitted audio on StartTurn. Gemini's automatic
		// VAD has already received the pre-roll on this warm connection.
		if r.d.cfg.Provider == "openai" {
			r.mic.AudioTapWithPreRoll(r.enqueue)
		} else {
			r.mic.AudioTap(r.enqueue)
		}
	} else {
		r.text <- text
		r.d.server.Publish(ipc.Event{Type: "transcript", Text: text, Final: true})
	}
	r.d.setState(state, func(s *ipc.Status) { s.Transcript, s.Reply, s.Step = text, "", 0 })
}

func (r *directRun) enqueue(pcm []byte) { r.push(agent.AudioChunk{PCM: pcm}) }

func (r *directRun) push(chunk agent.AudioChunk) {
	select {
	case r.audio <- chunk:
	default:
		// Do not send a truncated instruction (especially a lost "don't").
		r.cancel(errors.New("audio stream stalled"))
	}
}

func (r *directRun) run(prev *directRun) {
	defer close(r.finished)
	if prev != nil {
		<-prev.finished // never overlap desktop actions or cursor ownership
	}
	var err error
	if r.ctx.Err() == nil {
		if r.local != nil {
			_, err = r.d.agent.RunLocal(r.ctx, "", *r.local)
		} else {
			err = r.serve()
		}
	}
	r.d.endDrive()
	r.mu.Lock()
	defer r.mu.Unlock()
	if cause := context.Cause(r.ctx); cause != nil {
		err = cause
	}
	r.cancel(nil)
	if r.current != r {
		return
	}
	r.current = nil
	if r.mic != nil {
		r.mic.AudioTap(nil)
	}
	if r.always && (r.local != nil || !r.continuous) && err == nil {
		if r.mic == nil {
			r.idle() // voiceReady will activate the configured listener
		} else if !r.begin("live", "").OK {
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

// Bound missing key-up / speech-end events independently from the idle
// timeout. Silence, JPEG heartbeats and unsolicited model output must never
// extend a completed request's follow-up window.
const maxUtterance = 2 * time.Minute

func (r *directRun) meter(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	last := time.Now()
	idle := time.Duration(r.d.cfg.FollowUpSeconds) * time.Second
	if idle == 0 || r.source == "typed" {
		idle = 30 * time.Second // no follow-ups, timeout if no response arrives
	}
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
			switch {
			case !r.pressed.IsZero() && now.Sub(r.pressed) >= maxUtterance,
				!r.speech.IsZero() && !r.continuous && now.Sub(r.speech) >= maxUtterance:
				r.cancel(errors.New("listening timed out, please try again"))
			case !r.continuous && r.speech.IsZero() && r.pressed.IsZero() && now.Sub(r.lastActivity) >= idle:
				r.cancel(nil)
			default:
				r.d.setState("", func(s *ipc.Status) { s.StreamFPS = fps })
			}
			r.mu.Unlock()
		}
	}
}

// serve keeps one trigger alive across provider rotations. Never replay a
// command on a fresh connection: the previous call may have taken effect.
func (r *directRun) serve() error {
	go r.meter(r.ctx)
	if r.d.cfg.StopOnMouseMove {
		go r.d.watchMouse(r.ctx, r.cancel)
	}
	var resume string
	var attempts int
	for {
		start := time.Now()
		rotated, err := r.connect(&resume, attempts == 0)
		r.d.endDrive()
		if r.ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, agent.ErrUserMoved) || err == nil {
			return err
		}
		r.mu.Lock()
		interrupted := !r.pressed.IsZero() || !r.speech.IsZero()
		r.mu.Unlock()
		if interrupted || !r.continuous && resume == "" {
			return fmt.Errorf("stream interrupted: %w", err)
		}
		if time.Since(start) > 30*time.Second {
			attempts = 0
		}
		if attempts >= 4 {
			return fmt.Errorf("stream reconnect failed: %w", err)
		}
		wait := 250 * time.Millisecond << attempts
		if rotated && attempts == 0 {
			wait = 0
		}
		attempts++
		log.Printf("stream reconnect in %s: %v", wait, err)
		select {
		case <-time.After(wait):
		case <-r.ctx.Done():
			return context.Cause(r.ctx)
		}
	}
}

// connect owns the media resources for exactly one socket. Capture warms
// concurrently with setup, and is restarted on reconnect even on a static UI.
func (r *directRun) connect(resume *string, first bool) (rotated bool, err error) {
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	capture := r.newScreen(r.cancel)
	if err := capture.Start(ctx); err != nil {
		return false, err
	}
	defer capture.Close()
	r.mu.Lock()
	r.screen = capture
	prompt := r.prompt
	r.mu.Unlock()

	cfg := &r.d.cfg
	// A released OpenAI session switches to server VAD. Reconnecting
	// must not put it back in manual mode without a new PTT start.
	manual := r.source == "ptt" && (first && cfg.Provider == "openai" || !r.continuous && cfg.FollowUpSeconds == 0)
	s, err := r.provider.Connect(ctx, stream.SessionConfig{
		APIKey: r.key, Model: r.model, SystemPrompt: prompt, Tools: stream.DesktopTools(cfg.Provider),
		VoiceReply: cfg.VoiceReply, Thinking: "minimal", ManualPTT: manual, ResumeHandle: *resume,
		LiveTranscription: cfg.Provider == "openai" && (r.source != "typed" || r.continuous),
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

	player := voice.NewPlayback(r.ctx)
	defer player.Close()
	var transcript, captionID string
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
		case stream.EventAudioOut:
			if cfg.VoiceReply {
				player.WritePCM(e.Audio)
			}
		case stream.EventSpeechStart, stream.EventToolCancel:
			if len(e.IDs) > 0 {
				return
			}
			player.Interrupt()
			r.d.endDrive()
			r.d.setState("idle", nil)
			transcript = ""
			if e.Kind == stream.EventSpeechStart {
				r.mu.Lock()
				r.speech, r.ready = time.Now(), false
				r.mu.Unlock()
				r.d.setState("listening", nil)
			}
		case stream.EventSpeechEnd:
			r.mu.Lock()
			if r.source == "wake" && cfg.FollowUpSeconds == 0 && r.current == r && r.ctx.Err() == nil {
				r.mic.AudioTap(localStopOnly)
			}
			r.lastActivity, r.speech = time.Now(), time.Time{}
			r.mu.Unlock()
			r.d.setState("thinking", nil)
		case stream.EventLiveUnavailable:
			log.Printf("stream %s live transcription unavailable, retaining final audio: %v", cfg.Provider, e.Err)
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
				transcript = ""
			}
		case stream.EventTurnEnd:
			if e.Live == 0 {
				transcript = ""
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
		completing := e.Kind == "done" && r.pressed.IsZero() && r.speech.IsZero()
		if completing {
			r.ready = true
		}
		r.mu.Unlock()
		if completing {
			r.d.endDrive()
			r.d.setState("idle", nil)
			if !r.continuous && (r.source == "typed" || cfg.FollowUpSeconds == 0) {
				completed.Store(true)
				cancel()
			}
			return
		}
		r.d.onAgentEvent(e)
	}
	loop.OnTiming = func(t agent.StreamTiming) {
		if t.FrameSent.IsZero() {
			return
		}
		log.Printf("stream %s %s capture-to-send=%s frame-to-call=%s exec=%s success=%t early=%t method=%s",
			cfg.Provider, t.Name, t.FrameSent.Sub(t.FrameStarted).Round(time.Millisecond),
			t.Received.Sub(t.FrameSent).Round(time.Millisecond), t.Executed.Sub(t.Received).Round(time.Microsecond), t.Err == nil, t.Early, t.Targeting)
	}
	err = loop.Run(ctx)
	if completed.Load() {
		drain, stop := context.WithTimeout(r.ctx, 12*time.Second)
		defer stop()
		if err := player.Drain(drain); err != nil && r.ctx.Err() == nil {
			log.Printf("playback: %v", err)
		}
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
	return screen.Capture(ctx, mon, screen.Options{MaxWidth: 2560, MaxHeight: 1600, Quality: 94})
}

func (r *directRun) connected(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.current == r && r.ctx.Err() == nil {
		r.d.setState("", func(s *ipc.Status) { s.StreamConnected, s.StreamFPS = on, 0 })
	}
}
