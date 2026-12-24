//go:build linux

package waylandbench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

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
	var chars, duringSpeech, typed, replayed int
	var decisions storyDecisions
	var heard strings.Builder // the recording's transcript, never the story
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
		OnHeard: func(h stream.Heard) {
			mu.Lock()
			defer mu.Unlock()
			heard.WriteString(h.Text + "\n")
			t.Logf("%s heard continues=%t %q", elapsed(), h.Continues, h.Text)
		},
		OnDecision: func(m stream.DecisionTiming) {
			mu.Lock()
			defer mu.Unlock()
			overBudget := decisions.add(m, ctx.Err() == nil)
			if usageOnly(m) {
				t.Log(elapsed(), usageLine(m))
				return
			}
			t.Logf("%s decision revision=%d %s %q elapsed=%s first=%s %s calls=%v words=%q", elapsed(), m.Revision, m.Outcome, m.Reason,
				m.Elapsed.Round(time.Millisecond), m.First.Round(time.Millisecond), m.Transport, m.Calls, m.Words)
			if overBudget {
				cancel() // bound the cost
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer joinStreamSession(t, session)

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
			if m.Operation == "type" && m.Err == nil {
				if m.Replayed {
					replayed++
				} else {
					typed++
				}
			}
		},
		OnStream: func(e stream.Event) {
			mu.Lock()
			defer mu.Unlock()
			switch e.Kind {
			case stream.EventSpeechStart:
				speaking = true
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
				t.Log(elapsed(), "reply of", len([]rune(e.Text)), "characters") // may quote the story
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
	if evalErr == nil {
		evalErr = json.Unmarshal([]byte(raw), &story)
	}
	mu.Lock()
	defer mu.Unlock()
	words := len(strings.Fields(story))
	t.Logf("RESULT document %s, first text %s, last text %s, speech ends %v, %d words, %d of %d characters typed during speech, %d decisions",
		opened, firstText, lastText, ends, words, duringSpeech, chars, decisions.total)
	t.Logf("USAGE %s", decisions.usage)
	if evalErr == nil {
		// Report these even if the trial timed out. That alone doesn't explain
		// why a detail is missing.
		report, spoken := inspectStory(story), inspectStory(heard.String())
		t.Logf("DETAILS %s (heard mara=%t robot=%t lighthouse=%t)", report.details(), spoken.mara > 0, spoken.robot > 0, spoken.lighthouse > 0)
		t.Logf("REPEATS %s, typed %d times, %d replays skipped, %d characters typed for %d in the document",
			report.repeats(), typed, replayed, chars, len([]rune(story)))
		for _, problem := range append(report.missing(), report.repeated()...) {
			t.Error(problem)
		}
	}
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
	if decisions.cancelledActing != 0 {
		t.Errorf("%d decisions were cancelled after they had started to act", decisions.cancelledActing)
	}
}

// storyDecisions bounds what a trial may cost. Usage-only rows are billing for
// a response that was already counted, or never could act.
type storyDecisions struct {
	total, cancelledActing int
	usage                  billedUsage
}

func (d *storyDecisions) add(m stream.DecisionTiming, running bool) (overBudget bool) {
	d.usage.add(m)
	if usageOnly(m) {
		return false
	}
	d.total++
	if m.Outcome == "cancelled" && len(m.Calls) > 0 && running {
		d.cancelledActing++
	}
	return d.total > 25
}

// storyReport checks a document against what the recording asks for: a story
// about a lighthouse keeper named Mara who finds a broken robot on the beach,
// with a friendly robot and a happy ending. It never holds or quotes the text.
type storyReport struct {
	mara, robot, lighthouse int // mentions
	// Loose word cues. A story can do without them, so they are only logged.
	broken, beach, friendly, happyEnd bool
	repeatedWords                     int // in runs of at least storyRun words that occurred before
	restarts                          int // times the opening line came up again
}

const (
	storyRun        = 12 // longer than a turn of phrase
	storyMaxRepeats = 25 // about two sentences, more than a refrain
)

func storyWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func inspectStory(text string) (r storyReport) {
	words := storyWords(text)
	count := func(words []string, any ...string) (n int) {
		for _, w := range words {
			if slices.Contains(any, w) {
				n++
			}
		}
		return n
	}
	r.mara, r.robot, r.lighthouse = count(words, "mara"), count(words, "robot", "robots"), count(words, "lighthouse", "lighthouses")
	r.broken = count(words, "broken", "damaged", "cracked", "dented", "rusted", "rusty", "repair", "repaired", "fix", "fixed") > 0
	r.beach = count(words, "beach", "shore", "sand", "tide") > 0
	r.friendly = count(words, "friendly", "friend", "friends", "friendship", "kind", "kindly", "kindness", "gentle", "gently") > 0
	r.happyEnd = count(words[len(words)*3/4:], "happy", "happily", "happiness", "joy", "smile", "smiled", "smiling", "laugh", "laughed", "together", "friend", "friends") > 0

	seen, end := make(map[string]bool), 0
	for i := 0; i+storyRun <= len(words); i++ {
		run := strings.Join(words[i:i+storyRun], " ")
		if seen[run] {
			r.repeatedWords += i + storyRun - max(i, end)
			end = i + storyRun
		}
		seen[run] = true
	}
	// A second version can differ in every sentence but still starts over.
	var opening string
	for line := range strings.Lines(text) {
		switch line = strings.Join(storyWords(line), " "); {
		case line == "":
		case opening == "":
			opening = line
		case line == opening:
			r.restarts++
		}
	}
	return r
}

func (r storyReport) details() string {
	return fmt.Sprintf("mara=%t robot=%t lighthouse=%t, mentions %d/%d/%d, cues broken=%t beach=%t friendly=%t happy_ending=%t",
		r.mara > 0, r.robot > 0, r.lighthouse > 0, r.mara, r.robot, r.lighthouse, r.broken, r.beach, r.friendly, r.happyEnd)
}

func (r storyReport) repeats() string {
	return fmt.Sprintf("repeated_words=%d restarts=%d", r.repeatedWords, r.restarts)
}

func (r storyReport) missing() (out []string) {
	for _, d := range []struct {
		name string
		n    int
	}{{"Mara", r.mara}, {"a robot", r.robot}, {"a lighthouse", r.lighthouse}} {
		if d.n == 0 {
			out = append(out, "the story ignores a spoken detail: "+d.name)
		}
	}
	return out
}

func (r storyReport) repeated() (out []string) {
	if r.repeatedWords >= storyMaxRepeats {
		out = append(out, fmt.Sprintf("repeated append: %d words were written more than once", r.repeatedWords))
	}
	if r.restarts > 0 {
		out = append(out, fmt.Sprintf("repeated append: the story started over %d times", r.restarts))
	}
	return out
}

func TestStoryDecisions(t *testing.T) {
	var d storyDecisions
	n := 7
	for range 40 {
		for _, outcome := range []string{"prefill", "drained"} {
			// Even with calls, a billing row is not a decision that was cut off.
			if d.add(stream.DecisionTiming{Outcome: outcome, Transport: "websocket", Calls: []string{"type"}, InputTokens: &n}, true) {
				t.Fatal("usage rows used up the decision budget")
			}
		}
	}
	if d.total != 0 || d.cancelledActing != 0 || d.usage != (billedUsage{prefills: 40, drained: 40, input: 560}) {
		t.Fatalf("after usage rows: %+v", d)
	}
	for i := range 26 {
		if over := d.add(stream.DecisionTiming{Outcome: "cancelled", Calls: []string{"type"}}, i == 0); over != (i == 25) {
			t.Fatalf("over budget = %t after %d decisions", over, i+1)
		}
	}
	if d.total != 26 || d.cancelledActing != 1 {
		t.Fatalf("after decisions: %+v", d)
	}
}

func TestInspectStory(t *testing.T) {
	var body strings.Builder
	for i := range 60 {
		fmt.Fprintf(&body, "word%d ", i)
	}
	filler := body.String()
	good := "The Title\n\nMARA’s lighthouse. " + filler + "A Robot-like thing lay broken on the sand. Her friend smiled.\n"
	for _, tc := range []struct {
		name, text        string
		missing, repeated int
		words, restarts   int
	}{
		{name: "good", text: good},
		{name: "empty", missing: 3},
		{name: "no robot", text: "Tamara and Mara kept the lighthouse. " + filler, missing: 1},
		{name: "refrain", text: good + "word1 word2 word3 word4 word5 word6 word7 word8 word9 word10 word11 word12 word13", words: 13},
		{name: "same text again", text: good + filler, repeated: 1, words: 60},
		{name: "another version", text: good + "\nthe title.\n\nMara woke up somewhere else entirely.", repeated: 1, restarts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := inspectStory(tc.text)
			if len(r.missing()) != tc.missing || len(r.repeated()) != tc.repeated || r.repeatedWords != tc.words || r.restarts != tc.restarts {
				t.Errorf("%s, %s, missing %q, repeated %q", r.details(), r.repeats(), r.missing(), r.repeated())
			}
		})
	}
	if r := inspectStory(good); r.mara != 1 || r.robot != 1 || r.lighthouse != 1 || !r.broken || !r.beach || !r.friendly || !r.happyEnd {
		t.Errorf("details = %s", r.details())
	}
}
