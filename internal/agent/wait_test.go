package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/grounding"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

func TestParseWait(t *testing.T) {
	for _, c := range []struct {
		name, args, mode, text string
		max                    time.Duration
	}{
		{"wait", `{"mode":"settled","max_seconds":2.5}`, "settled", "", 2500 * time.Millisecond},
		{"wait", `{}`, "settled", "", 5 * time.Second},
		{"wait", `{"mode":"text","text":" Results ","max_seconds":4}`, "text", "Results", 4 * time.Second},
		{"wait", `{"text":"Results"}`, "text", "Results", 5 * time.Second},
		{"wait", `{"mode":"time","max_seconds":600}`, "time", "", 5 * time.Second},
		{"click", `{"label":"Submit","then_wait":"settled","max_seconds":15}`, "settled", "", 5 * time.Second},
		{"click", `{"label":"Submit","then_wait":"settled","max_seconds":5}`, "settled", "", 5 * time.Second},
		{"click", `{"label":"Submit","max_seconds":3}`, "settled", "", 3 * time.Second},
		{"click", `{"label":"Submit","then_wait":"text","wait_text":"Thanks"}`, "text", "Thanks", 5 * time.Second},
		{"click_icon", `{"target":"play","x":1,"y":2,"then_wait":"change"}`, "change", "", 5 * time.Second},
		{"click", `{"label":"Submit"}`, "", "", 0},
	} {
		a, err := ParseStreamTool(c.name, []byte(c.args))
		if err != nil {
			t.Errorf("%s %s: %v", c.name, c.args, err)
			continue
		}
		var got screenWait
		if a.wait != nil {
			got = *a.wait
		}
		if want := (screenWait{c.mode, c.text, c.max}); got != want {
			t.Errorf("%s %s: %+v", c.name, c.args, got)
		}
		if c.text != "" && strings.Contains(a.Summary(), c.text) {
			t.Error("the overlay would show the words being waited for:", a.Summary())
		}
	}
	for _, c := range [][2]string{
		{"wait", `{"mode":"forever"}`}, {"wait", `{"mode":"text"}`}, {"wait", `{"mode":"text","text":" … "}`},
		{"wait", `{"mode":"time"}`}, {"wait", `{"max_seconds":0}`}, {"wait", `{"max_seconds":-1}`}, {"wait", `{"last":true}`},
		{"click", `{"label":"Submit","then_wait":"text"}`}, {"click", `{"label":"Submit","then_wait":"later"}`},
	} {
		if a, err := ParseStreamTool(c[0], []byte(c[1])); err == nil {
			t.Errorf("accepted %s %s: %+v", c[0], c[1], a)
		}
	}
}

func TestOnlyPlainSleepsBecomeWaits(t *testing.T) {
	for cmd, want := range map[string]time.Duration{
		"sleep 5": 5 * time.Second, " sleep  .5 ;": 500 * time.Millisecond, "sleep 2.5s": 2500 * time.Millisecond,
		"/usr/bin/sleep 1": time.Second, "sleep 12": 5 * time.Second, "sleep 1m": 5 * time.Second,
		"sleep": 0, "sleep 0": 0, "sleep 2 && ls": 0, "sleep 1; date": 0, "sleep $N": 0, "echo sleep 5": 0, "sleep infinity": 0,
	} {
		a, ok := sleepWait(Action{Op: "shell", Command: cmd})
		if ok != (want > 0) || ok && (a.Op != "wait" || a.wait.mode != "settled" || a.wait.max != want) || !ok && a.Command != cmd {
			t.Errorf("%q became %+v", cmd, a)
		}
	}
}

// scriptedScreen shows a new picture at each of the given times.
type scriptedScreen struct {
	*streamRig
	start time.Time
	steps []screenStep
}

type screenStep struct {
	at    time.Duration
	shade byte
	cells image.Rectangle // changed cells, the whole screen if empty
	shot  *screen.Shot
}

func (s *scriptedScreen) Latest() *screen.Shot {
	now := s.streamRig.Latest()
	for _, x := range s.steps {
		if time.Since(s.start) >= x.at {
			now = x.shot
		}
	}
	return now
}

