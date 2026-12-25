package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

// A typed request can watch the screen for as long as it takes, but a session
// that stops answering must still give the desktop back.

type movingCapture struct {
	*testCapture
	frames chan *screen.Shot
}

func (c *movingCapture) Frames() <-chan *screen.Shot { return c.frames }

type watchRig struct {
	t      *testing.T
	d      *Daemon
	p      *fastMockProvider
	frames chan *screen.Shot
	moved  chan struct{}
	s      *fastMockSession
}

var yielded = stream.DecisionTiming{Outcome: "completed", Dropped: "yield", Calls: []string{"yield"}, Elapsed: 500 * time.Millisecond, Transport: "websocket", Effort: "none"}

func newWatchRig(t *testing.T) *watchRig {
	t.Helper()
	cfg := config.Default()
	cfg.Provider = "openai"
	d, p, _, still := setupFastDirect(t, cfg)
	r := &watchRig{t: t, d: d, p: p, frames: make(chan *screen.Shot, 1), moved: make(chan struct{}, 1)}
	d.direct.newScreen = func(cancel context.CancelCauseFunc) screen.Stream {
		still.stopped = cancel
		return &movingCapture{still, r.frames}
	}
	d.watchFastPointers = func(context.Context) (<-chan struct{}, int, int) { return r.moved, 1, 0 }
	return r
}

func watching(t *testing.T, f func(*watchRig)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		r := newWatchRig(t)
		r.ask()
		f(r)
	})
}

func (r *watchRig) ask() {
	r.t.Helper()
	if rep := r.d.handle(ipc.Request{Cmd: "ask", Text: "Click Resume whenever it appears"}); !rep.OK {
		r.t.Fatal(rep.Error)
	}
	synctest.Wait()
	if list := r.p.list(); len(list) > 0 {
		r.s = list[0]
	}
}

func (r *watchRig) show(pixels string) {
	r.frames <- &screen.Shot{JPEG: []byte(pixels), Width: 1280, Height: 800, StartedAt: time.Now(), TakenAt: time.Now()}
	synctest.Wait()
}

func (r *watchRig) call(name, id, args string) {
	r.s.events <- stream.Event{Kind: stream.EventToolCall, Name: name, ID: id, Args: []byte(args)}
	synctest.Wait()
}

