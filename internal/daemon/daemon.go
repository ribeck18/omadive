// Package daemon wires Omadive together: voice in, agent loop, desktop hands,
// and the control socket the CLI and the Omarchy plugin talk to.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/cdp"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/llm"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/voice"
)

const Version = "0.1.0"

// Daemon is the long-lived Omadive process.
type Daemon struct {
	cfg    config.Config
	exe    string
	hypr   *hypr.Client
	dev    *input.Device
	cdp    *cdp.Client
	llm    *llm.Client
	agent  *agent.Agent
	hands  *agent.Hands
	voice  *voice.Engine
	server *ipc.Server

	mu         sync.Mutex
	status     ipc.Status
	taskCancel context.CancelCauseFunc
	taskID     int
	pttActive  bool
	lastUse    time.Time
	shotOpts   screen.Options
	quit       context.CancelFunc

	started      atomic.Bool
	direct       *directController
	amb          ambientState
	live         *liveState // current live session (live_loop), under mu
	glide        *glidePointer
	cursorMu     sync.Mutex
	cursorHidden bool
	mouseNote    string // last logged mouse-watch mode (under mu)
}

// Run starts the daemon and blocks until ctx ends.
func Run(ctx context.Context) error {
	ctx, quit := context.WithCancel(ctx)
	defer quit()
	if msg, err := config.Sync(); err != nil {
		log.Printf("config file: %v", err)
	} else if msg != "" {
		log.Print(msg)
	}
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config: %w", err)
	}
	d := &Daemon{cfg: cfg, quit: quit}
	d.exe, _ = os.Executable()
	d.status = ipc.Status{State: "idle", Wake: cfg.WakeEnabled, AlwaysOn: cfg.AlwaysOn && !cfg.Direct(), Provider: cfg.Provider, Model: cfg.ProviderModel(), Since: nowMS(), Pill: pillOf(cfg)}
	if cfg.Direct() {
		d.direct = newDirectController(ctx, d)
		d.status.Wake = cfg.WakeEnabled && voice.WakeModelPresent(cfg.ModelsDir)
	}
	d.shotOpts = screen.Options{MaxWidth: cfg.ShotWidth, MaxHeight: cfg.ShotHeight, Quality: cfg.ShotQuality}

	if d.hypr, err = hypr.New(); err != nil {
		return fmt.Errorf("Omadive needs a running Hyprland session: %w", err)
	}
	d.glide = &glidePointer{d: d, h: d.hypr}

	d.server, err = ipc.Listen(ipc.SocketPath(), d.handle, d.snapshot)
	if err != nil {
		return err
	}
	defer d.server.Close()
	d.repairCursor()
	log.Printf("omadive %s listening on %s", Version, ipc.SocketPath())

	t0 := time.Now()
	var wg sync.WaitGroup
	var catalog *agent.Catalog
	var apps []agent.App
	var cheats string
	wg.Add(4)
	go func() { // uinput device: created once, kept open
		defer wg.Done()
		dev, err := input.Open()
		if err != nil {
			d.fail("virtual input device: " + err.Error() + " (is /dev/uinput writable? install the udev rule)")
			return
		}
		d.dev = dev
	}()
	go func() {
		defer wg.Done()
		c, err := agent.LoadCatalog(ctx)
		if err != nil {
			log.Printf("omarchy catalog: %v", err)
		}
		catalog = c
	}()
	go func() { defer wg.Done(); apps = agent.LoadApps() }()
	go func() {
		defer wg.Done()
		if b, err := d.hypr.Binds(); err == nil {
			cheats = agent.Cheatsheet(b)
		}
	}()

	if d.direct == nil {
		key := cfg.ResolveAPIKey()
		d.llm = llm.New(cfg.BaseURL, key)
		if key == "" {
			d.fail("no OpenRouter API key: run `omadive setup`")
		} else {
			go d.warmLLM(ctx)
		}
	}
	d.cdp = cdp.New(cfg.CDPPort)

	wg.Wait()
	log.Printf("hands ready in %s (%d omarchy commands, %d apps)", time.Since(t0).Round(time.Millisecond), catalog.Len(), len(apps))

	d.hands = &agent.Hands{
		Pointer:       d.glide,
		FocusedWindow: d.hypr.ActiveWindow,
		Windows:       d.hypr.Clients,
		FastMode:      cfg.Direct() && cfg.FastCursor,
		Keys:          deviceOrNil(d.dev),
		TypeText:      input.TypeText,
		Browser:       d.cdp,
		Catalog:       catalog,
		Apps:          apps,
		Run:           agent.RunCommand,
		Start:         startDetached,
		NewWindowWorkspace: func() bool {
			d.mu.Lock()
			defer d.mu.Unlock()
			return strings.EqualFold(strings.TrimSpace(d.cfg.WindowWorkspace), "new")
		},
	}
	d.agent = &agent.Agent{
		LLM: d.llm,
		Settings: agent.Settings{
			Model: cfg.Model, DeepModel: cfg.DeepModel, Reasoning: cfg.Reasoning,
			DeepReasoning: cfg.DeepEffort, MaxSteps: cfg.MaxSteps, ProviderSort: cfg.ProviderSort,
			ProviderOrder: cfg.ProviderOrder, Live: cfg.LiveLoop,
		},
		Hands:    d.hands,
		Shoot:    d.shoot,
		Describe: d.describe,
		OnEvent:  d.onAgentEvent,
		Pins:     agent.LoadPins(config.StatePath("providers.json")),
	}
	d.setPrompts(cheats)
	d.started.Store(true)
	go d.startVoice(ctx, cfg)

	d.registerBinds()
	go d.watchHyprland(ctx)
	if d.llm != nil && d.llm.Key != "" {
		go d.keepCacheWarm(ctx)
	}
	d.refreshReady()

	<-ctx.Done()
	if d.direct != nil {
		d.direct.shutdown()
	}
	d.stopTask(errors.New("shutting down"))
	d.endDrive()
	d.unregisterBinds()
	if d.dev != nil {
		d.dev.Close()
	}
	return nil
}

