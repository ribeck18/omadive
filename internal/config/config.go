// Package config loads ~/.config/omadive/config.toml and resolves provider keys.
package config

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

type Config struct {
	// Direct streaming. AlwaysLive is independent of OpenRouter's AlwaysOn gate.
	Provider        string  `toml:"provider"`
	GeminiAPIKey    string  `toml:"gemini_api_key"`
	OpenAIAPIKey    string  `toml:"openai_api_key"`
	GeminiModel     string  `toml:"gemini_model"`
	OpenAIModel     string  `toml:"openai_model"`
	AlwaysLive      bool    `toml:"always_live"`
	FollowUpSeconds int     `toml:"follow_up_seconds"`
	StreamFPSMax    float64 `toml:"stream_fps_max"`
	StreamFPSIdle   float64 `toml:"stream_fps_idle"`
	FastCursor      bool    `toml:"fast_cursor"`
	VoiceReply      bool    `toml:"voice_reply"`
	DesktopContext  string  `toml:"desktop_context"`

	// OpenRouter
	APIKey       string `toml:"api_key"`    // prefer OPENROUTER_API_KEY or the keyring
	BaseURL      string `toml:"base_url"`   // default https://openrouter.ai/api/v1
	Model        string `toml:"model"`      // fast model
	DeepModel    string `toml:"deep_model"` // escalation model
	Reasoning    string `toml:"reasoning"`  // fast model reasoning: none|low|medium|high
	DeepEffort   string `toml:"deep_reasoning"`
	MaxSteps     int    `toml:"max_steps"`     // turns per task
	ProviderSort string `toml:"provider_sort"` // OpenRouter provider sort: "latency" (default), "throughput", "price", "" to disable
	// Providers to try first. One provider keeps the prompt cache in one
	// place; switching providers means a cold, slow first call. Empty: each
	// model sticks to the first provider that serves it.
	ProviderOrder []string `toml:"provider_order"`
	// LiveLoop acts while the user is still talking: live transcripts and
	// screen frames feed a continuous model loop. false = classic turns.
	LiveLoop bool `toml:"live_loop"`

	// Voice
	STTProvider      string   `toml:"stt_provider"`      // "local" (Parakeet) | "deepgram"
	DeepgramAPIKey   string   `toml:"deepgram_api_key"`  // prefer DEEPGRAM_API_KEY or the keyring
	DeepgramModel    string   `toml:"deepgram_model"`    // default "nova-3"
	DeepgramLanguage string   `toml:"deepgram_language"` // default "en" ("multi" for multilingual)
	DeepgramKeyterms []string `toml:"deepgram_keyterms"` // extra terms boosted on nova-3
	WakeWord         string   `toml:"wake_word"`
	WakeEnabled      bool     `toml:"wake_enabled"`
	// Always-on: listen to every phrase, no wake word or key. A decision
	// model on OpenRouter judges whether each phrase is a command.
	AlwaysOn      bool    `toml:"always_on"`
	GateModel     string  `toml:"gate_model"`
	GateThreshold float64 `toml:"gate_threshold"` // command probability needed (0..1)
	MicDevice     string  `toml:"mic_device"`
	ASRThreads    int     `toml:"asr_threads"`
	ModelsDir     string  `toml:"models_dir"`

	// Screen
	ShotWidth   int `toml:"screenshot_width"`
	ShotHeight  int `toml:"screenshot_height"`
	ShotQuality int `toml:"screenshot_quality"`

	// Browser
	CDPPort int `toml:"cdp_port"`

	// Where Omadive launches new windows: current or new.
	WindowWorkspace string `toml:"window_workspace"`

	// Hyprland binds (registered at runtime, never written to your config)
	BindPushToTalk string `toml:"bind_push_to_talk"`
	BindStop       string `toml:"bind_stop"`
	BindCommandBar string `toml:"bind_command_bar"`
	CommandBarCmd  string `toml:"command_bar_command"`

	// Drive mode
	StopOnMouseMove bool `toml:"stop_on_mouse_move"`
	CursorGlideMs   int  `toml:"cursor_glide_ms"` // pointer glide time for long moves; 0 = jump
	HideCursor      bool `toml:"hide_cursor"`     // hide the real cursor while the companion's pointer drives

	// Floating pill
	PillEnabled  bool   `toml:"pill_enabled"`
	Character    string `toml:"character"`     // one of Characters
	Palette      string `toml:"palette"`       // one of Palettes
	PillPosition string `toml:"pill_position"` // bottom-center | bottom-left | bottom-right | top-center | top-left | top-right
}

