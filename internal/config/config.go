// Package config loads ~/.config/omadive/config.toml and finds the OpenRouter key.
package config

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

type Config struct {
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
		BaseURL:         "https://openrouter.ai/api/v1",
		Model:           "anthropic/claude-haiku-5.5",
		DeepModel:       "anthropic/claude-sonnet-5.5",
		Reasoning:       "none",
		DeepEffort:      "low",
		MaxSteps:        25,
		ProviderSort:    "latency",
		ProviderOrder:   []string{},
		LiveLoop:         true,
		STTProvider:      "local",
		DeepgramModel:    "nova-3",
		DeepgramLanguage: "en",
		DeepgramKeyterms: []string{},
		WakeWord:         "omadive",
		WakeEnabled:     true,
		GateModel:       "typesafe/jev-1.16",
		GateThreshold:   0.6,
		ASRThreads:      4,
		ModelsDir:       filepath.Join(dataHome(home), "omadive", "models"),
		ShotWidth:       1280,
		ShotHeight:      800,
		ShotQuality:     70,
		CDPPort:         9222,
		WindowWorkspace: "current",
		BindPushToTalk:  "SUPER + ALT + SPACE",
		BindStop:        "SUPER + CTRL + ESCAPE",
		BindCommandBar:  "SUPER + ALT + J",
		CommandBarCmd:   "omarchy-shell shell toggle omadive.panel",
		StopOnMouseMove: true,
		CursorGlideMs:   110,
		HideCursor:      true,
		PillEnabled:     true,
		Character:       "pill",
		Palette:         "aurora",
		PillPosition:    "bottom-center",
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
	c := Default()
	b, err := os.ReadFile(Path())
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if _, err := toml.Decode(string(b), &c); err != nil {
		return c, err
	}
	return c, nil
}

// Save writes c as a documented template: settings that differ from the
// defaults are active, the rest are listed commented out (mode 0600: it may
// hold the key).
func Save(c Config) error {
	return writeAtomic(Path(), []byte(Template(c)))
}

// APIKey finds the OpenRouter key: env, then Secret Service, then the config file.
func (c Config) ResolveAPIKey() string {
	if k := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")); k != "" {
		return k
	}
	if k := keyringLookup("openrouter"); k != "" {
		return k
	}
	return strings.TrimSpace(c.APIKey)
}

// ResolveDeepgramAPIKey finds the Deepgram key: env, then Secret Service, then the config file.
func (c Config) ResolveDeepgramAPIKey() string {
	if k := strings.TrimSpace(os.Getenv("DEEPGRAM_API_KEY")); k != "" {
		return k
	}
	if k := keyringLookup("deepgram"); k != "" {
		return k
	}
	return strings.TrimSpace(c.DeepgramAPIKey)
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
	out, err := cmd.CombinedOutput()
	if err != nil {
		return errors.New(strings.TrimSpace(string(out)) + ": " + err.Error())
	}
	return nil
}
