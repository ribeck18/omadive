// Command omadive is Omadive's daemon and CLI.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/daemon"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/stream"
	"github.com/ribeck18/omadive/internal/voice"
)

const usage = `omadive — a voice agent for Omarchy

Omadive listens continuously by default and can act during speech.
OpenAI receives microphone audio while listening and screenshots with requests.
OpenRouter receives screenshots and transcripts, plus microphone audio via Inworld realtime STT by default using the same OpenRouter key (may require OpenRouter alpha access; set stt_provider = "local" for on-device Parakeet, or "deepgram" for explicit legacy Deepgram).

Usage:
  omadive start               start Omadive (runs setup first if needed)
  omadive quit                stop the Omadive daemon
  omadive setup               pick a provider, check access and install the bar plugin
  omadive provider [name]     show or set openai or openrouter for the next start
  omadive live [on|off]       toggle, resume or pause continuous listening for this run
  omadive ask <text>          run a typed request
  omadive stop                stop the current task and pause listening
  omadive config              bring the settings file up to date and print its path
  omadive config-reload       apply desktop preferences, openai_fast_mode, window workspace, pill and cursor settings
  omadive status [--json]     show the daemon state
  omadive watch               print the live event stream
  omadive models [download]   check or download local speech models for OpenRouter (local/deepgram STT)
  omadive plugin install      add the Omarchy bar plugin (uninstall removes it)
  omadive binds               print the keybind cheat sheet the agent sees
  omadive daemon              run the daemon in the foreground
  omadive version
`

func main() {
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	args := os.Args[1:]
	if len(args) == 0 {
		fmt.Print(usage)
		return
	}
	var err error
	switch args[0] {
	case "daemon":
		err = runDaemon()
	case "start":
		err = start()
	case "quit":
		err = quit()
	case "setup":
		err = setup()
	case "provider":
		err = provider(args[1:])
	case "live", "always-on", "always_on":
		err = live(args[1:])
	case "ask":
		err = call(ipc.Request{Cmd: "ask", Text: strings.Join(args[1:], " ")})
	case "stop":
		err = call(ipc.Request{Cmd: "stop"})
	case "config":
		var msg string
		if msg, err = config.Sync(); err == nil {
			if msg != "" {
				fmt.Println(msg)
			}
			fmt.Println(config.Path())
		}
	case "config-reload", "reload":
		err = call(ipc.Request{Cmd: "config_reload"})
	case "status":
		err = status(len(args) > 1 && args[1] == "--json")
	case "watch":
		err = watch()
	case "models":
		err = models(len(args) > 1 && args[1] == "download")
	case "plugin":
		switch {
		case len(args) > 1 && args[1] == "install":
			err = pluginInstall()
		case len(args) > 1 && args[1] == "uninstall":
			err = pluginUninstall()
		case len(args) > 1 && args[1] == "loaded": // the shell was restarted by hand
			var src string
			if src, err = pluginSource(); err == nil {
				markPluginLoaded(src)
			}
		default:
			err = errors.New("usage: omadive plugin install|uninstall")
		}
	case "binds":
		err = printBinds()
	case "version", "--version", "-v":
		fmt.Println("omadive", daemon.Version)
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		err = fmt.Errorf("unknown command %q\n\n%s", args[0], usage)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "omadive:", err)
		os.Exit(1)
	}
}

func runDaemon() error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	return daemon.Run(ctx)
}

func callReply(req ipc.Request) (ipc.Reply, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return ipc.Call(ctx, req)
}

func call(req ipc.Request) error {
	_, err := callReply(req)
	return err
}

func running() bool {
	_, err := callReply(ipc.Request{Cmd: "ping"})
	return err == nil
}

func live(args []string) error {
	req := ipc.Request{Cmd: "live"}
	if len(args) != 0 {
		if len(args) != 1 || (args[0] != "on" && args[0] != "off" && args[0] != "true" && args[0] != "false") {
			return errors.New("usage: omadive live [on|off]")
		}
		on := args[0] == "on" || args[0] == "true"
		req.Enabled = &on
	}
	rep, err := callReply(req)
	if err == nil && rep.Enabled != nil {
		fmt.Println("Continuous listening", map[bool]string{true: "on", false: "off"}[*rep.Enabled])
	}
	return err
}

