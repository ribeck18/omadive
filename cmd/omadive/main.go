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

Usage:
  omadive start               start Omadive (runs setup first if needed)
  omadive quit                stop the Omadive daemon
  omadive setup               pick a provider, check access and install the bar plugin
  omadive provider [name]     show or set gemini, openai or openrouter for the next start
  omadive live [on|off]       toggle continuous mic and screen streaming for this run
  omadive ask <text>          run a typed request
  omadive ptt start|stop      push-to-talk (bound to a Hyprland key by the daemon)
  omadive stop                stop the current task immediately
  omadive wake [on|off]       toggle the "Omadive" wake word
  omadive always-on [on|off]  toggle gated listening with OpenRouter
  omadive config              bring the settings file up to date and print its path
  omadive config-reload       apply desktop preferences, window workspace, pill, gate and cursor settings
  omadive status [--json]     show the daemon state
  omadive watch               print the live event stream
  omadive models [download]   check or download speech models (direct mode only uses optional keywords)
  omadive plugin install      add the Omarchy bar plugin (uninstall removes it)
  omadive binds               print the keybind cheat sheet the agent sees
  omadive daemon              run the daemon in the foreground
  omadive version
`

func main() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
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
	case "live":
		err = toggle("live", "continuous streaming", args[1:])
	case "ask":
		err = call(ipc.Request{Cmd: "ask", Text: strings.Join(args[1:], " ")})
	case "ptt":
		if len(args) < 2 || (args[1] != "start" && args[1] != "stop") {
			err = errors.New("usage: omadive ptt start|stop")
			break
		}
		err = call(ipc.Request{Cmd: "ptt_" + args[1]})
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
	case "wake":
		err = toggle("wake", "wake word", args[1:])
	case "always-on", "always_on":
		err = toggle("always_on", "always-on listening", args[1:])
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

func toggle(cmd, name string, args []string) error {
	req := ipc.Request{Cmd: cmd}
	if len(args) != 0 {
		if len(args) != 1 || (args[0] != "on" && args[0] != "off" && args[0] != "true" && args[0] != "false") {
			return fmt.Errorf("usage: omadive %s [on|off]", strings.ReplaceAll(cmd, "_", "-"))
		}
		on := args[0] == "on" || args[0] == "true"
		req.Enabled = &on
	}
	rep, err := callReply(req)
	if err == nil && rep.Wake != nil {
		fmt.Printf("%s %s\n", name, map[bool]string{true: "on", false: "off"}[*rep.Wake])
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
	field("wake word", s.Wake)
	field("provider", s.Provider)
	field("model", s.Model)
	if s.Provider == "gemini" || s.Provider == "openai" {
		field("always-live", s.AlwaysLive)
		field("connected", s.StreamConnected)
		field("stream fps", fmt.Sprintf("%.1f", s.StreamFPS))
	} else {
		field("always-on", s.AlwaysOn)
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
		(!cfg.Direct() && cfg.STTProviderName() == "deepgram" && os.Getenv("DEEPGRAM_API_KEY") != "") {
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
	if cfg.Direct() {
		return false // wake-word detection is optional, push-to-talk needs only PipeWire
	}
	if cfg.STTProviderName() == "deepgram" {
		return cfg.ResolveDeepgramAPIKey() == "" || !voice.CoreModelsPresent(cfg.ModelsDir)
	}
	return !voice.ModelsPresent(cfg.ModelsDir)
}

func start() error {
	if running() {
		ensurePlugin()
		notify("Omadive is already running")
		return nil
	}
	cfg, err := config.Load()
	if err != nil {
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
		logPath := filepath.Join(stateDir(), "omadive.log")
		_ = os.MkdirAll(filepath.Dir(logPath), 0o700)
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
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
		fmt.Println("logging to", logPath)
	}
	ensurePlugin()
	refreshShellPlugin()
	// A listening control socket precedes device and catalog initialization.
	// Wait until commands can be accepted before advertising the shortcuts.
	for i := 0; i < 150; i++ {
		rep, err := callReply(ipc.Request{Cmd: "status"})
		if err == nil && rep.Status != nil {
			if rep.Status.Error != "" {
				return errors.New(rep.Status.Error)
			}
			if rep.Status.Ready && (!cfg.Direct() || rep.Status.STT != "") {
				notify("Omadive started. " + talkHint(cfg))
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

func talkHint(cfg config.Config) string {
	var hints []string
	if cfg.BindPushToTalk != "" {
		hints = append(hints, "Hold "+cfg.BindPushToTalk+" to talk.")
	}
	if cfg.WakeEnabled && voice.WakeModelPresent(cfg.ModelsDir) {
		hints = append(hints, fmt.Sprintf("Say %q to wake Omadive.", cfg.WakeWord))
	}
	return strings.Join(hints, " ")
}

func setup() error {
	thenStart := len(os.Args) > 2 && os.Args[2] == "--then-start"
	cfg, err := config.Load()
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
		if cfg.Provider == "openai" {
			if err := checkClickTools(); err != nil {
				fmt.Println("✗ visual click fallback unavailable,", err)
			} else {
				fmt.Println("✓ local screen label recognition available")
			}
		}
	}
	if err := modelsForSetup(cfg, in); err != nil {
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

	// Reading the physical mouse, so taking it stops Omadive and the
	// compositor moving the cursor doesn't.
	switch readable, unreadable := input.PointerAccess(); {
	case len(unreadable) > 0:
		fmt.Printf("✗ can't read %s, so Omadive may stop by mistake when Hyprland moves the cursor\n", strings.Join(unreadable, ", "))
		fmt.Println("  Install the package (it ships a udev rule), then run: sudo udevadm trigger --subsystem-match=input")
		fmt.Println("  (or log out and back in).")
	case len(readable) > 0:
		fmt.Printf("✓ mouse access (%s)\n", strings.Join(readable, ", "))
	default:
		fmt.Println("✗ no mouse or touchpad found: moving the cursor yourself is detected by its position only")
	}

	// Bar plugin
	if err := pluginInstall(); err != nil {
		fmt.Println("✗ bar plugin:", err)
	}

	fmt.Println("\nDone.", talkHint(cfg))
	if cfg.BindStop != "" {
		fmt.Println("Stop Omadive with", cfg.BindStop)
	}
	if running() {
		fmt.Println("Restart to apply settings: omadive quit && omadive start")
	}
	if thenStart {
		return start()
	}
	return nil
}

func modelsForSetup(cfg config.Config, in *bufio.Reader) error {
	if cfg.Direct() {
		fmt.Println("✓ direct streaming needs no local speech recognition")
		if !cfg.WakeEnabled || voice.WakeModelPresent(cfg.ModelsDir) {
			return nil
		}
		fmt.Print("Download the optional model for wake-word and local \"stop\" detection (≈5 MB)? [y/N] ")
		answer, err := readLine(in)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if strings.EqualFold(answer, "y") || strings.EqualFold(answer, "yes") {
			if err := downloadModels(cfg.ModelsDir, voice.EnsureWakeModel); err != nil {
				fmt.Println("✗", err)
			}
		}
		if !voice.WakeModelPresent(cfg.ModelsDir) {
			fmt.Println("Run `omadive models download` and restart to enable the wake word and local \"stop\" detection.")
		}
		return nil
	}
	if cfg.STTProviderName() == "deepgram" {
		if voice.CoreModelsPresent(cfg.ModelsDir) {
			fmt.Println("✓ core speech models (VAD/wake) present in", cfg.ModelsDir)
			return nil
		}
		fmt.Println("Downloading core speech models (VAD/wake, ≈5 MB) to", cfg.ModelsDir)
		return downloadModels(cfg.ModelsDir, voice.EnsureCoreModels)
	}
	return speechModels(cfg, true)
}

func models(download bool) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.Direct() {
		if voice.WakeModelPresent(cfg.ModelsDir) {
			fmt.Println("✓ wake-word model present in", cfg.ModelsDir)
			return nil
		}
		if download {
			return downloadModels(cfg.ModelsDir, voice.EnsureWakeModel)
		}
		fmt.Println("Direct streaming needs no local speech model. Run `omadive models download` for wake-word and local \"stop\" detection.")
		return nil
	}
	return speechModels(cfg, download)
}

func speechModels(cfg config.Config, download bool) error {
	if voice.ModelsPresent(cfg.ModelsDir) {
		fmt.Println("✓ speech models present in", cfg.ModelsDir)
		return nil
	}
	if !download {
		if cfg.STTProviderName() == "deepgram" && voice.CoreModelsPresent(cfg.ModelsDir) {
			fmt.Println("✓ core speech models (VAD/wake) present in", cfg.ModelsDir, "(stt_provider = deepgram)")
			fmt.Println("  run `omadive models download` if you also want the local Parakeet model")
			return nil
		}
		fmt.Println("✗ speech models missing; run `omadive models download`")
		return nil
	}
	fmt.Println("Downloading speech models (≈700 MB, once) to", cfg.ModelsDir)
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