// Providers are the supported agent backends. The first is the fresh-install default.
var Providers = []string{"gemini", "openai", "openrouter"}

// Direct reports whether the selected provider accepts audio and images directly.
func (c Config) Direct() bool { return c.Provider == "gemini" || c.Provider == "openai" }

// ProviderModel returns the model ID for the selected provider.
func (c Config) ProviderModel() string {
	switch c.Provider {
	case "gemini":
		return c.GeminiModel
	case "openai":
		return c.OpenAIModel
	case "openrouter":
		return c.Model
	}
	return ""
}

// STTProviders are the supported speech-to-text backends. The first is the default.
var STTProviders = []string{"local", "deepgram"}

// Characters are the looks the companion can take. Each one has its own
// cursor form for drive mode. The first is the default.
var Characters = []string{"pill", "raindrop", "octagon", "dots"}

// Palettes are the companion's color sets. The first is the default. The
// colors themselves live in the shell plugin (plugin/omadive/Looks.js).
var Palettes = []string{"aurora", "iris", "signal", "ember", "bloom", "moss", "mono"}

// oneOf returns v (trimmed, lower-cased) if it is in list, else list[0].
func oneOf(v string, list []string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	for _, s := range list {
		if v == s {
			return v
		}
	}
	return list[0]
}

// STTProviderName is the configured STT provider, or "local" if unset/unknown.
func (c Config) STTProviderName() string { return oneOf(c.STTProvider, STTProviders) }

// CharacterName is the configured character, or the default if the value
// isn't one of Characters.
func (c Config) CharacterName() string { return oneOf(c.Character, Characters) }

// PaletteName is the configured palette, or the default if the value isn't
// one of Palettes.
func (c Config) PaletteName() string { return oneOf(c.Palette, Palettes) }

func Default() Config {
	home, _ := os.UserHomeDir()
	return Config{
		Provider:         Providers[0],
		GeminiModel:      "gemini-4-live",
		OpenAIModel:      "gpt-realtime",
		FollowUpSeconds:  20,
		StreamFPSMax:     5,
		FastCursor:       true,
		BaseURL:          "https://openrouter.ai/api/v1",
		Model:            "anthropic/claude-haiku-5.5",
		DeepModel:        "anthropic/claude-sonnet-5.5",
		Reasoning:        "none",
		DeepEffort:       "low",
		MaxSteps:         25,
		ProviderSort:     "latency",
		ProviderOrder:    []string{},
		LiveLoop:         true,
		STTProvider:      "local",
		DeepgramModel:    "nova-3",
		DeepgramLanguage: "en",
		DeepgramKeyterms: []string{},
		WakeWord:         "omadive",
		WakeEnabled:      true,
		GateModel:        "typesafe/jev-1.16",
		GateThreshold:    0.6,
		ASRThreads:       4,
		ModelsDir:        filepath.Join(dataHome(home), "omadive", "models"),
		ShotWidth:        1280,
		ShotHeight:       800,
		ShotQuality:      70,
		CDPPort:          9222,
		WindowWorkspace:  "current",
		BindPushToTalk:   "SUPER + ALT + SPACE",
		BindStop:         "SUPER + CTRL + ESCAPE",
		BindCommandBar:   "SUPER + ALT + J",
		CommandBarCmd:    "omarchy-shell shell toggle omadive.panel",
		StopOnMouseMove:  true,
		CursorGlideMs:    110,
		HideCursor:       true,
		PillEnabled:      true,
		Character:        "pill",
		Palette:          "aurora",
		PillPosition:     "bottom-center",
	}
}

func dataHome(home string) string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return d
	}
	return filepath.Join(home, ".local", "share")
}

// StatePath returns the location of an Omadive state file (things Omadive
// learns as it runs, not settings), under XDG_STATE_HOME.
func StatePath(name string) string {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "omadive", name)
}

// Path returns the config file location.
func Path() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "omadive", "config.toml")
}

// Load reads the config file over the defaults. A missing file is not an error.
func Load() (Config, error) {
	b, err := os.ReadFile(Path())
	if errors.Is(err, os.ErrNotExist) {
		return Default(), nil
	}
	if err != nil {
		return Config{}, err
	}
	return decode(string(b))
}