func deviceOrNil(dev *input.Device) agent.Keyboard {
	if dev == nil {
		return noKeyboard{}
	}
	return dev
}

type noKeyboard struct{}

var errNoInput = errors.New("virtual input device unavailable")

func (noKeyboard) Click(input.Button, int) error { return errNoInput }
func (noKeyboard) Press(input.Button) error      { return errNoInput }
func (noKeyboard) Release(input.Button) error    { return errNoInput }
func (noKeyboard) Scroll(int, int) error         { return errNoInput }
func (noKeyboard) Combo(string) error            { return errNoInput }

func startDetached(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Env = agent.CommandEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

func nowMS() int64 { return time.Now().UnixMilli() }

// ---- state ----

func (d *Daemon) snapshot() ipc.Status {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.status
}

func (d *Daemon) setState(state string, mut func(s *ipc.Status)) {
	d.mu.Lock()
	if state != "" && state != d.status.State {
		d.status.State = state
		d.status.Since = nowMS()
		if state != "error" {
			d.status.Error = ""
		}
	}
	if mut != nil {
		mut(&d.status)
	}
	st := d.status
	d.mu.Unlock()
	d.server.Publish(ipc.Event{Type: "status", Status: &st})
}

func (d *Daemon) fail(msg string) {
	log.Print(msg)
	d.setState("error", func(s *ipc.Status) { s.Error = msg })
	d.server.Publish(ipc.Event{Type: "error", Message: msg})
}

func (d *Daemon) refreshReady() {
	ready := d.setupHint() == ""
	d.setState("", func(s *ipc.Status) {
		s.Ready = ready
		if !ready && s.Error == "" {
			s.Error = d.setupHint()
		}
	})
}

// setupHint explains what is missing, or "" when Omadive is ready.
func (d *Daemon) setupHint() string {
	switch {
	case d.direct != nil && d.direct.key == "":
		return "no " + d.cfg.Provider + " API key: run `omadive setup`"
	case d.direct == nil && (d.llm == nil || d.llm.Key == ""):
		return "no OpenRouter API key: run `omadive setup`"
	case d.dev == nil:
		return "no keyboard/mouse access: /dev/uinput is not writable"
	}
	return ""
}

// ---- control socket ----

func (d *Daemon) handle(req ipc.Request) ipc.Reply {
	if !d.started.Load() {
		switch req.Cmd {
		case "ping", "status", "quit":
		case "stop", "cancel":
			// Listen may already be accepting before d.server is assigned.
			// Suppress automatic activation without publishing a status.
			if c := d.direct; c != nil {
				c.mu.Lock()
				c.always = false
				c.stop()
				c.mu.Unlock()
			}
			return ipc.Reply{OK: true}
		default:
			return ipc.Reply{Error: "still starting up"}
		}
	}
	switch req.Cmd {
	case "quit":
		go func() { time.Sleep(50 * time.Millisecond); d.quit() }()
		return ipc.Reply{OK: true}
	case "ping":
		return ipc.Reply{OK: true, Version: Version}
	case "status":
		st := d.snapshot()
		return ipc.Reply{OK: true, Status: &st}
	case "live":
		if d.direct == nil {
			return ipc.Reply{Error: "live requires gemini or openai"}
		}
		return d.direct.live(req.Enabled)
	case "ptt_start":
		if d.direct != nil {
			return d.direct.start("ptt", "")
		}
		d.pttStart()
		return ipc.Reply{OK: true}
	case "ptt_stop":
		if d.direct != nil {
			d.direct.release()
			return ipc.Reply{OK: true}
		}
		d.pttStop()
		return ipc.Reply{OK: true}
	case "ask":
		text := strings.TrimSpace(req.Text)
		if text == "" {
			return ipc.Reply{OK: false, Error: "empty request"}
		}
		if d.direct != nil {
			return d.direct.start("typed", text)
		}
		go d.runTask(text, nil, nil)
		return ipc.Reply{OK: true}
	case "stop", "cancel":
		d.stopAll()
		return ipc.Reply{OK: true}
	case "wake":
		on := !d.snapshot().Wake
		if req.Enabled != nil {
			on = *req.Enabled
		}
		d.mu.Lock()
		if on && d.direct != nil && (d.voice == nil || !d.voice.WakeAvailable()) {
			d.mu.Unlock()
			return ipc.Reply{Error: "install the optional wake model with omadive setup and restart the daemon"}
		}
		if d.voice != nil {
			d.voice.SetWake(on)
		}
		d.status.Wake = on
		d.mu.Unlock()
		d.setState("", nil)
		return ipc.Reply{OK: true, Wake: &on}
	case "always_on":
		if d.direct != nil {
			return ipc.Reply{Error: "use live with direct providers"}
		}
		on := !d.snapshot().AlwaysOn
		if req.Enabled != nil {
			on = *req.Enabled
		}
		d.setAlwaysOn(on)
		return ipc.Reply{OK: true, Wake: &on}
	case "config_reload":
		if cfg, err := config.Load(); err != nil {
			return ipc.Reply{Error: err.Error()}
		} else {
			d.mu.Lock()
			d.cfg.PillEnabled, d.cfg.PillPosition = cfg.PillEnabled, cfg.PillPosition
			d.cfg.Character, d.cfg.Palette = cfg.Character, cfg.Palette
			d.cfg.GateModel, d.cfg.GateThreshold = cfg.GateModel, cfg.GateThreshold
			d.cfg.CursorGlideMs, d.cfg.HideCursor = cfg.CursorGlideMs, cfg.HideCursor
			d.cfg.WindowWorkspace = cfg.WindowWorkspace
			d.cfg.DesktopContext = cfg.DesktopContext
			d.mu.Unlock()
			d.setState("", func(s *ipc.Status) { s.Pill = pillOf(cfg) })
		}
		if b, err := d.hypr.Binds(); err == nil && d.agent != nil {
			d.setPrompts(agent.Cheatsheet(b))
		}
		return ipc.Reply{OK: true}
	}
	return ipc.Reply{OK: false, Error: "unknown command: " + req.Cmd}
}

// ---- voice ----

func (d *Daemon) startVoice(ctx context.Context, cfg config.Config) {
	provider := cfg.STTProviderName()
	var dgKey string
	if d.direct != nil {
		provider = "direct"
	} else if provider == "deepgram" {
		dgKey = cfg.ResolveDeepgramAPIKey()
		if dgKey == "" {
			d.fail("no Deepgram API key: set DEEPGRAM_API_KEY, run `omadive setup`, or set deepgram_api_key in config.toml")
			return
		}
		if !voice.CoreModelsPresent(cfg.ModelsDir) {
			d.fail("core speech models missing: run `omadive setup` (typed commands still work)")
			return
		}
	} else if !voice.ModelsPresent(cfg.ModelsDir) {
		d.fail("speech models missing: run `omadive setup` (typed commands still work)")
		return
	}
	t0 := time.Now()
	eng, err := voice.New(voice.Config{
		ModelsDir:        cfg.ModelsDir,
		WakeWord:         cfg.WakeWord,
		WakeEnabled:      d.snapshot().Wake,
		AlwaysOn:         d.snapshot().AlwaysOn,
		NoLocalASR:       d.direct != nil,
		Threads:          cfg.ASRThreads,
		Device:           cfg.MicDevice,
		STTProvider:      provider,
		DeepgramAPIKey:   dgKey,
		DeepgramModel:    cfg.DeepgramModel,
		DeepgramLanguage: cfg.DeepgramLanguage,
		DeepgramKeyterms: cfg.DeepgramKeyterms,
	})
	if err != nil {
		d.fail("speech engine: " + err.Error())
		return
	}
	defer eng.Close()
	if err := eng.Start(ctx); err != nil {
		d.fail("microphone: " + err.Error())
		return
	}
	d.mu.Lock()
	d.voice = eng
	if d.direct != nil && !eng.WakeAvailable() {
		d.status.Wake = false
	}
	eng.SetWake(d.status.Wake)
	d.mu.Unlock()
	log.Printf("voice ready in %s (%s)", time.Since(t0).Round(time.Millisecond), eng.Provider())
	d.setState("", func(s *ipc.Status) { s.STT = eng.Provider() })
	if d.snapshot().State == "error" {
		d.setState("idle", nil)
		d.refreshReady()
	}
	if d.direct != nil {
		d.direct.voiceReady(eng)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-eng.Events():
			if !ok {
				return
			}
			d.onVoice(ev)
		}
	}
}

