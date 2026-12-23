package config

import (
	"os"
	"path/filepath"
	"reflect"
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

// The default template pins only the provider to prevent upgrades from
// changing where the user sends their audio and screen.
func TestTemplateDefaults(t *testing.T) {
	text := Template(Default())
	c := Default()
	md, err := toml.Decode(text, &c)
	if err != nil {
		t.Fatal(err)
	}
	if len(md.Keys()) != 1 || !md.IsDefined("provider") || !reflect.DeepEqual(c, Default()) {
		t.Fatalf("default template sets keys: %v", md.Keys())
	}
	if m := missing(text); len(m) != 0 {
		t.Fatalf("template omits %v", m)
	}
	for _, want := range []string{"# always_on = true", "# always_live = true", "# max_steps = 0", "# stop_on_mouse_move = false", `# character = "pill"`, `# palette = "aurora"`, "# cursor_glide_ms = 110"} {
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
	if !strings.Contains(text, `# model = "anthropic/claude-haiku-5.5"`) {
		t.Error("default-valued line was not turned into a comment")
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
	if !strings.Contains(text, "# pill_position = \"bottom-center\"") {
		t.Error("missing setting not appended")
	}
	c, err := Load()
	if err != nil || !c.AlwaysOn || c.Palette != "aurora" || c.Provider != "openrouter" {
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
	if c.STTProviderName() != "local" {
		t.Fatalf("default stt provider: %q", c.STTProviderName())
	}
	c.STTProvider = " Deepgram "
	if c.STTProviderName() != "deepgram" {
		t.Fatalf("normalised stt provider: %q", c.STTProviderName())
	}
	c.STTProvider = "unknown"
	if c.STTProviderName() != "local" {
		t.Fatalf("fallback stt provider: %q", c.STTProviderName())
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
