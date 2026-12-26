package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

func useDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	return filepath.Join(dir, "omadive", "config.toml")
}

func TestSettingsCoverConfig(t *testing.T) {
	listed := map[string]bool{}
	for _, s := range settings {
		if listed[s.key] {
			t.Errorf("%s listed twice", s.key)
		}
		listed[s.key] = true
	}
	for key := range fieldValues(Default()) {
		if !listed[key] {
			t.Errorf("config key %q has no entry in settings (template.go)", key)
		}
	}
	for key := range listed {
		if _, ok := fieldValues(Default())[key]; !ok {
			t.Errorf("settings lists %q, which Config doesn't have", key)
		}
	}
}

// The default template pins provider and stt_provider to prevent upgrades from
// changing where the user sends their audio and screen.
func TestTemplateDefaults(t *testing.T) {
	text := Template(Default())
	c := Default()
	md, err := toml.Decode(text, &c)
	if err != nil {
		t.Fatal(err)
	}
	if len(md.Keys()) != 2 || !md.IsDefined("provider") || !md.IsDefined("stt_provider") || !reflect.DeepEqual(c, Default()) {
		t.Fatalf("default template sets keys: %v", md.Keys())
	}
	if got, err := decode(text); err != nil || !reflect.DeepEqual(got, Default()) {
		t.Fatalf("default template failed decode round-trip: err=%v got=%+v", err, got)
	}
	if m := missing(text); len(m) != 0 {
		t.Fatalf("template omits %v", m)
	}
	for _, want := range []string{
		`provider = "openai"`,
		`stt_provider = "inworld"`,
		`# model = "deepseek/deepseek-v4.1-flash-1214"`,
		`# deep_model = "deepseek/deepseek-v4.1-flash-1214"`,
		"# always_on = true", "# always_live = true", "# max_steps = 0",
		"# stop_on_mouse_move = false", `# pointer_speed = "normal"`,
		`# character = "pill"`, `# palette = "aurora"`, "# cursor_glide_ms = 110", "# stream_fps_max = 30",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("template lacks %q", want)
		}
	}
}

func TestSaveKeepsChangedValues(t *testing.T) {
	useDir(t)
	c := Default()
	c.AlwaysOn = false
	c.MaxSteps = 16
	c.Palette = "ember"
	c.WindowWorkspace = "new"
	c.APIKey = "sk-or-test"
	if err := Save(c); err != nil {
		t.Fatal(err)
	}
	got, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, c) {
		t.Fatalf("round trip:\n got %+v\nwant %+v", got, c)
	}
	b, _ := os.ReadFile(Path())
	for _, want := range []string{"\nalways_on = false\n", "\npalette = \"ember\"\n", "\napi_key = \"sk-or-test\"\n", "\nmax_steps = 16\n"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("file lacks %q", want)
		}
	}
}

func TestSyncMigratesLegacyFile(t *testing.T) {
	p := useDir(t)
	legacy := legacyHeader + "\n" + `base_url = "https://openrouter.ai/api/v1"
model = "anthropic/claude-haiku-5.5"
wake_enabled = false
max_steps = 25
stop_on_mouse_move = true
`
	os.MkdirAll(filepath.Dir(p), 0o700)
	os.WriteFile(p, []byte(legacy), 0o600)
	msg, err := Sync()
	if err != nil || !strings.Contains(msg, "rewrote") {
		t.Fatalf("Sync: %q, %v", msg, err)
	}
	b, _ := os.ReadFile(p)
	text := string(b)
	if !strings.Contains(text, "\nmax_steps = 25\n") || !strings.Contains(text, "\nstop_on_mouse_move = true\n") {
		t.Error("lost explicit limits")
	}
	if strings.Contains(text, "wake_enabled") {
		t.Error("obsolete setting carried forward")
	}
	// Explicit non-default model must be preserved, default base_url commented,
	// and legacy provider/stt_provider pinned to openrouter/local so upgrades
	// never start sending raw mic audio externally.
	for _, want := range []string{
		"\nprovider = \"openrouter\"\n",
		"\nstt_provider = \"local\"\n",
		"\nmodel = \"anthropic/claude-haiku-5.5\"\n",
		"# base_url = \"https://openrouter.ai/api/v1\"\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("migrated file lacks %q", want)
		}
	}
	if got, err := Load(); err != nil || got.Provider != "openrouter" || got.STTProvider != "local" || got.Model != "anthropic/claude-haiku-5.5" {
		t.Fatalf("Load after legacy migration: %+v (%v)", got, err)
	}
	if bak, _ := os.ReadFile(p + ".bak"); string(bak) != legacy {
		t.Error("backup missing or wrong")
	}
	if msg, _ := Sync(); msg != "" {
		t.Errorf("second Sync changed something: %q", msg)
	}
}