func status(asJSON bool) error {
	rep, err := callReply(ipc.Request{Cmd: "status"})
	if err != nil {
		return err
	}
	return printStatus(os.Stdout, rep.Status, asJSON)
}

func printStatus(w io.Writer, s *ipc.Status, asJSON bool) error {
	if s == nil {
		return errors.New("daemon returned no status")
	}
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(s)
	}
	field := func(label string, value any) { fmt.Fprintf(w, "%-13s%v\n", label+":", value) }
	field("state", s.State)
	field("ready", s.Ready)
	field("provider", s.Provider)
	field("model", s.Model)
	if s.Provider == "openai" {
		field("always-live", s.AlwaysLive)
		field("connected", s.StreamConnected)
		field("stream fps", fmt.Sprintf("%.1f", s.StreamFPS))
	} else {
		field("always-on", s.AlwaysOn)
		if s.Provider == "openrouter" {
			field("connected", s.StreamConnected)
			field("stream fps", fmt.Sprintf("%.1f", s.StreamFPS))
		}
	}
	if s.STT != "" {
		field("stt", s.STT)
	}
	if s.Transcript != "" {
		field("last heard", s.Transcript)
	}
	if s.Reply != "" {
		field("last reply", s.Reply)
	}
	if s.Error != "" {
		field("error", s.Error)
	}
	return nil
}

func watch() error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	return ipc.Subscribe(ctx, func(e ipc.Event) {
		b, _ := json.Marshal(e)
		fmt.Println(string(b))
	})
}

// ---- start / quit ----

// Use the packaged unit only when it runs this binary. A checkout may have
// a different protocol or providers. The unit also cannot inherit shell
// overrides, and importing keys into the whole user manager would expose them
// to unrelated services.
func useUserUnit(exe string, cfg config.Config) bool {
	if os.Getenv("OMADIVE_SOCKET") != "" ||
		os.Getenv(strings.ToUpper(cfg.Provider)+"_API_KEY") != "" ||
		(cfg.Provider == "openrouter" && cfg.STTProviderName() == "deepgram" && os.Getenv("DEEPGRAM_API_KEY") != "") {
		return false
	}
	out, err := exec.Command("systemctl", "--user", "show", "--property=ExecStart", "--value", "omadive.service").Output()
	if err != nil {
		return false
	}
	// ExecStart is rendered as "{ path=/usr/bin/omadive ; argv[]=... }".
	_, rest, ok := strings.Cut(string(out), "path=")
	if !ok {
		return false
	}
	path, _, ok := strings.Cut(rest, " ;")
	if !ok || !filepath.IsAbs(path) {
		return false
	}
	unit, err := os.Stat(path)
	if err != nil {
		return false
	}
	here, err := os.Stat(exe)
	return err == nil && os.SameFile(here, unit)
}

func needsSetup(cfg config.Config) bool {
	if cfg.ResolveProviderKey() == "" {
		return true
	}
	switch cfg.Provider {
	case "openai":
		return false
	case "openrouter":
		switch cfg.STTProviderName() {
		case "inworld":
			return false
		case "deepgram":
			return cfg.ResolveDeepgramAPIKey() == "" || !voice.CoreModelsPresent(cfg.ModelsDir)
		default:
			return !voice.ModelsPresent(cfg.ModelsDir)
		}
	default:
		return true
	}
}

