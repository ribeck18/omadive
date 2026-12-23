//go:build linux

package waylandbench

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"os"
	"os/exec"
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
	pcm       chan struct{}
	finalized chan string
	live      chan liveInput
	frame     atomic.Pointer[[]byte]
	lastCall  atomic.Pointer[string]
	result    chan string
}

func (s *inboxSession) Events() <-chan stream.Event { return s.events }
func (s *inboxSession) FinalizeSpeech(_ context.Context, id, _, _ string) error {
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
	for _, mode := range []string{"ContinuousSpeech", "TabRecovery", "RenameNotebook", "InterleavedNotebook", "TypedLabel", "Ambiguous", "Obscured"} {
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
	s.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "speech", Text: s.words}
}

func (s *liveScript) next() liveInput {
	s.t.Helper()
	in := inboxEvent(s.t, s.ctx, s.live, "live response request")
	if in.Revision <= s.revision || in.ID != "speech" || in.Text != s.words || in.lastCall != s.lastID ||
		len(in.frame) == 0 || !strings.Contains(in.Focus, "chromium") {
		s.t.Fatalf("unexpected live input %q rev %d %q, focus %q, frame %d bytes, last result %q (want %q, %q)",
			in.ID, in.Revision, in.Text, in.Focus, len(in.frame), in.lastCall, s.words, s.lastID)
	}
	s.revision = in.Revision
	return in
}

func (s *liveScript) propose(name, args string) {
	s.lastID = fmt.Sprintf("live-%d", s.revision)
	s.events <- stream.Event{Kind: stream.EventToolCall, ID: s.lastID, Live: s.revision, Name: name, Args: []byte(args)}
	s.events <- stream.Event{Kind: stream.EventTurnEnd, Live: s.revision}
}

func (s *liveScript) try(name, args string) string {
	s.t.Helper()
	s.propose(name, args)
	return inboxEvent(s.t, s.ctx, s.result, name+" result")
}

func (s *liveScript) call(name, args string) {
	s.t.Helper()
	if result := s.try(name, args); strings.HasPrefix(result, "ERROR") {
		s.t.Fatal(result)
	}
}

// Send the shortcut to the isolated Sway seat. Omadive has no DevTools
// handle and must observe the change on the private monitor.
type tabKeyboard struct {
	agent.Keyboard
	ctx context.Context
}

func (k tabKeyboard) Combo(key string) error {
	if key != "ctrl+tab" {
		return fmt.Errorf("unexpected recovery key %q", key)
	}
	return exec.CommandContext(k.ctx, "wtype", "-M", "ctrl", "-k", "Tab", "-m", "ctrl").Run()
}

// Keep the real pointer action in flight after writing it to the private
// compositor. Chromium can paint the editor, but the executor cannot yet
// report success or accept dependent input.
type pendingClick struct {
	agent.Keyboard
	ctx              context.Context
	written, release chan struct{}
}

func (k pendingClick) Click(button input.Button, count int) error {
	if err := k.Keyboard.Click(button, count); err != nil {
		return err
	}
	close(k.written)
	select {
	case <-k.release:
		return nil
	case <-k.ctx.Done():
		return k.ctx.Err()
	}
}

// Only the overlap case opts in to advisory updates. The original notebook
// case still requires the post-action decision without further speech.
type notebookPlanner struct {
	*inboxSession
	updates chan stream.LiveRequest
}

func (p notebookPlanner) UpdateLive(ctx context.Context, update stream.LiveRequest) {
	select {
	case p.updates <- update:
	case <-ctx.Done():
	}
}

