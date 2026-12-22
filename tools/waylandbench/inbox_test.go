//go:build linux

package waylandbench

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/grounding"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

// Snapshot what has reached the model at each inference request. A later
// tool output or frame cannot retroactively satisfy a continuation.
type liveInput struct {
	stream.LiveRequest
	frame    []byte
	lastCall string
}

type inboxSession struct {
	events    chan stream.Event
	started   chan struct{}
	pcm       chan struct{}
	finalized chan string
	live      chan liveInput
	frame     atomic.Pointer[[]byte]
	lastCall  atomic.Pointer[string]
	result    chan string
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
func (s *inboxSession) FinalizeSpeech(_ context.Context, id, _ string) error {
	s.finalized <- id
	return nil
}

func (s *inboxSession) RespondLive(ctx context.Context, req stream.LiveRequest) error {
	in := liveInput{LiveRequest: req}
	if last := s.lastCall.Load(); last != nil {
		in.lastCall = *last
	}
	if frame := s.frame.Load(); frame != nil {
		in.frame = *frame
	}
	select {
	case s.live <- in:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Check for the fixture's blue button below the text in the supplied crop.
// This answer is deliberately stale in the Obscured case.
func (*inboxSession) Preview(_ context.Context, req stream.PreviewRequest) (json.RawMessage, error) {
	if req.Tool.Name != "verify" || !(strings.Contains(req.Text, "Compose") || strings.Contains(req.Text, "Rename")) {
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
func buttonPainted(frame []byte) bool {
	img, err := jpeg.Decode(bytes.NewReader(frame))
	if err != nil {
		return false
	}
	for y := 0; y < img.Bounds().Dy(); y += 8 {
		for x := 0; x < img.Bounds().Dx(); x += 8 {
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
func (s *inboxSession) SendFrame(_ context.Context, jpeg []byte) error {
	s.frame.Store(&jpeg)
	return nil
}
func (s *inboxSession) SendAudio(ctx context.Context, _ []byte) error {
	select {
	case s.pcm <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (s *inboxSession) SendToolResult(ctx context.Context, id, _, result string, _ bool) error {
	s.lastCall.Store(&id)
	select {
	case s.result <- result:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (*inboxSession) UpdateContext(context.Context, string) error { return nil }
func (*inboxSession) Close() error                                { return nil }

func TestWaylandInbox(t *testing.T) {
	benchmarkDuration(t)
	for _, mode := range []string{"HeldPTT", "RenameNotebook", "TypedLabel", "Ambiguous", "Obscured"} {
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

// The script can only propose the next action when Omadive asks for it
// with the current transcript, focus, frame and previous tool result.
type liveScript struct {
	*inboxSession
	t             *testing.T
	ctx           context.Context
	words, lastID string
	revision      uint64
}

func (s *liveScript) say(more string) {
	s.words += more
	s.events <- stream.Event{Kind: stream.EventLiveTranscript, Turn: 1, Text: s.words}
}

func (s *liveScript) next() liveInput {
	s.t.Helper()
	in := inboxEvent(s.t, s.ctx, s.live, "live response request")
	if in.Revision <= s.revision || in.Turn != 1 || in.Text != s.words || in.lastCall != s.lastID ||
		len(in.frame) == 0 || !strings.Contains(in.Focus, "chromium") {
		s.t.Fatalf("unexpected live input %+v, last result %q (want %q, %q)", in.LiveRequest, in.lastCall, s.words, s.lastID)
	}
	s.revision = in.Revision
	return in
}

func (s *liveScript) call(name, args string) {
	s.t.Helper()
	s.lastID = fmt.Sprintf("live-%d", s.revision)
	s.events <- stream.Event{Kind: stream.EventToolCall, ID: s.lastID, Live: s.revision, Name: name, Args: []byte(args)}
	s.events <- stream.Event{Kind: stream.EventTurnEnd, Live: s.revision}
	if result := inboxEvent(s.t, s.ctx, s.result, name+" result"); strings.HasPrefix(result, "ERROR") {
		s.t.Fatal(result)
	}
}

func runInbox(t *testing.T, mode string) {
	notebook := mode == "RenameNotebook"
	speech := mode == "HeldPTT" || notebook
	path := "testdata/inbox.html"
	if notebook {
		path = "testdata/notebook.html"
	}
	monitor := hypr.Monitor{Name: "HEADLESS-1", Width: 5120, Height: 2880, Scale: 2, Focused: true}
	pointer, browser, id := desktopPage(t, monitor, path, "")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	fixture := &fixtureBrowser{virtualPointer: pointer, showInbox: func() error {
		_, err := browser.Eval(ctx, id, fmt.Sprintf("showInbox(%t)", mode == "Ambiguous"))
		return err
	}}
	hands := fixture.hands()
	if notebook {
		// Sway's headless seat has no keyboard. Keep an idle virtual keyboard
		// on it so Chromium binds wl_keyboard before the first text input.
		display := "WAYLAND_DISPLAY=" + os.Getenv("WAYLAND_DISPLAY")
		startPrivateProgram(t, os.Getenv("XDG_RUNTIME_DIR"), []string{display}, "wtype", "-s", "30000")
		hands.TypeText = input.TypeText
	}
	if !speech {
		if err := fixture.open(); err != nil {
			t.Fatal(err)
		}
	}
	s := &inboxSession{
		events: make(chan stream.Event, 8), started: make(chan struct{}), pcm: make(chan struct{}),
		finalized: make(chan string, 1), result: make(chan string, 1), live: make(chan liveInput, 1),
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
		FocusedWindow: hands.FocusedWindow,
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
			if m.Early != speech {
				t.Errorf("unexpected live flag for %s: %t", m.Name, m.Early)
			}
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
	waitFor(t, "initial provider frame", func() bool {
		frame := s.frame.Load()
		return frame != nil && (mode == "HeldPTT" || buttonPainted(*frame))
	})
	release := func() {
		t.Helper()
		audio <- agent.AudioChunk{End: true}
		if got := inboxEvent(t, ctx, s.finalized, "speech handoff"); got != "ptt" {
			t.Errorf("handoff for unexpected speech ID %q", got)
		}
	}
	var start time.Time
	if speech {
		audio <- agent.AudioChunk{Start: true}
		inboxEvent(t, ctx, s.started, "PTT start")
		model := liveScript{inboxSession: s, t: t, ctx: ctx}
		start = time.Now()
		if notebook {
			model.say("I'd like this notebook to be called Citrine")
			model.next()
			model.call("click", `{"label":"Rename"}`)
			if in := model.next(); buttonPainted(in.frame) {
				t.Fatal("model was asked to continue before the title editor was visible")
			}
			model.call("type", `{"text":"Citrine"}`)
			check := func() bool {
				got, err := browser.Eval(ctx, id, `[clicks, trustedInput > 0, editor === document.activeElement, editor.value]`)
				return err == nil && got == `[[["rename",true]],true,true,"Citrine"]`
			}
			waitFor(t, "trusted Rename click and title typed in focused editor", check)
			t.Logf("request to completed title while PTT held %s", time.Since(start))
			model.next()
			model.call("done", `{}`)
			release()
			if !check() {
				t.Fatal("unexpected input during speech handoff")
			}
			return
		}
		model.say("Open a new browser window")
		model.next()
		// Input and transcript continue while the first response is in flight.
		audio <- agent.AudioChunk{PCM: make([]byte, 800)}
		inboxEvent(t, ctx, s.pcm, "concurrent microphone packet")
		model.say(" and go to my Gmail")
		model.call("browser", `{"op":"new_window"}`)
		if !fixture.newWindow.Load() || fixture.opened.Load() {
			t.Fatal("expected only a new blank browser window")
		}
		model.next()
		model.say(" and start composing an email")
		model.call("browser", `{"op":"navigate","url":"https://mail.google.com/"}`)
		if in := model.next(); !fixture.opened.Load() || !buttonPainted(in.frame) || !strings.Contains(in.Focus, "Inbox") {
			t.Fatal("model did not receive painted inbox before next inference")
		}
		t.Logf("first partial to visible inbox %s", time.Since(start))
		start = time.Now()
		model.call("click", `{"label":"Compose"}`)
		model.next()
		model.call("done", `{}`)
	} else {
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

	// Observe the browser before allowing a speech-end event. Even a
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
		release()
		assertDraft()
	}
}