func (d *Daemon) onVoice(ev voice.Event) {
	switch ev.Type {
	case voice.Level:
		d.server.Publish(ipc.Event{Type: "level", Value: ev.Value})
	case voice.StopDetected:
		d.stopAll()
	case voice.WakeDetected:
		if d.direct != nil {
			d.direct.start("wake", "")
			return
		}
		d.stopTask(errors.New("interrupted by wake word"))
		d.setState("listening", func(s *ipc.Status) { s.Transcript = ""; s.Reply = "" })
		if d.cfg.LiveLoop {
			d.startLive("wake", nil)
			d.setState("listening", nil)
		}
	case voice.UtteranceStart:
		d.setState("listening", nil)
	case voice.Partial:
		if s := d.currentLive("ptt", "wake"); s != nil {
			d.hear(s, ev.Text, false)
			return
		}
		if !d.cfg.LiveLoop || !d.snapshot().AlwaysOn {
			return
		}
		if s := d.currentLive("ambient"); s != nil && d.ambientOwned() {
			d.hear(s, ev.Text, false)
			return
		}
		d.ambientPartial(ev.Text, ev.Value > 0)
	case voice.Utterance:
		text := strings.TrimSpace(ev.Text)
		if s := d.currentLive("wake"); s != nil {
			if text == "" {
				d.cancelLive("nothing heard", "wake")
				return
			}
			d.hear(s, text, true)
			return
		}
		if text == "" {
			d.setState("idle", nil)
			return
		}
		go d.runTask(text, nil, nil)
	case voice.Hearing:
		on := ev.Value > 0
		if on {
			d.ambientStarted()
		} else if d.cfg.LiveLoop && d.ambientOwned() {
			d.ambientEnded() // the phrase stopped without a final transcript
		}
		d.setState("", func(s *ipc.Status) { s.Hearing = on && s.AlwaysOn })
	case voice.Heard:
		if d.cfg.LiveLoop && d.ambientFinal(ev.Text) {
			d.setState("", func(s *ipc.Status) { s.Hearing = false })
			return
		}
		go d.onHeard(ev.Text, ev.Value > 0)
	case voice.Error:
		if ev.Err != nil {
			d.server.Publish(ipc.Event{Type: "error", Message: ev.Err.Error()})
		}
	}
}