func start() error {
	if running() {
		ensurePlugin()
		notify("Omadive is already running. Use omadive live on to resume or omadive stop to pause.")
		return nil
	}
	cfg, err := config.Load()
	if err != nil && !errors.Is(err, config.ErrGemini) { // setup below replaces Gemini
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if needsSetup(cfg) {
		if isTerminal() {
			if err := setup(); err != nil {
				return err
			}
			if cfg, err = config.Load(); err != nil {
				return err
			}
		} else {
			// Launched from the app launcher: open setup in a terminal.
			return exec.Command("xdg-terminal-exec", "--title=Omadive setup", "-e", exe, "setup", "--then-start").Start()
		}
	}
	if useUserUnit(exe, cfg) {
		_ = exec.Command("systemctl", "--user", "reset-failed", "omadive.service").Run()
		if out, err := exec.Command("systemctl", "--user", "start", "omadive.service").CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl: %s", strings.TrimSpace(string(out)))
		}
	} else {
		f, err := openLog(stateDir())
		if err != nil {
			return err
		}
		defer f.Close()
		cmd := exec.Command(exe, "daemon")
		cmd.Stdout, cmd.Stderr = f, f
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return err
		}
		fmt.Println("logging to", f.Name())
	}
	ensurePlugin()
	refreshShellPlugin()
	// A listening control socket precedes device and catalog initialization.
	// Wait until commands can be accepted before reporting readiness.
	for i := 0; i < 150; i++ {
		rep, err := callReply(ipc.Request{Cmd: "status"})
		if err == nil && rep.Status != nil {
			listening := rep.Status.AlwaysLive || rep.Status.AlwaysOn
			if rep.Status.Error != "" && !(rep.Status.Ready && listening && !rep.Status.StreamConnected) {
				return errors.New(rep.Status.Error)
			}
			if rep.Status.Ready && rep.Status.STT != "" {
				msg := "Omadive started. " + listeningHint(cfg)
				if rep.Status.Error != "" {
					msg += " " + rep.Status.Error
				}
				notify(msg)
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("daemon did not become ready, check `journalctl --user -u omadive` or the log")
}

func quit() error {
	// Always through the socket: it reaches exactly the daemon OMADIVE_SOCKET
	// names, and a clean exit leaves the systemd unit stopped, not failed.
	if !running() {
		return nil
	}
	if err := call(ipc.Request{Cmd: "quit"}); err != nil {
		return err
	}
	for i := 0; i < 30 && running(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

// openLog appends to the daemon log. It holds what the user says, so keep an
// existing file or folder private too.
func openLog(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "omadive.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func stateDir() string {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "omadive")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "omadive")
}

func notify(msg string) {
	if isTerminal() {
		fmt.Println(msg)
		return
	}
	_ = exec.Command("notify-send", "--app-name=Omadive", "Omadive", msg).Start()
}

// ---- setup ----

func listeningHint(cfg config.Config) string {
	mode := "Listens continuously from startup."
	if (cfg.Provider == "openai" && !cfg.AlwaysLive) || (cfg.Provider == "openrouter" && !cfg.AlwaysOn) {
		mode = "Starts paused. Use omadive live on to listen."
	}
	var sharing string
	switch cfg.Provider {
	case "openai":
		sharing = "openai receives microphone audio while listening and screenshots with requests."
	case "openrouter":
		switch cfg.STTProviderName() {
		case "inworld":
			sharing = "OpenRouter receives microphone audio via Inworld STT while listening and screenshots with requests."
		case "deepgram":
			sharing = "OpenRouter receives transcripts and screenshots. Deepgram receives microphone audio."
		default:
			sharing = "OpenRouter receives transcripts and screenshots. Speech recognition stays local (Parakeet)."
		}
	default:
		sharing = fmt.Sprintf("%s receives microphone audio while listening and screenshots with requests.", cfg.Provider)
	}
	return mode + " " + sharing + " Use omadive stop to pause."
}

func setup() error {
	thenStart := len(os.Args) > 2 && os.Args[2] == "--then-start"
	cfg, err := loadForProvider()
	if err != nil {
		return err
	}
	fmt.Println("Omadive setup")
	fmt.Println("=============")
	in := bufio.NewReader(os.Stdin)
	if err := setupProvider(in, &cfg, stream.Validate); err != nil {
		return err
	}
	if err := config.Update(cfg); err != nil {
		return err
	}
	fmt.Println("✓ settings in", config.Path())
	if cfg.Direct() {
		if err := checkCapture(cfg); err != nil {
			fmt.Println("✗ screen access:", err)
		}
		if err := checkClickTools(); err != nil {
			fmt.Println("✗ visual click fallback unavailable,", err)
		} else {
			fmt.Println("✓ local screen label recognition available")
		}
	}
	if err := speechModels(cfg, true); err != nil {
		return err
	}

	// uinput access
	if f, err := os.OpenFile("/dev/uinput", os.O_WRONLY, 0); err != nil {
		fmt.Println("✗ /dev/uinput is not writable:", err)
		fmt.Println("  Install the package (it ships a udev rule) or log out and back in after installing.")
	} else {
		f.Close()
		fmt.Println("✓ keyboard/mouse access (/dev/uinput)")
	}

	reportPointerAccess(os.Stdout, cfg, input.PointerAccess)

	// Bar plugin
	if err := pluginInstall(); err != nil {
		fmt.Println("✗ bar plugin:", err)
	}

	fmt.Println("\nSetup complete.")
	if cfg.BindStop != "" {
		fmt.Println("Stop Omadive with", cfg.BindStop)
	}
	if running() {
		fmt.Println("Restart to apply settings: omadive quit && omadive start")
	} else if !thenStart {
		fmt.Println("Run omadive start to launch.")
	}
	if thenStart {
		return start()
	}
	return nil
}

func reportPointerAccess(w io.Writer, cfg config.Config, pointerAccess func() (readable, unreadable []string)) {
	if !cfg.StopOnMouseMove && !cfg.Direct() {
		return
	}
	readable, unreadable := pointerAccess()
	switch {
	case len(unreadable) > 0:
		if cfg.Direct() {
			fmt.Fprintf(w, "✗ can't read %s; cursor-position fallback can miss stationary clicks, scrolls and button holds\n", strings.Join(unreadable, ", "))
		} else {
			fmt.Fprintf(w, "✗ can't read %s, so Omadive may stop by mistake when Hyprland moves the cursor\n", strings.Join(unreadable, ", "))
		}
		fmt.Fprintln(w, "  Install the package (it ships a udev rule), then run: sudo udevadm trigger --subsystem-match=input")
		fmt.Fprintln(w, "  (or log out and back in).")
	case len(readable) > 0:
		fmt.Fprintf(w, "✓ mouse access (%s)\n", strings.Join(readable, ", "))
	default:
		if cfg.Direct() {
			fmt.Fprintln(w, "✗ no mouse or touchpad found: cursor-position fallback can miss stationary clicks, scrolls and button holds")
		} else {
			fmt.Fprintln(w, "✗ no mouse or touchpad found: moving the cursor yourself is detected by its position only")
		}
	}
}

func models(download bool) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	return speechModels(cfg, download)
}

func speechModels(cfg config.Config, download bool) error {
	return speechModelsTo(os.Stdout, cfg, download)
}

func speechModelsTo(w io.Writer, cfg config.Config, download bool) error {
	if cfg.Provider == "openai" {
		fmt.Fprintln(w, "OpenAI streaming needs no local speech model.")
		return nil
	}
	if cfg.Provider == "openrouter" && cfg.STTProviderName() == "inworld" {
		fmt.Fprintln(w, "OpenRouter Inworld STT needs no local speech model.")
		return nil
	}
	if cfg.STTProviderName() == "deepgram" {
		if voice.CoreModelsPresent(cfg.ModelsDir) {
			fmt.Fprintln(w, "✓ speech activity model present in", cfg.ModelsDir)
			return nil
		}
		if !download {
			fmt.Fprintln(w, "✗ speech activity model missing; run `omadive models download`")
			return nil
		}
		fmt.Fprintln(w, "Downloading speech activity model to", cfg.ModelsDir)
		return downloadModels(cfg.ModelsDir, voice.EnsureCoreModels)
	}
	if voice.ModelsPresent(cfg.ModelsDir) {
		fmt.Fprintln(w, "✓ speech models present in", cfg.ModelsDir)
		return nil
	}
	if !download {
		fmt.Fprintln(w, "✗ speech models missing; run `omadive models download`")
		return nil
	}
	fmt.Fprintln(w, "Downloading speech models (≈700 MB, once) to", cfg.ModelsDir)
	return downloadModels(cfg.ModelsDir, voice.EnsureModels)
}

func downloadModels(dir string, ensure func(context.Context, string, func(string, int64, int64)) error) error {
	last := ""
	err := ensure(context.Background(), dir, func(name string, done, total int64) {
		line := fmt.Sprintf("  %s: %d MB", name, done>>20)
		if total > 0 {
			line = fmt.Sprintf("  %s: %d / %d MB", name, done>>20, total>>20)
		}
		if line != last {
			fmt.Printf("\r%-70s", line)
			last = line
		}
	})
	fmt.Println()
	if err != nil {
		return fmt.Errorf("model download: %w", err)
	}
	fmt.Println("✓ speech models ready")
	return nil
}

func printBinds() error {
	h, err := hypr.New()
	if err != nil {
		return err
	}
	b, err := h.Binds()
	if err != nil {
		return err
	}
	fmt.Println(agent.Cheatsheet(b))
	return nil
}
