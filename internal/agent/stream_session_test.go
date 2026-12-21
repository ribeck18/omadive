package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

// A local socket and screen with controllable writes, no real device I/O.
type streamRig struct {
	s           StreamSession
	events      chan stream.Event
	writes      chan string
	frames      chan *screen.Shot
	latest      atomic.Pointer[screen.Shot]
	kicks       atomic.Int32
	text        chan string
	audio       chan AudioChunk
	updates     chan string
	keys        fakeKeys
	ptr         fakePointer
	blockResult chan struct{}
}

func newStreamRig() *streamRig {
	r := &streamRig{
		events: make(chan stream.Event, 128), writes: make(chan string, 128),
		frames: make(chan *screen.Shot, 1), text: make(chan string, 1),
		audio: make(chan AudioChunk, 4), updates: make(chan string, 1),
	}
	r.latest.Store(&screen.Shot{
		JPEG: []byte("A"), Width: 1280, Height: 720,
		Monitor:   hypr.Monitor{X: -2560, Y: 100, Width: 5120, Height: 2880, Scale: 2},
		StartedAt: time.Now(), TakenAt: time.Now(),
	})
	r.s = StreamSession{
		Session: r, Screen: r, Hands: &Hands{FastMode: true, Pointer: &r.ptr, Keys: &r.keys},
		Text: r.text, Audio: r.audio, Updates: r.updates,
	}
	return r
}

func (r *streamRig) Start(context.Context) error                 { return nil }
func (r *streamRig) Close() error                                { return nil }
func (r *streamRig) Latest() *screen.Shot                        { return r.latest.Load() }
func (r *streamRig) Frames() <-chan *screen.Shot                 { return r.frames }
func (r *streamRig) Kick()                                       { r.kicks.Add(1) }
func (r *streamRig) Events() <-chan stream.Event                 { return r.events }
func (r *streamRig) write(w string) error                        { r.writes <- w; return nil }
func (r *streamRig) StartTurn(context.Context) error             { return r.write("start") }
func (r *streamRig) EndTurn(context.Context) error               { return r.write("end") }
func (r *streamRig) SendAudio(_ context.Context, b []byte) error { return r.write("pcm " + string(b)) }
func (r *streamRig) SendText(_ context.Context, s string) error  { return r.write("text " + s) }
func (r *streamRig) SendFrame(_ context.Context, b []byte) error {
	return r.write("frame " + string(b))
}
func (r *streamRig) UpdateContext(_ context.Context, s string) error { return r.write("prompt " + s) }
func (r *streamRig) SendToolResult(ctx context.Context, id, name, out string, silent bool) error {
	if r.blockResult != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.blockResult:
		}
	}
	return r.write(fmt.Sprintf("%s %t %s", id, silent, out))
}

type explicitRig struct{ *streamRig }

func (r explicitRig) Continue(context.Context) error { return r.write("continue") }

func streamRead[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(2 * time.Second):
		t.Fatal("session stalled")
	}
	panic("unreachable")
}
func (r *streamRig) expect(t *testing.T, want ...string) {
	t.Helper()
	for _, w := range want {
		if got := streamRead(t, r.writes); got != w && !(strings.HasSuffix(w, "ERROR") && strings.HasPrefix(got, w+":")) {
			t.Fatalf("received %q, want %q", got, w)
		}
	}
}
func (r *streamRig) run(t *testing.T, typed bool) (context.CancelCauseFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(t.Context())
	done := make(chan error, 1)
	if typed {
		r.text <- "go"
	}
	go func() { done <- r.s.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(nil); streamRead(t, done) })
	r.expect(t, "frame A")
	if typed {
		r.expect(t, "text go")
	}
	return cancel, done
}

func call(id, name, args string) stream.Event {
	return stream.Event{Kind: stream.EventToolCall, ID: id, Name: name, Args: json.RawMessage(args)}
}

const clickArgs = `{"x":250,"y":750}`

