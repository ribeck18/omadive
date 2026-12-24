package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
	"golang.org/x/sys/unix"
)

// loadForProvider lets a config that still names Gemini choose another provider.
func loadForProvider() (config.Config, error) {
	cfg, err := config.Load()
	if errors.Is(err, config.ErrGemini) {
		fmt.Println("Your settings use Gemini, which isn't supported yet. Choose another provider.")
		cfg.Provider = config.Providers[0]
		err = nil
	}
	return cfg, err
}

func provider(args []string) error {
	load := loadForProvider
	if len(args) == 0 {
		load = config.Load
	}
	cfg, err := load()
	if err != nil {
		return err
	}
	if len(args) == 0 {
		fmt.Println(cfg.Provider)
		return nil
	}
	if len(args) != 1 {
		return errors.New("usage: omadive provider [openai|openrouter]")
	}
	if err := selectProvider(&cfg, args[0]); err != nil {
		return err
	}
	if err := config.Update(cfg); err != nil {
		return err
	}
	fmt.Printf("Provider for next start: %s (%s)\n", cfg.Provider, cfg.ProviderModel())
	fmt.Println(listeningHint(cfg))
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
	cfg.Provider = name
	return nil
}

func selectSTTProvider(cfg *config.Config, name string) error {
	name = strings.ToLower(strings.TrimSpace(name))
	if !slices.Contains(config.STTProviders, name) {
		return fmt.Errorf("choose speech recognition from %s", strings.Join(config.STTProviders, ", "))
	}
	cfg.STTProvider = name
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
	return setupProviderTo(os.Stdout, in, cfg, validate)
}

func setupProviderTo(out io.Writer, in *bufio.Reader, cfg *config.Config, validate validateSession) error {
	fmt.Fprintf(out, "Provider (%s) [%s]: ", strings.Join(config.Providers, "/"), cfg.Provider)
	choice, err := readLine(in)
	if err != nil {
		return err
	}
	if choice != "" {
		if err := selectProvider(cfg, choice); err != nil {
			return err
		}
	}
	if cfg.Provider == "openrouter" {
		curSTT := cfg.STTProviderName()
		options := "inworld/local"
		fmt.Fprintln(out, "  inworld: realtime cloud STT via OpenRouter (sends mic audio through OpenRouter; may require OpenRouter alpha access — choose local if unavailable)")
		fmt.Fprintln(out, "  local:   on-device Parakeet (keeps mic audio on this machine; downloads local speech models)")
		if curSTT == "deepgram" {
			options = "inworld/local/deepgram"
			fmt.Fprintln(out, "  deepgram: explicit legacy Deepgram streaming (sends mic audio to Deepgram; requires a second API key)")
		}
		fmt.Fprintf(out, "Speech recognition (%s) [%s]: ", options, curSTT)
		sttChoice, err := readLine(in)
		if err != nil {
			return err
		}
		if sttChoice != "" {
			if err := selectSTTProvider(cfg, sttChoice); err != nil {
				return err
			}
		} else {
			cfg.STTProvider = curSTT
		}

		curModel := strings.TrimSpace(cfg.Model)
		if curModel == "" {
			curModel = config.Default().Model
		}
		fmt.Fprintf(out, "OpenRouter model (model ID or @preset/...) [%s]: ", curModel)
		modelChoice, err := readLine(in)
		if err != nil {
			return err
		}
		if modelChoice != "" {
			cfg.Model = modelChoice
		} else {
			cfg.Model = curModel
		}

		curDeep := strings.TrimSpace(cfg.DeepModel)
		if curDeep == "" {
			curDeep = cfg.Model
		}
		fmt.Fprintf(out, "OpenRouter escalation model (model ID or @preset/...) [%s]: ", curDeep)
		deepChoice, err := readLine(in)
		if err != nil {
			return err
		}
		if deepChoice != "" {
			cfg.DeepModel = deepChoice
		} else {
			cfg.DeepModel = curDeep
		}
	}
	fmt.Fprintln(out, listeningHint(*cfg))
	fmt.Fprintln(out, "Actions including typing, submissions and commands can run while you speak.")
	switch cfg.Provider {
	case "openai":
		fmt.Fprintln(out, "OpenAI transcribes speech on live and final transcription connections. The desktop model receives text, screenshots, focused window titles and action results. No voice replies.")
		fmt.Fprintln(out, "Some clicks send a 384 × 224 close-up of the control to OpenAI to check the location.")
		fmt.Fprintln(out, "The setup check sends synthetic text. Setup, transcription and desktop requests can incur API charges.")
	case "openrouter":
		switch cfg.STTProviderName() {
		case "inworld":
			fmt.Fprintln(out, "OpenRouter streams microphone audio to Inworld realtime STT using your OpenRouter API key (no 2nd key or local speech model needed; may require OpenRouter alpha access — choose local if unavailable). The desktop model receives text, screenshots, focused window titles and action results. No voice replies.")
		case "deepgram":
			fmt.Fprintln(out, "Explicit legacy Deepgram transcribes microphone audio using a second Deepgram API key. OpenRouter receives transcripts, screenshots, focused window titles and action results. No voice replies.")
		default:
			fmt.Fprintln(out, "On-device Parakeet transcribes speech locally (mic audio stays on this machine). OpenRouter receives transcripts, screenshots, focused window titles and action results. No voice replies.")
		}
		fmt.Fprintln(out, "Some clicks send a 384 × 224 close-up of the control to OpenRouter to check the location.")
		fmt.Fprintln(out, "The setup check verifies OpenRouter authentication via GET /key (not configured model or Inworld STT access; custom endpoints may fall back to a synthetic text check on 404). Transcription (when cloud STT is selected) and desktop requests can incur API charges.")
	}
	if err := setupKey(in, cfg, validate); err != nil {
		return err
	}
	fmt.Fprintln(out, "✓", cfg.Provider, "key ready")
	if cfg.Provider == "openrouter" && cfg.STTProviderName() == "deepgram" && cfg.ResolveDeepgramAPIKey() == "" {
		fmt.Fprintln(out, "A second API key is only needed for explicit legacy Deepgram STT.")
		fmt.Fprintln(out, "Get a Deepgram key at https://console.deepgram.com")
		k, err := readSecret(in, "Deepgram")
		if err != nil {
			return err
		}
		if err := config.StoreDeepgramKey(k); err != nil {
			fmt.Fprintln(out, "Keyring unavailable. Saving the Deepgram key to", config.Path())
			cfg.DeepgramAPIKey = k
		}
	}
	return nil
}

