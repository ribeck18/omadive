package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/stream"
)

func TestClickToolsRequireEnglishData(t *testing.T) {
	isolateCLI(t)
	dir := os.Getenv("PATH")
	check := func(missing string) {
		t.Helper()
		err := checkClickTools()
		if missing == "" && err != nil || missing != "" && (err == nil || !strings.Contains(err.Error(), missing)) {
			t.Fatalf("expected missing tool %q, got %v", missing, err)
		}
	}
	install := func(name, script string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	check("grim")
	install("grim", "exit 1")
	check("tesseract")
	install("tesseract", "echo osd")
	check("tesseract-data-eng")
	install("tesseract", `test "$1" = --list-langs && echo eng`)
	check("")
}

// Never touch the user's keyring, model cache or running daemon.
func isolateCLI(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_DATA_HOME", dir)
	t.Setenv("OMADIVE_SOCKET", filepath.Join(dir, "control.sock"))
	t.Setenv("PATH", dir)
	for _, k := range []string{"GEMINI_API_KEY", "OPENAI_API_KEY", "OPENROUTER_API_KEY", "DEEPGRAM_API_KEY"} {
		t.Setenv(k, "")
	}
}

func TestSetupDirectNeedsOnlySelectedProvider(t *testing.T) {
	isolateCLI(t)
	for _, name := range []string{"openai"} {
		t.Run(name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Provider = "openrouter"
			cfg.APIKey = "old-router-key"
			cfg.STTProvider = "deepgram"
			in := bufio.NewReader(strings.NewReader(name + "\nnew-key\n"))
			checked := false
			err := setupProvider(in, &cfg, func(ctx context.Context, provider string, sc stream.SessionConfig) error {
				checked = true
				if _, ok := ctx.Deadline(); !ok {
					t.Error("unbounded handshake")
				}
				if provider != name || sc.APIKey != "new-key" || sc.Model != cfg.ProviderModel() || sc.VoiceReply || sc.OpenAIFastMode || sc.ParseCommand != nil || len(sc.Tools) != 0 || sc.SystemPrompt != "" || sc.Memory != nil || sc.LiveTranscription {
					t.Error("unexpected direct session parameters")
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if !checked || cfg.ResolveProviderKey() != "new-key" || cfg.APIKey != "old-router-key" || cfg.DeepgramAPIKey != "" {
				t.Fatal("selected key not verified and isolated")
			}
			if err := speechModels(cfg, true); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(cfg.ModelsDir); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unexpected local model installation")
			}
			if needsSetup(cfg) {
				t.Fatal("direct listening required local models")
			}
		})
	}
}

func TestSetupOpenRouterCloudInworldOneKey(t *testing.T) {
	isolateCLI(t)
	cfg := config.Default()
	cfg.OpenAIAPIKey = "old-openai-key"
	// Choose openrouter, press Enter for [inworld], Enter for default model, Enter for default escalation model, enter single OpenRouter key.
	in := bufio.NewReader(strings.NewReader("openrouter\n\n\n\nor-single-key\n"))
	var out bytes.Buffer
	var gotProvider string
	var gotSC stream.SessionConfig
	err := setupProviderTo(&out, in, &cfg, func(ctx context.Context, provider string, sc stream.SessionConfig) error {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("unbounded handshake")
		}
		gotProvider = provider
		gotSC = sc
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotProvider != "openrouter" ||
		gotSC.APIKey != "or-single-key" ||
		gotSC.Model != "deepseek/deepseek-v4.1-flash-1214" ||
		gotSC.DeepModel != "deepseek/deepseek-v4.1-flash-1214" ||
		gotSC.BaseURL != "https://openrouter.ai/api/v1" ||
		gotSC.STTProvider != "inworld" ||
		gotSC.Reasoning != "none" ||
		gotSC.DeepReasoning != "low" ||
		gotSC.ProviderSort != "latency" ||
		gotSC.OpenAIFastMode {
		t.Fatalf("unexpected OpenRouter validation call: provider=%q sc=%+v", gotProvider, gotSC)
	}
	if cfg.Provider != "openrouter" || cfg.STTProvider != "inworld" || cfg.ResolveProviderKey() != "or-single-key" ||
		cfg.OpenAIAPIKey != "old-openai-key" || cfg.DeepgramAPIKey != "" {
		t.Fatalf("OpenRouter setup mutated unrelated keys or STT: %+v", cfg)
	}
	for _, want := range []string{
		"sends mic audio through OpenRouter",
		"alpha access",
		"keeps mic audio on this machine",
		"OpenRouter model (model ID or @preset/...) [deepseek/deepseek-v4.1-flash-1214]:",
		"OpenRouter escalation model (model ID or @preset/...) [deepseek/deepseek-v4.1-flash-1214]:",
		"GET /key",
		"not configured model or Inworld STT access",
		"404",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("setup output missing %q:\n%s", want, out.String())
		}
	}
	var buf bytes.Buffer
	if err := speechModelsTo(&buf, cfg, true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "no local speech model") {
		t.Fatalf("unexpected speechModels output: %q", buf.String())
	}
	if _, err := os.Stat(cfg.ModelsDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("OpenRouter Inworld setup created local models directory")
	}
	if needsSetup(cfg) {
		t.Fatal("OpenRouter Inworld one-key setup still reported needsSetup")
	}
}

func TestSetupOpenRouterModelAndPresetSelection(t *testing.T) {
	isolateCLI(t)
	cfg := config.Default()
	// Choose openrouter, inworld, @preset/fast for normal model, explicit escalation model, key.
	in := bufio.NewReader(strings.NewReader("openrouter\n\n@preset/omadive-fast\nanthropic/claude-sonnet-5.5\nor-preset-key\n"))
	var gotSC stream.SessionConfig
	err := setupProvider(in, &cfg, func(_ context.Context, provider string, sc stream.SessionConfig) error {
		if provider != "openrouter" {
			t.Errorf("unexpected provider %q", provider)
		}
		gotSC = sc
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model != "@preset/omadive-fast" || cfg.DeepModel != "anthropic/claude-sonnet-5.5" ||
		gotSC.Model != "@preset/omadive-fast" || gotSC.DeepModel != "anthropic/claude-sonnet-5.5" {
		t.Fatalf("custom/preset models not saved or passed: cfg=%+v sc=%+v", cfg, gotSC)
	}
	if err := config.Update(cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load()
	if err != nil || loaded.Model != "@preset/omadive-fast" || loaded.DeepModel != "anthropic/claude-sonnet-5.5" {
		t.Fatalf("preset/escalation models lost on save/load: %+v (%v)", loaded, err)
	}
	// Re-running setup and hitting Enter preserves existing model and escalation model choices.
	var out bytes.Buffer
	err = setupProviderTo(&out, bufio.NewReader(strings.NewReader("\n\n\n\n")), &loaded, func(_ context.Context, _ string, sc stream.SessionConfig) error {
		gotSC = sc
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Model != "@preset/omadive-fast" || loaded.DeepModel != "anthropic/claude-sonnet-5.5" ||
		gotSC.Model != "@preset/omadive-fast" || gotSC.DeepModel != "anthropic/claude-sonnet-5.5" {
		t.Fatalf("Enter did not preserve existing models: loaded=%+v sc=%+v", loaded, gotSC)
	}
	for _, want := range []string{
		"[@preset/omadive-fast]:",
		"[anthropic/claude-sonnet-5.5]:",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("re-run prompt missing current model %q:\n%s", want, out.String())
		}
	}
}

func TestSetupOpenRouterCanChooseLocalParakeet(t *testing.T) {
	isolateCLI(t)
	cfg := config.Default()
	in := bufio.NewReader(strings.NewReader("openrouter\nlocal\n\n\nor-local-key\n"))
	var out bytes.Buffer
	var gotSTT string
	err := setupProviderTo(&out, in, &cfg, func(_ context.Context, provider string, sc stream.SessionConfig) error {
		if provider != "openrouter" || sc.APIKey != "or-local-key" {
			t.Errorf("unexpected validate args: %q %+v", provider, sc)
		}
		gotSTT = sc.STTProvider
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotSTT != "local" || cfg.STTProvider != "local" || cfg.STTProviderName() != "local" || cfg.DeepgramAPIKey != "" {
		t.Fatalf("expected local Parakeet selection, got stt=%q cfg=%+v", gotSTT, cfg)
	}
	if !strings.Contains(out.String(), "mic audio stays on this machine") {
		t.Fatalf("local selection did not state where mic audio goes:\n%s", out.String())
	}
	if !needsSetup(cfg) {
		t.Fatal("local Parakeet without downloaded models must report needsSetup")
	}
	var buf bytes.Buffer
	if err := speechModelsTo(&buf, cfg, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "omadive models download") {
		t.Fatalf("expected missing local model hint, got %q", buf.String())
	}
}

func TestSetupOpenRouterLegacyLocalStaysLocalOnEnter(t *testing.T) {
	isolateCLI(t)
	// Legacy config file without stt_provider decodes to local; explicit model/deep_model stay preserved.
	p := config.Path()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("provider = \"openrouter\"\napi_key = \"or-legacy\"\nmodel = \"anthropic/claude-haiku-5.5\"\ndeep_model = \"anthropic/claude-sonnet-5.5\"\nalways_on = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	var gotSTT string
	err = setupProvider(bufio.NewReader(strings.NewReader("\n\n\n\n")), &cfg, func(_ context.Context, provider string, sc stream.SessionConfig) error {
		if provider != "openrouter" || sc.APIKey != "or-legacy" || sc.Model != "anthropic/claude-haiku-5.5" || sc.DeepModel != "anthropic/claude-sonnet-5.5" {
			t.Errorf("unexpected validate call: %q %+v", provider, sc)
		}
		gotSTT = sc.STTProvider
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotSTT != "local" || cfg.STTProvider != "local" || cfg.AlwaysOn || cfg.Model != "anthropic/claude-haiku-5.5" || cfg.DeepModel != "anthropic/claude-sonnet-5.5" {
		t.Fatalf("legacy OpenRouter setup altered STT/models/always_on: stt=%q cfg=%+v", gotSTT, cfg)
	}
}

func TestSetupOpenRouterRejectsSTTTypo(t *testing.T) {
	isolateCLI(t)
	cfg := config.Default()
	called := false
	err := setupProvider(bufio.NewReader(strings.NewReader("openrouter\nparakeet\n")), &cfg, func(context.Context, string, stream.SessionConfig) error {
		called = true
		return nil
	})
	if err == nil || called {
		t.Fatalf("expected error on invalid STT choice, err=%v called=%v", err, called)
	}
}

func TestSetupValidatesOpenRouterCustomFieldsAndRedactsKey(t *testing.T) {
	isolateCLI(t)
	cfg := config.Default()
	cfg.Provider = "openrouter"
	cfg.BaseURL = "https://proxy.example.com/api/v1"
	cfg.Model = "anthropic/claude-haiku-5.5"
	cfg.DeepModel = "anthropic/claude-sonnet-5.5"
	cfg.Reasoning = "minimal"
	cfg.DeepEffort = "max"
	cfg.ProviderSort = "throughput"
	cfg.ProviderOrder = []string{"anthropic", "amazon-bedrock"}
	cfg.STTProvider = "inworld"

	var gotProvider string
	var gotSC stream.SessionConfig
	err := checkKey(cfg, "sk-or-custom+secret/1", func(_ context.Context, provider string, sc stream.SessionConfig) error {
		gotProvider = provider
		gotSC = sc
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotProvider != "openrouter" ||
		gotSC.APIKey != "sk-or-custom+secret/1" ||
		gotSC.BaseURL != "https://proxy.example.com/api/v1" ||
		gotSC.Model != "anthropic/claude-haiku-5.5" ||
		gotSC.DeepModel != "anthropic/claude-sonnet-5.5" ||
		gotSC.Reasoning != "minimal" ||
		gotSC.DeepReasoning != "max" ||
		gotSC.ProviderSort != "throughput" ||
		!reflect.DeepEqual(gotSC.ProviderOrder, []string{"anthropic", "amazon-bedrock"}) ||
		gotSC.STTProvider != "inworld" {
		t.Fatalf("unexpected OpenRouter checkKey config: provider=%q sc=%+v", gotProvider, gotSC)
	}

	// Verify both raw and URL-escaped key values are redacted on failure.
	secret := "sk-or-secret+a/b"
	err = checkKey(cfg, secret, func(context.Context, string, stream.SessionConfig) error {
		return fmt.Errorf("auth failed for %s and %s", secret, url.QueryEscape(secret))
	})
	if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), url.QueryEscape(secret)) {
		t.Fatalf("expected redacted error, got %v", err)
	}

	// OpenRouter env key rejection mentions OPENROUTER_API_KEY and hides the key.
	t.Setenv("OPENROUTER_API_KEY", "or-env-secret")
	err = setupProvider(bufio.NewReader(strings.NewReader("\n\n\n\n")), &cfg, func(_ context.Context, _ string, sc stream.SessionConfig) error {
		return fmt.Errorf("bad %s", sc.APIKey)
	})
	if err == nil || strings.Contains(err.Error(), "or-env-secret") || !strings.Contains(err.Error(), "OPENROUTER_API_KEY") {
		t.Fatalf("missing safe OPENROUTER_API_KEY recovery error: %v", err)
	}
}

func TestSetupValidatesConfiguredOpenAITier(t *testing.T) {
	isolateCLI(t)
	for _, fast := range []bool{false, true} {
		cfg := config.Default()
		cfg.Provider, cfg.OpenAIFastMode, cfg.OpenAIModel = "openai", fast, "gpt-custom"
		cfg.BaseURL = "https://proxy.example.com/api/v1"
		cfg.APIKey = "openrouter-should-not-leak"
		var gotProvider string
		var got stream.SessionConfig
		err := checkKey(cfg, "k", func(_ context.Context, provider string, sc stream.SessionConfig) error {
			gotProvider = provider
			got = sc
			return nil
		})
		if err != nil || gotProvider != "openai" || got.OpenAIFastMode != fast || got.Model != "gpt-custom" || got.APIKey != "k" || got.BaseURL != "" || got.STTProvider != "" {
			t.Fatalf("fast=%v: err=%v provider=%q config=%+v", fast, err, gotProvider, got)
		}
	}
}

func TestSetupDoesNotStoreOrPrintRejectedKey(t *testing.T) {
	isolateCLI(t)
	cfg := config.Default()
	reject := func(ctx context.Context, p string, sc stream.SessionConfig) error {
		return fmt.Errorf("rejected %s", sc.APIKey)
	}
	err := setupProvider(bufio.NewReader(strings.NewReader("openai\nsecret-value")), &cfg, reject)
	if err == nil || strings.Contains(err.Error(), "secret-value") || !needsSetup(cfg) {
		t.Fatal("rejected key leaked or was stored")
	}
	t.Setenv("OPENAI_API_KEY", "existing-secret")
	err = setupProvider(bufio.NewReader(strings.NewReader("\n")), &cfg, reject)
	if err == nil || strings.Contains(err.Error(), "existing-secret") || !strings.Contains(err.Error(), "OPENAI_API_KEY") {
		t.Fatal("missing safe recovery instructions for invalid environment key")
	}
}

func TestSetupOpenRouterStillOffersDeepgram(t *testing.T) {
	isolateCLI(t)
	cfg := config.Default()
	cfg.Provider = "openrouter"
	cfg.APIKey = "router-key"
	cfg.STTProvider = "deepgram"
	in := bufio.NewReader(strings.NewReader("\n\n\n\ndeepgram-key\n"))
	validated := false
	err := setupProvider(in, &cfg, func(_ context.Context, provider string, sc stream.SessionConfig) error {
		validated = true
		if provider != "openrouter" || sc.APIKey != "router-key" || sc.STTProvider != "deepgram" {
			t.Errorf("unexpected validate call: %q %+v", provider, sc)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !validated || cfg.ResolveDeepgramAPIKey() != "deepgram-key" || !needsSetup(cfg) {
		t.Fatal("OpenRouter with Deepgram requires validated OpenRouter key, Deepgram credentials, and core voice models")
	}
}

func TestSetupReportsMissingCompositor(t *testing.T) {
	t.Setenv("HYPRLAND_INSTANCE_SIGNATURE", "")
	if err := checkCapture(config.Default()); err == nil {
		t.Fatal("reported access without a compositor")
	}
}

func TestProviderSwitchKeepsListeningSettings(t *testing.T) {
	isolateCLI(t)
	cfg := config.Default()
	cfg.Provider = "openai"
	cfg.AlwaysLive = true
	cfg.Palette = "ember"
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if err := provider([]string{"unknown"}); err == nil {
		t.Fatal("accepted unknown provider")
	}
	if err := provider([]string{"openai"}); err != nil {
		t.Fatal(err)
	}
	before, err := config.Load()
	if err != nil || !before.AlwaysLive {
		t.Fatalf("same provider lost listening setting: %v", err)
	}
	if err := provider([]string{"gemini"}); err == nil {
		t.Fatal("Gemini is still selectable")
	}
	if err := provider([]string{"OpenRouter"}); err != nil {
		t.Fatal(err)
	}
	after, err := config.Load()
	if err != nil || after.Provider != "openrouter" || !after.AlwaysLive || after.Palette != "ember" || after.STTProvider != "inworld" {
		t.Fatalf("unexpected provider change: %+v (%v)", after, err)
	}

	// Legacy pre-Inworld OpenAI config without explicit stt_provider must stay local when switching to openrouter.
	legacy := "# Omadive settings.\nprovider = \"openai\"\n# stt_provider = \"local\"\nalways_on = false\n"
	if err := os.WriteFile(config.Path(), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := provider([]string{"openrouter"}); err != nil {
		t.Fatal(err)
	}
	switched, err := config.Load()
	if err != nil || switched.Provider != "openrouter" || switched.STTProvider != "local" || switched.AlwaysOn {
		t.Fatalf("legacy provider switch opted into cloud STT or lost always_on=false: %+v (%v)", switched, err)
	}
}

func TestGeminiConfigCanSwitch(t *testing.T) {
	isolateCLI(t)
	if err := config.Save(config.Default()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(config.Path())
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(string(b), `provider = "openai"`, `provider = "gemini"`, 1)
	if err := os.WriteFile(config.Path(), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := provider(nil); !errors.Is(err, config.ErrGemini) {
		t.Fatalf("expected the Gemini notice, got %v", err)
	}
	if err := provider([]string{"openai"}); err != nil {
		t.Fatal(err)
	}
	if cfg, err := config.Load(); err != nil || cfg.Provider != "openai" {
		t.Fatalf("could not leave Gemini: %v", err)
	}
}

func TestListeningHint(t *testing.T) {
	// OpenAI
	c := config.Default()
	c.Provider = "openai"
	mode := listeningHint(c)
	if !strings.Contains(mode, "continuously") || !strings.Contains(mode, "omadive stop") || !strings.Contains(strings.ToLower(mode), "openai") || !strings.Contains(mode, "microphone audio") {
		t.Fatalf("unexpected openai hint: %s", mode)
	}
	c.AlwaysLive = false
	if !strings.Contains(listeningHint(c), "paused") || !strings.Contains(listeningHint(c), "omadive live on") {
		t.Fatal(listeningHint(c))
	}

	// OpenRouter + Inworld (default)
	c = config.Default()
	c.Provider = "openrouter"
	c.STTProvider = "inworld"
	mode = listeningHint(c)
	if !strings.Contains(mode, "continuously") || !strings.Contains(mode, "OpenRouter") || !strings.Contains(mode, "Inworld") || !strings.Contains(mode, "microphone audio") {
		t.Fatalf("unexpected openrouter inworld hint: %s", mode)
	}
	c.AlwaysOn = false
	if !strings.Contains(listeningHint(c), "paused") || !strings.Contains(listeningHint(c), "omadive live on") {
		t.Fatal(listeningHint(c))
	}

	// OpenRouter + local Parakeet
	c.AlwaysOn = true
	c.STTProvider = "local"
	mode = listeningHint(c)
	if strings.Contains(mode, "microphone audio") || !strings.Contains(mode, "Parakeet") || !strings.Contains(mode, "local") {
		t.Fatalf("unexpected openrouter local hint: %s", mode)
	}
	c.AlwaysOn = false
	if !strings.Contains(listeningHint(c), "paused") || !strings.Contains(listeningHint(c), "omadive live on") {
		t.Fatal(listeningHint(c))
	}

	// OpenRouter + explicit legacy Deepgram
	c.AlwaysOn = true
	c.STTProvider = "deepgram"
	if !strings.Contains(listeningHint(c), "Deepgram receives microphone audio") {
		t.Fatal(listeningHint(c))
	}
	c.AlwaysOn = false
	if !strings.Contains(listeningHint(c), "paused") || !strings.Contains(listeningHint(c), "omadive live on") {
		t.Fatal(listeningHint(c))
	}
}

func TestUsagePrivacyMentionsInworldAndParakeet(t *testing.T) {
	for _, want := range []string{"OpenAI", "OpenRouter", "Inworld", "alpha access", `stt_provider = "local"`, "Parakeet", "Deepgram"} {
		if !strings.Contains(usage, want) {
			t.Errorf("usage missing %q", want)
		}
	}
}

func TestLiveIPC(t *testing.T) {
	isolateCLI(t)
	got := make(chan ipc.Request, 1)
	s, err := ipc.Listen(ipc.SocketPath(), func(r ipc.Request) ipc.Reply {
		got <- r
		return ipc.Reply{OK: true, Enabled: r.Enabled}
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, args := range [][]string{nil, {"on"}, {"off"}} {
		if err := live(args); err != nil {
			t.Fatal(err)
		}
		r := <-got
		if r.Cmd != "live" || (r.Enabled == nil) != (len(args) == 0) || (r.Enabled != nil && *r.Enabled != (args[0] == "on")) {
			t.Fatalf("wrong live command for %v", args)
		}
	}
	if err := live([]string{"oops"}); err == nil || len(got) != 0 {
		t.Fatal("invalid live option reached daemon")
	}
}

func TestDirectStatus(t *testing.T) {
	s := &ipc.Status{Provider: "openai", Model: "gpt-6.1-terra", AlwaysLive: true, StreamConnected: true, StreamFPS: 4.5}
	var b bytes.Buffer
	if err := printStatus(&b, s, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"openai", "gpt-6.1-terra", "always-live", "connected", "stream fps", "4.5"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in %q", want, b.String())
		}
	}
	b.Reset()
	if err := printStatus(&b, s, true); err != nil {
		t.Fatal(err)
	}
	var decoded ipc.Status
	if err := json.Unmarshal(b.Bytes(), &decoded); err != nil || decoded != *s {
		t.Fatal("JSON status lost stream health data")
	}

	// OpenRouter reports always-on (preserving false/true), stream connection/FPS, and STT.
	for _, alwaysOn := range []bool{true, false} {
		orStatus := &ipc.Status{
			Provider:        "openrouter",
			Model:           "deepseek/deepseek-v4.1-flash-1214",
			AlwaysOn:        alwaysOn,
			StreamConnected: alwaysOn,
			StreamFPS:       3.2,
			STT:             "inworld",
		}
		b.Reset()
		if err := printStatus(&b, orStatus, false); err != nil {
			t.Fatal(err)
		}
		out := b.String()
		wantAlways := fmt.Sprintf("always-on:   %t", alwaysOn)
		for _, want := range []string{"openrouter", "deepseek/deepseek-v4.1-flash-1214", wantAlways, "connected:", "stream fps:", "3.2", "stt:", "inworld"} {
			if !strings.Contains(out, want) {
				t.Errorf("alwaysOn=%v: missing %q in %q", alwaysOn, want, out)
			}
		}
		if strings.Contains(out, "always-live") {
			t.Errorf("openrouter status printed always-live: %q", out)
		}
		b.Reset()
		if err := printStatus(&b, orStatus, true); err != nil {
			t.Fatal(err)
		}
		var orDecoded ipc.Status
		if err := json.Unmarshal(b.Bytes(), &orDecoded); err != nil || orDecoded != *orStatus {
			t.Fatalf("openrouter JSON status mismatch: %+v vs %+v (%v)", orDecoded, *orStatus, err)
		}
	}
}

func TestLogIsPrivateEvenIfItAlreadyExists(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "omadive")
	path := filepath.Join(dir, "omadive.log")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := openLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(f, "after")
	f.Close()
	for p, want := range map[string]os.FileMode{dir: 0o700, path: 0o600} {
		if st, err := os.Stat(p); err != nil || st.Mode().Perm() != want {
			t.Fatalf("%s is %v, want %v", p, st.Mode().Perm(), want)
		}
	}
	if b, _ := os.ReadFile(path); string(b) != "before\nafter\n" {
		t.Fatalf("log was replaced: %q", b)
	}
}

func TestReportPointerAccess(t *testing.T) {
	// Both OpenAI and OpenRouter use the fast loop with automatic physical pointer pause,
	// so both always check physical pointer access even when stop_on_mouse_move is false.
	for _, prov := range config.Providers {
		t.Run(prov+" always checks physical pointers even with stop_on_mouse_move false", func(t *testing.T) {
			cfg := config.Config{Provider: prov, StopOnMouseMove: false}
			for _, tc := range []struct {
				name     string
				readable []string
				unavail  []string
				want     []string
			}{
				{
					"unreadable",
					[]string{"Touchpad"},
					[]string{"USB Mouse"},
					[]string{"USB Mouse", "cursor-position fallback", "stationary clicks", "scrolls", "holds", "udevadm trigger"},
				},
				{
					"readable",
					[]string{"Touchpad", "USB Mouse"},
					nil,
					[]string{"✓ mouse access (Touchpad, USB Mouse)"},
				},
				{
					"none",
					nil,
					nil,
					[]string{"no mouse or touchpad found", "cursor-position fallback", "stationary clicks", "scrolls", "holds"},
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var buf bytes.Buffer
					reportPointerAccess(&buf, cfg, func() ([]string, []string) {
						return tc.readable, tc.unavail
					})
					out := buf.String()
					for _, w := range tc.want {
						if !strings.Contains(out, w) {
							t.Errorf("missing %q in %q", w, out)
						}
					}
				})
			}
		})
	}
}