func TestStreamSessionFastClicks(t *testing.T) {
	r := newStreamRig()
	timings := make(chan StreamTiming, 1)
	r.s.OnTiming = func(tm StreamTiming) { timings <- tm }
	r.frames <- r.Latest() // already in the screen ring at startup
	cancel, done := r.run(t, true)
	var elapsed []time.Duration
	for i := range 31 {
		id := fmt.Sprint(i)
		r.events <- call(id, "click", clickArgs)
		r.expect(t, id+" true ok")
		tm := streamRead(t, timings)
		if tm.ID != id || tm.Err != nil || tm.FrameStarted.IsZero() || tm.FrameSent.Before(tm.FrameStarted) || tm.Received.Before(tm.FrameSent) {
			t.Fatalf("invalid timing %+v", tm)
		}
		elapsed = append(elapsed, tm.Executed.Sub(tm.Received))
	}
	cancel(nil)
	if err := streamRead(t, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if x, y, _ := r.ptr.CursorPos(); x != -1920 || y != 1180 || len(r.keys.log) != len(elapsed) || int(r.kicks.Load()) != len(elapsed) {
		t.Fatalf("cursor %g,%g clicks %v kicks %d", x, y, r.keys.log, r.kicks.Load())
	}
	// Use the median so one scheduler pause doesn't fail the suite.
	slices.Sort(elapsed)
	median := elapsed[len(elapsed)/2]
	t.Logf("received tool to fake desktop click: median %v", median)
	if median >= 5*time.Millisecond {
		t.Fatalf("fast click dispatch took %v", median)
	}
}

func TestStreamSessionPumpsDuringBlockedAction(t *testing.T) {
	r := newStreamRig()
	entered := make(chan struct{})
	r.s.Hands.TypeText = func(ctx context.Context, _ string) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	r.run(t, true)
	r.events <- call("slow", "type", `{"text":"hi"}`)
	streamRead(t, entered)
	r.events <- call("queued", "click", clickArgs)
	r.audio <- AudioChunk{PCM: []byte("sound")}
	r.expect(t, "pcm sound")
	r.updates <- "new binds"
	r.expect(t, "prompt new binds")
	next := *r.Latest()
	next.JPEG = []byte("B")
	r.latest.Store(&next)
	r.frames <- &next
	r.expect(t, "frame B")
	r.events <- stream.Event{Kind: stream.EventToolCancel, IDs: []string{"slow", "queued"}}
	r.events <- call("new", "key", `{"combo":"super+space"}`)
	r.expect(t, "new true ok")
	if !slices.Equal(r.keys.log, []string{"combo super+space"}) {
		t.Fatal(r.keys.log)
	}
}

func TestStreamSessionResultWriteDoesNotDelayNextAction(t *testing.T) {
	r := newStreamRig()
	r.blockResult = make(chan struct{})
	executed := make(chan string, 3)
	ended := make(chan struct{})
	r.s.OnTiming = func(tm StreamTiming) { executed <- tm.ID }
	r.s.OnEvent = func(e Event) {
		if e.Kind == "done" {
			close(ended)
		}
	}
	r.run(t, true)
	r.events <- call("a", "click", clickArgs)
	r.events <- call("b", "key", `{"combo":"super+space"}`)
	r.events <- call("c", "done", `{}`)
	for _, id := range []string{"a", "b", "c"} {
		if got := streamRead(t, executed); got != id {
			t.Fatal(got)
		}
	}
	select {
	case <-ended:
		t.Fatal("ended before acknowledgment")
	default:
	}
	close(r.blockResult)
	r.expect(t, "a true ok", "b true ok", "c true ok")
	streamRead(t, ended)
}

func TestStreamSessionTakeback(t *testing.T) {
	r := newStreamRig()
	p := &slowPointer{started: make(chan struct{}), release: make(chan struct{})}
	r.s.Hands.Pointer = p
	cancel, done := r.run(t, true)
	r.events <- call("click", "click", clickArgs)
	streamRead(t, p.started)
	r.events <- call("queued", "key", `{"combo":"Return"}`)
	cancel(ErrUserMoved)
	close(p.release)
	if err := streamRead(t, done); !errors.Is(err, ErrUserMoved) || len(r.keys.log) != 0 {
		t.Fatalf("takeback: %v, events: %v", err, r.keys.log)
	}
}

func TestStreamSessionStopInterruptsCurrentAction(t *testing.T) {
	r := newStreamRig()
	entered := make(chan struct{})
	r.s.Hands.TypeText = func(ctx context.Context, _ string) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	_, done := r.run(t, true)
	r.events <- call("slow", "type", `{"text":"hi"}`)
	streamRead(t, entered)
	r.events <- stream.Event{Kind: stream.EventTranscript, Text: "Can"}
	r.events <- stream.Event{Kind: stream.EventTranscript, Text: "cel!"}
	if err := streamRead(t, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestStreamSessionExplicitContinuation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newStreamRig()
		r.s.Session = explicitRig{r}
		r.run(t, true)
		time.Sleep(time.Millisecond)
		first := call("a", "click", clickArgs)
		first.MoreInBatch = true
		r.events <- first
		r.events <- call("b", "key", `{}`)
		r.expect(t, "a true ok", "b true ERROR")
		// A queued pre-action frame must not trigger continuation.
		stale := *r.Latest()
		stale.JPEG = []byte("old")
		r.frames <- &stale
		r.expect(t, "frame old")
		// A damage-driven copy started before the input but presents after.
		time.Sleep(time.Millisecond)
		next := stale
		next.JPEG = []byte("new")
		next.TakenAt = time.Now()
		r.frames <- &next
		when := time.Now()
		r.expect(t, "frame new", "continue")
		if time.Since(when) > 0 {
			t.Fatal("missed damage-driven frame, waited for fallback")
		}
		r.events <- call("c", "click", clickArgs)
		r.expect(t, "c true ok")
		r.expect(t, "continue")
		if time.Since(when) < 400*time.Millisecond {
			t.Fatal("continued on static screen too early")
		}
		r.events <- call("d", "done", `{}`)
		r.expect(t, "d true ok")
		synctest.Wait()
		if len(r.writes) > 0 {
			t.Fatal("continued after done")
		}
	})
}

