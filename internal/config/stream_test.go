package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDirectDefaultsAndMigration(t *testing.T) {
	p := useDir(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !c.Direct() || c.Provider != "openai" || c.ProviderModel() != "gpt-6.1-terra" ||
		c.StreamFPSMax != 30 || c.StreamFPSIdle != 0 || c.MaxSteps != 0 || c.StopOnMouseMove ||
		!c.AlwaysLive || !c.FastCursor || c.PointerSpeed != "normal" || c.PointerSpeedName() != "normal" {
		t.Fatal("unexpected fresh-install defaults")
	}
	if _, err := Sync(); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(); err != nil || !reflect.DeepEqual(got, c) {
		t.Fatalf("fresh Sync didn't retain defaults: %v", err)
	}
	for _, initial := range []string{"", legacyHeader + "\n", "always_on = true\n", "# provider = \"openai\"\n"} {
		if err := os.WriteFile(p, []byte(initial), 0600); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			got, err := Load()
			if err != nil || got.Provider != "openrouter" || got.Direct() || !got.AlwaysOn || got.ProviderModel() != got.Model {
				t.Fatalf("implicit provider change on %q: %v", initial, err)
			}
			if _, err := Sync(); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestContinuousListeningWithOldSettings(t *testing.T) {
	p := useDir(t)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	for _, provider := range Providers {
		legacy := `provider = "` + provider + `"
wake_enabled = true
wake_word = "old trigger"
bind_push_to_talk = "SUPER + SHIFT + J"
follow_up_seconds = 0
gate_threshold = 1.0
# always_live = false
# always_on = false
`
		for _, paused := range []bool{false, true} {
			text := legacy
			if paused {
				text += "always_live = false\nalways_on = false\n"
			}
			if err := os.WriteFile(p, []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := Sync(); err != nil {
				t.Fatal(err)
			}
			c, err := Load()
			if err != nil || c.Provider != provider || c.AlwaysLive == paused || c.AlwaysOn == paused {
				t.Fatalf("provider %s, paused %v: %v", provider, paused, err)
			}
			for _, removed := range []string{"wake_", "bind_push_to_talk", "follow_up_seconds", "gate_"} {
				if strings.Contains(Template(c), removed) {
					t.Errorf("obsolete setting %s appeared in template", removed)
				}
			}
		}
	}
}

func TestStreamingSettings(t *testing.T) {
	c, err := decode(`provider = "  OpenAI "
stream_fps_max = 8
stream_fps_idle = 0.5
always_live = true
desktop_context = "Use the office profile for mail."
fast_cursor = false
`)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Direct() || c.Provider != "openai" || c.ProviderModel() != "gpt-6.1-terra" ||
		c.StreamFPSMax != 8 || c.StreamFPSIdle != 0.5 ||
		!c.AlwaysLive || c.FastCursor || c.DesktopContext != "Use the office profile for mail." {
		t.Fatal("streaming settings were not applied")
	}
	for _, invalid := range []string{
		`provider = "typo"`, `provider = ""`,
		"provider = \"openai\"\nopenai_model = \" \"",
		"stream_fps_max = 0", "stream_fps_max = -1", "stream_fps_max = 31",
		"stream_fps_max = nan", "stream_fps_idle = nan", "stream_fps_idle = inf",
		"stream_fps_idle = -0.1", "stream_fps_idle = 30.1",
		"stream_fps_max = 5\nstream_fps_idle = 5.1",
		"max_steps = -1",
		`pointer_speed = "turbo"`, `pointer_speed = ""`,
	} {
		if _, err := decode(invalid); err == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
}

func TestProviderKeys(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("FAKE_KEYRING", dir)
	// Check exact secret-tool attributes. Only stdin may contain the secret.
	script := `#!/bin/sh
case "$1" in
  store)
    [ "$#" = 6 ] && [ "$3 $4 $5" = "service omadive key" ] || exit 1
    /bin/cat > "$FAKE_KEYRING/$6"
    ;;
  lookup)
    [ "$#" = 5 ] && [ "$2 $3 $4" = "service omadive key" ] || exit 1
    /bin/cat "$FAKE_KEYRING/$5"
    ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "secret-tool"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	c := Default()
	c.OpenAIAPIKey = "  openai-file\n"
	c.APIKey = "openrouter-file"
	for _, name := range Providers {
		c.Provider = name
		env := strings.ToUpper(name) + "_API_KEY"
		t.Setenv(env, "")
		if got := c.ResolveProviderKey(); got != name+"-file" {
			t.Errorf("%s file fallback: %q", name, got)
		}
		if err := StoreProviderKey(name, name+"-ring"); err != nil {
			t.Fatal(err)
		}
		if got := c.ResolveProviderKey(); got != name+"-ring" {
			t.Errorf("%s keyring: %q", name, got)
		}
		t.Setenv(env, "\t"+name+"-env\n")
		if got := c.ResolveProviderKey(); got != name+"-env" {
			t.Errorf("%s env: %q", name, got)
		}
	}
	c.Provider = "bogus"
	if c.ResolveProviderKey() != "" || StoreProviderKey(c.Provider, "key") == nil {
		t.Fatal("unknown provider accepted")
	}
}

func TestMalformedKeyErrorHidesSecret(t *testing.T) {
	for _, setting := range []string{"openai_api_key", "api_key", "deepgram_api_key"} {
		_, err := decode(setting + " = unquotedsecret")
		if err == nil || strings.Contains(err.Error(), "unquotedsecret") {
			t.Errorf("expected a redacted error for %s", setting)
		}
	}
}

func TestUpdatePreservesCustomConfig(t *testing.T) {
	p := useDir(t)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	before := `# my settings
# provider = "openrouter"
provider = "gemini"   # primary account
gemini_api_key = "unused"
voice_reply = true
openai_api_key = 'old#key'  # fallback
unknown = [1, 2, 3]
always_on = true
`
	if err := os.WriteFile(p, []byte(before), 0644); err != nil {
		t.Fatal(err)
	}
	// A config that still names Gemini must fail with advice and stay fixable.
	c, err := Load()
	if !errors.Is(err, ErrGemini) || !c.AlwaysOn {
		t.Fatalf("expected the Gemini notice with other settings intact, got %v", err)
	}
	c.Provider = "openai"
	c.OpenAIAPIKey = "new#\"key"
	c.AlwaysLive = true
	for range 2 {
		if err := Update(c); err != nil {
			t.Fatal(err)
		}
		got, err := Load()
		if err != nil || !reflect.DeepEqual(got, c) {
			t.Fatalf("update failed round-trip: %v", err)
		}
		c.AlwaysLive = !c.AlwaysLive
	}
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"# my settings", `# provider = "openrouter"`, `provider = "openai"   # primary account`,
		"  # fallback", "unknown = [1, 2, 3]", `gemini_api_key = "unused"`, "voice_reply = true", "always_on = true", "\nalways_live = false\n",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("updated file missing %q", want)
		}
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatal("updated secrets were not saved privately")
	}
}

func TestUpdateRespectsTOMLScopeAndRefusesInvalidFiles(t *testing.T) {
	p := useDir(t)
	c := Default()
	c.Provider = "openai"
	if err := Update(c); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(); err != nil || !reflect.DeepEqual(got, c) {
		t.Fatalf("fresh update: %v", err)
	}

	const custom = "[other]\nprovider = 'something-else'\n"
	if err := os.WriteFile(p, []byte(custom), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Update(c); err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(p)
	if err != nil || !strings.Contains(string(text), custom) {
		t.Fatal("custom table changed")
	}
	const malformed = "provider = \"openai"
	if err := os.WriteFile(p, []byte(malformed), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Update(c); err == nil {
		t.Fatal("expected error on malformed config")
	}
	text, err = os.ReadFile(p)
	if err != nil || string(text) != malformed {
		t.Fatal("malformed file changed")
	}
}

func TestOpenAIFastModeOptIn(t *testing.T) {
	c, err := decode(`provider = "openai"`)
	if err != nil {
		t.Fatal(err)
	}
	if c.OpenAIFastMode || !strings.Contains(Template(c), "# openai_fast_mode = false\n") {
		t.Fatal("OpenAI Fast mode must be disabled by default")
	}
	for _, enabled := range []bool{true, false} {
		c.OpenAIFastMode = enabled
		got, err := decode(Template(c))
		if err != nil || got.OpenAIFastMode != enabled {
			t.Fatalf("openai_fast_mode = %v failed round-trip: %v", enabled, err)
		}
	}
}

func TestOpenAIUsesResponsesModel(t *testing.T) {
	for _, model := range []string{"gpt-realtime", "gpt-realtime-2.1", "gpt-realtime-2025-08-28", "gpt-6.1-terra", "gpt-6-luna"} {
		cfg, err := decode("provider = \"openai\"\nopenai_model = \"" + model + "\"")
		want := "gpt-6.1-terra"
		if model == "gpt-6-luna" {
			want = model
		}
		if err != nil || cfg.ProviderModel() != want {
			t.Fatalf("%s: got %s, %v", model, cfg.ProviderModel(), err)
		}
	}
}

func TestPointerSpeedConfig(t *testing.T) {
	if got := (Config{}).PointerSpeedName(); got != "normal" {
		t.Fatalf("zero config PointerSpeedName = %q, want normal", got)
	}
	if got := (Config{PointerSpeed: "unknown"}).PointerSpeedName(); got != "normal" {
		t.Fatalf("unknown PointerSpeedName = %q, want normal", got)
	}
	for _, preset := range PointerSpeeds {
		c, err := decode("provider = \"openai\"\npointer_speed = \"  " + strings.ToUpper(preset) + " \"\n")
		if err != nil || c.PointerSpeed != preset || c.PointerSpeedName() != preset {
			t.Fatalf("preset %q: got %q (%v)", preset, c.PointerSpeed, err)
		}
		got, err := decode(Template(c))
		if err != nil || got.PointerSpeed != preset {
			t.Fatalf("preset %q round-trip: got %q (%v)", preset, got.PointerSpeed, err)
		}
	}
	// Existing configs setting cursor_glide_ms or fast_cursor without pointer_speed stay intact.
	c, err := decode("provider = \"openai\"\ncursor_glide_ms = 0\nfast_cursor = false\nstream_fps_max = 5\n")
	if err != nil {
		t.Fatal(err)
	}
	if c.PointerSpeed != "normal" || c.CursorGlideMs != 0 || c.FastCursor || c.StreamFPSMax != 5 {
		t.Fatalf("existing config values altered: %+v", c)
	}
}

func TestTemplateClarifiedSettingComments(t *testing.T) {
	text := Template(Default())
	for _, want := range []string{
		"# Paid tier only: set true to request OpenAI Fast processing for desktop decisions (off by default).",
		"# Reloadable with omadive config-reload.",
		"# openai_fast_mode = false",
		"# Maximum local JPEG capture rate when the desktop changes (0.001 to 30; default 30 fps).",
		"# Frames stay local until needed; inference samples screen changes about every 300 ms.",
		"# stream_fps_max = 30",
		"# Optional stop for legacy OpenRouter tasks when you move, click or scroll your mouse or touchpad.",
		"# OpenAI pauses automatically on mouse motion, clicks or scrolls and resumes with a fresh view after 2 seconds of stillness.",
		"# stop_on_mouse_move = false",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("template missing clarified comment/line %q", want)
		}
	}
	got, err := decode(text)
	if err != nil || !reflect.DeepEqual(got, Default()) {
		t.Fatalf("template failed default round-trip: err=%v got=%+v", err, got)
	}
}
