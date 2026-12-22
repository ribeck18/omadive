//go:build linux

package waylandbench

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"strings"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/grounding"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

// inboxSession scripts the provider boundary only. For speech it sends no
// actions at all. The only information the executor sees is text and pixels.
type inboxSession struct {
	events   chan stream.Event
	started  chan struct{}
	progress chan string
	result   chan string
}

func (s *inboxSession) Events() <-chan stream.Event { return s.events }
func (s *inboxSession) StartTurn(context.Context) error {
	close(s.started)
	return nil
}
func (s *inboxSession) EndTurn(context.Context) error {
	s.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "ptt", Turn: 1}
	return nil
}
func (s *inboxSession) FinalizeSpeech(_ context.Context, _, progress string) error {
	s.progress <- progress
	return nil
}

// Never suggest a speech action. For the verification pass only, check
// for the fixture's blue button just below the text in the supplied crop.
// This answer is deliberately stale in the Obscured case.
func (*inboxSession) Preview(_ context.Context, req stream.PreviewRequest) (json.RawMessage, error) {
	if req.Tool.Name == "prepare" {
		return json.RawMessage(`{"op":"wait","target":""}`), nil
	}
	if req.Tool.Name != "verify" || !strings.Contains(req.Text, "Compose") {
		return nil, fmt.Errorf("unexpected verification: %s", req.Text)
	}
	img, err := jpeg.Decode(bytes.NewReader(req.JPEG))
	if err != nil {
		return nil, err
	}
	center := img.Bounds().Max.Div(2)
	if blue(img, center.X+8, center.Y+18) {
		return json.RawMessage(`{"match":true}`), nil
	}
	return json.RawMessage(`{"match":false}`), nil
}

func blue(img image.Image, x, y int) bool {
	r, g, b, _ := img.At(x, y).RGBA()
	// RGBA returns 16-bit channels. Allow JPEG noise around #c2e7ff.
	return g > r+20*257 && b > g+10*257
}

// Chromium can acknowledge the page load before the compositor presents
// its first nonblank frame. Never pass the location to the agent.
func inboxPainted(shot *screen.Shot) bool {
	if shot == nil {
		return false
	}
	img, err := jpeg.Decode(bytes.NewReader(shot.JPEG))
	if err != nil {
		return false
	}
	for y := 0; y < shot.Height; y += 8 {
		for x := 0; x < shot.Width; x += 8 {
			if blue(img, x, y) {
				return true
			}
		}
	}
	return false
}

func (s *inboxSession) SendText(context.Context, string) error {
	s.events <- stream.Event{Kind: stream.EventToolCall, ID: "typed", Name: "click", Args: []byte(`{"label":"Compose"}`)}
	return nil
}
func (*inboxSession) SendFrame(context.Context, []byte) error { return nil }
func (*inboxSession) SendAudio(context.Context, []byte) error { return nil }
func (s *inboxSession) SendToolResult(_ context.Context, _, _, result string, _ bool) error {
	s.result <- result
	return nil
}
func (*inboxSession) UpdateContext(context.Context, string) error { return nil }
func (*inboxSession) Close() error                                { return nil }

func TestWaylandInbox(t *testing.T) {
	benchmarkDuration(t)
	for _, mode := range []string{"HeldPTT", "TypedLabel", "Ambiguous", "Obscured"} {
		t.Run(mode, func(t *testing.T) { runInbox(t, mode) })
	}
}

func inboxEvent[T any](t *testing.T, ctx context.Context, ch <-chan T, name string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %s", name)
		panic("unreachable")
	}
}

