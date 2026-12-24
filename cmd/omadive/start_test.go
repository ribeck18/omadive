package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ribeck18/omadive/internal/config"
)

func TestCheckoutPrefersMatchingPlugin(t *testing.T) {
	root := t.TempDir()
	local := filepath.Join(root, "plugin", "omadive")
	installed := filepath.Join(root, "share", "omadive.panel")
	writeManifest := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeManifest(installed)
	if got, err := findPlugin(filepath.Join(root, "omadive"), installed); err != nil || got != installed {
		t.Fatalf("expected installed fallback, got %q (%v)", got, err)
	}
	writeManifest(local)
	if got, err := findPlugin(filepath.Join(root, "unrelated", "omadive"), installed); err != nil || got != installed {
		t.Fatalf("unrelated parent plugin selected, got %q (%v)", got, err)
	}
	for _, path := range []string{"omadive", "bin/omadive", "cmd/omadive/omadive"} {
		if got, err := findPlugin(filepath.Join(root, path), installed); err != nil || got != local {
			t.Errorf("%s: expected checkout plugin, got %q (%v)", path, got, err)
		}
	}
}

func TestStartUsesOnlyMatchingUnitWithoutShellOverrides(t *testing.T) {
	isolateCLI(t)
	t.Setenv("OMADIVE_SOCKET", "")
	dir := os.Getenv("PATH")
	exe := filepath.Join(dir, "omadive")
	other := filepath.Join(dir, "old")
	link := filepath.Join(dir, "symlink")
	for _, p := range []string{exe, other} {
		if err := os.WriteFile(p, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	const systemctl = `#!/bin/sh
printf '{ path=%s ; argv[]=%s daemon ; ... }\n' "$UNIT_EXE" "$UNIT_EXE"
`
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte(systemctl), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	t.Setenv("UNIT_EXE", other)
	if useUserUnit(exe, cfg) {
		t.Fatal("checkout would launch a different binary")
	}
	t.Setenv("UNIT_EXE", link)
	if !useUserUnit(exe, cfg) {
		t.Fatal("matching unit was skipped")
	}
	t.Setenv("OPENAI_API_KEY", "shell-only")
	if useUserUnit(exe, cfg) {
		t.Fatal("unit would lose shell credential")
	}
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENROUTER_API_KEY", "unrelated-openrouter-key")
	if !useUserUnit(exe, cfg) {
		t.Fatal("unrelated OPENROUTER_API_KEY blocked OpenAI unit")
	}
	t.Setenv("OPENROUTER_API_KEY", "")

	// OpenRouter shell overrides: OPENROUTER_API_KEY always bypasses the unit;
	// DEEPGRAM_API_KEY bypasses the unit only when stt_provider = "deepgram".
	orCfg := config.Default()
	orCfg.Provider = "openrouter"
	orCfg.STTProvider = "inworld"
	if !useUserUnit(exe, orCfg) {
		t.Fatal("matching unit was skipped for OpenRouter")
	}
	t.Setenv("OPENROUTER_API_KEY", "or-shell-only")
	if useUserUnit(exe, orCfg) {
		t.Fatal("unit would lose OpenRouter shell credential")
	}
	t.Setenv("OPENROUTER_API_KEY", "")
	t.Setenv("DEEPGRAM_API_KEY", "dg-shell-only")
	if !useUserUnit(exe, orCfg) {
		t.Fatal("DEEPGRAM_API_KEY should not bypass unit when stt_provider=inworld")
	}
	orCfg.STTProvider = "deepgram"
	if useUserUnit(exe, orCfg) {
		t.Fatal("unit would lose Deepgram shell credential when stt_provider=deepgram")
	}
	t.Setenv("DEEPGRAM_API_KEY", "")

	t.Setenv("OMADIVE_SOCKET", filepath.Join(dir, "custom.sock"))
	if useUserUnit(exe, cfg) {
		t.Fatal("unit would lose socket override")
	}
}