func decode(text string) (Config, error) {
	c := Default()
	// A pre-streaming file must never opt the user into sending raw audio
	// to a different service. New files explicitly set the provider.
	c.Provider = "openrouter"
	if _, err := toml.Decode(text, &c); err != nil {
		// A missing quote can make the TOML parser echo the key into logs.
		if pe, ok := err.(toml.ParseError); ok && strings.HasSuffix(strings.ToLower(pe.LastKey), "api_key") {
			return Config{}, fmt.Errorf("toml: line %d: invalid API key setting, expected a quoted string", pe.Position.Line)
		}
		return Config{}, err
	}
	c.Provider = strings.ToLower(strings.TrimSpace(c.Provider))
	c.GeminiModel = strings.TrimSpace(c.GeminiModel)
	c.OpenAIModel = strings.TrimSpace(c.OpenAIModel)
	if err := c.validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

func (c Config) validate() error {
	switch {
	case !slices.Contains(Providers, c.Provider):
		return fmt.Errorf("provider must be one of %s", strings.Join(Providers, ", "))
	case c.Direct() && strings.TrimSpace(c.ProviderModel()) == "":
		return fmt.Errorf("%s_model must not be empty", c.Provider)
	case !(c.StreamFPSMax >= 0.001 && c.StreamFPSMax <= 30):
		return errors.New("stream_fps_max must be between 0.001 and 30")
	case c.StreamFPSIdle != 0 && !(c.StreamFPSIdle >= 0.001 && c.StreamFPSIdle <= c.StreamFPSMax):
		return errors.New("stream_fps_idle must be zero or between 0.001 and stream_fps_max")
	case c.FollowUpSeconds < 0 || int64(c.FollowUpSeconds) > math.MaxInt64/int64(time.Second):
		return errors.New("follow_up_seconds must be a nonnegative duration in seconds")
	}
	return nil
}

// Save replaces the file with a documented template (mode 0600).
func Save(c Config) error {
	if err := c.validate(); err != nil {
		return err
	}
	return writeAtomic(Path(), []byte(Template(c)))
}

// ResolveProviderKey looks up only the selected provider's credentials.
func (c Config) ResolveProviderKey() string {
	switch c.Provider {
	case "gemini":
		return resolveKey("gemini", c.GeminiAPIKey)
	case "openai":
		return resolveKey("openai", c.OpenAIAPIKey)
	case "openrouter":
		return c.ResolveAPIKey()
	}
	return ""
}

// ResolveAPIKey finds the OpenRouter key.
func (c Config) ResolveAPIKey() string { return resolveKey("openrouter", c.APIKey) }

// ResolveDeepgramAPIKey finds the Deepgram key.
func (c Config) ResolveDeepgramAPIKey() string {
	return resolveKey("deepgram", c.DeepgramAPIKey)
}

// Prefer environment overrides, then Secret Service, then the local config.
func resolveKey(name, fallback string) string {
	if k := strings.TrimSpace(os.Getenv(strings.ToUpper(name) + "_API_KEY")); k != "" {
		return k
	}
	if k := keyringLookup(name); k != "" {
		return k
	}
	return strings.TrimSpace(fallback)
}

func keyringLookup(key string) string {
	if _, err := exec.LookPath("secret-tool"); err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "secret-tool", "lookup", "service", "omadive", "key", key).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// StoreProviderKey stores an agent provider's API key under its own service key.
func StoreProviderKey(provider, key string) error {
	switch provider {
	case "gemini":
		return storeKeyringKey("Omadive Gemini API key", provider, key)
	case "openai":
		return storeKeyringKey("Omadive OpenAI API key", provider, key)
	case "openrouter":
		return StoreKey(key)
	}
	return errors.New("unsupported keyring provider")
}

// StoreKey saves the OpenRouter key in the Secret Service keyring.
func StoreKey(key string) error {
	return storeKeyringKey("Omadive OpenRouter API key", "openrouter", key)
}

// StoreDeepgramKey saves the Deepgram key in the Secret Service keyring.
func StoreDeepgramKey(key string) error {
	return storeKeyringKey("Omadive Deepgram API key", "deepgram", key)
}

func storeKeyringKey(label, keyName, secret string) error {
	if _, err := exec.LookPath("secret-tool"); err != nil {
		return errors.New("secret-tool not found")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "secret-tool", "store", "--label="+label, "service", "omadive", "key", keyName)
	cmd.Stdin = strings.NewReader(secret)
	return cmd.Run()
}