func TestSyncAppendsMissingSettings(t *testing.T) {
	p := useDir(t)
	mine := "# my settings\nalways_on = true\n# palette = \"iris\"\n"
	os.MkdirAll(filepath.Dir(p), 0o700)
	os.WriteFile(p, []byte(mine), 0o600)
	msg, err := Sync()
	if err != nil || !strings.Contains(msg, "added new settings") {
		t.Fatalf("Sync: %q, %v", msg, err)
	}
	b, _ := os.ReadFile(p)
	text := string(b)
	if !strings.HasPrefix(text, mine) {
		t.Fatal("user's lines were changed")
	}
	if strings.Count(text, "always_on") != 1 || strings.Count(text, "palette =") != 1 {
		t.Error("re-added a setting the file already mentions")
	}
	for _, want := range []string{
		`# provider = "openrouter"`,
		`# stt_provider = "local"`,
		`# pill_position = "bottom-center"`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing setting not appended: %q", want)
		}
	}
	c, err := Load()
	if err != nil || !c.AlwaysOn || c.Palette != "aurora" || c.Provider != "openrouter" || c.STTProvider != "local" || c.STTProviderName() != "local" {
		t.Fatalf("Load after sync: %+v %v", c, err)
	}
	if msg, _ := Sync(); msg != "" {
		t.Errorf("second Sync changed something: %q", msg)
	}
}

func TestSyncCreatesFile(t *testing.T) {
	p := useDir(t)
	if _, err := Sync(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil || !strings.HasPrefix(string(b), header) {
		t.Fatalf("no template written: %v", err)
	}
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
}

func TestLookNamesFallBack(t *testing.T) {
	c := Default()
	if c.CharacterName() != "pill" || c.PaletteName() != "aurora" {
		t.Fatalf("defaults: %q %q", c.CharacterName(), c.PaletteName())
	}
	c.Character, c.Palette = " Octagon ", "BLOOM"
	if c.CharacterName() != "octagon" || c.PaletteName() != "bloom" {
		t.Fatalf("normalised: %q %q", c.CharacterName(), c.PaletteName())
	}
	c.Character, c.Palette = "cube", "#ff79c6"
	if c.CharacterName() != "pill" || c.PaletteName() != "aurora" {
		t.Fatalf("unknown values: %q %q", c.CharacterName(), c.PaletteName())
	}
}

func TestSTTProviderConfig(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // don't query the user's keyring
	c := Default()
	if c.STTProviderName() != "inworld" {
		t.Fatalf("default stt provider: %q", c.STTProviderName())
	}
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{" Inworld ", "inworld"},
		{" LOCAL ", "local"},
		{" Deepgram ", "deepgram"},
		{"", "local"},
		{"unknown", "local"},
		{"parakeet", "local"},
	} {
		c.STTProvider = tc.raw
		if got := c.STTProviderName(); got != tc.want {
			t.Fatalf("STTProvider=%q: got %q, want %q", tc.raw, got, tc.want)
		}
	}
	t.Setenv("DEEPGRAM_API_KEY", "dg-env-key")
	c.DeepgramAPIKey = "dg-file-key"
	if got := c.ResolveDeepgramAPIKey(); got != "dg-env-key" {
		t.Fatalf("env key: got %q", got)
	}
	t.Setenv("DEEPGRAM_API_KEY", "")
	if got := c.ResolveDeepgramAPIKey(); got != "dg-file-key" {
		t.Fatalf("file key: got %q", got)
	}
}