func (s *liveScript) planRename(k pendingClick, updates <-chan stream.LiveRequest, audio chan<- agent.AudioChunk) string {
	s.t.Helper()
	const prefix = "Rename this notebook to "
	s.say(strings.TrimSpace(prefix))
	first := s.next()
	s.propose("click", `{"label":"Rename"}`)
	inboxEvent(s.t, s.ctx, k.written, "Rename input")
	audio <- agent.AudioChunk{PCM: make([]byte, 800)}
	inboxEvent(s.t, s.ctx, s.pcm, "microphone during Rename")
	s.say(" Citrine")
	for {
		u := inboxEvent(s.t, s.ctx, updates, "new words and painted editor during Rename")
		if u.Text != s.words || len(u.JPEG) == 0 || buttonPainted(u.JPEG) {
			continue
		}
		if u.ID != first.ID || u.Revision != first.Revision || u.Superseded || !strings.Contains(u.Focus, "chromium") ||
			s.lastCall.Load() != nil || len(s.live) != 0 {
			s.t.Fatal("advisory update lost its revision or overtook the click")
		}
		args := fmt.Sprintf(`{"text":%q}`, strings.TrimPrefix(u.Text, prefix))
		close(k.release)
		if result := inboxEvent(s.t, s.ctx, s.result, "Rename result"); strings.HasPrefix(result, "ERROR") {
			s.t.Fatal(result)
		}
		return args
	}
}

