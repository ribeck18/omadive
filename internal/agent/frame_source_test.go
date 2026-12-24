package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

// sourcedRig is a fast session that returns the source of a call's frame.
type sourcedRig struct {
	*fastRig
	mu      sync.Mutex
	sources []stream.FrameSource
	sending func(jpeg []byte, source stream.FrameSource) // runs before the send returns
}

func newSourcedRig() *sourcedRig {
	r := &sourcedRig{fastRig: newFastRig(true)}
	r.s.Session = r
	return r
}

func (r *sourcedRig) SendFrameFrom(ctx context.Context, jpeg []byte, source stream.FrameSource) error {
	r.mu.Lock()
	r.sources = append(r.sources, source)
	r.mu.Unlock()
	err := r.SendFrame(ctx, jpeg)
	if r.sending != nil {
		r.sending(jpeg, source)
	}
	return err
}

func (r *sourcedRig) source(i int) stream.FrameSource {
	r.mu.Lock()
	defer r.mu.Unlock()
	if i < 0 {
		i += len(r.sources)
	}
	return r.sources[i]
}

// Two displays side by side, DP-1 from x=0 and DP-2 from x=1920.
func displayShot(id int, jpeg []byte) *screen.Shot {
	return &screen.Shot{
		JPEG: jpeg, Width: 320, Height: 180,
		Monitor:   hypr.Monitor{ID: id, Name: fmt.Sprintf("DP-%d", id), Width: 1920, Height: 1080, Scale: 1, X: (id - 1) * 1920, Focused: true},
		StartedAt: time.Now(), TakenAt: time.Now(),
	}
}

func (r *fastRig) show(t *testing.T, shot *screen.Shot) {
	t.Helper()
	r.latest.Store(shot)
	r.frames <- shot
	r.expect(t, "frame "+string(shot.JPEG))
}

// touched lists everything that reached the desktop.
func (r *fastRig) touched(drawn []DrawSpec) string {
	var out []string
	if x, y, _ := r.ptr.CursorPos(); x != 0 || y != 0 {
		out = append(out, fmt.Sprintf("cursor %g,%g", x, y))
	}
	out = append(out, r.skeys.snapshot()...)
	for _, d := range drawn {
		out = append(out, fmt.Sprintf("draw %s %g,%g", d.Monitor, d.X, d.Y))
	}
	return strings.Join(out, "; ")
}

var placedCalls = []struct{ name, args, onSecond string }{
	{"click", `{"x":500,"y":500}`, "cursor 2880,540; click1"},
	{"move", `{"x":500,"y":500}`, "cursor 2880,540"},
	{"drag", `{"x1":500,"y1":500,"x2":750,"y2":750}`, "cursor 3360,810; press; release"},
	{"scroll", `{"x":500,"y":500,"dx":0,"dy":5}`, "cursor 2880,540; scroll 0,5"},
	{"draw", `{"shape":"box","x1":500,"y1":500,"x2":750,"y2":750}`, "draw DP-2 2880,540"},
}

type otherSource struct{}

func (otherSource) SameDisplay(stream.FrameSource) bool { return true }

func TestFastLoopCoordinatesNeedTheirOwnDisplay(t *testing.T) {
	same := []byte("same pixels")
	for _, tc := range []struct {
		name  string
		event func(r *sourcedRig, e *stream.Event)
		runs  bool
	}{
		{"current display", func(r *sourcedRig, e *stream.Event) { e.Source = r.source(1) }, true},
		{"earlier display", func(r *sourcedRig, e *stream.Event) { e.Source = r.source(0) }, false},
		{"no source", func(r *sourcedRig, e *stream.Event) {}, false},
		{"no image", func(r *sourcedRig, e *stream.Event) { e.Source, e.Frame = r.source(1), nil }, false},
		{"another image", func(r *sourcedRig, e *stream.Event) { e.Source, e.Frame = r.source(1), []byte("other pixels") }, false},
		{"foreign source", func(r *sourcedRig, e *stream.Event) { e.Source = otherSource{} }, false},
	} {
		for _, op := range placedCalls {
			t.Run(tc.name+"/"+op.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := newSourcedRig()
					var drawn []DrawSpec
					r.s.Hands.Draw = func(_ context.Context, d DrawSpec) error { drawn = append(drawn, d); return nil }
					r.latest.Store(displayShot(1, same))
					r.startRun(t, true)
					r.show(t, displayShot(2, same))

					e := fastCall("c", op.name, op.args, same, nil)
					tc.event(r, &e)
					r.events <- e
					out := streamRead(t, r.writes)
					synctest.Wait()
					got := r.touched(drawn)
					if failed := strings.HasPrefix(out, "c true ERROR:"); failed == tc.runs {
						t.Fatalf("result %q, desktop %q", out, got)
					}
					if tc.runs && got != op.onSecond || !tc.runs && got != "" {
						t.Fatalf("desktop got %q (result %q)", got, out)
					}
				})
			})
		}
	}
}

