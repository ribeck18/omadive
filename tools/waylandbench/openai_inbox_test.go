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

// TestOpenAIInbox explicitly opts into one billable request. Never inherit
// a real display, profile, microphone, launch command or desktop input device.
func TestOpenAIInbox(t *testing.T) {
	mode := os.Getenv("OMADIVE_OPENAI_INBOX")
	switch mode {
	case "":
		t.Skip("set OMADIVE_OPENAI_INBOX to ptt, vad or typed for a billable test")
	case "ptt", "vad", "typed":
	default:
		t.Fatal("invalid OMADIVE_OPENAI_INBOX mode")
	}
	voice, manual := mode != "typed", mode == "ptt"
	var pcm []byte
	if voice {
		// Fixed AI-generated voice fixture. Decode at the microphone's rate.
		var err error
		pcm, err = exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error",
			"-i", "testdata/command.opus", "-t", "10", "-ac", "1", "-ar", "16000", "-f", "s16le", "-").Output()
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
	ctx, cancel := context.WithTimeout(t.Context(), 24*time.Second)
	defer cancel()
	var opened, released, committed, clicked atomic.Bool
	var partials atomic.Int64
	var start time.Time
	elapsed := func() time.Duration { return time.Since(start).Round(time.Millisecond) }
	open := func() error {
		if opened.Load() {
			return errors.New("duplicate launch")
		}
		if _, err := browser.Eval(ctx, id, "showInbox(false)"); err != nil {
			return err
		}
		opened.Store(true)
		if voice {
			t.Log(elapsed(), "inbox visible")
		}
		return nil
	}
	hands := &agent.Hands{FastMode: true, Pointer: ptr, Keys: ptr, Start: func(name string, args ...string) error {
		if !voice || name != "xdg-open" || len(args) != 1 || strings.TrimSuffix(args[0], "/") != "https://mail.google.com" {
			return errors.New("unexpected launch")
		}
		return open()
	}}
	text := make(chan string, 1)
	if !voice {
		if err := open(); err != nil {
			t.Fatal(err)
		}
		text <- "Click the Compose button in my email."
	}
	capture := nativeCapture(t, mon)
	if err := capture.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	// A first PTT press records into the daemon's 400-packet queue while
	// OpenAI connects. Hands-free speech starts on an already open session.
	audio := make(chan agent.AudioChunk, 400)
	feedDone := make(chan struct{})
	play := func() {
		defer close(feedDone)
		if voice {
			playSpeech(ctx, audio, pcm, manual, func() {
				released.Store(true)
				t.Log(elapsed(), "end of fixture audio")
			})
		}
	}
	if manual {
		start = time.Now()
		go play()
	}
	session, err := (stream.OpenAI{}).Connect(ctx, stream.SessionConfig{
		APIKey: key, Model: cfg.OpenAIModel, LiveTranscription: voice, ManualPTT: manual,
		SystemPrompt: stream.SystemPrompt("", ""), Tools: stream.DesktopTools("openai"),
	})
	if err != nil {
		if manual {
			cancel()
			<-feedDone
		}
		t.Fatal(err)
	}
	defer session.Close()
	if manual {
		t.Log(elapsed(), "main socket ready")
	}
	loop := agent.StreamSession{
		Session: session, Screen: capture, Hands: hands, Audio: audio, Text: text, GroundClicks: true, MaxSteps: 2,
		FocusedWindow: func() (*hypr.Window, error) {
			w := &hypr.Window{Address: "fixture", Class: "chromium", Size: [2]int{2560, 1440}}
			if opened.Load() {
				w.Title = "Inbox - Gmail"
			}
			return w, nil
		},
		CaptureLabel: func(ctx context.Context, mon hypr.Monitor) (*screen.Shot, error) {
			return screen.Capture(ctx, mon, screen.Options{MaxWidth: 2560, MaxHeight: 1600, Quality: 94})
		},
		Allow: func(a agent.Action) bool {
			if committed.Load() || released.Load() {
				return false
			}
			return voice && a.Op == "open_url" && a.URL == "mail.google.com" ||
				a.Op == "click" && strings.EqualFold(a.Label, "compose") && a.Count == 1 && a.Button == 0
		},
		OnTiming: func(m agent.StreamTiming) {
			t.Log(elapsed(), m.Name, m.Targeting, "early", m.Early, "error", m.Err)
			if m.Name != "click" || m.Err != nil {
				return
			}
			// The input write can precede delivery to Chromium.
			if _, err := browser.Eval(ctx, id, "firstClick"); err != nil {
				t.Error(err)
				return
			}
			result, err := browser.Eval(ctx, id, `[clicks, document.querySelector('#draft').getClientRects().length > 0]`)
			if err != nil || result != `[[["compose",true]],true]` || released.Load() || committed.Load() || m.Early != voice {
				t.Errorf("unexpected click result %s (%v)", result, err)
				return
			}
			clicked.Store(true)
			t.Log(elapsed(), "one trusted click, draft visible")
			if !voice {
				cancel()
			}
		},
		OnStream: func(e stream.Event) {
			switch e.Kind {
			case stream.EventLiveTranscript:
				partials.Add(1)
			case stream.EventLiveUnavailable, stream.EventError:
				t.Error(e.Err)
				cancel()
			case stream.EventSpeechEnd:
				committed.Store(true)
				t.Log(elapsed(), "speech committed")
			case stream.EventToolCall:
				// Observe the first proposed continuation, never execute it.
				t.Log(elapsed(), "main response proposed", e.Name)
				if voice || e.Name != "click" {
					cancel()
				}
			case stream.EventTurnEnd:
				if voice {
					cancel()
				}
			}
		},
	}
	if !manual {
		start = time.Now()
		go play()
	}
	err = loop.Run(ctx)
	cancel()
	<-feedDone
	t.Log(elapsed(), "partials", partials.Load())
	if !errors.Is(err, context.Canceled) || !clicked.Load() || voice && (partials.Load() == 0 || !committed.Load() || !released.Load()) {
		t.Fatalf("incomplete %s trial, draft=%t commit=%t, session error %v", mode, clicked.Load(), committed.Load(), err)
	}
}

// Feed microphone-sized chunks in real time. In VAD mode follow the spoken
// command with silence so the provider has to detect both boundaries.
func playSpeech(ctx context.Context, audio chan<- agent.AudioChunk, pcm []byte, manual bool, end func()) {
	send := func(a agent.AudioChunk) bool {
		select {
		case audio <- a:
			return true
		case <-ctx.Done():
			return false
		}
	}
	if manual && !send(agent.AudioChunk{Start: true}) {
		return
	}
	pcm = append(make([]byte, 4800), pcm...) // 150 ms pre-roll
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for silence := 0; silence < 70; {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if len(pcm) > 0 {
			n := min(800, len(pcm))
			if !send(agent.AudioChunk{PCM: pcm[:n]}) {
				return
			}
			pcm = pcm[n:]
			continue
		}
		if silence == 0 {
			end()
			if manual {
				send(agent.AudioChunk{End: true})
				return
			}
		}
		if !send(agent.AudioChunk{PCM: make([]byte, 800)}) {
			return
		}
		silence++
	}
}