func runInbox(t *testing.T, mode string) {
	overlap := mode == "InterleavedNotebook"
	notebook := mode == "RenameNotebook" || overlap
	recoverTab := mode == "TabRecovery"
	speech := mode == "ContinuousSpeech" || notebook || recoverTab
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
	if speech {
		// Sway's headless seat has no keyboard. Keep an idle virtual keyboard
		// on it so Chromium binds wl_keyboard before the first text input.
		display := "WAYLAND_DISPLAY=" + os.Getenv("WAYLAND_DISPLAY")
		startPrivateProgram(t, os.Getenv("XDG_RUNTIME_DIR"), []string{display}, "wtype", "-s", "30000")
	}
	if notebook {
		hands.TypeText = input.TypeText
	}
	if mode == "ContinuousSpeech" {
		// The draft in this private page focuses the recipient just as a
		// native editor would. Address-bar input remains simulated.
		if _, err := browser.Eval(ctx, id, `
			window.trustedRecipient = false;
			const recipient = document.querySelector('#draft input');
			document.getElementById('compose').addEventListener('click', () => {
				queueMicrotask(() => requestAnimationFrame(() => recipient.focus()));
			});
			recipient.addEventListener('input', e => { if (e.isTrusted) trustedRecipient = true });
			true`); err != nil {
			t.Fatal(err)
		}
		hands.TypeText = func(ctx context.Context, text string) error {
			if fixture.opened.Load() && text == "John" {
				return input.TypeText(ctx, text)
			}
			return fixture.typeURL(ctx, text)
		}
	}
	if !speech || recoverTab {
		if err := fixture.open(); err != nil {
			t.Fatal(err)
		}
	}
	if recoverTab {
		blank, err := browser.NewTab(ctx, "about:blank")
		if err != nil {
			t.Fatal(err)
		}
		if err := browser.Activate(ctx, blank.ID); err != nil {
			t.Fatal(err)
		}
		blankVisible := func() bool {
			visible, err := browser.Eval(ctx, blank.ID, "document.visibilityState === 'visible'")
			return err == nil && visible == "true"
		}
		waitFor(t, "competing tab", blankVisible)
		hands.Keys = tabKeyboard{hands.Keys, ctx}
		hands.FocusedWindow = func() (*hypr.Window, error) {
			w, err := fixture.focus()
			if blankVisible() {
				w.Title = "about:blank"
			}
			return w, err
		}
	}
	s := &inboxSession{
		events: make(chan stream.Event, 8), pcm: make(chan struct{}),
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
				original := capture.Latest()
				_, err = browser.Eval(ctx, id, "obscureTarget()")
				obscured = err == nil
				// Exercise a new frame arriving during lookup even if local
				// OCR would otherwise finish before the 5 FPS sampler.
				for obscured && capture.Latest() == original {
					select {
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-time.After(10 * time.Millisecond):
					}
				}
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
	var click pendingClick
	var updates chan stream.LiveRequest
	if overlap {
		click = pendingClick{hands.Keys, ctx, make(chan struct{}), make(chan struct{})}
		hands.Keys = click
		updates = make(chan stream.LiveRequest, 8)
		session.Session = notebookPlanner{s, updates}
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
		return frame != nil && (mode == "ContinuousSpeech" || buttonPainted(*frame) != recoverTab)
	})
	endSpeech := func() {
		t.Helper()
		s.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "speech"}
		if got := inboxEvent(t, ctx, s.finalized, "speech handoff"); got != "speech" {
			t.Errorf("handoff for unexpected speech ID %q", got)
		}
	}
	var start time.Time
	if speech {
		s.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "speech"}
		model := liveScript{inboxSession: s, t: t, ctx: ctx}
		start = time.Now()
		if notebook {
			args := `{"text":"Citrine"}`
			if overlap {
				args = model.planRename(click, updates, audio)
			} else {
				model.say("I'd like this notebook to be called Citrine")
				model.next()
				model.call("click", `{"label":"Rename"}`)
			}
			if in := model.next(); buttonPainted(in.frame) {
				t.Fatal("model was asked to continue before the title editor was visible")
			}
			model.call("type", args)
			check := func() bool {
				got, err := browser.Eval(ctx, id, `[clicks, trustedInput > 0, editor === document.activeElement, editor.value]`)
				return err == nil && got == `[[["rename",true]],true,true,"Citrine"]`
			}
			waitFor(t, "trusted Rename click and title typed in focused editor", check)
			t.Logf("request to completed title during speech %s", time.Since(start))
			model.next()
			model.call("done", `{}`)
			endSpeech()
			if !check() {
				t.Fatal("unexpected input during speech handoff")
			}
			return
		}
		if recoverTab {
			model.say("Start composing an email in my open inbox")
			model.next()
			if result := model.try("click", `{"label":"Compose"}`); !strings.Contains(result, "ERROR") || !strings.Contains(result, "switch") {
				t.Fatalf("expected a recoverable miss, got %q", result)
			}
			model.next()
			// A failed label lookup used to be followed by an unchecked
			// coordinate guess. Reject it without moving or pressing.
			x, y, _ := pointer.CursorPos()
			if result := model.try("click", `{"x":350,"y":620}`); !strings.HasPrefix(result, "ERROR") {
				t.Fatalf("accepted an unverified point: %s", result)
			}
			if nx, ny, _ := pointer.CursorPos(); nx != x || ny != y {
				t.Fatalf("moved cursor on rejected click: %v,%v to %v,%v", x, y, nx, ny)
			}
			model.next()
			model.call("key", `{"combo":"ctrl+tab"}`)
		} else {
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
		}
		if in := model.next(); !fixture.opened.Load() || !buttonPainted(in.frame) || !strings.Contains(in.Focus, "Inbox") {
			t.Fatal("model did not receive painted inbox before next inference")
		}
		t.Logf("first partial to visible inbox %s", time.Since(start))
		start = time.Now()
		model.call("click", `{"label":"Compose"}`)
		model.next()
		model.call("done", `{}`)
		if mode == "ContinuousSpeech" {
			model.say(" to John")
			model.next()
			model.say(" with the subject")
			model.call("type", `{"text":"John"}`)
			waitFor(t, "recipient input during speech", func() bool {
				got, err := browser.Eval(ctx, id, `[trustedRecipient,document.activeElement.placeholder,document.activeElement.value]`)
				return err == nil && got == `[true,"To","John"]`
			})
			t.Logf("Compose request to focused recipient and trusted text entry during speech %s", time.Since(start))
			model.next()
			model.call("done", `{}`)
		}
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
	if recoverTab {
		if tabs, err := browser.Tabs(ctx); err != nil || len(tabs) != 2 {
			t.Fatalf("expected two tabs after recovery, got %d: %v", len(tabs), err)
		}
	}
	t.Logf("request to visible draft %s", time.Since(start))
	if speech {
		endSpeech()
		assertDraft()
	}
}