func setupKey(in *bufio.Reader, cfg *config.Config, validate validateSession) error {
	if key := cfg.ResolveProviderKey(); key != "" {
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
	keyURL := map[string]string{
		"openai":     "https://platform.openai.com/api-keys",
		"openrouter": "https://openrouter.ai/keys",
	}[cfg.Provider]
	fmt.Println("Get a key at", keyURL)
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

// Confirm the provider accepts the API key.
// OpenAI checks transcription and the fast plain-command Responses shape
// with a synthetic, billable text-only request (no desktop data, shortcuts,
// history or JSON tools).
// OpenRouter checks authentication via GET /key (not configured model or STT
// access); custom OpenRouter-compatible endpoints may fall back to a synthetic
// text check if GET /key returns 404.
func checkKey(cfg config.Config, key string, validate validateSession) error {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	var err error
	switch cfg.Provider {
	case "openai":
		err = validate(ctx, cfg.Provider, stream.SessionConfig{
			APIKey:         key,
			Model:          cfg.ProviderModel(),
			OpenAIFastMode: cfg.OpenAIFastMode,
		})
	case "openrouter":
		err = validate(ctx, cfg.Provider, stream.SessionConfig{
			APIKey:        key,
			Model:         cfg.Model,
			BaseURL:       cfg.BaseURL,
			STTProvider:   cfg.STTProviderName(),
			DeepModel:     cfg.DeepModel,
			Reasoning:     cfg.Reasoning,
			DeepReasoning: cfg.DeepEffort,
			ProviderSort:  cfg.ProviderSort,
			ProviderOrder: slices.Clone(cfg.ProviderOrder),
		})
	default:
		return fmt.Errorf("unsupported provider %q", cfg.Provider)
	}
	if err != nil {
		msg := strings.ReplaceAll(err.Error(), url.QueryEscape(key), "[redacted]")
		msg = strings.ReplaceAll(msg, key, "[redacted]")
		return fmt.Errorf("could not verify %s (%s): %s", cfg.Provider, cfg.ProviderModel(), msg)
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