func newScriptedScreen(r *streamRig, steps ...screenStep) *scriptedScreen {
	base := *r.Latest()
	base.Thumb = make([]byte, screen.ThumbW*screen.ThumbH)
	r.latest.Store(&base)
	s := &scriptedScreen{streamRig: r, start: time.Now()}
	prev := &base
	for i, x := range steps {
		shot := *prev
		shot.JPEG = fmt.Append(nil, "step ", i)
		shot.Thumb = slices.Clone(prev.Thumb)
		shot.StartedAt = s.start.Add(x.at)
		shot.TakenAt = shot.StartedAt
		if x.cells.Empty() {
			x.cells = image.Rect(0, 0, screen.ThumbW, screen.ThumbH)
		}
		for y := x.cells.Min.Y; y < x.cells.Max.Y; y++ {
			for c := x.cells.Min.X; c < x.cells.Max.X; c++ {
				shot.Thumb[y*screen.ThumbW+c] = x.shade
			}
		}
		x.shot, prev = &shot, &shot
		s.steps = append(s.steps, x)
	}
	r.s.Screen = s
	return s
}

const ms = time.Millisecond

func animation(from, to, every time.Duration, cells image.Rectangle) []screenStep {
	var out []screenStep
	for at := from; at <= to; at += every {
		out = append(out, screenStep{at: at, shade: byte(100 + 100*(len(out)%2)), cells: cells})
	}
	return out
}

func TestWaitEndsWithTheScreen(t *testing.T) {
	caret, piece := image.Rect(40, 40, 41, 42), image.Rect(60, 40, 63, 43)
	for _, c := range []struct {
		name, args, ended string
		steps             []screenStep
		took              time.Duration
	}{
		{"page load", `{"mode":"settled","max_seconds":5}`, waitSettled, animation(1000*ms, 1800*ms, 200*ms, image.Rectangle{}), 2200 * ms},
		{"nothing", `{"mode":"settled","max_seconds":5}`, waitUnchanged, nil, 5000 * ms},
		{"video", `{"mode":"settled","max_seconds":3}`, waitMoving, animation(0, 9000*ms, 200*ms, image.Rectangle{}), 3000 * ms},
		{"loaded meanwhile", `{"mode":"settled","max_seconds":5}`, waitSettled, []screenStep{{at: -900 * ms, shade: 200}}, 0},
		{"just loaded", `{"mode":"settled","max_seconds":5}`, waitSettled, []screenStep{{at: -100 * ms, shade: 200}}, 300 * ms},
		{"caret", `{"mode":"change","max_seconds":2}`, waitUnchanged, animation(100*ms, 3000*ms, 500*ms, caret), 2000 * ms},
		{"move", `{"mode":"change","max_seconds":5}`, waitChanged, []screenStep{{at: 700 * ms, shade: 200, cells: piece}}, 700 * ms},
		{"moved meanwhile", `{"mode":"change","max_seconds":5}`, waitChanged, []screenStep{{at: -300 * ms, shade: 200, cells: piece}}, 0},
		{"time", `{"mode":"time","max_seconds":4}`, waitElapsed, animation(0, 3000*ms, 200*ms, image.Rectangle{}), 4000 * ms},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newStreamRig()
				newScriptedScreen(r, c.steps...)
				j := waitJob(t, r, c.args)
				run := streamRun{StreamSession: &r.s}
				run.perform(j)
				w := j.timing.Wait
				if w == nil || w.Ended != c.ended || w.Took < c.took || w.Took > c.took+waitPoll || j.timing.Err != nil {
					t.Fatalf("%+v, want %s after %s: %v", w, c.ended, c.took, j.timing.Err)
				}
				if len(j.request.progress) != 0 || j.visual {
					t.Fatal("a wait is not a desktop action")
				}
				if blocked := c.name == "caret"; j.batch.failed != blocked {
					t.Fatal("later actions blocked:", j.batch.failed)
				}
			})
		})
	}
}

// waitJob is a lone wait, decided while the rig's first frame was showing.
func waitJob(t *testing.T, r *streamRig, args string) *streamJob {
	t.Helper()
	a, err := ParseStreamTool("wait", []byte(args))
	if err != nil {
		t.Fatal(err)
	}
	r.s.GroundClicks = true
	d := newDesktopRequest(t.Context())
	t.Cleanup(d.cancel)
	first := r.latest.Load()
	return &streamJob{ctx: d.ctx, request: d, action: a, shot: first, saw: first, batch: new(streamBatch)}
}

func TestWaitIgnoresOmadiveItself(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newStreamRig()
		// The monitor is 2560x1440 at -2560,100, so a cell is 20x18.
		companion, pointer := image.Rect(58, 74, 68, 80), image.Rect(19, 19, 22, 22)
		steps := append(animation(100*ms, 1000*ms, 200*ms, companion), animation(1100*ms, 1900*ms, 200*ms, pointer)...)
		steps = append(steps, animation(100*ms, 1900*ms, 900*ms, image.Rect(0, 0, screen.ThumbW, 1))...) // glow
		slices.SortStableFunc(steps, func(a, b screenStep) int { return int(a.at - b.at) })
		newScriptedScreen(r, steps...)
		r.s.OwnAreas = func(m hypr.Monitor) []image.Rectangle {
			return []image.Rectangle{image.Rect(m.X+1160, m.Y+1328, m.X+1380, m.Y+1440)}
		}
		r.ptr.MoveCursor(-2560+410, 100+369)
		j := waitJob(t, r, `{"mode":"change","max_seconds":2}`)
		run := streamRun{StreamSession: &r.s}
		run.perform(j)
		if j.timing.Wait.Ended != waitUnchanged {
			t.Fatalf("%+v", j.timing.Wait)
		}
	})
}