func (d *Daemon) pttStart() {
	d.stopTask(errors.New("interrupted by push-to-talk"))
	d.mu.Lock()
	eng := d.voice
	d.pttActive = true
	d.mu.Unlock()
	if eng == nil {
		d.fail("speech engine not ready yet")
		return
	}
	eng.BeginPTT()
	d.setState("listening", func(s *ipc.Status) { s.Transcript = ""; s.Reply = "" })
	if d.cfg.LiveLoop {
		d.startLive("ptt", nil)
		d.setState("listening", nil)
	}
}

func (d *Daemon) pttStop() {
	d.mu.Lock()
	eng := d.voice
	was := d.pttActive
	d.pttActive = false
	d.mu.Unlock()
	if eng == nil || !was {
		return
	}
	if s := d.currentLive("ptt"); s != nil {
		go func() {
			t0 := time.Now()
			text, err := eng.EndPTT()
			text = strings.TrimSpace(text)
			log.Printf("stt %s: %q", time.Since(t0).Round(time.Millisecond), text)
			if err != nil || text == "" {
				if err != nil {
					log.Printf("speech-to-text: %v", err)
				}
				d.cancelLive("nothing heard", "ptt")
				return
			}
			d.hear(s, text, true)
		}()
		return
	}
	d.setState("transcribing", nil)
	go func() {
		// Screenshot in parallel with speech-to-text: the screen is what the
		// user was looking at while talking.
		shotCh := make(chan *screen.Shot, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			s, _ := d.shoot(ctx)
			shotCh <- s
		}()
		t0 := time.Now()
		text, err := eng.EndPTT()
		stt := time.Since(t0)
		if err != nil {
			d.fail("speech-to-text: " + err.Error())
			return
		}
		text = strings.TrimSpace(text)
		log.Printf("stt %s: %q", stt.Round(time.Millisecond), text)
		if text == "" {
			d.setState("idle", nil)
			return
		}
		d.runTask(text, shotCh, nil)
	}()
}