func TestStreamSessionRejectsDependentActionsAfterFailure(t *testing.T) {
	r := newStreamRig()
	r.run(t, true)
	bad := call("bad", "click", `{"x":10,"y":1001}`)
	bad.MoreInBatch = true
	r.events <- bad
	r.events <- call("danger", "key", `{"combo":"Return"}`)
	r.events <- call("correct", "click", clickArgs)
	r.expect(t, "bad true ERROR", "danger false ERROR", "correct true ok")
	if !slices.Equal(r.keys.log, []string{"click1"}) {
		t.Fatal(r.keys.log)
	}
}

func TestStreamSessionAuthorization(t *testing.T) {
	r := newStreamRig()
	r.run(t, false)
	key := func(id string) { r.events <- call(id, "key", `{"combo":"Return"}`) }
	key("unsolicited")
	r.expect(t, "unsolicited true ERROR")
	r.audio <- AudioChunk{Start: true, PCM: []byte("voice")}
	r.expect(t, "start", "pcm voice")
	key("held")
	r.expect(t, "held true ERROR")
	r.audio <- AudioChunk{End: true}
	r.expect(t, "end")
	key("allowed")
	r.expect(t, "allowed true ok")

	// Gemini can interrupt work during a new, still incomplete utterance.
	r.events <- stream.Event{Kind: stream.EventSpeechStart}
	r.events <- stream.Event{Kind: stream.EventToolCancel}
	r.events <- stream.Event{Kind: stream.EventTranscript, Text: "press"}
	key("early")
	r.events <- call("premature", "done", `{"say":"OK"}`)
	r.expect(t, "early true ERROR", "premature true ERROR")
	r.events <- stream.Event{Kind: stream.EventSpeechEnd}
	key("after")
	r.expect(t, "after true ok")
	// Realtime can deliver the complete transcription after the response.
	r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "speech"}
	r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "speech"}
	key("vad")
	r.events <- call("end", "done", `{}`)
	r.expect(t, "vad true ok", "end true ok")
	r.events <- stream.Event{Kind: stream.EventTranscript, ID: "speech", Final: true, Text: "press Return"}
	key("late")
	r.expect(t, "late true ERROR")
	if len(r.keys.log) != 3 {
		t.Fatal(r.keys.log)
	}
}