func runInbox(t *testing.T, mode string) {
	speech := mode == "HeldPTT"
	monitor := hypr.Monitor{Name: "HEADLESS-1", Width: 5120, Height: 2880, Scale: 2, Focused: true}
	pointer, browser, id := desktopPage(t, monitor, "testdata/inbox.html", "")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	open := func() error {
		_, err := browser.Eval(ctx, id, fmt.Sprintf("showInbox(%t)", mode == "Ambiguous"))
		return err
	}

	// Intercept xdg-open. No external URL, real browser profile, device, or
	// DevTools handle is accessible to the agent on this private display.
	opened := make(chan struct{})
	hands := &agent.Hands{
		FastMode: true, Pointer: pointer, Keys: pointer,
		Start: func(name string, args ...string) error {
			select {
			case <-opened:
				t.Error("tried to open Gmail twice")
				return fmt.Errorf("duplicate launch")
			default:
			}
			if !speech || name != "xdg-open" || len(args) != 1 || strings.TrimSuffix(args[0], "/") != "https://mail.google.com" {
				err := fmt.Errorf("unexpected launch %s %v", name, args)
				t.Error(err)
				return err
			}
			if err := open(); err != nil {
				return err
			}
			close(opened)
			return nil
		},
	}
	if !speech {
		if err := open(); err != nil {
			t.Fatal(err)
		}
	}
	s := &inboxSession{
		events: make(chan stream.Event, 8), started: make(chan struct{}),
		progress: make(chan string, 1), result: make(chan string, 1),
	}
	audio, text := make(chan agent.AudioChunk, 1), make(chan string, 1)
	capture := nativeCapture(t, monitor)
	defer capture.Close()
	if err := capture.Start(ctx); err != nil {
		t.Fatal(err)
	}
	obscured := false
	session := agent.StreamSession{
		Session: s, Screen: capture, Hands: hands, Audio: audio, Text: text, GroundClicks: true,
		CaptureLabel: func(ctx context.Context, mon hypr.Monitor) (*screen.Shot, error) {
			shot, err := screen.Capture(ctx, mon, screen.Options{MaxWidth: 2560, MaxHeight: 1600, Quality: 94})
			// Replace the target after the OCR input has been captured.
			if err == nil && mode == "Obscured" && !obscured {
				_, err = browser.Eval(ctx, id, "obscureTarget()")
				obscured = err == nil
			}
			return shot, err
		},
		OnTiming: func(m agent.StreamTiming) {
			t.Logf("%s in %s, error %v", m.Name, m.Executed.Sub(m.Received), m.Err)
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := session.Run(ctx); ctx.Err() == nil {
			t.Errorf("session ended early: %v", err)
			cancel()
		}
	}()
	defer func() { cancel(); <-done }()
	painted := func() bool { return inboxPainted(capture.Latest()) }
	var start time.Time
	if speech {
		audio <- agent.AudioChunk{Start: true}
		inboxEvent(t, ctx, s.started, "PTT start")
		waitFor(t, "the initial desktop", func() bool { return capture.Latest() != nil })
		partial := func(text string) {
			s.events <- stream.Event{Kind: stream.EventLiveTranscript, Turn: 1, Text: text}
		}
		start = time.Now()
		partial("Open my")
		partial("Open my Gmail")
		partial("Open my Gmail, start")
		inboxEvent(t, ctx, opened, "Gmail launch while speaking")
		waitFor(t, "painted inbox", painted)
		t.Logf("first partial to visible inbox %s", time.Since(start))
		start = time.Now()
		partial("Open my Gmail, start composing")
		partial("Open my Gmail, start composing an email")
		partial("Open my Gmail, start composing an email to John Doe")
	} else {
		waitFor(t, "painted inbox", painted)
		start = time.Now()
		text <- "Click the Compose button"
		result := inboxEvent(t, ctx, s.result, "label tool result")
		if mode == "Ambiguous" || mode == "Obscured" {
			got, err := browser.Eval(ctx, id, "clicks")
			if !strings.HasPrefix(result, "ERROR") || got != "[]" || err != nil {
				t.Fatalf("unsafe target should fail without input, got %s, clicks %s (%v)", result, got, err)
			}
			if mode == "Ambiguous" && !strings.Contains(result, grounding.ErrAmbiguous.Error()) {
				t.Fatalf("expected ambiguity, got %s", result)
			}
			if mode == "Obscured" && (!obscured || !strings.Contains(result, "changed")) {
				t.Fatalf("expected changed target after verification, got %s", result)
			}
			return
		}
		if strings.HasPrefix(result, "ERROR") {
			t.Fatal(result)
		}
	}

	// Observe the browser before allowing an end-of-turn event. Even a
	// single miss or untrusted click fails the check.
	const check = `[clicks, document.querySelector('#draft').getClientRects().length > 0]`
	assertDraft := func() {
		t.Helper()
		got, err := browser.Eval(ctx, id, check)
		if err != nil || got != `[[["compose",true]],true]` {
			t.Fatalf("wanted exactly one trusted Compose click and visible draft, got %s (%v)", got, err)
		}
	}
	if _, err := browser.Eval(ctx, id, "firstClick"); err != nil {
		t.Fatalf("no click before end of turn: %v", err)
	}
	assertDraft()
	t.Logf("request to visible draft %s", time.Since(start))
	if speech {
		audio <- agent.AudioChunk{End: true}
		progress := inboxEvent(t, ctx, s.progress, "speech handoff")
		if !strings.Contains(progress, "mail.google.com") || !strings.Contains(strings.ToLower(progress), "compose") {
			t.Fatalf("early progress missing launch or draft %q", progress)
		}
		assertDraft()
	}
}