// Sessions that only return the image keep their rules: a late call for
// another display and an image seen on both are refused.
func TestFastLoopCoordinatesWithoutSourcesFailClosed(t *testing.T) {
	for _, tc := range []struct{ name, first, second, frame string }{
		{"late call", "one", "two", "one"},
		{"ambiguous image", "same", "same", "same"},
		{"unknown image", "one", "two", "three"},
		{"no image", "one", "two", ""},
	} {
		for _, op := range placedCalls {
			t.Run(tc.name+"/"+op.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := newFastRig(true)
					var drawn []DrawSpec
					r.s.Hands.Draw = func(_ context.Context, d DrawSpec) error { drawn = append(drawn, d); return nil }
					r.latest.Store(displayShot(1, []byte(tc.first)))
					r.startRun(t, true)
					r.show(t, displayShot(2, []byte(tc.second)))
					r.events <- fastCall("c", op.name, op.args, []byte(tc.frame), nil)
					r.expect(t, "c true ERROR")
					synctest.Wait()
					if got := r.touched(drawn); got != "" {
						t.Fatalf("desktop got %q", got)
					}
				})
			})
		}
	}
}

func TestFastLoopActionsWithoutCoordinatesNeedNoSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSourcedRig()
		var drawn []DrawSpec
		r.s.Hands.Draw = func(_ context.Context, d DrawSpec) error { drawn = append(drawn, d); return nil }
		r.latest.Store(displayShot(1, []byte("one")))
		r.startRun(t, true)
		r.show(t, displayShot(2, []byte("two")))
		old := fastCall("k", "key", `{"combo":"Tab"}`, []byte("one"), nil)
		old.Source = r.source(0) // decided on the display before
		r.events <- old
		r.events <- fastCall("d", "draw", `{"shape":"clear"}`, nil, nil)
		r.events <- fastCall("s", "scroll", `{"dx":0,"dy":5}`, nil, nil)
		r.expect(t, "k true ok", "d true cleared drawings", "s true ok")
		if got := r.skeys.snapshot(); !slices.Equal(got, []string{"combo Tab", "scroll 0,5"}) || len(drawn) != 1 || !drawn[0].Clear {
			t.Fatalf("keys %v, drawn %+v", got, drawn)
		}

		// Even an image shown on one display only can't replace a lost source.
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		r.events <- fastCall("m", "move", `{"x":500,"y":500}`, []byte("two"), nil)
		r.expect(t, "m true ERROR")
		if x, y, _ := r.ptr.CursorPos(); x != 0 || y != 0 {
			t.Fatalf("moved to %g,%g without a source", x, y)
		}
	})
}

// The display can change after the first check, while the desktop is looked up.
func TestFastLoopDisplayChangesBeforeInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSourcedRig()
		r.s.GroundClicks = true
		r.s.OwnAreas = func(hypr.Monitor) []image.Rectangle {
			r.latest.Store(displayShot(2, []byte("two")))
			return nil
		}
		one := displayShot(1, []byte("one"))
		r.latest.Store(one)
		r.startRun(t, true)
		e := fastCall("c", "drag", `{"x1":500,"y1":500,"x2":750,"y2":750}`, one.JPEG, nil)
		e.Source = r.source(0)
		r.events <- e
		r.expect(t, "c true ERROR")
		if got := r.touched(nil); got != "" {
			t.Fatalf("desktop got %q", got)
		}
	})
}

