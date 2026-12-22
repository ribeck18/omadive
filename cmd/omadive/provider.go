package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/llm"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
	"golang.org/x/sys/unix"
)

func provider(args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		fmt.Println(cfg.Provider)
		return nil
	}
	if len(args) != 1 {
		return errors.New("usage: omadive provider [gemini|openai|openrouter]")
	}
	if err := selectProvider(&cfg, args[0]); err != nil {
		return err
	}
	if err := config.Update(cfg); err != nil {
		return err
	}
	fmt.Printf("Provider for next start: %s (%s)\n", cfg.Provider, cfg.ProviderModel())
	if needsSetup(cfg) {
		fmt.Println("Run `omadive setup` to finish configuring this provider.")
	}
	if running() {
		fmt.Println("Restart to apply settings: omadive quit && omadive start")
	}
	return nil
}

func selectProvider(cfg *config.Config, name string) error {
	name = strings.ToLower(strings.TrimSpace(name))
	if !slices.Contains(config.Providers, name) {
		return fmt.Errorf("choose a provider from %s", strings.Join(config.Providers, ", "))
	}
	if cfg.Provider != name && cfg.AlwaysLive {
		// A new destination requires a new opt-in to continuous sharing.
		cfg.AlwaysLive = false
		fmt.Println("Switching providers resets always_live to false.")
	}
	cfg.Provider = name
	return nil
}

func readLine(in *bufio.Reader) (string, error) {
	line, err := in.ReadString('\n')
	if errors.Is(err, io.EOF) && len(line) > 0 {
		err = nil
	}
	return strings.TrimSpace(line), err
}

func isTerminal() bool {
	_, err := unix.IoctlGetTermios(int(os.Stdin.Fd()), unix.TCGETS)
	return err == nil
}