// ---- tasks ----

func (d *Daemon) stopTask(cause error) {
	d.mu.Lock()
	cancel := d.taskCancel
	d.taskCancel = nil
	d.mu.Unlock()
	if cancel != nil {
		cancel(cause)
	}
}

func (d *Daemon) stopAll() {
	if d.direct != nil {
		off := false
		d.direct.live(&off)
		return
	}
	d.stopTask(errors.New("stopped"))
	d.mu.Lock()
	eng := d.voice
	d.pttActive = false
	d.mu.Unlock()
	if eng != nil {
		eng.CancelPTT()
	}
	d.setState("idle", nil)
}

func (d *Daemon) runTask(text string, shotCh <-chan *screen.Shot, _ any) {
	if d.agent == nil {
		d.fail("still starting up")
		return
	}
	if hint := d.setupHint(); hint != "" {
		d.server.Publish(ipc.Event{Type: "transcript", Text: text, Final: true})
		d.fail(hint)
		return
	}
	if d.cfg.LiveLoop {
		// A finished request (typed, or a phrase the gate let through):
		// a live session that starts with the final transcript.
		var first *screen.Shot
		if shotCh != nil {
			select {
			case first = <-shotCh:
			case <-time.After(300 * time.Millisecond):
			}
		}
		if s := d.startLive("typed", first); s != nil {
			d.hear(s, text, true)
		}
		return
	}
	d.stopTask(errors.New("replaced by a new request"))
	ctx, cancel := context.WithCancelCause(context.Background())
	d.mu.Lock()
	d.taskID++
	id := d.taskID
	d.taskCancel = cancel
	d.lastUse = time.Now()
	d.mu.Unlock()
	defer func() {
		cancel(nil)
		d.mu.Lock()
		if d.taskID == id {
			d.taskCancel = nil
		}
		d.mu.Unlock()
	}()

	d.server.Publish(ipc.Event{Type: "transcript", Text: text, Final: true})
	d.setState("thinking", func(s *ipc.Status) { s.Transcript = text; s.Reply = ""; s.Step = 0; s.Model = d.cfg.Model })
	t0 := time.Now()

	if d.cfg.StopOnMouseMove {
		d.hands.Rebaseline()
		go d.watchMouse(ctx, cancel)
	}

	var res agent.Result
	var err error
	kind, act := agent.MatchLocal(text, d.hands.Apps)
	switch kind {
	case agent.LocalStop:
		d.stopAll()
		return
	case agent.LocalAction:
		log.Printf("local: %s %s", act.Op, act.Summary())
		res, err = d.agent.RunLocal(ctx, text, act)
	default:
		var first *screen.Shot
		if shotCh != nil {
			first = <-shotCh
		}
		res, err = d.agent.Run(ctx, text, first)
	}
	log.Printf("task %q: %d steps in %s, err=%v", clip(text, 60), res.Steps, time.Since(t0).Round(time.Millisecond), err)

	d.mu.Lock()
	current := d.taskID == id
	d.mu.Unlock()
	if !current {
		return // a newer task took over; it owns the state
	}
	d.endDrive()
	if err != nil {
		cause := context.Cause(ctx)
		if cause != nil && !errors.Is(cause, context.Canceled) {
			err = cause
		}
		if errors.Is(err, agent.ErrUserMoved) || strings.HasPrefix(err.Error(), "stopped") || strings.HasPrefix(err.Error(), "interrupted") {
			d.setState("idle", func(s *ipc.Status) { s.Reply = err.Error() })
			d.server.Publish(ipc.Event{Type: "reply", Text: err.Error()})
			return
		}
		d.fail(friendly(err))
		return
	}
	d.setState("idle", func(s *ipc.Status) { s.Reply = res.Say })
}

