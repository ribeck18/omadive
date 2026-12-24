//go:build linux

package waylandbench

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

type waitSession struct{ *inboxSession }

func (waitSession) SendText(context.Context, string) error { return nil }

// Waits must follow a real page through the production capture and text
// recognition: no early end while it loads, and little delay once it is ready.
func TestWaylandWait(t *testing.T) {
	benchmarkDuration(t)
	monitor := hypr.Monitor{Name: "HEADLESS-1", Width: 5120, Height: 2880, Scale: 2, Focused: true}
	pointer, browser, id := desktopPage(t, monitor, "testdata/loading.html", "")
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	fixture := &fixtureBrowser{virtualPointer: pointer, showInbox: func() error { return nil }}
	if err := fixture.open(); err != nil {
		t.Fatal(err)
	}
	hands := fixture.hands()
	s := waitSession{&inboxSession{events: make(chan stream.Event, 8), result: make(chan string, 1)}}
	capture := nativeCapture(t, monitor)
	defer capture.Close()
	if err := capture.Start(ctx); err != nil {
		t.Fatal(err)
	}
	text := make(chan string, 1)
	text <- "load the report"
	timings := make(chan agent.StreamTiming, 1)
	session := agent.StreamSession{
		Session: s, Screen: capture, Hands: hands, Text: text, GroundClicks: true,
		FocusedWindow: hands.FocusedWindow, FrameInterval: 200 * time.Millisecond,
		CaptureLabel: func(ctx context.Context, mon hypr.Monitor) (*screen.Shot, error) {
			return screen.Snapshot(ctx, mon, screen.Options{MaxWidth: 2560, MaxHeight: 1600})
		},
		OnTiming: func(m agent.StreamTiming) { timings <- m },
	}
	done := make(chan struct{})
	go func() { defer close(done); session.Run(ctx) }()
	defer func() { cancel(); <-done }()
	waitFor(t, "initial provider frame", func() bool {
		frame := s.frame.Load()
		return frame != nil && buttonPainted(*frame)
	})
	time.Sleep(500 * time.Millisecond) // let the typed request take over
	eval := func(js string) string {
		out, err := browser.Eval(ctx, id, js)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	calls := 0
	do := func(name, args string) (*agent.WaitTiming, time.Time) {
		t.Helper()
		calls++
		s.events <- stream.Event{Kind: stream.EventToolCall, ID: fmt.Sprint(calls), Name: name, Args: []byte(args), Frame: *s.frame.Load()}
		m := inboxEvent(t, ctx, timings, name)
		result := inboxEvent(t, ctx, s.result, "result")
		t.Logf("%s %s: %s", name, args, result)
		if m.Err != nil || m.Wait == nil {
			t.Fatal(m.Err, m.Wait)
		}
		return m.Wait, m.Executed
	}

	for _, c := range []struct {
		wait, ended string
		most        time.Duration // after the page is ready
	}{
		{`"then_wait":"settled"`, "settled", 900 * time.Millisecond},
		{`"then_wait":"text","wait_text":"240 results"`, "found", 1800 * time.Millisecond},
	} {
		w, at := do("click", `{"label":"Load report","x":50,"y":40,"max_seconds":5,`+c.wait+`}`)
		ms, err := strconv.ParseInt(eval("readyAt"), 10, 64)
		if err != nil || ms == 0 {
			t.Fatal("ended before the page was ready", w, err)
		}
		late := at.Sub(time.UnixMilli(ms))
		t.Logf("%s: waited %s, %s after the page was ready", c.wait, w.Took, late)
		if w.Ended != c.ended || late < -50*time.Millisecond || late > c.most {
			t.Errorf("%+v", w)
		}
	}
	if w, _ := do("click", `{"label":"Load report","x":50,"y":40,"max_seconds":5,"then_wait":"change"}`); w.Ended != "changed" || w.Took > time.Second {
		t.Errorf("%+v", w)
	}
	time.Sleep(2 * time.Second)

	// A blinking text cursor is not a change.
	eval("document.getElementById('caret').focus(); true")
	time.Sleep(700 * time.Millisecond)
	if w, _ := do("wait", `{"mode":"change","max_seconds":3}`); w.Ended != "unchanged" {
		t.Errorf("%+v", w)
	}
	// Something that keeps moving, such as a video, uses the whole time.
	eval("document.activeElement.blur(); page.animate([{translate: '0'}, {translate: '900px'}], {duration: 1700, iterations: Infinity}); true")
	if w, _ := do("shell", `{"command":"sleep 2"}`); w.Ended != "moving" || w.Max != 2*time.Second {
		t.Errorf("%+v", w)
	}
}