// The first answer to a frame can come in while its send is still returning.
func TestFastLoopCallOvertakesItsFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSourcedRig()
		r.s.GroundClicks = true // checks the display again before pressing
		one, two := encodeSolidJPEG(t, 320, 180, 90), encodeSolidJPEG(t, 320, 180, 180)
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) { return displayShot(2, two), nil }
		timings := make(chan StreamTiming, 1)
		r.s.OnTiming = func(tm StreamTiming) { timings <- tm }
		r.sending = func(jpeg []byte, source stream.FrameSource) {
			if string(jpeg) != string(two) {
				return
			}
			e := fastCall("c", "click", `{"x":500,"y":500}`, jpeg, nil)
			e.Source = source
			r.events <- e
			time.Sleep(time.Second) // the click runs meanwhile
			_ = r.write("sent")
		}
		r.latest.Store(displayShot(1, one))
		r.startRun(t, true)
		shot := displayShot(2, two)
		r.show(t, shot)
		r.expect(t, "c true click dispatched", "sent")
		if x, y, _ := r.ptr.CursorPos(); x != 2880 || y != 540 {
			t.Fatalf("clicked at %g,%g", x, y)
		}
		if tm := streamRead(t, timings); !tm.FrameStarted.Equal(shot.StartedAt) || tm.FrameSent.After(tm.Received) {
			t.Fatalf("timing %+v for a frame started at %v", tm, shot.StartedAt)
		}
	})
}

// A slow decision on an animated screen still belongs to the frame it was made
// from, long after that frame has left the recent ones.
func TestFastLoopSlowCallKeepsItsFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSourcedRig()
		timings := make(chan StreamTiming, 2)
		r.s.OnTiming = func(tm StreamTiming) { timings <- tm }
		first := displayShot(1, []byte("start"))
		r.latest.Store(first)
		time.Sleep(30 * time.Millisecond) // capture and encoding
		sent := time.Now()
		r.startRun(t, true)
		for i := range 2 * len(shownFrames{}.shots) {
			time.Sleep(100 * time.Millisecond)
			r.show(t, displayShot(1, fmt.Appendf(nil, "frame %d", i)))
		}
		e := fastCall("m", "move", `{"x":500,"y":500}`, first.JPEG, nil)
		e.Source = r.source(0)
		r.events <- e
		r.expect(t, "m true ok")
		tm := streamRead(t, timings)
		if !tm.FrameStarted.Equal(first.StartedAt) || !tm.FrameSent.Equal(sent) || tm.Received.Sub(tm.FrameSent) < 50*time.Second {
			t.Fatalf("capture %v, inference %v", tm.FrameSent.Sub(tm.FrameStarted), tm.Received.Sub(tm.FrameSent))
		}

		// The source of a resent, identical frame is told apart from the first.
		r.show(t, displayShot(1, first.JPEG))
		e.ID = "again"
		r.events <- e
		r.expect(t, "again true ok")
		if tm := streamRead(t, timings); !tm.FrameSent.Equal(sent) {
			t.Fatalf("credited to the frame sent at %v, want %v", tm.FrameSent, sent)
		}
	})
}

// With only the image to go by, timing follows the frame it matches.
func TestTimingUsesTheFrameACallWasDecidedFrom(t *testing.T) {
	for _, fast := range []bool{true, false} {
		t.Run(fmt.Sprint("fast ", fast), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newFastRig(fast)
				timings := make(chan StreamTiming, 2)
				r.s.OnTiming = func(tm StreamTiming) { timings <- tm }
				first := displayShot(1, []byte("one"))
				r.latest.Store(first)
				r.startRun(t, true)
				time.Sleep(time.Second)
				second := displayShot(1, []byte("two"))
				r.show(t, second)
				r.events <- fastCall("a", "yield", `{}`, first.JPEG, nil)
				r.events <- fastCall("b", "yield", `{}`, nil, nil) // unknown, so the last one sent
				for _, want := range []*screen.Shot{first, second} {
					if tm := streamRead(t, timings); !tm.FrameStarted.Equal(want.StartedAt) || !tm.FrameSent.Equal(want.StartedAt) {
						t.Fatalf("%s started %v sent %v, want %v", tm.ID, tm.FrameStarted, tm.FrameSent, want.StartedAt)
					}
				}
			})
		})
	}
}

