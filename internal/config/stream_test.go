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
		c.Model != "deepseek/deepseek-v4.1-flash-1214" || c.DeepModel != "deepseek/deepseek-v4.1-flash-1214" ||
		c.STTProvider != "inworld" || c.STTProviderName() != "inworld" ||
		c.StreamFPSMax != 30 || c.StreamFPSIdle != 0 || c.MaxSteps != 0 || c.StopOnMouseMove ||
		!c.AlwaysLive || !c.AlwaysOn || !c.LiveLoop || !c.FastCursor || c.PointerSpeed != "normal" || c.PointerSpeedName() != "normal" {
		t.Fatalf("unexpected fresh-install defaults: %+v", c)
	}
	if _, err := Sync(); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(); err != nil || !reflect.DeepEqual(got, c) {
		t.Fatalf("fresh Sync didn't retain defaults: %v", err)
	}
	// Legacy configs without provider or stt_provider must stay on OpenRouter
	// with local Parakeet STT so upgrades never silently send raw mic audio externally.
	for _, initial := range []string{
		"",
		legacyHeader + "\n",
		"always_on = true\n",
		"# provider = \"openai\"\n",
		"provider = \"openrouter\"\n# stt_provider = \"local\"\n",
		"provider = \"openrouter\"\napi_key = \"sk-or-test\"\n",
	} {
		if err := os.WriteFile(p, []byte(initial), 0600); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			got, err := Load()
			if err != nil || got.Provider != "openrouter" || !got.Direct() || !got.AlwaysOn ||
				got.STTProvider != "local" || got.STTProviderName() != "local" ||
				got.ProviderModel() != got.Model {
				t.Fatalf("implicit provider/STT change on %q: got=%+v err=%v", initial, got, err)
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
		"provider = \"openrouter\"\nmodel = \" \"",
		"provider = \"openrouter\"\nbase_url = \"openrouter.ai/api/v1\"",
		"provider = \"openrouter\"\nbase_url = \"ftp://openrouter.ai/api/v1\"",
		`stt_provider = "parakeet"`, `stt_provider = "inwrold"`,
		"provider = \"openrouter\"\nstt_provider = \"whisper\"",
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

func TestLegacyBlankAndUnknownSTTMigration(t *testing.T) {
	t.Run("fresh install keeps Inworld default", func(t *testing.T) {
		useDir(t)
		c, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if c.Provider != "openai" || c.STTProvider != "inworld" || c.STTProviderName() != "inworld" || c.BaseURL != "https://openrouter.ai/api/v1" {
			t.Fatalf("unexpected fresh defaults: %+v", c)
		}
	})

	t.Run("blank stt_provider and base_url normalize safely on decode and refresh", func(t *testing.T) {
		p := useDir(t)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, text := range []string{
			"provider = \"openrouter\"\nstt_provider = \"\"\nbase_url = \"\"\n",
			"provider = \"openrouter\"\nstt_provider = \"   \"\nbase_url = \"  \t \"\n",
			"stt_provider = \" \"\nbase_url = \"\"\n",
		} {
			got, err := decode(text)
			if err != nil {
				t.Fatalf("decode(%q): %v", text, err)
			}
			if got.Provider != "openrouter" || got.STTProvider != "local" || got.STTProviderName() != "local" || got.BaseURL != Default().BaseURL {
				t.Fatalf("decode(%q): got=%+v", text, got)
			}
		}

		// Outdated generated template with blank stt_provider/base_url and explicit active model
		// must refresh cleanly via Sync without opting into cloud STT or losing the model.
		outdated := strings.Replace(oldTemplate, `provider = "openai"`, `provider = "openrouter"`, 1) + `
model = "anthropic/claude-haiku-5.5"
stt_provider = "  "
base_url = ""
`
		if err := os.WriteFile(p, []byte(outdated), 0o600); err != nil {
			t.Fatal(err)
		}
		before, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if before.Provider != "openrouter" || before.Model != "anthropic/claude-haiku-5.5" || before.STTProvider != "local" || before.BaseURL != Default().BaseURL {
			t.Fatalf("Load outdated blank fields: %+v", before)
		}
		msg, err := Sync()
		if err != nil || !strings.Contains(msg, "cleaned up") {
			t.Fatalf("Sync outdated blank fields: msg=%q err=%v", msg, err)
		}
		after, err := Load()
		if err != nil || !reflect.DeepEqual(after, before) {
			t.Fatalf("Sync round-trip mismatch:\n got %+v\nwant %+v (%v)", after, before, err)
		}
		if msg, err := Sync(); err != nil || msg != "" {
			t.Fatalf("second Sync changed file: msg=%q err=%v", msg, err)
		}
	})

	t.Run("openai loads with irrelevant unknown legacy stt_provider but switching to openrouter rejects it", func(t *testing.T) {
		p := useDir(t)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		raw := oldTemplate + "\nstt_provider = \"whisper\"\nmodel = \"anthropic/claude-haiku-5.5\"\n"
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		c, err := Load()
		if err != nil {
			t.Fatalf("OpenAI failed to load with unknown legacy stt_provider: %v", err)
		}
		if c.Provider != "openai" || c.STTProvider != "whisper" || c.STTProviderName() != "local" || c.Model != "anthropic/claude-haiku-5.5" {
			t.Fatalf("unexpected OpenAI load with legacy STT: %+v", c)
		}
		// Sync/refresh preserves active model and legacy stt_provider while staying valid for OpenAI.
		msg, err := Sync()
		if err != nil || !strings.Contains(msg, "cleaned up") {
			t.Fatalf("Sync OpenAI with legacy STT: msg=%q err=%v", msg, err)
		}
		afterSync, err := Load()
		if err != nil || !reflect.DeepEqual(afterSync, c) {
			t.Fatalf("OpenAI Sync round-trip mismatch:\n got %+v\nwant %+v (%v)", afterSync, c, err)
		}
		// Unrelated OpenAI Update succeeds and preserves active values.
		afterSync.OpenAIFastMode = true
		if err := Update(afterSync); err != nil {
			t.Fatalf("OpenAI Update with legacy STT failed: %v", err)
		}
		reloaded, err := Load()
		if err != nil || !reloaded.OpenAIFastMode || reloaded.STTProvider != "whisper" || reloaded.Model != "anthropic/claude-haiku-5.5" {
			t.Fatalf("OpenAI Update altered legacy STT or model: %+v (%v)", reloaded, err)
		}

		// Switching to OpenRouter with that unknown STT must be rejected (cannot silently opt in to cloud STT).
		switched := reloaded
		switched.Provider = "openrouter"
		if err := Update(switched); err == nil {
			t.Fatal("Update allowed switching to OpenRouter with unknown stt_provider")
		}
		if err := Save(switched); err == nil {
			t.Fatal("Save allowed switching to OpenRouter with unknown stt_provider")
		}
		// Explicitly choosing local (or inworld) allows switching while preserving active model.
		switched.STTProvider = "local"
		if err := Update(switched); err != nil {
			t.Fatalf("Update to OpenRouter with explicit local failed: %v", err)
		}
		final, err := Load()
		if err != nil || final.Provider != "openrouter" || final.STTProvider != "local" || final.Model != "anthropic/claude-haiku-5.5" {
			t.Fatalf("explicit switch lost model or STT: %+v (%v)", final, err)
		}
	})
}

func TestOpenRouterModelsRoutingAndSTTRoundTrip(t *testing.T) {
	p := useDir(t)
	cfg, err := decode(`provider = "openrouter"
stt_provider = "inworld"
base_url = "https://proxy.example.com/api/v1"
model = "anthropic/claude-haiku-5.5"
deep_model = "anthropic/claude-sonnet-5.5"
reasoning = "low"
deep_reasoning = "high"
provider_sort = "price"
provider_order = ["anthropic", "amazon-bedrock"]
always_on = false
live_loop = false
`)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Direct() || cfg.Provider != "openrouter" || cfg.STTProvider != "inworld" || cfg.STTProviderName() != "inworld" ||
		cfg.BaseURL != "https://proxy.example.com/api/v1" ||
		cfg.Model != "anthropic/claude-haiku-5.5" || cfg.ProviderModel() != "anthropic/claude-haiku-5.5" ||
		cfg.DeepModel != "anthropic/claude-sonnet-5.5" ||
		cfg.Reasoning != "low" || cfg.DeepEffort != "high" ||
		cfg.ProviderSort != "price" || !reflect.DeepEqual(cfg.ProviderOrder, []string{"anthropic", "amazon-bedrock"}) ||
		cfg.AlwaysOn || cfg.LiveLoop {
		t.Fatalf("unexpected decoded OpenRouter config: %+v", cfg)
	}
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	if msg, err := Sync(); err != nil || msg != "" {
		t.Fatalf("Sync after Save changed file: msg=%q err=%v", msg, err)
	}
	got, err := Load()
	if err != nil || !reflect.DeepEqual(got, cfg) {
		t.Fatalf("Save/Load round-trip mismatch:\n got %+v\nwant %+v (%v)", got, cfg, err)
	}

	// All OpenRouter reasoning effort values (including minimal, xhigh, max) round-trip cleanly.
	for _, effort := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"} {
		gotEffort, err := decode("provider = \"openrouter\"\nstt_provider = \"inworld\"\nreasoning = \" " + strings.ToUpper(effort) + " \"\ndeep_reasoning = \"" + effort + "\"\n")
		if err != nil || gotEffort.Reasoning != effort || gotEffort.DeepEffort != effort {
			t.Fatalf("reasoning effort %q: got=%q/%q err=%v", effort, gotEffort.Reasoning, gotEffort.DeepEffort, err)
		}
	}

	// OpenRouter preset IDs like @preset/... remain valid for both model and deep_model.
	presetCfg, err := decode(`provider = "openrouter"
stt_provider = "inworld"
model = "@preset/omadive-fast"
deep_model = "@preset/omadive-deep"
`)
	if err != nil || presetCfg.Model != "@preset/omadive-fast" || presetCfg.DeepModel != "@preset/omadive-deep" {
		t.Fatalf("preset model IDs failed: got=%+v err=%v", presetCfg, err)
	}
	if got, err := decode(Template(presetCfg)); err != nil || !reflect.DeepEqual(got, presetCfg) {
		t.Fatalf("preset model IDs template round-trip failed: got=%+v err=%v", got, err)
	}

	// Independent model/deep_model selection: changing only one leaves the other intact.
	onlyFast, err := decode(`provider = "openrouter"
stt_provider = "inworld"
model = "meta/muse-ember"
`)
	if err != nil {
		t.Fatal(err)
	}
	if onlyFast.Model != "meta/muse-ember" || onlyFast.DeepModel != "deepseek/deepseek-v4.1-flash-1214" {
		t.Fatalf("independent model selection failed: model=%q deep=%q", onlyFast.Model, onlyFast.DeepModel)
	}
	onlyDeep, err := decode(`provider = "openrouter"
stt_provider = "inworld"
deep_model = "anthropic/claude-sonnet-5.5"
`)
	if err != nil {
		t.Fatal(err)
	}
	if onlyDeep.Model != "deepseek/deepseek-v4.1-flash-1214" || onlyDeep.DeepModel != "anthropic/claude-sonnet-5.5" {
		t.Fatalf("independent deep_model selection failed: model=%q deep=%q", onlyDeep.Model, onlyDeep.DeepModel)
	}

	// Switching stt_provider via Update (inworld -> local -> deepgram -> inworld) round-trips cleanly.
	for _, stt := range []string{"local", "deepgram", "inworld"} {
		cfg.STTProvider = stt
		if err := Update(cfg); err != nil {
			t.Fatalf("Update stt_provider=%s: %v", stt, err)
		}
		got, err := Load()
		if err != nil || got.STTProvider != stt || got.STTProviderName() != stt || got.AlwaysOn {
			t.Fatalf("after Update(%s): got=%+v err=%v", stt, got, err)
		}
	}

	// Legacy pre-Inworld file with commented stt_provider stays local across Sync and Update of unrelated fields.
	legacyOpenRouter := "# Omadive settings.\nprovider = \"openrouter\"\n# stt_provider = \"local\"\nalways_on = false\n"
	if err := os.WriteFile(p, []byte(legacyOpenRouter), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load()
	if err != nil || loaded.STTProvider != "local" || loaded.AlwaysOn {
		t.Fatalf("legacy OpenRouter load: %+v (%v)", loaded, err)
	}
	loaded.Palette = "moss"
	if err := Update(loaded); err != nil {
		t.Fatal(err)
	}
	after, err := Load()
	if err != nil || after.STTProvider != "local" || after.Palette != "moss" || after.AlwaysOn {
		t.Fatalf("legacy OpenRouter after unrelated Update: %+v (%v)", after, err)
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
	// OpenAI credentials must never be routed to OpenRouter, or vice versa.
	t.Setenv("FAKE_KEYRING", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "only-openai-env")
	t.Setenv("OPENROUTER_API_KEY", "")
	isolated := Default()
	isolated.OpenAIAPIKey = "only-openai-file"
	isolated.APIKey = ""
	isolated.Provider = "openrouter"
	if got := isolated.ResolveProviderKey(); got != "" {
		t.Fatalf("openrouter read OpenAI key: %q", got)
	}
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "only-openrouter-env")
	isolated.Provider = "openai"
	isolated.OpenAIAPIKey = ""
	isolated.APIKey = "only-openrouter-file"
	if got := isolated.ResolveProviderKey(); got != "" {
		t.Fatalf("openai read OpenRouter key: %q", got)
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
		"You can set model and deep_model independently",
		"@preset/...",
		"alpha access",
		`# model = "deepseek/deepseek-v4.1-flash-1214"`,
		`# deep_model = "deepseek/deepseek-v4.1-flash-1214"`,
		"none | minimal | low | medium | high | xhigh | max",
		"session_id",
		`stt_provider = "inworld"`,
		`Second API key needed ONLY for explicit legacy stt_provider = "deepgram".`,
		"# Both OpenAI and OpenRouter pause automatically on mouse motion, clicks or scrolls and resume with a fresh view after 2 seconds of stillness.",
		"# stop_on_mouse_move = false",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("template missing clarified comment/line %q", want)
		}
	}
	if strings.Contains(text, "providers.json") {
		t.Error("template still mentions obsolete providers.json")
	}
	got, err := decode(text)
	if err != nil || !reflect.DeepEqual(got, Default()) {
		t.Fatalf("template failed default round-trip: err=%v got=%+v", err, got)
	}
}