func TestTextWait(t *testing.T) {
	const args = `{"mode":"text","text":"Results","max_seconds":5}`
	lookup := 300 * ms
	for _, c := range []struct {
		name, ended string
		from        time.Duration // when the words can be read
		err         error
		least, most time.Duration
	}{
		{"already there", waitFound, 0, nil, lookup, lookup + waitPoll},
		// Nothing the thumbnail notices, so only the regular look finds it.
		{"small", waitFound, 2500 * ms, nil, 2500 * ms, 4200 * ms},
		{"never", waitMissing, time.Hour, nil, 5000 * ms, 5000 * ms},
		{"no recognition", waitUnavailable, 0, grounding.ErrUnavailable, lookup, lookup + waitPoll},
		{"one bad lookup", waitMissing, 0, grounding.ErrNotFound, 5000 * ms, 5000 * ms},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newStreamRig()
				s := newScriptedScreen(r)
				r.s.readText = func(string) func(context.Context, *screen.Shot) (bool, error) {
					return func(ctx context.Context, _ *screen.Shot) (bool, error) {
						found := time.Since(s.start) >= c.from
						sleepCtx(ctx, lookup)
						return found && c.err == nil, c.err
					}
				}
				j := waitJob(t, r, args)
				run := streamRun{StreamSession: &r.s}
				run.perform(j)
				w := j.timing.Wait
				if w.Ended != c.ended || w.Took < c.least || w.Took > c.most || j.batch.failed == w.met() {
					t.Fatalf("%+v blocked=%t", w, j.batch.failed)
				}
			})
		})
	}
}

// Speech must not wait for a lookup that is still running.
func TestSpeechEndsWaitsAtOnce(t *testing.T) {
	for _, args := range []string{
		`{"mode":"settled","max_seconds":5}`, `{"mode":"text","text":"Results","max_seconds":5}`, `{"mode":"time","max_seconds":5}`,
	} {
		synctest.Test(t, func(t *testing.T) {
			r := newSpeechRig()
			r.s.readText = func(string) func(context.Context, *screen.Shot) (bool, error) {
				return func(ctx context.Context, _ *screen.Shot) (bool, error) { <-ctx.Done(); return false, ctx.Err() }
			}
			r.run(t, false)
			r.start("voice")
			r.partial("open my inbox")
			r.respond(r.expectRequest(t, "open my inbox"), call("w", "wait", args), call("next", "key", `{"combo":"Tab"}`))
			time.Sleep(3 * time.Second)
			r.partial("Open my inbox.") // the same words again
			synctest.Wait()
			if len(r.writes) != 0 {
				t.Fatal("ended without new words")
			}
			r.partial("Open my inbox and archive it")
			before := time.Now()
			r.expect(t, "w true The wait stopped after 3 s because the user said more.", "next true ERROR")
			r.expectRequest(t, "Open my inbox and archive it")
			if late := time.Since(before); late > waitPoll || len(r.keys.log) != 0 {
				t.Fatal(late, r.keys.log)
			}
		})
	}
}

func TestResumedSpeechEndsWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		r.s.Text = nil
		r.run(t, false)
		r.start("voice")
		r.partial("open it")
		r.respond(r.expectRequest(t, "open it"), call("w", "wait", `{"mode":"time","max_seconds":5}`))
		r.commit()
		time.Sleep(time.Second)
		if len(r.writes) != 0 {
			t.Fatal("silence is not a new instruction")
		}
		r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "more", Continues: true, Words: "open it"}
		r.expect(t, "w true The wait stopped after 1 s because the user said more.")
	})
}

func TestShellSleepIsReplaced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newStreamRig()
		newScriptedScreen(r, screenStep{at: 1000 * ms, shade: 200})
		r.s.GroundClicks = true
		r.s.Hands.Run = func(context.Context, string, ...string) (string, error) {
			t.Error("ran the shell")
			return "", nil
		}
		timings := make(chan StreamTiming, 1)
		r.s.OnTiming = func(m StreamTiming) { timings <- m }
		r.run(t, true)
		r.events <- call("s", "shell", `{"command":"sleep 5"}`)
		if m := <-timings; m.Name != "shell" || m.Operation != "wait" || m.Wait == nil || m.Wait.Max != 5*time.Second || m.Wait.Took > 1500*ms {
			t.Fatalf("%+v %+v", m, m.Wait)
		}
		r.expect(t, "s false The screen settled after 1.4 s.")
	})
}