func (r *watchRig) pass(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func (r *watchRig) running() bool {
	r.d.direct.mu.Lock()
	defer r.d.direct.mu.Unlock()
	return r.d.direct.current != nil
}

func (r *watchRig) alive(when string) {
	r.t.Helper()
	if !r.running() || !r.d.snapshot().StreamConnected {
		r.t.Fatalf("request dropped %s: %+v", when, r.d.snapshot())
	}
}

// givesUp checks that the request ends 30s from now, and not much earlier.
func (r *watchRig) givesUp(when string) {
	r.t.Helper()
	r.pass(28 * time.Second)
	r.alive("too early " + when)
	r.pass(4 * time.Second)
	r.ended(when)
}

func (r *watchRig) ended(when string) {
	r.t.Helper()
	if r.running() || r.d.snapshot().State != "idle" || !r.s.closed {
		r.t.Fatalf("request still holds the desktop %s: %+v", when, r.d.snapshot())
	}
}

func TestTypedWatchOnStillScreen(t *testing.T) {
	watching(t, func(r *watchRig) {
		r.pass(time.Second)
		r.s.cfg.OnDecision(yielded)
		r.pass(3 * time.Hour)
		r.alive("on a still screen")
		if n := len(r.p.list()); n != 1 || r.s.text != "Click Resume whenever it appears" {
			t.Fatalf("%d sessions, text %q", n, r.s.text)
		}

		// Then it appears.
		r.show("resume")
		r.pass(time.Second)
		r.s.cfg.OnDecision(stream.DecisionTiming{Outcome: "completed", Calls: []string{"launch", "done"}, Transport: "websocket"})
		r.call("done", "d1", "{}")
		r.ended("after done")
		if e := r.d.snapshot().Error; e != "" {
			t.Fatal(e)
		}
	})
}

func TestTypedWatchStops(t *testing.T) {
	for _, req := range []ipc.Request{{Cmd: "stop"}, {Cmd: "ask", Text: "stop"}} {
		t.Run(req.Cmd, func(t *testing.T) {
			watching(t, func(r *watchRig) {
				r.s.cfg.OnDecision(yielded)
				r.pass(10 * time.Minute)
				r.alive("before stop")
				if rep := r.d.handle(req); !rep.OK {
					t.Fatal(rep.Error)
				}
				synctest.Wait()
				r.ended("after stop")
				r.pass(time.Minute)
				if len(r.p.list()) != 1 {
					t.Fatal("watch came back after stop")
				}
			})
		})
	}
	t.Run("quit", func(t *testing.T) {
		watching(t, func(r *watchRig) {
			r.s.cfg.OnDecision(yielded)
			r.pass(10 * time.Minute)
			r.d.direct.shutdown() // waits for the run
			r.ended("after shutdown")
		})
	})
}

func TestTypedWatchOnChangingScreen(t *testing.T) {
	watching(t, func(r *watchRig) {
		for i := range 20 * 60 {
			r.show(fmt.Sprint("frame ", i))
			r.pass(time.Second)
			r.s.cfg.OnDecision(yielded)
		}
		r.alive("while it was answering")

		// The screen goes on, the answers don't. New frames and failures
		// must not pass for progress.
		failed := stream.DecisionTiming{Outcome: "failed", Reason: "Responses stopped sending", Transport: "http-fallback"}
		for i := range 28 {
			r.show(fmt.Sprint("more ", i))
			r.s.cfg.OnDecision(failed)
			r.pass(time.Second)
		}
		r.alive("too early")
		for i := range 4 {
			if r.running() {
				r.show(fmt.Sprint("last ", i))
				r.s.cfg.OnDecision(failed)
			}
			r.pass(time.Second)
		}
		r.ended("after the answers stopped")
	})
}

func TestTypedWatchNeedsAnswerToNewScreen(t *testing.T) {
	watching(t, func(r *watchRig) {
		r.s.cfg.OnDecision(yielded)
		r.pass(10 * time.Minute)
		r.show("something new")
		r.givesUp("without a decision on the new screen")
	})
	t.Run("alternating", func(t *testing.T) {
		watching(t, func(r *watchRig) {
			r.show("a")
			r.pass(time.Second)
			r.show("b")
			r.pass(time.Second)
			r.s.cfg.OnDecision(yielded)
			r.pass(10 * time.Minute)
			for i := 0; i < 40 && r.running(); i++ {
				r.show([]string{"a", "b"}[i%2]) // seen before, still new looks
				r.pass(time.Second)
			}
			r.ended("on screens it had seen before")
		})
	})
}

func TestTypedWatchIgnoresRepeatedAndRevertedFrames(t *testing.T) {
	watching(t, func(r *watchRig) {
		r.show("page")
		r.pass(time.Second)
		look := yielded
		look.Elapsed = 100 * time.Millisecond
		r.s.cfg.OnDecision(look)
		// The fast loop looks at most every 300ms. A flicker in between is
		// never looked at, so no decision will follow.
		r.show("flicker")
		r.pass(50 * time.Millisecond)
		r.show("page")
		for range 10 * 60 {
			r.pass(time.Second)
			r.show("page") // heartbeat
		}
		r.alive("without anything new to look at")
	})
}

// A frame that arrives while the model decides gets a look of its own. The
// answer to the older one must not settle it, in whatever order they come.
func TestTypedWatchOverlappingLooks(t *testing.T) {
	slow := yielded
	slow.Elapsed = 3 * time.Second
	watching(t, func(r *watchRig) {
		r.pass(time.Second)
		r.show("newer")
		r.pass(2 * time.Second)
		r.s.cfg.OnDecision(slow)
		r.givesUp("with the newer look unanswered")
	})
	watching(t, func(r *watchRig) {
		r.pass(time.Second)
		r.show("newer")
		r.pass(time.Second)
		look := yielded
		look.Elapsed = time.Second
		r.s.cfg.OnDecision(look)
		r.pass(time.Second)
		r.s.cfg.OnDecision(slow)
		r.pass(10 * time.Minute)
		r.alive("after both looks")
	})
}

func TestOtherReportsAreNoWatch(t *testing.T) {
	with := func(f func(*stream.DecisionTiming)) stream.DecisionTiming {
		m := yielded
		f(&m)
		return m
	}
	for name, m := range map[string]stream.DecisionTiming{
		"drained":   with(func(m *stream.DecisionTiming) { m.Outcome = "drained" }),
		"prefill":   with(func(m *stream.DecisionTiming) { m.Outcome = "prefill" }),
		"cancelled": with(func(m *stream.DecisionTiming) { m.Outcome, m.Reason = "cancelled", "another look won" }),
		"failed":    with(func(m *stream.DecisionTiming) { m.Outcome = "failed" }),
		"live":      with(func(m *stream.DecisionTiming) { m.Revision = 3 }),
		"preview":   with(func(m *stream.DecisionTiming) { m.Transport, m.Dropped, m.Calls = "preview", "", []string{"point"} }),
		"action":    with(func(m *stream.DecisionTiming) { m.Dropped, m.Calls = "", []string{"click"} }),
		"escalate":  with(func(m *stream.DecisionTiming) { m.Dropped, m.Calls = "", []string{"escalate"} }),
	} {
		t.Run(name, func(t *testing.T) {
			watching(t, func(r *watchRig) {
				r.s.cfg.OnDecision(m)
				r.givesUp("after a report that was no watch")
			})
			if name == "action" || name == "escalate" || name == "preview" {
				return // the watching look itself moved on
			}
			// Usage of a losing look doesn't answer for the new screen either.
			watching(t, func(r *watchRig) {
				r.s.cfg.OnDecision(yielded)
				r.pass(time.Minute)
				r.show("new")
				r.pass(20 * time.Second)
				r.s.cfg.OnDecision(m)
				r.alive("too early")
				r.pass(12 * time.Second)
				r.ended("on the word of a losing look")
			})
		})
	}
	for _, effort := range []string{"low", "medium"} {
		t.Run("escalate at "+effort, func(t *testing.T) {
			watching(t, func(r *watchRig) {
				// Escalating raises nothing here, so it counts as a wait.
				r.s.cfg.OnDecision(with(func(m *stream.DecisionTiming) {
					m.Dropped, m.Calls, m.Effort = "", []string{"escalate"}, effort
				}))
				r.pass(10 * time.Minute)
				r.alive("on a still screen")
			})
		})
	}
}

func TestTypedWatchEndsWithAction(t *testing.T) {
	watching(t, func(r *watchRig) {
		r.d.hands.TypeText = func(ctx context.Context, _ string) error {
			<-ctx.Done()
			return ctx.Err()
		}
		r.s.cfg.OnDecision(yielded)
		r.pass(10 * time.Minute)
		r.call("type", "t1", `{"text":"hello"}`)
		r.givesUp("while an action hung")
	})
	watching(t, func(r *watchRig) {
		r.d.hands.TypeText = func(context.Context, string) error { return nil }
		r.s.cfg.OnDecision(yielded)
		r.pass(10 * time.Minute)
		r.call("type", "t1", `{"text":"hello"}`)
		r.pass(20 * time.Second)
		r.s.cfg.OnDecision(yielded)
		r.pass(10 * time.Minute)
		r.alive("while watching again after a step")
	})
}

func TestTypedWatchAcrossPointerPause(t *testing.T) {
	pause := func(r *watchRig) {
		r.d.focusedMon = func() (hypr.Monitor, error) { return hypr.Monitor{ID: 1}, nil }
		r.d.snapshotJPEGFn = func(context.Context, hypr.Monitor, screen.Options) (*screen.Shot, error) {
			return &screen.Shot{JPEG: []byte("resumed"), StartedAt: time.Now(), TakenAt: time.Now()}, nil
		}
		r.ask()
		r.s.cfg.OnDecision(yielded)
		r.pass(10 * time.Minute)
		for range 90 {
			r.moved <- struct{}{}
			r.pass(time.Second)
			if r.d.snapshot().State != "paused" {
				r.t.Fatalf("not paused: %+v", r.d.snapshot())
			}
		}
		r.pass(1500 * time.Millisecond)
		r.alive("after the pause")
		if r.d.snapshot().State != "thinking" {
			r.t.Fatalf("did not resume: %+v", r.d.snapshot())
		}
	}
	synctest.Test(t, func(t *testing.T) {
		r := newWatchRig(t)
		pause(r)
		r.pass(time.Second)
		r.s.cfg.OnDecision(yielded)
		r.pass(10 * time.Minute)
		r.alive("while watching again")
	})
	synctest.Test(t, func(t *testing.T) {
		r := newWatchRig(t)
		pause(r)
		// The yield from before the pause no longer counts.
		r.givesUp("without a decision after the pause")
	})
}

func TestTypedWaitAfterWatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newWatchRig(t)
		if rep := r.d.handle(ipc.Request{Cmd: "ask", Text: "when it is done wait 10 minutes, then close it"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		r.s = r.p.list()[0]
		r.s.cfg.OnDecision(yielded)
		r.pass(5 * time.Minute)
		r.call("wait", "w1", `{"mode":"time","max_seconds":600}`)
		for i := range 9 * 60 {
			r.show(fmt.Sprint("frame ", i)) // no look is due during an action
			r.pass(time.Second)
		}
		r.alive("during a requested wait")
		r.pass(time.Minute)
		r.givesUp("without a decision after the wait")
	})
}

