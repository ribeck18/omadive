// Command omadive is Omadive's daemon and CLI.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/ribeck18/omadive/internal/llm"
	"github.com/ribeck18/omadive/internal/voice"
)

const usage = `omadive — a voice agent for Omarchy

Usage:
  omadive start               start Omadive (runs setup first if needed)
  omadive quit                stop the Omadive daemon
  omadive setup               add your OpenRouter key, download speech models, install the bar plugin
  omadive ask <text>          run a typed request
  omadive ptt start|stop      push-to-talk (bound to a Hyprland key by the daemon)
  omadive stop                stop the current task immediately
  omadive wake [on|off]       toggle the "Omadive" wake word
  omadive always-on [on|off]  listen without wake word or key (a decision model filters chatter)
  omadive config              bring the settings file up to date and print its path
  omadive config-reload       apply window workspace, pill, gate and cursor settings
  omadive status [--json]     show the daemon state
  omadive watch               print the live event stream
  omadive models [download]   check or download speech models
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
		req := ipc.Request{Cmd: "wake"}
		if len(args) > 1 {
			on := args[1] == "on" || args[1] == "true"
			req.Enabled = &on
		}
		var rep ipc.Reply
		if rep, err = callReply(req); err == nil && rep.Wake != nil {
			fmt.Printf("wake word %s\n", map[bool]string{true: "on", false: "off"}[*rep.Wake])
		}
	case "always-on", "always_on":
		req := ipc.Request{Cmd: "always_on"}
		if len(args) > 1 {
			on := args[1] == "on" || args[1] == "true"
			req.Enabled = &on
		}
		var rep ipc.Reply
		if rep, err = callReply(req); err == nil && rep.Wake != nil {
			fmt.Printf("always-on listening %s\n", map[bool]string{true: "on", false: "off"}[*rep.Wake])
		}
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

func status(asJSON bool) error {
	rep, err := callReply(ipc.Request{Cmd: "status"})
	if err != nil {
		return err
	}
	if asJSON {
		b, _ := json.MarshalIndent(rep.Status, "", "  ")
		fmt.Println(string(b))
		return nil
	}
	s := rep.Status
	fmt.Printf("state:      %s\nready:      %v\nwake word:  %v\nalways-on:  %v\nmodel:      %s\n", s.State, s.Ready, s.Wake, s.AlwaysOn, s.Model)
	if s.STT != "" {
		fmt.Printf("stt:        %s\n", s.STT)
	}
	if s.Transcript != "" {
		fmt.Printf("last heard: %s\n", s.Transcript)
	}
	if s.Reply != "" {
		fmt.Printf("last reply: %s\n", s.Reply)
	}
	if s.Error != "" {
		fmt.Printf("error:      %s\n", s.Error)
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

func hasUserUnit() bool {
	out, err := exec.Command("systemctl", "--user", "cat", "omadive.service").CombinedOutput()
	return err == nil && len(out) > 0
}

func needsSetup() bool {
	cfg, _ := config.Load()
	if cfg.ResolveAPIKey() == "" {
		return true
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
	if needsSetup() {
		if isTerminal() {
			if err := setup(); err != nil {
				return err
			}
		} else {
			// Launched from the app launcher: open setup in a terminal.
			exe, _ := os.Executable()
			return exec.Command("xdg-terminal-exec", "--title=Omadive setup", "-e", exe, "setup", "--then-start").Start()
		}
	}
	if hasUserUnit() {
		_ = exec.Command("systemctl", "--user", "reset-failed", "omadive.service").Run()
		if out, err := exec.Command("systemctl", "--user", "start", "omadive.service").CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl: %s", strings.TrimSpace(string(out)))
		}
	} else {
		exe, _ := os.Executable()
		logPath := filepath.Join(stateDir(), "omadive.log")
		_ = os.MkdirAll(filepath.Dir(logPath), 0o700)
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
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
	for i := 0; i < 50; i++ {
		if running() {
			notify("Omadive is ready. Hold Super+Alt+Space or say \"Omadive\".")
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return errors.New("daemon did not come up; check `journalctl --user -u omadive` or the log")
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

func isTerminal() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// ---- setup ----

func readSecret(prompt string) (string, error) {
	fmt.Print(prompt)
	if isTerminal() {
		_ = exec.Command("stty", "-F", "/dev/tty", "-echo").Run()
		defer func() { _ = exec.Command("stty", "-F", "/dev/tty", "echo").Run(); fmt.Println() }()
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimSpace(line), err
}

func setup() error {
	thenStart := len(os.Args) > 2 && os.Args[2] == "--then-start"
	cfg, _ := config.Load()
	fmt.Println("Omadive setup")
	fmt.Println("=========")

	// 1. OpenRouter key
	key := cfg.ResolveAPIKey()
	if key != "" {
		fmt.Println("✓ OpenRouter key found")
	} else {
		fmt.Println("Get a key at https://openrouter.ai/keys")
		for {
			k, err := readSecret("OpenRouter API key: ")
			if err != nil {
				return err
			}
			if k == "" {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			info, err := llm.New(cfg.BaseURL, k).Warm(ctx)
			cancel()
			if err != nil {
				fmt.Println("✗ that key didn't work:", err)
				continue
			}
			fmt.Printf("✓ key accepted (%s)\n", info.Label)
			if err := config.StoreKey(k); err != nil {
				fmt.Println("  keyring unavailable (" + err.Error() + "); saving to " + config.Path())
				cfg.APIKey = k
				if err := config.Save(cfg); err != nil {
					return err
				}
			} else {
				fmt.Println("✓ saved to your keyring")
			}
			break
		}
	}
	if msg, err := config.Sync(); err != nil {
		fmt.Println("✗ settings file:", err)
	} else if msg != "" {
		fmt.Println("✓", msg)
	} else {
		fmt.Println("✓ settings in", config.Path())
	}

	// 1b. Deepgram key (only when stt_provider = "deepgram")
	if cfg.STTProviderName() == "deepgram" {
		if cfg.ResolveDeepgramAPIKey() != "" {
			fmt.Println("✓ Deepgram key found")
		} else {
			fmt.Println("Get a Deepgram key at https://console.deepgram.com")
			for {
				k, err := readSecret("Deepgram API key: ")
				if err != nil {
					return err
				}
				if k == "" {
					continue
				}
				if err := config.StoreDeepgramKey(k); err != nil {
					fmt.Println("  keyring unavailable (" + err.Error() + "); saving to " + config.Path())
					cfg.DeepgramAPIKey = k
					if err := config.Save(cfg); err != nil {
						return err
					}
				} else {
					fmt.Println("✓ Deepgram key saved to your keyring")
				}
				break
			}
		}
	}

	// 2. Speech models
	if err := modelsForSetup(cfg); err != nil {
		return err
	}

	// 3. uinput access
	if f, err := os.OpenFile("/dev/uinput", os.O_WRONLY, 0); err != nil {
		fmt.Println("✗ /dev/uinput is not writable:", err)
		fmt.Println("  Install the package (it ships a udev rule) or log out and back in after installing.")
	} else {
		f.Close()
		fmt.Println("✓ keyboard/mouse access (/dev/uinput)")
	}

	// 3b. Reading the physical mouse, so taking it stops Omadive and the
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

	// 4. Bar plugin
	if err := pluginInstall(); err != nil {
		fmt.Println("✗ bar plugin:", err)
	}

	fmt.Println("\nDone. Hold Super+Alt+Space to talk, or say \"Omadive, ...\".")
	fmt.Println("Super+Ctrl+Escape (or moving your mouse) stops Omadive.")
	if thenStart {
		return start()
	}
	return nil
}

func modelsForSetup(cfg config.Config) error {
	if cfg.STTProviderName() == "deepgram" {
		if voice.CoreModelsPresent(cfg.ModelsDir) {
			fmt.Println("✓ core speech models (VAD/wake) present in", cfg.ModelsDir)
			return nil
		}
		fmt.Println("Downloading core speech models (VAD/wake, ≈5 MB) to", cfg.ModelsDir)
		return downloadModels(cfg.ModelsDir, voice.EnsureCoreModels)
	}
	return models(true)
}

func models(download bool) error {
	cfg, _ := config.Load()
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
