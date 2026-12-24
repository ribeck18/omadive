package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

func TestSetupValidatesConfiguredOpenAITier(t *testing.T) {
	isolateCLI(t)
	for _, fast := range []bool{false, true} {
		cfg := config.Default()
		cfg.Provider, cfg.OpenAIFastMode, cfg.OpenAIModel = "openai", fast, "gpt-custom"
		var got stream.SessionConfig
		err := checkKey(cfg, "k", func(_ context.Context, provider string, sc stream.SessionConfig) error {
			got = sc
			return nil
		})
		if err != nil || got.OpenAIFastMode != fast || got.Model != "gpt-custom" || got.APIKey != "k" {
			t.Fatalf("fast=%v: err=%v config=%+v", fast, err, got)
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
	in := bufio.NewReader(strings.NewReader("\ndeepgram-key\n"))
	if err := setupProvider(in, &cfg, nil); err != nil {
		t.Fatal(err)
	}
	if cfg.ResolveDeepgramAPIKey() != "deepgram-key" || !needsSetup(cfg) {
		t.Fatal("OpenRouter with Deepgram requires credentials and core voice models")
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
	if err != nil || after.Provider != "openrouter" || !after.AlwaysLive || after.Palette != "ember" {
		t.Fatalf("unexpected provider change: %v", err)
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
	for _, provider := range config.Providers {
		c := config.Default()
		c.Provider = provider
		mode := listeningHint(c)
		if !strings.Contains(mode, "continuously") || !strings.Contains(mode, "omadive stop") || !strings.Contains(strings.ToLower(mode), provider) {
			t.Fatalf("missing listening notice for %s: %s", provider, mode)
		}
		if c.Direct() {
			if !strings.Contains(mode, "microphone audio") {
				t.Fatal(mode)
			}
			c.AlwaysLive = false
		} else {
			if strings.Contains(mode, "microphone audio") {
				t.Fatal(mode)
			}
			c.STTProvider = "deepgram"
			if !strings.Contains(listeningHint(c), "Deepgram receives microphone audio") {
				t.Fatal(listeningHint(c))
			}
			c.AlwaysOn = false
		}
		if !strings.Contains(listeningHint(c), "paused") || !strings.Contains(listeningHint(c), "omadive live on") {
			t.Fatal(listeningHint(c))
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
	t.Run("openrouter skipped when stop_on_mouse_move is false", func(t *testing.T) {
		var buf bytes.Buffer
		called := false
		cfg := config.Config{Provider: "openrouter", StopOnMouseMove: false}
		reportPointerAccess(&buf, cfg, func() ([]string, []string) {
			called = true
			return nil, []string{"Mouse"}
		})
		if called || buf.Len() != 0 {
			t.Fatalf("openrouter stop_on_mouse_move=false checked pointers: called=%t out=%q", called, buf.String())
		}
	})

	t.Run("openrouter checks when stop_on_mouse_move is true", func(t *testing.T) {
		cfg := config.Config{Provider: "openrouter", StopOnMouseMove: true}
		for _, tc := range []struct {
			name     string
			readable []string
			unavail  []string
			want     []string
		}{
			{"unreadable", nil, []string{"Logitech Mouse"}, []string{"Logitech Mouse", "may stop by mistake", "udevadm trigger"}},
			{"readable", []string{"Touchpad"}, nil, []string{"✓ mouse access (Touchpad)"}},
			{"none", nil, nil, []string{"no mouse or touchpad found", "detected by its position only"}},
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

	t.Run("openai always checks physical pointers even with stop_on_mouse_move false", func(t *testing.T) {
		cfg := config.Config{Provider: "openai", StopOnMouseMove: false}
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
