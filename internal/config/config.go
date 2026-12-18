// Package config loads ~/.config/jac/config.toml and finds the OpenRouter key.
package config

import (
	"bytes"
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

	// Voice
	WakeWord    string `toml:"wake_word"`
	WakeEnabled bool   `toml:"wake_enabled"`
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

	// Hyprland binds (registered at runtime, never written to your config)
	BindPushToTalk string `toml:"bind_push_to_talk"`
	BindStop       string `toml:"bind_stop"`
	BindCommandBar string `toml:"bind_command_bar"`
	CommandBarCmd  string `toml:"command_bar_command"`

	// Drive mode
	StopOnMouseMove bool `toml:"stop_on_mouse_move"`
	CursorGlideMs   int  `toml:"cursor_glide_ms"` // pointer glide time for long moves; 0 = jump
	HideCursor      bool `toml:"hide_cursor"`     // hide the real cursor while the fairy drives

	// Floating pill
	PillEnabled  bool   `toml:"pill_enabled"`
	PillColor    string `toml:"pill_color"`    // "#rrggbb"; "" = Omarchy theme accent
	PillPosition string `toml:"pill_position"` // bottom-center | bottom-left | bottom-right | top-center | top-left | top-right
}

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
		WakeWord:        "benson",
		WakeEnabled:     true,
		GateModel:       "typesafe/jev-1.16",
		GateThreshold:   0.6,
		ASRThreads:      4,
		ModelsDir:       filepath.Join(dataHome(home), "jac", "models"),
		ShotWidth:       1280,
		ShotHeight:      800,
		ShotQuality:     70,
		CDPPort:         9222,
		BindPushToTalk:  "SUPER + ALT + SPACE",
		BindStop:        "SUPER + CTRL + ESCAPE",
		BindCommandBar:  "SUPER + ALT + J",
		CommandBarCmd:   "omarchy-shell shell toggle jac.panel",
		StopOnMouseMove: true,
		CursorGlideMs:   110,
		HideCursor:      true,
		PillEnabled:     true,
		PillPosition:    "bottom-center",
	}
}

func dataHome(home string) string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return d
	}
	return filepath.Join(home, ".local", "share")
}

// Path returns the config file location.
func Path() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "jac", "config.toml")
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

// Save writes the config (mode 0600: it may hold the key).
func Save(c Config) error {
	p := Path()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	var buf bytes.Buffer
	buf.WriteString("# JAC configuration. See `jac help config`.\n")
	if err := toml.NewEncoder(&buf).Encode(c); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// APIKey finds the OpenRouter key: env, then Secret Service, then the config file.
func (c Config) ResolveAPIKey() string {
	if k := strings.TrimSpace(os.Getenv("OPENROUTER_API_KEY")); k != "" {
		return k
	}
	if k := keyringLookup(); k != "" {
		return k
	}
	return strings.TrimSpace(c.APIKey)
}

func keyringLookup() string {
	if _, err := exec.LookPath("secret-tool"); err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "secret-tool", "lookup", "service", "jac", "key", "openrouter").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// StoreKey saves the key in the Secret Service keyring.
func StoreKey(key string) error {
	if _, err := exec.LookPath("secret-tool"); err != nil {
		return errors.New("secret-tool not found")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "secret-tool", "store", "--label=JAC OpenRouter API key", "service", "jac", "key", "openrouter")
	cmd.Stdin = strings.NewReader(key)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return errors.New(strings.TrimSpace(string(out)) + ": " + err.Error())
	}
	return nil
}