// A file from before the looks change may still set pill_color. It must load
// without error and be ignored.
func TestOldPillColorIgnored(t *testing.T) {
	p := useDir(t)
	os.MkdirAll(filepath.Dir(p), 0o700)
	os.WriteFile(p, []byte("pill_color = \"#ff79c6\"\n"), 0o600)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.PaletteName() != "aurora" || c.CharacterName() != "pill" {
		t.Fatalf("got %q %q", c.CharacterName(), c.PaletteName())
	}
}

// oldTemplate is what a file generated before direct streaming looks like
// after a later update appended to it.
const oldTemplate = `# Omadive settings.
#
# Every setting is listed with its default value, commented out. To change
# one, remove the leading "# " and edit the value.

# ---- Voice ----
# Wake word.
wake_word = "jane"
# gate_threshold = 0.6
always_on = true
palette = "moss"
# Moving your mouse stops Omadive immediately.
# stop_on_mouse_move = true

# ==== Added by an Omadive update (defaults shown, commented out) ====
provider = "openai"
# gemini_api_key = ""
openai_model = "gpt-realtime"
`

func TestSyncCleansOutdatedTemplate(t *testing.T) {
	current := Template(Default())
	for name, old := range map[string]string{
		"old header":      oldTemplate,
		"retired setting": current + "\nvoice_reply = true\npalette = \"moss\"\nalways_on = true\n",
	} {
		t.Run(name, func(t *testing.T) {
			p := useDir(t)
			os.MkdirAll(filepath.Dir(p), 0o700)
			os.WriteFile(p, []byte(old), 0o600)
			os.WriteFile(p+".bak", []byte("earlier backup"), 0o600)
			before, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			msg, err := Sync()
			if err != nil || !strings.Contains(msg, "cleaned up") || !strings.Contains(msg, "config.toml.bak.1") {
				t.Fatalf("Sync: %q, %v", msg, err)
			}
			if after, err := Load(); err != nil || !reflect.DeepEqual(after, before) {
				t.Fatalf("settings changed:\n got %+v\nwant %+v (%v)", after, before, err)
			}
			b, _ := os.ReadFile(p)
			text := string(b)
			for _, key := range retired {
				if strings.Contains(text, key) {
					t.Errorf("kept retired setting %s", key)
				}
			}
			// always_on was set explicitly, so it stays active at its default.
			for _, want := range []string{header, "\nalways_on = true\n", "\npalette = \"moss\"\n", "\n# stop_on_mouse_move = false\n", "\n# openai_model = \"gpt-6.1-terra\"\n"} {
				if !strings.Contains(text, want) {
					t.Errorf("file lacks %q", want)
				}
			}
			if strings.Contains(text, "Added by an Omadive update") {
				t.Error("kept the appended section")
			}
			if b, _ := os.ReadFile(p + ".bak"); string(b) != "earlier backup" {
				t.Error("overwrote an earlier backup")
			}
			if b, _ := os.ReadFile(p + ".bak.1"); string(b) != old {
				t.Error("backup missing or wrong")
			}
			if msg, _ := Sync(); msg != "" {
				t.Errorf("second Sync changed something: %q", msg)
			}
		})
	}
}

func TestSyncLeavesOtherFilesAlone(t *testing.T) {
	for name, text := range map[string]string{
		"hand-written":    "# my settings\nwake_word = \"jane\"\n",
		"unknown setting": oldTemplate + "my_key = 1\n",
		"custom table":    oldTemplate + "[mine]\nwake_word = \"jane\"\n",
		"gemini":          strings.Replace(oldTemplate, `"openai"`, `"gemini"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			p := useDir(t)
			os.MkdirAll(filepath.Dir(p), 0o700)
			os.WriteFile(p, []byte(text), 0o600)
			if msg, err := Sync(); err != nil || strings.Contains(msg, "cleaned up") {
				t.Fatalf("Sync: %q, %v", msg, err)
			}
			if b, _ := os.ReadFile(p); !strings.HasPrefix(string(b), text) {
				t.Error("existing lines were changed")
			}
		})
	}
}

func TestRetiredSettingsAreGone(t *testing.T) {
	for key := range fieldValues(Default()) {
		if slices.Contains(retired, key) {
			t.Errorf("%s is still a setting but is listed as retired", key)
		}
	}
}