func readSecret(in *bufio.Reader, label string) (string, error) {
	fd := int(os.Stdin.Fd())
	var interrupted chan os.Signal
	if tty, err := unix.IoctlGetTermios(fd, unix.TCGETS); err == nil {
		// Restore terminal echo even if setup is interrupted during the read.
		interrupted = make(chan os.Signal, 1)
		signal.Notify(interrupted, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer signal.Stop(interrupted)
		hidden := *tty
		hidden.Lflag &^= unix.ECHO
		if err := unix.IoctlSetTermios(fd, unix.TCSETS, &hidden); err != nil {
			return "", fmt.Errorf("hide key input: %w", err)
		}
		defer func() {
			_ = unix.IoctlSetTermios(fd, unix.TCSETS, tty)
			fmt.Println()
		}()
	}
	fmt.Print(label, " API key: ")
	type result struct {
		key string
		err error
	}
	line := make(chan result, 1)
	go func() {
		key, err := readLine(in)
		line <- result{key, err}
	}()
	select {
	case <-interrupted:
		return "", errors.New("setup interrupted")
	case r := <-line:
		if r.err == nil && r.key == "" {
			return "", errors.New("an API key is required")
		}
		return r.key, r.err
	}
}

type validateSession func(context.Context, string, stream.SessionConfig) error

func setupProvider(in *bufio.Reader, cfg *config.Config, validate validateSession) error {
	fmt.Printf("Provider (%s) [%s]: ", strings.Join(config.Providers, "/"), cfg.Provider)
	choice, err := readLine(in)
	if err != nil {
		return err
	}
	if choice != "" {
		if err := selectProvider(cfg, choice); err != nil {
			return err
		}
	}
	if cfg.Direct() {
		fmt.Printf("Omadive sends microphone audio and screen images to %s during live sessions.\n", cfg.Provider)
		fmt.Println("Push-to-talk and wake-word requests include up to 250 ms of microphone audio from before the trigger.")
		if cfg.Provider == "openai" {
			fmt.Println("OpenAI also receives speech over a live transcription connection. The desktop model sees evolving text, focused window titles and action results.")
			fmt.Println("Actions including typing, submissions and commands can run while you speak, before release. Use the stop shortcut to take back control.")
			fmt.Println("Checking a control can send a 384×224 close-up. Live transcription, repeated model responses and checks can add API charges.")
		}
		if cfg.FollowUpSeconds > 0 {
			fmt.Printf("Triggered voice sessions keep sharing the mic and screen until %d seconds of inactivity.\n", cfg.FollowUpSeconds)
			fmt.Println("Set follow_up_seconds = 0 in config.toml to disable follow-ups.")
		} else {
			fmt.Println("Follow-up sharing is disabled.")
		}
		if fps := stream.FrameRate(cfg.Provider, cfg.StreamFPSMax); fps < cfg.StreamFPSMax {
			fmt.Printf("%s limits live video to %g FPS.\n", cfg.Provider, fps)
		}
		if cfg.AlwaysLive {
			fmt.Println("Always-live is enabled. Sharing begins when the daemon starts.")
		}
	}
	if err := setupKey(in, cfg, validate); err != nil {
		return err
	}
	fmt.Println("✓", cfg.Provider, "key ready")
	if !cfg.Direct() && cfg.STTProviderName() == "deepgram" && cfg.ResolveDeepgramAPIKey() == "" {
		fmt.Println("Get a Deepgram key at https://console.deepgram.com")
		k, err := readSecret(in, "Deepgram")
		if err != nil {
			return err
		}
		if err := config.StoreDeepgramKey(k); err != nil {
			fmt.Println("Keyring unavailable. Saving the Deepgram key to", config.Path())
			cfg.DeepgramAPIKey = k
		}
	}
	return nil
}

func setupKey(in *bufio.Reader, cfg *config.Config, validate validateSession) error {
	if key := cfg.ResolveProviderKey(); key != "" {
		if !cfg.Direct() {
			return nil
		}
		err := checkKey(*cfg, key, validate)
		if err == nil {
			return nil
		}
		env := strings.ToUpper(cfg.Provider) + "_API_KEY"
		if strings.TrimSpace(os.Getenv(env)) != "" {
			return fmt.Errorf("%w. Check %s", err, env)
		}
		fmt.Println(err)
		fmt.Println("Enter a replacement key or leave it blank to cancel.")
	}
	url := map[string]string{
		"gemini":     "https://aistudio.google.com/apikey",
		"openai":     "https://platform.openai.com/api-keys",
		"openrouter": "https://openrouter.ai/keys",
	}[cfg.Provider]
	fmt.Println("Get a key at", url)
	key, err := readSecret(in, cfg.Provider)
	if err != nil {
		return err
	}
	if err := checkKey(*cfg, key, validate); err != nil {
		return err
	}
	if err := config.StoreProviderKey(cfg.Provider, key); err == nil {
		fmt.Println("✓ key saved to your keyring")
		return nil
	}
	switch cfg.Provider {
	case "gemini":
		cfg.GeminiAPIKey = key
	case "openai":
		cfg.OpenAIAPIKey = key
	case "openrouter":
		cfg.APIKey = key
	}
	if cfg.ResolveProviderKey() != key {
		return errors.New("could not replace your existing keyring entry")
	}
	fmt.Println("Keyring unavailable. Saving the key to", config.Path())
	return nil
}

// Confirm the server accepts this model and the daemon's tool schema.
// The handshake sends no live desktop or microphone data.
func checkKey(cfg config.Config, key string, validate validateSession) error {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	var err error
	if cfg.Direct() {
		err = validate(ctx, cfg.Provider, stream.SessionConfig{
			APIKey: key, Model: cfg.ProviderModel(), VoiceReply: cfg.VoiceReply,
			Thinking: "minimal", SystemPrompt: stream.SystemPrompt("", ""), Tools: stream.DesktopTools(cfg.Provider),
		})
	} else {
		_, err = llm.New(cfg.BaseURL, key).Warm(ctx)
	}
	if err != nil {
		return fmt.Errorf("could not verify %s (%s): %s", cfg.Provider, cfg.ProviderModel(), strings.ReplaceAll(err.Error(), key, "[redacted]"))
	}
	return nil
}

// A normal stream can work without the higher-resolution OCR fallback.
// Check it separately so setup can explain why a label may be unavailable.
func checkClickTools() error {
	if _, err := exec.LookPath("grim"); err != nil {
		return errors.New("install grim to capture the focused screen for label checks")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "tesseract", "--list-langs")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	langs, err := cmd.Output()
	if err != nil || !slices.Contains(strings.Fields(string(langs)), "eng") {
		return errors.New("install tesseract and tesseract-data-eng to locate English labels")
	}
	return nil
}

// checkCapture probes the same Wayland stream and fallback as the daemon.
// Discard the first image locally, independently of the key handshake.
func checkCapture(cfg config.Config) error {
	h, err := hypr.New()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	warnings := make(chan error, 2)
	s := screen.NewStream(screen.StreamOptions{
		Options:        screen.Options{MaxWidth: cfg.ShotWidth, MaxHeight: cfg.ShotHeight, Quality: cfg.ShotQuality},
		FocusedMonitor: h.FocusedMonitor,
		OnError: func(err error) {
			select {
			case warnings <- err:
			default:
			}
		},
	})
	if err := s.Start(ctx); err != nil {
		return err
	}
	var shot *screen.Shot
	select {
	case shot = <-s.Frames():
	case <-ctx.Done():
	}
	s.Close()
	close(warnings)
	for err := range warnings {
		fmt.Println("  capture:", err)
	}
	if shot != nil && len(shot.JPEG) > 0 {
		fmt.Printf("✓ screen access (%s, %d×%d)\n", shot.Monitor.Name, shot.Width, shot.Height)
		return nil
	}
	return errors.New("could not capture a frame. Check Wayland access and the grim fallback")
}
