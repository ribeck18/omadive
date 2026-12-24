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
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
	"github.com/ribeck18/omadive/internal/voice"
)

const Version = "0.3.1"

// Daemon is the long-lived Omadive process.
type Daemon struct {
	cfg    config.Config
	exe    string
	hypr   *hypr.Client
	dev    *input.Device
	cdp    *cdp.Client
	hands  *agent.Hands
	voice  *voice.Engine
	server *ipc.Server
	usage  *usageMeter // nil unless OpenAI

	mu       sync.Mutex
	status   ipc.Status
	shotOpts screen.Options
	quit     context.CancelFunc

	started      atomic.Bool
	direct       *directController
	glide        *glidePointer
	cursorMu     sync.Mutex
	cursorHidden bool
	driving      bool          // the overlay is drawing the pointer away from its corner
	settling     chan struct{} // closed to end a wait in settleDrive
	mouseNote    string        // last logged mouse-watch mode (under mu)
	cheats       string        // last Hyprland keybind cheatsheet (under mu)
	haveCheats   bool          // whether cheats has been populated (under mu)

	// Optional test hooks; nil uses production desktop/device implementations.
	watchPointers     func(context.Context) (<-chan struct{}, int, int)
	watchFastPointers func(context.Context) (<-chan struct{}, int, int)
	focusedMon        func() (hypr.Monitor, error)
	snapshotJPEGFn    func(context.Context, hypr.Monitor, screen.Options) (*screen.Shot, error)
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
	d.status = ipc.Status{State: "idle", Provider: cfg.Provider, Model: cfg.ProviderModel(), Since: nowMS(), Pill: pillOf(cfg)}
	if cfg.Provider == "openai" {
		d.usage = newUsageMeter(cfg.ProviderModel(), time.Now())
	}
	if cfg.Direct() {
		d.direct = newDirectController(ctx, d)
	}
	if cfg.Provider == "openrouter" && d.direct != nil && d.direct.key != "" {
		go stream.KeepOpenRouterWarm(ctx, cfg.BaseURL, d.direct.key)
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
			log.Printf("virtual input device unavailable: %v (check the /dev/uinput udev rule). Browser, app and command tools remain available.", err)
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

	d.cdp = cdp.New(cfg.CDPPort)

	wg.Wait()
	log.Printf("hands ready in %s (%d omarchy commands, %d apps)", time.Since(t0).Round(time.Millisecond), catalog.Len(), len(apps))

	d.hands = &agent.Hands{
		Pointer:       d.glide,
		FocusedWindow: d.hypr.ActiveWindow,
		Windows:       d.hypr.Clients,
		FastMode:      cfg.Direct() && cfg.FastCursor,
		FastPacing:    d.fastPacing,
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
	d.configureDesktopActions()
	d.setPrompts(cheats)
	d.started.Store(true)
	go d.startVoice(ctx, cfg)

	d.steadyOverlay()
	d.registerBinds()
	go d.watchHyprland(ctx)
	d.refreshReady()

	<-ctx.Done()
	if d.direct != nil {
		d.direct.shutdown()
	}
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

// fastPacing reports whether direct fast cursor and virtual input pacing is enabled.
func (d *Daemon) fastPacing() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg.Direct() && d.cfg.FastCursor
}

// ---- state ----

func (d *Daemon) snapshot() ipc.Status {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.statusLocked()
}

func (d *Daemon) statusLocked() ipc.Status {
	st := d.status
	st.Usage = d.usage.report(time.Now())
	return st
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
	st := d.statusLocked()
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
	if d.direct != nil && d.direct.key == "" {
		return "no " + d.cfg.Provider + " API key: run `omadive setup`"
	}
	return ""
}

// ---- control socket ----

func (d *Daemon) handle(req ipc.Request) ipc.Reply {
	if !d.started.Load() {
		switch req.Cmd {
		case "ping", "status", "quit":
		case "stop", "cancel", "live", "always_on":
			// Listen may already be accepting before d.server is assigned.
			// Remember the requested startup mode without publishing a status.
			enable := func(current bool) bool {
				if req.Cmd == "stop" || req.Cmd == "cancel" {
					return false
				}
				if req.Enabled != nil {
					return *req.Enabled
				}
				return !current
			}
			if c := d.direct; c != nil {
				c.mu.Lock()
				if !d.started.Load() {
					on := enable(c.always)
					c.always = on
					c.mu.Unlock()
					return ipc.Reply{OK: true, Enabled: &on}
				}
				c.mu.Unlock()
			}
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
	case "live", "always_on":
		if d.direct == nil {
			return ipc.Reply{Error: "still starting up"}
		}
		return d.direct.live(req.Enabled)
	case "ask":
		text := strings.TrimSpace(req.Text)
		if text == "" {
			return ipc.Reply{OK: false, Error: "empty request"}
		}
		if d.direct == nil {
			return ipc.Reply{Error: "still starting up"}
		}
		return d.direct.ask(text)
	case "stop", "cancel":
		d.stopAll()
		return ipc.Reply{OK: true}
	case "config_reload":
		if cfg, err := config.Load(); err != nil {
			return ipc.Reply{Error: err.Error()}
		} else {
			d.mu.Lock()
			d.cfg.PillEnabled, d.cfg.PillPosition = cfg.PillEnabled, cfg.PillPosition
			d.cfg.Character, d.cfg.Palette = cfg.Character, cfg.Palette
			d.cfg.PointerSpeed = cfg.PointerSpeed
			d.cfg.FastCursor = cfg.FastCursor
			d.cfg.CursorGlideMs, d.cfg.HideCursor = cfg.CursorGlideMs, cfg.HideCursor
			d.cfg.OpenAIFastMode = cfg.OpenAIFastMode
			d.cfg.WindowWorkspace = cfg.WindowWorkspace
			d.cfg.DesktopContext = cfg.DesktopContext
			d.cfg.LiveLoop = cfg.LiveLoop
			d.mu.Unlock()
			d.setState("", func(s *ipc.Status) { s.Pill = pillOf(cfg) })
			if d.direct != nil {
				d.direct.syncFastMode()
			}
		}
		var cheats string
		haveCheats := false
		if d.hypr != nil {
			if b, err := d.hypr.Binds(); err == nil {
				cheats, haveCheats = agent.Cheatsheet(b), true
			}
		}
		if !haveCheats {
			d.mu.Lock()
			cheats, haveCheats = d.cheats, d.haveCheats
			d.mu.Unlock()
		}
		if haveCheats && d.direct != nil {
			d.setPrompts(cheats)
		}
		return ipc.Reply{OK: true}
	}
	return ipc.Reply{OK: false, Error: "unknown command: " + req.Cmd}
}

// ---- voice ----

func usesCloudPCM(cfg config.Config) bool {
	if cfg.Provider == "openrouter" {
		return cfg.STTProviderName() == "inworld"
	}
	return true
}

func statusSTT(cfg config.Config, eng *voice.Engine) string {
	if cfg.Provider == "openrouter" {
		return cfg.STTProviderName()
	}
	return eng.Provider()
}

func (d *Daemon) startVoice(ctx context.Context, cfg config.Config) {
	cloudPCM := usesCloudPCM(cfg)
	var provider, dgKey string
	if cloudPCM {
		if cfg.Provider == "openrouter" {
			provider = "inworld"
		} else {
			provider = "direct"
		}
	} else {
		provider = cfg.STTProviderName()
		if provider == "deepgram" {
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
	}
	t0 := time.Now()
	eng, err := voice.New(voice.Config{
		ModelsDir:        cfg.ModelsDir,
		AlwaysOn:         false, // directController activates local listening once connected
		NoLocalASR:       cloudPCM,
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
	d.mu.Unlock()
	stt := statusSTT(cfg, eng)
	log.Printf("voice ready in %s (%s)", time.Since(t0).Round(time.Millisecond), eng.Provider())
	d.setState("", func(s *ipc.Status) { s.STT = stt })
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
	case voice.Hearing, voice.Partial, voice.Heard:
		if d.direct != nil {
			d.direct.onVoice(ev)
		}
	case voice.Error:
		if ev.Err != nil {
			d.server.Publish(ipc.Event{Type: "error", Message: ev.Err.Error()})
		}
	}
}

// ---- tasks ----

func (d *Daemon) stopAll() {
	if d.direct != nil {
		off := false
		d.direct.live(&off)
	}
}

func (d *Daemon) openPointers(ctx context.Context, fast bool) (<-chan struct{}, int, int) {
	if fast && d.watchFastPointers != nil {
		return d.watchFastPointers(ctx)
	}
	if d.watchPointers != nil {
		return d.watchPointers(ctx)
	}
	if fast {
		return input.WatchPointerActivity(ctx)
	}
	return input.WatchPointers(ctx)
}

func (d *Daemon) focusedMonitor() (hypr.Monitor, error) {
	if d.focusedMon != nil {
		return d.focusedMon()
	}
	if d.hypr == nil {
		return hypr.Monitor{}, errors.New("hyprland client unavailable")
	}
	return d.hypr.FocusedMonitor()
}

func (d *Daemon) snapshotJPEG(ctx context.Context, mon hypr.Monitor, opt screen.Options) (*screen.Shot, error) {
	if d.snapshotJPEGFn != nil {
		return d.snapshotJPEGFn(ctx, mon, opt)
	}
	return screen.SnapshotJPEG(ctx, mon, opt)
}

// watchMouse stops the task when the user takes the mouse. It reads the
// physical mice and touchpads directly, so the compositor moving the cursor
// by itself (Hyprland warps it on focus and workspace changes) never counts.
// While some pointer device can't be read (the udev rule isn't installed, or
// its access hasn't been applied yet), it also falls back to watching the
// cursor position.
func (d *Daemon) watchMouse(ctx context.Context, cancel context.CancelCauseFunc) {
	moved, readable, unreadable := d.openPointers(ctx, false)
	d.noteMouseWatch(readable, unreadable)
	if (readable == 0 || unreadable > 0) && d.hands != nil && d.hands.Pointer != nil {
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

// watchPointerActivity reports coalesced repeated physical pointer activity for
// fast sessions until ctx ends. When some pointer device can't be read directly
// it also runs a cursor-position fallback that ignores Omadive's own moves and
// Hyprland auto-warps.
func (d *Daemon) watchPointerActivity(ctx context.Context) <-chan struct{} {
	moved, readable, unreadable := d.openPointers(ctx, true)
	d.noteMouseWatch(readable, unreadable)
	if readable > 0 && unreadable == 0 {
		return moved
	}
	out := make(chan struct{}, 1)
	notify := func() {
		select {
		case out <- struct{}{}:
		default:
		}
	}
	if moved != nil {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case _, ok := <-moved:
					if !ok {
						return
					}
					notify()
				}
			}
		}()
	}
	if d.hands != nil && d.hands.Pointer != nil {
		go func() {
			d.hands.Rebaseline()
			d.watchCursorActivity(ctx, notify)
		}()
	}
	return out
}

// watchCursorActivity is the repeated-activity cursor fallback when physical
// evdev nodes are unreadable. It ignores Omadive's own moves and compositor
// auto-warps to the focused window or monitor center.
func (d *Daemon) watchCursorActivity(ctx context.Context, notify func()) {
	const (
		coldThreshold   = 40.0
		activeThreshold = 8.0
		activeWindow    = 2500 * time.Millisecond
	)
	t := time.NewTicker(60 * time.Millisecond)
	defer t.Stop()
	var lastActive time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		active := !lastActive.IsZero() && time.Since(lastActive) <= activeWindow
		threshold := coldThreshold
		if active {
			threshold = activeThreshold
		}
		if !d.hands.UserMoved(threshold) {
			continue
		}
		if !active {
			// Look again shortly: ride out a move of our own that was starting.
			select {
			case <-ctx.Done():
				return
			case <-time.After(80 * time.Millisecond):
			}
			if !d.hands.UserMoved(threshold) {
				continue
			}
		}
		if d.atWarpTarget() {
			d.hands.Rebaseline()
			continue
		}
		d.hands.Rebaseline()
		lastActive = time.Now()
		notify()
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

// friendly turns provider errors into something a user can act on.
func friendly(err error) string {
	return err.Error()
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
	unbind(d.cfg.BindStop)
	unbind(d.cfg.BindCommandBar)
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
	log.Printf("binds: stop=%q command bar=%q", d.cfg.BindStop, d.cfg.BindCommandBar)
}

func (d *Daemon) unregisterBinds() {
	var sb strings.Builder
	for _, k := range []string{d.cfg.BindStop, d.cfg.BindCommandBar} {
		if k != "" {
			fmt.Fprintf(&sb, "pcall(hl.unbind, %s) ", luaString(k))
		}
	}
	_ = d.hypr.Eval(sb.String())
}

// steadyOverlayLua stops Hyprland from animating the companion's window. The
// window covers the screen for a flight and shrinks to a small box afterwards
// (Pill.qml). Animated, that resize slides the companion home a second time.
// The rule is named, so setting it again replaces it.
const steadyOverlayLua = `hl.layer_rule({name="omadive-pill", match={namespace="^omadive-pill$"}, no_anim=true})`

func (d *Daemon) steadyOverlay() {
	if err := d.hypr.Eval(steadyOverlayLua); err != nil {
		log.Printf("overlay layer rule: %v", err)
	}
}

// watchHyprland restores the overlay rule and binds, and refreshes the keybind
// cheat sheet, whenever the user's Hyprland config reloads.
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
				d.steadyOverlay()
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