// Speech looks carry the source, too, and another display is worth a look even
// if it shows the very same picture.
func TestFastLoopSpeechNoticesIdenticalDisplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFastLiveRig()
		same := []byte("same pixels")
		first := displayShot(1, same)
		r.latest.Store(first)
		r.startRun(t, false)
		r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "v"}
		r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "v", Text: "click Ready when it appears"}
		req := streamRead(t, r.requests)
		yield := func(id string, rev uint64) {
			r.events <- stream.Event{Kind: stream.EventToolCall, ID: id, Name: "yield", Args: json.RawMessage(`{}`), Live: rev, MoreInBatch: true}
			r.events <- stream.Event{Kind: stream.EventTurnEnd, Live: rev}
			r.expect(t, id+" true ok")
			synctest.Wait()
		}
		yield("y1", req.Revision)

		r.show(t, displayShot(1, same)) // a heartbeat
		synctest.Wait()
		if len(r.requests) != 0 {
			t.Fatal("looked again at the same display")
		}

		r.show(t, displayShot(2, same))
		next := streamRead(t, r.requests)
		if req.Source == nil || next.Source == nil || req.Source.SameDisplay(next.Source) {
			t.Fatalf("sources %v and %v don't tell the displays apart", req.Source, next.Source)
		}
		// This rig isn't a FrameSourceSender. A source it does return counts.
		e := stream.Event{Kind: stream.EventToolCall, ID: "c", Name: "move", Args: json.RawMessage(`{"x":500,"y":500}`), Live: next.Revision, Frame: same, Source: next.Source}
		r.events <- e
		r.expect(t, "c true ok")
		if x, y, _ := r.ptr.CursorPos(); x != 2880 || y != 540 {
			t.Fatalf("moved to %g,%g", x, y)
		}
	})
}

// fastOpenAI runs the desktop against the production session and a fake
// Responses server whose replies the test writes.
type fastOpenAI struct {
	*fastRig
	requests chan *fastSSEReq
	timings  chan StreamTiming
	done     chan struct{}
}

type fastSession interface {
	stream.Session
	stream.TextTurnSender
	stream.FrameSourceSender
	FastLoop() bool
	SetPaused(bool)
}