func TestLongStreamedTyping(t *testing.T) {
	type1 := func(r *watchRig) *stream.TextStream {
		text := stream.NewTextStream()
		r.s.events <- stream.Event{Kind: stream.EventToolCall, Name: "type", ID: "t1", Typing: text}
		synctest.Wait()
		return text
	}
	t.Run("still being written", func(t *testing.T) {
		watching(t, func(r *watchRig) {
			var typed atomic.Int64
			r.d.hands.TypeText = func(_ context.Context, s string) error { typed.Add(int64(len(s))); return nil }
			text := type1(r)
			for range 60 {
				r.pass(5 * time.Second)
				text.Append("a few more words ")
			}
			r.pass(time.Second)
			r.alive("while typing")
			if n := typed.Load(); n != 60*17 {
				t.Fatalf("typed %d characters", n)
			}
			// The model stops in the middle of it.
			r.givesUp("with the text stuck")
		})
	})
	t.Run("written faster than typed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newWatchRig(t)
			r.d.hypr = hypr.NewWithDir(t.TempDir()) // nobody answers, but it is asked before each piece
			r.ask()
			var stuck atomic.Bool
			r.d.hands.TypeText = func(ctx context.Context, _ string) error {
				if stuck.Load() {
					<-ctx.Done()
				} else {
					time.Sleep(10 * time.Second)
				}
				return ctx.Err()
			}
			text := type1(r)
			text.Append(strings.Repeat("x", 64*30))
			text.Finish(stream.TextEnd{})
			r.pass(4 * time.Minute)
			r.alive("while typing")
			stuck.Store(true)
			r.pass(9 * time.Second)
			r.alive("too early")
			r.pass(33 * time.Second)
			r.ended("with the keyboard stuck")
		})
	})
}

