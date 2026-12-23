//go:build linux

package waylandbench

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

// TestOpenAIInbox explicitly opts into one short billable trial. Never inherit
// a real display, profile, microphone, launch command or desktop input device.
func TestOpenAIInbox(t *testing.T) {
	mode := os.Getenv("OMADIVE_OPENAI_INBOX")
	switch mode {
	case "":
		t.Skip("set OMADIVE_OPENAI_INBOX to browser, vad or typed for a billable test")
	case "vad", "typed", "browser":
	default:
		t.Fatal("invalid OMADIVE_OPENAI_INBOX mode")
	}
	newWindow := mode == "browser"
	voice := mode != "typed"
	path := "testdata/command.opus"
	if newWindow {
		path = "testdata/browser.opus"
	}
	var pcm []byte
	if voice {
		// Fixed AI-generated voice fixture. Decode at the microphone's rate.
		var err error
		pcm, err = exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error",
			"-i", path, "-t", "12", "-ac", "1", "-ar", "16000", "-f", "s16le", "-").Output()
		if err != nil || len(pcm) == 0 {
			t.Fatalf("decoding synthetic audio with ffmpeg: %v", err)
		}
	}
	cfg, err := config.Load()
	if err != nil || cfg.Provider != "openai" {
		t.Fatal("this test requires OpenAI as the configured provider")
	}
	key := cfg.ResolveProviderKey()
	if key == "" {
		t.Fatal("OpenAI key unavailable")
	}
	mon := hypr.Monitor{Name: "HEADLESS-1", Width: 5120, Height: 2880, Scale: 2, Focused: true}
	ptr, browser, id := desktopPage(t, mon, "testdata/inbox.html", "")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var playbackDone, committed, clickRequested, clicked atomic.Bool
	var partials, responses atomic.Int64
	var start time.Time
	elapsed := func() time.Duration { return time.Since(start).Round(time.Millisecond) }
	fixture := &fixtureBrowser{virtualPointer: ptr, showInbox: func() error {
		if _, err := browser.Eval(ctx, id, "showInbox(false)"); err != nil {
			return err
		}
		if voice {
			t.Log(elapsed(), "inbox visible")
		}
		return nil
	}}
	text := make(chan string, 1)
	if !voice {
		if err := fixture.open(); err != nil {
			t.Fatal(err)
		}
		text <- "Click the Compose button in my email."
	}
	capture := nativeCapture(t, mon)
	if err := capture.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	// Speech starts on an already open session.
	audio := make(chan agent.AudioChunk, 400)
	feedDone := make(chan struct{})
	play := func() {
		defer close(feedDone)
		if voice {
			playSpeech(ctx, audio, pcm, func() {
				playbackDone.Store(true)
				t.Log(elapsed(), "end of fixture audio")
				cancel()
			})
		}
	}
	// Deliberately offer a competing mail app shortcut. The new-window
	// instruction must take precedence over the apparent shortcut.
	prompt := stream.DesktopPrompt("SUPER+SHIFT+B — Browser\nSUPER+SHIFT+E — Email app\nSUPER+E — Editor", "theme list — List installed themes", "My usual email service is Gmail.", true)
	session, err := (stream.OpenAI{}).Connect(ctx, stream.SessionConfig{
		APIKey: key, Model: cfg.OpenAIModel, LiveTranscription: voice,
		OpenAIFastMode: cfg.OpenAIFastMode,
		SystemPrompt:   prompt, Tools: stream.DesktopTools("openai", true),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	loop := agent.StreamSession{
		Session: session, Screen: capture, Hands: fixture.hands(), Audio: audio, Text: text, GroundClicks: true,
		MaxSteps: 3, FocusedWindow: fixture.focus, FrameInterval: time.Second / 5,
		OnFrame: func(*screen.Shot) {
			t.Log(elapsed(), "frame available")
		},
		CaptureLabel: func(ctx context.Context, mon hypr.Monitor) (*screen.Shot, error) {
			return screen.Capture(ctx, mon, screen.Options{MaxWidth: 2560, MaxHeight: 1600, Quality: 94})
		},
		Allow: func(a agent.Action) bool {
			if committed.Load() || playbackDone.Load() || clickRequested.Load() {
				return false
			}
			switch a.Op {
			case "browser_new_window":
				return voice && (a.URL == "" || a.URL == "about:blank" || gmailURL(a.URL))
			case "open_url", "browser_navigate":
				return voice && (!newWindow || fixture.newWindow.Load()) && gmailURL(a.URL)
			case "click":
				return (!newWindow || fixture.newWindow.Load()) && strings.EqualFold(a.Label, "compose") && a.Count == 1 && a.Button == 0 && !clickRequested.Swap(true)
			}
			return false
		},
		OnTiming: func(m agent.StreamTiming) {
			t.Log(elapsed(), m.Name, m.Targeting, "early", m.Early, "error", m.Err)
			if m.Err != nil {
				cancel()
				return
			}
			if m.Name != "click" {
				return
			}
			defer cancel()
			// The input write can precede delivery to Chromium.
			if _, err := browser.Eval(ctx, id, "firstClick"); err != nil {
				t.Error(err)
				return
			}
			result, err := browser.Eval(ctx, id, `[clicks, document.querySelector('#draft').getClientRects().length > 0]`)
			if err != nil || result != `[[["compose",true]],true]` || playbackDone.Load() || committed.Load() || m.Early != voice {
				t.Errorf("unexpected click result %s (%v)", result, err)
				return
			}
			clicked.Store(true)
			t.Log(elapsed(), "one trusted click, draft visible")
		},
		OnStream: func(e stream.Event) {
			switch e.Kind {
			case stream.EventSpeechStart:
				t.Log(elapsed(), "speech detected")
			case stream.EventLiveTranscript:
				partials.Add(1)
				t.Log(elapsed(), "synthetic transcript", e.Text)
			case stream.EventLiveUnavailable, stream.EventError:
				t.Error(e.Err)
				cancel()
			case stream.EventSpeechEnd:
				t.Log(elapsed(), "speech committed")
				committed.Store(true)
				cancel()
			case stream.EventToolCall:
				t.Log(elapsed(), "revision", e.Live, "proposed", e.Name, string(e.Args))
				if voice && e.Live == 0 || !voice && e.Name != "click" {
					cancel()
				}
			case stream.EventTurnEnd:
				if m := e.Decision; m.Transport != "" {
					t.Log(elapsed(), "decision", m.Transport, m.Elapsed.Round(time.Millisecond), "depth", m.Depth, "steered", m.Steered, "tier", m.ServiceTier)
				}
				// A live turn end precedes execution and the next partial.
				// Bound spend even if the model repeatedly yields.
				if voice && (e.Live == 0 || responses.Add(1) > 10) {
					cancel()
				}
			}
		},
	}
	start = time.Now()
	go play()
	err = loop.Run(ctx)
	cancel()
	<-feedDone
	t.Log(elapsed(), "partials", partials.Load(), "live responses", responses.Load())
	if !errors.Is(err, context.Canceled) || !clicked.Load() || voice && partials.Load() == 0 {
		t.Fatalf("incomplete %s trial, draft=%t commit=%t, session error %v", mode, clicked.Load(), committed.Load(), err)
	}
}

// Feed microphone-sized chunks in real time. Stop before trailing silence
// could trigger an ordinary post-speech response.
func playSpeech(ctx context.Context, audio chan<- agent.AudioChunk, pcm []byte, end func()) {
	send := func(a agent.AudioChunk) bool {
		select {
		case audio <- a:
			return true
		case <-ctx.Done():
			return false
		}
	}
	pcm = append(make([]byte, 4800), pcm...) // 150 ms pre-roll
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for len(pcm) > 0 {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		n := min(800, len(pcm))
		if !send(agent.AudioChunk{PCM: pcm[:n]}) {
			return
		}
		pcm = pcm[n:]
	}
	end()
}