func TestStreamSessionResumeDoesNotReplayOrResetBudget(t *testing.T) {
	r := newStreamRig()
	r.s.MaxSteps = 1
	_, done := r.run(t, true)
	r.events <- call("a", "click", clickArgs)
	r.expect(t, "a true ok")
	r.events <- stream.Event{Kind: stream.EventGoAway}
	if err := streamRead(t, done); !errors.Is(err, io.EOF) || !r.s.ResumeActive {
		t.Fatal(err)
	}
	r.run(t, false)
	r.events <- call("a", "click", clickArgs)
	r.events <- call("b", "click", clickArgs)
	r.expect(t, "b true ERROR: stopped after 1 actions")
	if len(r.keys.log) != 1 {
		t.Fatal(r.keys.log)
	}
}

func TestStreamSessionCancelBeforeUICleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newStreamRig()
		r.s.Hands.TypeText = func(ctx context.Context, _ string) error {
			sleepCtx(ctx, time.Millisecond)
			return ctx.Err()
		}
		r.s.OnStream = func(e stream.Event) {
			if e.Kind == stream.EventToolCancel {
				time.Sleep(time.Second)
			}
		}
		r.run(t, true)
		r.events <- call("typing", "type", `{"text":"unsent"}`)
		r.events <- call("submit", "key", `{"combo":"Return"}`)
		synctest.Wait()
		r.events <- stream.Event{Kind: stream.EventToolCancel}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if len(r.keys.log) > 0 || len(r.writes) > 0 {
			t.Fatal("work continued during UI cleanup")
		}
	})
}

func TestStreamSessionLateReplyEndsPendingContinuation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newStreamRig()
		r.s.Session = explicitRig{r}
		ended := make(chan struct{})
		r.s.OnEvent = func(e Event) {
			if e.Kind == "done" {
				close(ended)
			}
		}
		r.run(t, true)
		r.events <- call("a", "click", clickArgs)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		r.expect(t, "a true ok")
		synctest.Wait()
		r.events <- stream.Event{Kind: stream.EventReply, Text: "Finished"}
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		streamRead(t, ended)
		time.Sleep(time.Second)
		r.events <- call("late", "key", `{"combo":"ctrl+w"}`)
		r.expect(t, "late true ERROR")
		if !slices.Equal(r.keys.log, []string{"click1"}) {
			t.Fatal(r.keys.log)
		}
	})
}

func TestStreamSessionPartialSpeechCannotResume(t *testing.T) {
	r := newStreamRig()
	_, done := r.run(t, false)
	r.events <- stream.Event{Kind: stream.EventSpeechStart}
	r.events <- stream.Event{Kind: stream.EventTranscript, Text: "send the"}
	r.events <- stream.Event{Kind: stream.EventGoAway}
	if err := streamRead(t, done); !errors.Is(err, io.EOF) || r.s.ResumeActive {
		t.Fatalf("resume=%t, err=%v", r.s.ResumeActive, err)
	}
	r.run(t, false)
	r.events <- stream.Event{Kind: stream.EventTranscript, Text: " message"}
	r.events <- call("late", "key", `{"combo":"Return"}`)
	r.expect(t, "late true ERROR")
	if len(r.keys.log) > 0 {
		t.Fatal(r.keys.log)
	}
}

func TestStreamSessionMonitorChangeAndAllowlist(t *testing.T) {
	r := newStreamRig()
	r.s.Allow = func(a Action) bool { return a.Op == "click" }
	r.run(t, true)
	switched := *r.Latest()
	switched.Monitor.X = 0
	r.latest.Store(&switched) // new output ready locally, not sent yet
	r.events <- call("stale", "click", clickArgs)
	r.events <- call("key", "key", `{"combo":"Return"}`)
	r.expect(t, "stale false ERROR", "key true ERROR")
	if len(r.keys.log) > 0 {
		t.Fatal(r.keys.log)
	}
}

type failedAudioRig struct {
	*streamRig
	err error
}

func (r failedAudioRig) SendAudio(context.Context, []byte) error { return r.err }

func TestStreamSessionTransportFailureInterruptsAction(t *testing.T) {
	r := newStreamRig()
	want := errors.New("lost connection")
	r.s.Session = failedAudioRig{r, want}
	entered := make(chan struct{})
	r.s.Hands.TypeText = func(ctx context.Context, _ string) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	_, done := r.run(t, true)
	r.events <- call("typing", "type", `{"text":"unsent"}`)
	streamRead(t, entered)
	r.audio <- AudioChunk{PCM: []byte("audio")}
	if got := streamRead(t, done); !errors.Is(got, want) {
		t.Fatal(got)
	}
}