// The session reports with its lock held, and the daemon delivers text and
// status with its own. Neither may wait for the other.
func TestDecisionReportTakesNoDaemonLock(t *testing.T) {
	watching(t, func(r *watchRig) {
		r.d.direct.mu.Lock()
		r.d.mu.Lock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.s.cfg.OnDecision(yielded)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("report waits for a daemon lock")
		}
		r.d.mu.Unlock()
		r.d.direct.mu.Unlock()
		<-done
		r.pass(10 * time.Minute)
		r.alive("after the report")
	})
}

func TestProgressConcurrently(t *testing.T) {
	p, text := new(progress), stream.NewTextStream()
	var wg sync.WaitGroup
	for _, f := range []func(int){
		func(int) { p.decided(yielded) },
		func(i int) { p.frame(fmt.Append(nil, i)) },
		func(i int) { p.acting(fmt.Sprint(i%4), text) },
		func(i int) { p.acted(fmt.Sprint(i % 4)) },
		func(int) { text.Append("x") },
		func(int) { p.piece() },
		func(int) { p.interrupted() },
		func(int) { p.activity(time.Now()) },
	} {
		wg.Go(func() {
			for i := range 500 {
				f(i)
			}
		})
	}
	wg.Wait()
	if len(p.frames) != frameHistory {
		t.Fatalf("kept %d frames", len(p.frames))
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The real OpenAI session on a virtual clock, without a network.
func TestTypedWatchWithRealSession(t *testing.T) {
	var requests atomic.Int64
	var hang atomic.Bool
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = roundTrip(func(req *http.Request) (*http.Response, error) {
		n := requests.Add(1)
		delay := time.After(700 * time.Millisecond)
		if hang.Load() {
			delay = nil
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-delay:
		}
		body := fmt.Sprintf(`data: {"type":"response.completed","response":{"id":"r%d","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"wait\n"}]}]}}`+"\n\n", n)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	start := func(t *testing.T) *watchRig {
		requests.Store(0)
		hang.Store(false)
		r := newWatchRig(t)
		r.d.direct.provider = stream.OpenAI{ResponsesURL: "http://responses.invalid/v1/responses"}
		r.s = &fastMockSession{testSession: &testSession{closed: true}} // not used
		r.ask()
		return r
	}

	t.Run("still", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := start(t)
			r.pass(2 * time.Hour)
			r.alive("on a still screen")
			if n := requests.Load(); n != 1 {
				t.Fatalf("%d requests for one still screen", n)
			}
			// One change that reverts before the next look.
			r.show("next")
			r.pass(100 * time.Millisecond)
			r.show("flicker")
			r.pass(50 * time.Millisecond)
			r.show("next")
			r.pass(2 * time.Hour)
			r.alive("after a flicker")
			if n := requests.Load(); n > 3 {
				t.Fatalf("%d requests for one new screen", n)
			}
		})
	})
	t.Run("changing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := start(t)
			frame := 0
			play := func(d time.Duration) {
				for end := time.Now().Add(d); time.Now().Before(end) && r.running(); frame++ {
					r.show(fmt.Sprint("frame ", frame))
					r.pass(100 * time.Millisecond)
				}
			}
			play(10 * time.Minute)
			r.alive("on a changing screen")
			if n := requests.Load(); n < 600 || n > 10*60*4 {
				t.Fatalf("%d looks in 10 minutes", n)
			}
			// It settles, and changes again after a while.
			r.pass(time.Hour)
			r.alive("once the screen was still")
			play(time.Minute)
			r.alive("on a changing screen again")

			hang.Store(true)
			play(28 * time.Second)
			r.alive("too early")
			play(5 * time.Second)
			r.ended("with a dead connection")
		})
	})
	t.Run("silent from the start", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := start(t)
			r.d.handle(ipc.Request{Cmd: "stop"})
			synctest.Wait()
			hang.Store(true)
			r.ask()
			r.pass(32 * time.Second)
			if r.running() {
				t.Fatal("request still holds the desktop without any answer")
			}
		})
	})
}