// watchMouse stops the task when the user takes the mouse. It reads the
// physical mice and touchpads directly, so the compositor moving the cursor
// by itself (Hyprland warps it on focus and workspace changes) never counts.
// While some pointer device can't be read (the udev rule isn't installed, or
// its access hasn't been applied yet), it also falls back to watching the
// cursor position.
func (d *Daemon) watchMouse(ctx context.Context, cancel context.CancelCauseFunc) {
	moved, readable, unreadable := input.WatchPointers(ctx)
	d.noteMouseWatch(readable, unreadable)
	if readable == 0 || unreadable > 0 {
		go func() {
			if d.direct != nil {
				d.hands.Rebaseline()
			}
			d.watchCursor(ctx, cancel)
		}()
	}
	select {
	case <-ctx.Done():
	case <-moved:
		cancel(agent.ErrUserMoved)
	}
}

// noteMouseWatch logs how the mouse is being watched, when that changes.
func (d *Daemon) noteMouseWatch(readable, unreadable int) {
	var note string
	switch {
	case unreadable == 0 && readable > 0:
		note = fmt.Sprintf("mouse watch: reading %d pointer device(s) directly", readable)
	case readable == 0 && unreadable == 0:
		note = "mouse watch: no pointer devices found; watching the cursor position"
	default:
		note = fmt.Sprintf("mouse watch: %d pointer device(s) not readable, also watching the cursor position "+
			"(install 70-omadive-pointers.rules, then: sudo udevadm trigger --subsystem-match=input)", unreadable)
	}
	d.mu.Lock()
	changed := note != d.mouseNote
	d.mouseNote = note
	d.mu.Unlock()
	if changed {
		log.Print(note)
	}
}