func newFastOpenAI(t *testing.T, wrap func(fastSession) stream.Session) *fastOpenAI {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	r := &fastOpenAI{
		fastRig: newFastRig(true), requests: make(chan *fastSSEReq, 16),
		timings: make(chan StreamTiming, 16), done: make(chan struct{}, 1),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		body, err := io.ReadAll(q.Body)
		if err != nil {
			return
		}
		req := &fastSSEReq{rawBody: string(body), reqCtx: q.Context(), frames: make(chan []byte), gone: make(chan struct{})}
		r.requests <- req
		req.serve(ctx, w)
	}))
	s, err := (stream.OpenAI{URL: srv.URL, ResponsesURL: srv.URL + "/v1/responses"}).Connect(ctx, stream.SessionConfig{
		APIKey: "test-key", SystemPrompt: "rules", ParseCommand: ParseFastCommand,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.s.Session = s
	if wrap != nil {
		r.s.Session = wrap(s.(fastSession))
	}
	r.s.OnTiming = func(tm StreamTiming) { r.timings <- tm }
	r.s.OnEvent = func(e Event) {
		if e.Kind == "done" {
			r.done <- struct{}{}
		}
	}
	t.Cleanup(func() { s.Close(); cancel(); srv.Close() })
	return r
}

func (r *fastOpenAI) start(t *testing.T, task string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	r.text <- task
	go func() { ended <- r.s.Run(ctx) }()
	t.Cleanup(func() { cancel(); streamRead(t, ended) })
}

func TestOpenAIFastLoopTellsIdenticalDisplaysApart(t *testing.T) {
	same := encodeSolidJPEG(t, 320, 180, 120)

	t.Run("after switching", func(t *testing.T) {
		r := newFastOpenAI(t, nil)
		var mu sync.Mutex
		focused := 1
		monitors := func() ([]hypr.Monitor, error) {
			mu.Lock()
			defer mu.Unlock()
			one, two := displayShot(1, nil).Monitor, displayShot(2, nil).Monitor
			one.Focused, two.Focused = focused == 1, focused == 2
			return []hypr.Monitor{one, two}, nil
		}
		r.s.Hands.Monitors = monitors
		r.s.Hands.FocusMonitor = func(context.Context, string) error {
			mu.Lock()
			defer mu.Unlock()
			focused = 2
			return nil
		}
		r.s.FreshFrame = func(context.Context) (*screen.Shot, error) {
			shot := displayShot(2, same)
			r.latest.Store(shot)
			return shot, nil
		}
		r.latest.Store(displayShot(1, same))
		r.start(t, "click the middle of the other screen")

		streamRead(t, r.requests).sendDeltas("monitor DP-2\n")
		if tm := streamRead(t, r.timings); tm.Err != nil {
			t.Fatal(tm.Err)
		}
		req := streamRead(t, r.requests)
		// The new display is a change in itself. Waiting for new pixels would
		// have ended in a recovery look at another effort.
		for _, wrong := range []string{"Screen unchanged", "configuration_update"} {
			if strings.Contains(req.rawBody, wrong) {
				t.Errorf("request contains %q", wrong)
			}
		}
		req.sendDeltas("click 500 500\ndone\n")
		if tm := streamRead(t, r.timings); tm.Err != nil {
			t.Fatal(tm.Err)
		}
		streamRead(t, r.done)
		if got := r.touched(nil); got != "cursor 2880,540; click1" {
			t.Fatalf("desktop got %q", got)
		}
	})

	t.Run("while deciding", func(t *testing.T) {
		r := newFastOpenAI(t, nil)
		first := displayShot(1, same)
		r.latest.Store(first)
		r.start(t, "drag it to the corner")
		slow := streamRead(t, r.requests)

		// The user turns to the other display before the answer is there.
		second := displayShot(2, same)
		r.latest.Store(second)
		r.frames <- second
		sibling := streamRead(t, r.requests)
		slow.sendDeltas("drag 500 500 750 750\n")
		tm := streamRead(t, r.timings)
		if tm.Err == nil || !tm.FrameStarted.Equal(first.StartedAt) {
			t.Fatalf("late drag: error %v, frame from %v, want the one from %v", tm.Err, tm.FrameStarted, first.StartedAt)
		}
		if got := r.touched(nil); got != "" {
			t.Fatalf("late drag reached the desktop: %q", got)
		}
		streamRead(t, sibling.cancelled())

		streamRead(t, r.requests).sendDeltas("drag 500 500 750 750\ndone\n")
		if tm := streamRead(t, r.timings); tm.Err != nil || !tm.FrameStarted.Equal(second.StartedAt) {
			t.Fatalf("retry: error %v, frame from %v, want the one from %v", tm.Err, tm.FrameStarted, second.StartedAt)
		}
		streamRead(t, r.done)
		if got := r.touched(nil); got != "cursor 3360,810; press; release" {
			t.Fatalf("desktop got %q", got)
		}
	})
}

// slowPauseSession is held by another caller until input has stopped.
type slowPauseSession struct {
	fastSession
	stopped <-chan struct{}
}

func (s slowPauseSession) SetPaused(on bool) {
	select {
	case <-s.stopped:
		time.Sleep(50 * time.Millisecond) // for the results to come through
	case <-time.After(2 * time.Second): // input was waiting for the session
	}
	s.fastSession.SetPaused(on)
}

// Moving the mouse cancels the running action at once. Its failed result must
// not get the session to look again before it hears of the pause.
func TestOpenAIFastLoopPauseStartsNoLook(t *testing.T) {
	typing, stopped, late := make(chan struct{}), make(chan struct{}), make(chan struct{})
	r := newFastOpenAI(t, func(s fastSession) stream.Session { return slowPauseSession{s, stopped} })
	pointer := make(chan struct{}, 1)
	r.s.PointerActivity = pointer
	paused := make(chan struct{})
	r.s.OnPause = func(on bool) {
		if on {
			close(paused)
		}
	}
	r.s.Hands.TypeText = func(ctx context.Context, _ string) error {
		close(typing)
		select {
		case <-ctx.Done():
			close(stopped)
		case <-time.After(time.Second):
			close(late)
		}
		return ctx.Err()
	}
	r.start(t, "type hello")
	streamRead(t, r.requests).sendDeltas("type hello\nkey Return\n")
	streamRead(t, typing)
	pointer <- struct{}{}
	select {
	case <-stopped:
	case <-late:
		t.Fatal("input went on while the session was busy")
	}
	streamRead(t, paused)
	for range 2 {
		if tm := streamRead(t, r.timings); tm.Err == nil {
			t.Errorf("%s ran on during the pause", tm.Name)
		}
	}
	select {
	case req := <-r.requests:
		t.Fatalf("looked again while pausing: %s", req.rawBody)
	case <-time.After(150 * time.Millisecond):
	}
	if got := r.skeys.snapshot(); len(got) != 0 {
		t.Fatalf("keys pressed during the pause: %v", got)
	}
}