func TestTypedWatchLosesConnection(t *testing.T) {
	watching(t, func(r *watchRig) {
		r.s.cfg.OnDecision(yielded)
		r.pass(10 * time.Minute)
		r.s.events <- stream.Event{Kind: stream.EventError, Err: errors.New("network down")}
		synctest.Wait()
		if st := r.d.snapshot(); r.running() || st.State != "error" || st.Error == "" || !r.s.closed {
			t.Fatalf("lost connection went unnoticed: %+v", st)
		}
		// A late report from the closed session changes nothing.
		r.s.cfg.OnDecision(yielded)
		r.pass(time.Minute)
		if r.running() || len(r.p.list()) != 1 {
			t.Fatal("came back to life")
		}
	})
}

func TestTypedWatchTimesOutAfterStalledYield(t *testing.T) {
	var requests atomic.Int64
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = roundTrip(func(req *http.Request) (*http.Response, error) {
		n := requests.Add(1)
		text := "wait\n"
		if n == 1 {
			text = "type hi\n"
		}
		body := fmt.Sprintf(`data: {"type":"response.completed","response":{"id":"r%d","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":%q}]}]}}`+"\n\n", n, text)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	synctest.Test(t, func(t *testing.T) {
		r := newWatchRig(t)
		r.d.hands.TypeText = func(context.Context, string) error { return nil }
		r.d.direct.provider = stream.OpenAI{ResponsesURL: "http://responses.invalid/v1/responses"}
		r.s = &fastMockSession{testSession: &testSession{closed: true}}
		r.ask()
		// Let type run, 500ms recovery timer fire, recovery look wait, and nudge look wait.
		r.pass(2 * time.Second)
		if n := requests.Load(); n != 3 {
			t.Fatalf("got %d looks, want 3 (action, recovery wait, nudge wait)", n)
		}
		// Still screen after unmoved action + repeated wait must hit typedIdleTimeout.
		r.pass(typedIdleTimeout + 2*time.Second)
		if r.running() {
			t.Fatal("typed request stalled forever after unmoved action and bare wait")
		}
	})
}