func TestClickThenWait(t *testing.T) {
	for _, c := range []struct {
		name, args string
		steps      []screenStep
		want       string
		clicked    bool // the next click in the batch still runs
	}{
		{"settles", `"then_wait":"settled","max_seconds":5`, []screenStep{{at: 1600 * ms, shade: 200}}, "The screen settled after 1 s.", true},
		// The page moved before the press. That isn't what the click did.
		{"earlier change", `"then_wait":"change","max_seconds":2`, []screenStep{{at: 800 * ms, shade: 200}}, "Nothing changed in 2 s.", false},
		{"no reaction", `"then_wait":"settled","max_seconds":2`, nil, "Nothing changed in 2 s.", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newStreamRig()
				rig := verifiedIconRig(t, r)
				newScriptedScreen(r, c.steps...)
				r.s.GroundClicks, r.s.Session = true, explicitClickRig{rig}
				var rings []time.Time
				r.s.OnEvent = func(e Event) {
					if e.Kind == "action" && e.Op == "click" {
						rings = append(rings, time.Now())
					}
				}
				r.run(t, true)
				time.Sleep(time.Second)
				start := time.Now()
				first := call("a", "click_icon", `{"target":"pencil","x":500,"y":500,`+c.args+`}`)
				first.MoreInBatch = true
				r.events <- first
				if got, want := <-r.writes, "a true click dispatched. "+c.want; got != want {
					t.Fatalf("%q, want %q", got, want)
				}
				if len(rings) != 1 || rings[0].Sub(start) > 0 {
					t.Fatal("the overlay showed the click late", rings)
				}
				r.events <- call("b", "click_icon", `{"target":"pencil","x":500,"y":500}`)
				if got := <-r.writes; strings.HasPrefix(got, "b true ERROR") == c.clicked {
					t.Fatal(got)
				}
			})
		})
	}
}

func TestUnmetWaitDoesNotEndTheRequest(t *testing.T) {
	for ended, ends := range map[string]bool{waitSettled: true, waitFound: true, waitUnchanged: false, waitMoving: false, waitMissing: false, waitSpeech: false} {
		j := &streamJob{ctx: t.Context(), request: newDesktopRequest(t.Context()), action: Action{Op: "click", last: true}}
		j.timing.Targeting, j.timing.Wait = "ocr", &WaitTiming{Ended: ended}
		if j.ends() != ends {
			t.Error(ended, !ends)
		}
	}
}

// The frame a decision was based on is older than the latest one by the time
// the call arrives.
func TestWaitComparesWithTheFrameTheModelSaw(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newStreamRig()
		s := newScriptedScreen(r, screenStep{at: 100 * ms, shade: 200})
		r.s.GroundClicks = true
		r.run(t, true)
		time.Sleep(time.Second)
		r.frames <- s.Latest()
		r.expect(t, "frame step 0")
		synctest.Wait()
		e := stream.Event{Kind: stream.EventToolCall, ID: "w", Name: "wait", Args: json.RawMessage(`{"mode":"settled","max_seconds":5}`), Frame: []byte("A")}
		r.events <- e
		r.expect(t, "w false The screen settled after 0 s.")
		e.ID, e.Frame = "again", []byte("step 0")
		r.events <- e
		if got := <-r.writes; got != "again false Nothing changed in 5 s." {
			t.Fatal(got)
		}
	})
}

// The page from before a click stays up for a moment, with its old text.
func TestTextWaitSkipsTheOldPage(t *testing.T) {
	for _, reacts := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			r := newStreamRig()
			var steps []screenStep
			if reacts {
				steps = []screenStep{{at: 150 * ms, shade: 200}}
			}
			s := newScriptedScreen(r, steps...)
			var first time.Duration
			r.s.readText = func(string) func(context.Context, *screen.Shot) (bool, error) {
				return func(context.Context, *screen.Shot) (bool, error) { first = time.Since(s.start); return true, nil }
			}
			j := waitJob(t, r, `{"text":"Results"}`)
			j.batch.before, j.batch.acted = view{shot: r.latest.Load()}, s.start
			run := streamRun{StreamSession: &r.s}
			run.perform(j)
			want := stillFor
			if reacts {
				want = 150 * ms
			}
			if j.timing.Wait.Ended != waitFound || first != want {
				t.Fatalf("reacts=%t: %+v, first look after %s", reacts, j.timing.Wait, first)
			}
		})
	}
}