// watchCursor is the fallback: it stops the task when the cursor is far from
// where Omadive left it, unless Hyprland itself warped it there.
func (d *Daemon) watchCursor(ctx context.Context, cancel context.CancelCauseFunc) {
	t := time.NewTicker(60 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if !d.hands.UserMoved(40) {
			continue
		}
		// Look again shortly: ride out a move of our own that was starting.
		select {
		case <-ctx.Done():
			return
		case <-time.After(80 * time.Millisecond):
		}
		if !d.hands.UserMoved(40) {
			continue
		}
		if d.atWarpTarget() {
			d.hands.Rebaseline()
			continue
		}
		cancel(agent.ErrUserMoved)
		return
	}
}

func (d *Daemon) onAgentEvent(e agent.Event) {
	switch e.Kind {
	case "state":
		if e.State == "acting" {
			d.armMouse()
		}
		d.setState(e.State, func(s *ipc.Status) { s.Step = e.Step })
	case "step":
		d.setState("", func(s *ipc.Status) { s.Step = e.Step; s.Model = e.Model })
	case "action":
		d.server.Publish(ipc.Event{Type: "action", Op: e.Op, Summary: e.Summary, X: e.X, Y: e.Y})
	case "reply":
		d.setState("", func(s *ipc.Status) { s.Reply = e.Text })
		d.server.Publish(ipc.Event{Type: "reply", Text: e.Text})
	case "usage":
		log.Printf("llm %s %s", e.Model, e.Text)
	}
}

// ---- desktop helpers ----

func (d *Daemon) shoot(ctx context.Context) (*screen.Shot, error) {
	mon, err := d.hypr.FocusedMonitor()
	if err != nil {
		return nil, err
	}
	shot, err := screen.Capture(ctx, mon, d.shotOpts)
	if err != nil && ctx.Err() == nil {
		// grim occasionally returns nothing under load; one retry is cheap.
		log.Printf("screenshot: %v (retrying)", err)
		shot, err = screen.Capture(ctx, mon, d.shotOpts)
	}
	return shot, err
}

func (d *Daemon) describe(ctx context.Context) agent.Env {
	var env agent.Env
	if w, err := d.hypr.ActiveWindow(); err == nil && w != nil {
		env.ActiveWindow = clip(w.Class+" — "+w.Title, 120)
	}
	bctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	env.Browser = d.cdp.Available(bctx)
	cancel()
	return env
}

// friendly turns provider errors into something a user can act on.
func friendly(err error) string {
	var ae *llm.APIError
	if errors.As(err, &ae) {
		switch ae.Status {
		case 401, 403:
			return "OpenRouter rejected the API key: run `omadive setup`"
		case 402:
			return "OpenRouter says the account is out of credits"
		case 429:
			return "OpenRouter rate limit hit; try again in a moment"
		}
		if ae.Status >= 500 {
			return fmt.Sprintf("OpenRouter is having trouble (HTTP %d); try again", ae.Status)
		}
	}
	return err.Error()
}

func clip(s string, n int) string {
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// ---- warm connections ----

func (d *Daemon) warmLLM(ctx context.Context) {
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	info, err := d.llm.Warm(wctx)
	cancel()
	if err != nil {
		var ae *llm.APIError
		if errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403) {
			d.fail("OpenRouter rejected the API key: run `omadive setup`")
		} else {
			log.Printf("openrouter warmup: %v", err)
		}
	} else {
		log.Printf("openrouter connection warm (key %q)", info.Label)
	}
	d.llm.KeepWarm(ctx, 50*time.Second)
}

