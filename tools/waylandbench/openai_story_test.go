//go:build linux

package waylandbench

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

// editKeys allows a few editing keys, sent to the private display only.
type editKeys struct{ *virtualPointer }

func (editKeys) Combo(combo string) error {
	parts := strings.Split(strings.ToLower(combo), "+")
	name, ok := map[string]string{"a": "a", "z": "z", "home": "Home", "end": "End", "up": "Up", "down": "Down", "left": "Left",
		"right": "Right", "backspace": "BackSpace", "delete": "Delete", "return": "Return", "enter": "Return", "tab": "Tab",
		"pageup": "Prior", "pagedown": "Next"}[parts[len(parts)-1]]
	if !ok {
		return errors.New("unavailable here: " + combo)
	}
	var args []string
	for _, mod := range parts[:len(parts)-1] {
		if mod != "ctrl" && mod != "shift" {
			return errors.New("unavailable here: " + combo)
		}
		args = append(args, "-M", mod)
	}
	return exec.Command("wtype", append(args, "-k", name)...).Run()
}

// TestOpenAIStory is billable and opt-in, like TestOpenAIInbox. The recording
// asks for a new document, pauses, describes a 500-word story, pauses again
// and adds to it. The document must open before the story has been described,
// and the story must keep growing while the user is still talking.
func TestOpenAIStory(t *testing.T) {
	if os.Getenv("OMADIVE_OPENAI_STORY") != "1" {
		t.Skip("set OMADIVE_OPENAI_STORY=1 for a billable test")
	}
	pcm, err := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error",
		"-i", "testdata/story.opus", "-t", "30", "-ac", "1", "-ar", "16000", "-f", "s16le", "-").Output()
	if err != nil || len(pcm) == 0 {
		t.Fatalf("decoding synthetic audio with ffmpeg: %v", err)
	}
	cfg, err := config.Load()
	if err != nil || cfg.Provider != "openai" || cfg.ResolveProviderKey() == "" {
		t.Fatal("this test requires OpenAI as the configured provider")
	}
	mon := hypr.Monitor{Name: "HEADLESS-1", Width: 2560, Height: 1440, Scale: 1, Focused: true}
	ptr, browser, id := desktopPage(t, mon, "testdata/story.html", "")
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	var mu sync.Mutex
	start := time.Now()
	var speaking bool
	var item, decisions, chars, duringSpeech, cancelledActing int
	var opened, firstText, lastText time.Duration
	var ends []time.Duration // of each speech item
	elapsed := func() time.Duration { return time.Since(start).Round(time.Millisecond) }

	keys := editKeys{ptr}
	hands := &agent.Hands{
		FastMode: true, Pointer: ptr, Keys: keys,
		Start: func(string, ...string) error { return errors.New("the documents page is already open") },
		Run: func(context.Context, string, ...string) (string, error) {
			return "", errors.New("commands unavailable on private display")
		},
		TypeText: func(ctx context.Context, text string) error {
			if err := input.TypeText(ctx, text); err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			if chars == 0 {
				firstText = elapsed()
				t.Log(firstText, "first text typed")
			}
			lastText = elapsed()
			chars += len([]rune(text))
			if speaking {
				duringSpeech += len([]rune(text))
			}
			return nil
		},
	}
	hands.FocusedWindow = func() (*hypr.Window, error) {
		return &hypr.Window{Class: "chromium", Title: "Documents", Address: "fixture", Size: [2]int{int(ptr.width), int(ptr.height)}}, nil
	}
	capture := nativeCaptureFPS(t, mon, 30)
	if err := capture.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer capture.Close()
	prompt := stream.FastPrompt("SUPER+E — Editor", "theme list — List installed themes", "")
	session, err := (stream.OpenAI{}).Connect(ctx, stream.SessionConfig{
		APIKey: cfg.ResolveProviderKey(), Model: cfg.OpenAIModel, LiveTranscription: true, OpenAIFastMode: cfg.OpenAIFastMode,
		SystemPrompt: prompt,
		ParseCommand: agent.ParseFastCommand,
		LocalCommand: func(text string) (stream.Event, bool) { return agent.LocalFastCommand(text, nil) },
		OnHeard:      func(h stream.Heard) { t.Logf("%s heard continues=%t %q", elapsed(), h.Continues, h.Text) },
		OnDecision: func(m stream.DecisionTiming) {
			mu.Lock()
			defer mu.Unlock()
			decisions++
			t.Logf("%s decision revision=%d %s %q elapsed=%s first=%s %s calls=%v words=%q", elapsed(), m.Revision, m.Outcome, m.Reason,
				m.Elapsed.Round(time.Millisecond), m.First.Round(time.Millisecond), m.Transport, m.Calls, m.Words)
			if m.Outcome == "cancelled" && len(m.Calls) > 0 && ctx.Err() == nil {
				cancelledActing++
			}
			if decisions > 25 {
				cancel() // bound the cost
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	audio := make(chan agent.AudioChunk, 400)
	loop := agent.StreamSession{
		Session: session, Screen: capture, Hands: hands, Audio: audio, GroundClicks: true, MaxSteps: 12,
		FocusedWindow: hands.FocusedWindow, FrameInterval: time.Second / 30,
		CapturePoint: func(ctx context.Context, mon hypr.Monitor) (*screen.Shot, error) {
			return screen.SnapshotJPEG(ctx, mon, screen.Options{})
		},
		CaptureLabel: func(ctx context.Context, mon hypr.Monitor) (*screen.Shot, error) {
			return screen.Capture(ctx, mon, screen.Options{MaxWidth: 2560, MaxHeight: 1600, Quality: 94})
		},
		Allow: func(a agent.Action) bool {
			switch a.Op {
			case "click":
				return a.Button == input.Left && (a.Count == 0 || a.Count == 1)
			case "type", "key":
				return true
			}
			return false
		},
		OnTiming: func(m agent.StreamTiming) {
			t.Log(elapsed(), "tool", m.Name, m.Arguments, "early", m.Early, "during speech", m.DuringSpeech, "exec", m.Executed.Sub(m.Received).Round(time.Millisecond), "error", m.Err)
			mu.Lock()
			defer mu.Unlock()
			if (strings.HasPrefix(m.Name, "click") || m.Operation == "click") && m.Err == nil && opened == 0 {
				opened = elapsed()
			}
		},
		OnStream: func(e stream.Event) {
			mu.Lock()
			defer mu.Unlock()
			switch e.Kind {
			case stream.EventSpeechStart:
				speaking = true
				item++
				t.Log(elapsed(), "speech started, continues", e.Continues)
			case stream.EventSpeechEnd:
				speaking = false
				ends = append(ends, elapsed())
				t.Log(elapsed(), "speech ended")
			case stream.EventError:
				t.Error(e.Err)
			}
		},
		OnEvent: func(e agent.Event) {
			mu.Lock()
			defer mu.Unlock()
			if e.Kind == "reply" {
				t.Log(elapsed(), "reply", e.Text)
			}
			// The pauses can end up between two requests. Only stop once
			// everything has been said and done.
			if e.Kind == "done" {
				t.Log(elapsed(), "request done")
				if len(ends) >= 3 && !speaking {
					cancel()
				}
			}
		},
	}
	fed := make(chan struct{})
	start = time.Now()
	go func() {
		defer close(fed)
		// A real microphone goes on after the last word.
		playSpeech(ctx, audio, append(pcm, make([]byte, 32000*60)...), func() {})
	}()
	err = loop.Run(ctx)
	timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
	cancel()
	<-fed

	raw, evalErr := browser.Eval(context.Background(), id, "editor.value")
	var story string
	if json.Unmarshal([]byte(raw), &story) != nil {
		story = raw
	}
	mu.Lock()
	defer mu.Unlock()
	words := len(strings.Fields(story))
	t.Logf("RESULT document %s, first text %s, last text %s, speech ends %v, %d words, %d of %d characters typed during speech, %d decisions",
		opened, firstText, lastText, ends, words, duringSpeech, chars, decisions)
	t.Logf("story: %s", story)
	if evalErr != nil || timedOut || !errors.Is(err, context.Canceled) {
		t.Fatalf("incomplete, timed out=%t, session error %v, page error %v", timedOut, err, evalErr)
	}
	if len(ends) < 2 || opened == 0 || opened > ends[1] {
		t.Error("the document opened only after the story had been described")
	}
	if words < 350 {
		t.Errorf("only %d words", words)
	}
	if duringSpeech == 0 {
		t.Error("nothing was typed while the user was talking")
	}
	if cancelledActing != 0 {
		t.Errorf("%d decisions were cancelled after they had started to act", cancelledActing)
	}
}