// keepCacheWarm primes the prompt cache (system prompt + tools) at startup
// and keeps it alive while Omadive is in active use, so the first request of a
// task reads the long prefix from cache instead of re-processing it.
func (d *Daemon) keepCacheWarm(ctx context.Context) {
	prime := func() {
		pctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := d.agent.Prime(pctx); err != nil {
			log.Printf("cache prime: %v", err)
		}
	}
	time.Sleep(2 * time.Second)
	prime()
	t := time.NewTicker(4*time.Minute + 30*time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.mu.Lock()
			active := time.Since(d.lastUse) < 30*time.Minute && d.taskCancel == nil
			d.mu.Unlock()
			if active {
				prime()
			}
		}
	}
}

// ---- Hyprland binds (runtime only; nothing is written to the user's config) ----

func luaString(s string) string {
	return "\"" + strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", " ").Replace(s) + "\""
}

func (d *Daemon) bindLua() string {
	exe := d.exe
	if exe == "" {
		exe = "omadive"
	}
	q := func(args string) string { return luaString("'" + exe + "' " + args) }
	var sb strings.Builder
	unbind := func(keys string) {
		if keys != "" {
			fmt.Fprintf(&sb, "pcall(hl.unbind, %s) ", luaString(keys))
		}
	}
	unbind(d.cfg.BindPushToTalk)
	unbind(d.cfg.BindStop)
	unbind(d.cfg.BindCommandBar)
	if k := d.cfg.BindPushToTalk; k != "" {
		fmt.Fprintf(&sb, "o.bind_hold(%s, %s, %s, %s, %s) ", luaString(k), luaString("Omadive: talk (hold)"), q("ptt start"), luaString("Omadive: stop talking"), q("ptt stop"))
	}
	if k := d.cfg.BindStop; k != "" {
		fmt.Fprintf(&sb, "o.bind(%s, %s, %s) ", luaString(k), luaString("Omadive: stop"), q("stop"))
	}
	if k := d.cfg.BindCommandBar; k != "" && d.cfg.CommandBarCmd != "" {
		fmt.Fprintf(&sb, "o.bind(%s, %s, %s) ", luaString(k), luaString("Omadive: command bar"), luaString(d.cfg.CommandBarCmd))
	}
	return sb.String()
}

func (d *Daemon) registerBinds() {
	if err := d.hypr.Eval(d.bindLua()); err != nil {
		log.Printf("register binds: %v", err)
		return
	}
	log.Printf("binds: talk=%q stop=%q command bar=%q", d.cfg.BindPushToTalk, d.cfg.BindStop, d.cfg.BindCommandBar)
}

func (d *Daemon) unregisterBinds() {
	var sb strings.Builder
	for _, k := range []string{d.cfg.BindPushToTalk, d.cfg.BindStop, d.cfg.BindCommandBar} {
		if k != "" {
			fmt.Fprintf(&sb, "pcall(hl.unbind, %s) ", luaString(k))
		}
	}
	_ = d.hypr.Eval(sb.String())
}

// watchHyprland re-registers binds and refreshes the keybind cheat sheet
// whenever the user's Hyprland config reloads.
func (d *Daemon) watchHyprland(ctx context.Context) {
	for ctx.Err() == nil {
		evs, err := d.hypr.Events(ctx)
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		for ev := range evs {
			if ev.Name == "focusedmon" && d.direct != nil {
				d.direct.kick()
			}
			if ev.Name == "configreloaded" {
				time.Sleep(150 * time.Millisecond)
				d.registerBinds()
				if b, err := d.hypr.Binds(); err == nil {
					d.setPrompts(agent.Cheatsheet(b))
					log.Printf("hyprland config reloaded: binds re-registered, cheat sheet refreshed")
				}
			}
		}
	}
}

func pillOf(c config.Config) ipc.Pill {
	return ipc.Pill{Enabled: c.PillEnabled, Character: c.CharacterName(), Palette: c.PaletteName(), Position: c.PillPosition}
}
