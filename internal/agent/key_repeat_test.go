package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

// repeatRig runs a hook inside chosen presses, while the executor is busy.
type repeatRig struct {
	*fastLiveRig
	mu      sync.Mutex
	on      map[int]func() error // by press, counting from one
	pressed int
	timings chan StreamTiming
	ui      chan Event
}

func (k *repeatRig) Combo(combo string) error {
	k.mu.Lock()
	k.pressed++
	hook := k.on[k.pressed]
	k.mu.Unlock()
	if hook != nil {
		if err := hook(); err != nil {
			return err
		}
	}
	return k.skeys.Combo(combo)
}

type repeatKeys struct {
	*syncFakeKeys
	rig *repeatRig
}

func (k repeatKeys) Combo(combo string) error { return k.rig.Combo(combo) }

func newRepeatRig() *repeatRig {
	r := &repeatRig{fastLiveRig: newFastLiveRig(), on: map[int]func() error{},
		timings: make(chan StreamTiming, 64), ui: make(chan Event, 256)}
	r.s.Hands.Keys = repeatKeys{r.skeys, r}
	r.s.OnTiming = func(tm StreamTiming) { r.timings <- tm }
	r.s.OnEvent = func(e Event) { r.ui <- e }
	return r
}

func keyArgs(combo string, n int) string { return fmt.Sprintf(`{"combo":%q,"count":%d}`, combo, n) }

func (r *repeatRig) expectPresses(t *testing.T, combo string, n int) {
	t.Helper()
	synctest.Wait()
	got := r.skeys.snapshot()
	if len(got) != n {
		t.Fatalf("got %d presses, want %d: %v", len(got), n, got)
	}
	for _, k := range got {
		if k != "combo "+combo {
			t.Fatalf("unexpected input %q in %v", k, got)
		}
	}
}

func (r *repeatRig) expectPartial(t *testing.T, id string, done, of int, cause error) {
	t.Helper()
	got := streamRead(t, r.writes)
	if !strings.HasPrefix(got, fmt.Sprintf("%s true ERROR: key stopped after %d of %d presses", id, done, of)) ||
		!strings.HasSuffix(got, ": "+cause.Error()) {
		t.Fatalf("unexpected partial result %q", got)
	}
}

func TestFastKeyRepeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRepeatRig()
		r.run(t, true)
		start := time.Now()
		r.events <- fastCall("k", "key", keyArgs("Right", 66), nil, nil)
		r.events <- fastCall("one", "key", `{"combo":"Right"}`, nil, nil)
		r.events <- fastCall("d", "done", `{}`, nil, nil)
		r.expect(t, "k true ok, pressed 66 times", "one true ok", "d true ok")
		if took := time.Since(start); took != 65*keyRepeatGap {
			t.Fatalf("66 presses took %s", took)
		}
		r.expectPresses(t, "Right", 67)
		if tm := streamRead(t, r.timings); tm.Arguments != "key count=66" || tm.Err != nil {
			t.Fatalf("timing: %+v", tm)
		}
		if tm := streamRead(t, r.timings); tm.Arguments != "key" {
			t.Fatalf("ordinary key timing: %+v", tm)
		}
		var summaries []string
		for len(r.ui) > 0 {
			if e := <-r.ui; e.Kind == "action" {
				summaries = append(summaries, e.Summary)
			}
		}
		if strings.Join(summaries, ",") != "Right ×66,Right" {
			t.Fatalf("summaries: %q", summaries)
		}
	})
}

func TestFastKeyRepeatInterrupted(t *testing.T) {
	t.Run("failure drops the tail", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRepeatRig()
			boom := errors.New("device gone")
			r.on[4] = func() error { return boom }
			r.run(t, true)
			r.events <- fastCall("k", "key", keyArgs("Down", 9), nil, nil)
			r.events <- fastCall("next", "key", `{"combo":"Return"}`, nil, nil)
			r.events <- fastCall("d", "done", `{}`, nil, nil)
			if got, want := streamRead(t, r.writes), "3 of 9 presses, and one more may have registered."; !strings.Contains(got, want) || !strings.HasSuffix(got, boom.Error()) {
				t.Fatalf("result %q", got)
			}
			r.expect(t, "next true ERROR", "d true ERROR")
			r.expectPresses(t, "Down", 3)
			if tm := streamRead(t, r.timings); tm.Arguments != "key count=9 pressed=3" {
				t.Fatalf("timing: %+v", tm)
			}
			// The rest is not mistaken for a replay.
			r.events <- stream.Event{Kind: stream.EventTurnEnd}
			r.events <- fastCall("rest", "key", keyArgs("Down", 6), nil, nil)
			r.expect(t, "rest true ok, pressed 6 times")
			r.expectPresses(t, "Down", 9)
		})
	})

	t.Run("pointer pause", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRepeatRig()
			moved := make(chan struct{}, 1)
			r.s.PointerActivity = moved
			r.on[5] = func() error { moved <- struct{}{}; synctest.Wait(); return nil }
			r.run(t, true)
			r.events <- fastCall("k", "key", keyArgs("Right", 66), nil, nil)
			r.events <- fastCall("next", "key", `{"combo":"Return"}`, nil, nil)
			r.expect(t, "session-pause true")
			r.expectPartial(t, "k", 5, 66, errPaused)
			r.expect(t, "next true ERROR")
			r.expectPresses(t, "Right", 5)
		})
	})

	t.Run("superseded", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRepeatRig()
			newer := make(chan struct{})
			r.on[7] = func() error { close(newer); synctest.Wait(); return nil }
			r.run(t, true)
			r.events <- fastCall("k", "key", keyArgs("Right", 66), nil, newer)
			r.expectPartial(t, "k", 7, 66, errInvalidated)
			r.expectPresses(t, "Right", 7)
		})
	})

	t.Run("cancelled run", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRepeatRig()
			reached := make(chan struct{})
			r.on[2] = func() error { close(reached); return nil }
			cancel, _ := r.run(t, true)
			r.events <- fastCall("k", "key", keyArgs("Right", 66), nil, nil)
			streamRead(t, reached)
			cancel(ErrVoiceStop)
			time.Sleep(time.Second)
			r.expectPresses(t, "Right", 2)
		})
	})

	t.Run("focus moves", func(t *testing.T) {
		for _, tc := range []struct {
			combo string
			want  int
		}{{"BackSpace", 2}, {"alt+Tab", 5}} { // a window switch is meant to
			synctest.Test(t, func(t *testing.T) {
				r := newRepeatRig()
				var addr atomic.Value
				addr.Store("0x1")
				r.s.FocusedWindow = func() (*hypr.Window, error) {
					return &hypr.Window{Address: addr.Load().(string), PID: 1, Size: [2]int{10, 10}}, nil
				}
				r.on[2] = func() error { addr.Store("0x2"); return nil }
				r.run(t, true)
				r.events <- fastCall("k", "key", keyArgs(tc.combo, 5), nil, nil)
				if tc.want == 5 {
					r.expect(t, "k true ok, pressed 5 times")
				} else {
					r.expectPartial(t, "k", tc.want, 5, errors.New("another window took the focus"))
				}
				r.expectPresses(t, tc.combo, tc.want)
			})
		}
	})

	t.Run("submitting to an unseen place", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRepeatRig()
			r.run(t, true)
			r.events <- fastCall("k", "key", keyArgs("ctrl+Return", 3), nil, nil)
			r.events <- fastCall("next", "key", `{"combo":"Return"}`, nil, nil)
			r.expectPartial(t, "k", 1, 3, errContextChanged)
			r.expect(t, "next true ERROR")
			r.expectPresses(t, "ctrl+Return", 1)
		})
	})
}

func TestFastKeyRepeatSpeech(t *testing.T) {
	start := func(t *testing.T, r *repeatRig) <-chan error {
		_, done := r.run(t, false)
		r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u"}
		r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u", Text: "press right 66 times"}
		req := streamRead(t, r.requests)
		k := fastCall("k", "key", keyArgs("Right", 66), nil, nil)
		k.Live = req.Revision
		r.events <- k
		return done
	}
	say := func(r *repeatRig, words string) func() error {
		return func() error {
			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u", Text: words}
			synctest.Wait()
			return nil
		}
	}

	t.Run("stop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRepeatRig()
			r.on[3] = say(r, "Stop.")
			done := start(t, r)
			time.Sleep(time.Second)
			r.expectPresses(t, "Right", 3) // held
			r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u"}
			waitVoiceStop(t, done)
			r.expectPresses(t, "Right", 3)
		})
	})

	t.Run("stop turns out to be more", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRepeatRig()
			r.on[3] = say(r, "Stop.")
			start(t, r)
			time.Sleep(time.Second)
			r.expectPresses(t, "Right", 3)
			_ = say(r, "press right 66 times then stop the music")()
			r.expect(t, "k true ok, pressed 66 times")
			r.expectPresses(t, "Right", 66)
		})
	})

	t.Run("correction", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRepeatRig()
			r.on[4] = say(r, "press left 2 times")
			start(t, r)
			got := streamRead(t, r.writes)
			if !strings.HasPrefix(got, "k true ERROR: key stopped after 4 of 66 presses.") || !strings.HasSuffix(got, ": "+errSpeechChanged.Error()) {
				t.Fatalf("result %q", got)
			}
			r.expectPresses(t, "Right", 4)
		})
	})
}

func TestFastKeyRepeatStepLimit(t *testing.T) {
	t.Run("cut down to what is left", func(t *testing.T) {
		for _, limit := range []int{2, 10} { // one press left, or several
			synctest.Test(t, func(t *testing.T) {
				r := newRepeatRig()
				r.s.MaxSteps = limit
				r.run(t, true)
				r.events <- fastCall("a", "key", `{"combo":"Right"}`, nil, nil)
				r.events <- fastCall("k", "key", keyArgs("Right", 66), nil, nil)
				r.events <- fastCall("next", "key", `{"combo":"Right"}`, nil, nil)
				r.expect(t, "a true ok", fmt.Sprintf("k true ERROR: stopped after %d actions", limit), "next true ERROR")
				r.expectPresses(t, "Right", limit)
				var done int
				for len(r.ui) > 0 {
					if e := <-r.ui; e.Kind == "done" {
						done++
					}
				}
				if done != 1 {
					t.Fatalf("%d done events", done)
				}
			})
		}
	})

	t.Run("exact fit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRepeatRig()
			r.s.MaxSteps = 5
			r.run(t, true)
			r.events <- fastCall("k", "key", keyArgs("Right", 5), nil, nil)
			r.expect(t, "k true ok, pressed 5 times")
			r.events <- fastCall("next", "key", `{"combo":"Right"}`, nil, nil)
			r.expect(t, "next true ERROR: stopped after 5 actions")
			r.expectPresses(t, "Right", 5)
		})
	})

	t.Run("untried presses are given back", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newRepeatRig()
			r.s.MaxSteps = 10
			moved := make(chan struct{}, 1)
			r.s.PointerActivity = moved
			r.s.FreshFrame = func(context.Context) (*screen.Shot, error) {
				s := *r.Latest()
				s.JPEG, s.StartedAt, s.TakenAt = []byte("B"), time.Now(), time.Now()
				return &s, nil
			}
			r.on[4] = func() error { moved <- struct{}{}; synctest.Wait(); return nil }
			r.run(t, true)
			r.events <- fastCall("k", "key", keyArgs("Right", 10), nil, nil)
			r.expect(t, "session-pause true")
			r.expectPartial(t, "k", 4, 10, errPaused)
			r.events <- stream.Event{Kind: stream.EventTurnEnd}
			time.Sleep(pointerPauseQuiet)
			r.expect(t, "frame B", "session-pause false")
			r.events <- fastCall("rest", "key", keyArgs("Right", 6), nil, nil)
			r.expect(t, "rest true ok, pressed 6 times")
			r.events <- fastCall("over", "key", `{"combo":"Right"}`, nil, nil)
			r.expect(t, "over true ERROR: stopped after 10 actions")
			r.expectPresses(t, "Right", 10)
		})
	})
}

func TestKeyRepeatOnlyOnFastLoop(t *testing.T) {
	fast, other := newFastRig(true), newFastRig(false)
	for _, tc := range []struct {
		r     *fastRig
		count int
		ok    bool
	}{{fast, 0, true}, {fast, 1, true}, {fast, 100, true}, {fast, 101, false}, {fast, -1, false},
		{other, 0, true}, {other, 1, true}, {other, 2, false}} {
		r := &streamRun{StreamSession: &tc.r.s}
		if err := r.checkKeyRepeat(Action{Op: "key", Keys: "Right", Count: tc.count}); (err == nil) != tc.ok {
			t.Errorf("fast=%t count=%d: %v", tc.r.fast, tc.count, err)
		}
	}
}

func TestKeysLeft(t *testing.T) {
	right := func(n int) Action { return Action{Op: "key", Keys: "Right", Count: n} }
	const words = "press right 66 times"
	for _, tc := range []struct {
		words             string
		done, interrupted []Action
		next              Action
		left              int
		known             bool
	}{
		{words, nil, nil, right(66), 0, false}, // nothing to compare with
		{words, []Action{right(66)}, nil, right(66), 0, true},
		{words, []Action{right(60)}, nil, right(66), 6, true},
		{words, []Action{right(60), right(0)}, nil, right(0), 5, true},
		{words, nil, []Action{right(12)}, right(66), 54, true},
		{words, []Action{right(20)}, []Action{right(12)}, right(66), 34, true},
		{"press the right arrow key 66 times", []Action{right(60)}, nil, right(6), 6, true},
		{words, []Action{right(0)}, nil, right(0), 0, false}, // ordinary keys
		{words, []Action{right(60)}, nil, Action{Op: "key", Keys: "Left", Count: 3}, 0, false},
		{"next slide 3 times", []Action{right(3)}, nil, right(3), 0, false}, // not named
		{"press right", []Action{right(3)}, nil, right(3), 0, false},        // no number
	} {
		d := &desktopRequest{progress: tc.done, interrupted: tc.interrupted}
		j := &streamJob{instruction: tc.words, batch: new(streamBatch)}
		if left, known := d.keysLeft(j, tc.next); left != tc.left || known != tc.known {
			t.Errorf("%q after %v and %v: left=%d known=%t", tc.words, tc.done, tc.interrupted, left, known)
		}
	}
}

// A decision made before the final transcript can do part of what was asked.
// The next one may add the rest, but not start over.
func TestFastKeyRepeatAfterProvisional(t *testing.T) {
	const words = "Press Right 3 times"
	for _, tc := range []struct {
		name          string
		first, second int
		limit         int
		result        string
		presses       int
	}{
		{"starts over", 2, 3, 0, "ok", 3},
		{"replays all of it", 3, 3, 0, stream.ResultAlreadyTyped, 3},
		{"adds the rest", 1, 2, 0, "ok, pressed 2 times", 3},
		{"adds the last one", 2, 1, 0, "ok", 3},
		{"starts over within the step limit", 2, 3, 3, "ok", 3},
		{"past the step limit", 1, 2, 2, "ERROR: stopped after 2 actions", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newRepeatRig()
				r.s.MaxSteps = tc.limit
				r.run(t, false)
				r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u"}
				r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u", Text: words}
				req := streamRead(t, r.requests)
				r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u"}
				r.events <- stream.Event{Kind: stream.EventTurnEnd, Live: req.Revision}
				r.expect(t, `final u [] ""`)

				early := fastCall("early", "key", keyArgs("Right", tc.first), nil, nil)
				early.Asked, early.Stale = words, true
				r.events <- early
				if got := streamRead(t, r.writes); !strings.HasPrefix(got, "early true ok") {
					t.Fatal(got)
				}
				r.events <- stream.Event{Kind: stream.EventTurnEnd}
				r.events <- stream.Event{Kind: stream.EventTranscript, ID: "u", Text: words, Words: words, Final: true}
				again := fastCall("again", "key", keyArgs("Right", tc.second), nil, nil)
				again.Asked = words
				r.events <- again
				r.expect(t, "again true "+tc.result)
				r.expectPresses(t, "Right", tc.presses)
			})
		})
	}
}

func TestFastKeyRepeatStopDuringFocusLookup(t *testing.T) {
	for _, at := range []int{1, 2, 3} { // before the first press, or between two
		synctest.Test(t, func(t *testing.T) {
			r := newRepeatRig()
			var lookups int
			var live bool
			r.s.FocusedWindow = func() (*hypr.Window, error) {
				if live { // not the lookup for the model's request
					if lookups++; lookups == at {
						r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u", Text: "Stop."}
						synctest.Wait()
					}
				}
				return &hypr.Window{Address: "0x1", PID: 1, Size: [2]int{10, 10}}, nil
			}
			_, done := r.run(t, false)
			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u"}
			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u", Text: "press right 4 times"}
			req := streamRead(t, r.requests)
			synctest.Wait()
			live = true
			k := fastCall("k", "key", keyArgs("Right", 4), nil, nil)
			k.Live = req.Revision
			r.events <- k
			time.Sleep(time.Second)
			r.expectPresses(t, "Right", at-1)
			r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u"}
			waitVoiceStop(t, done)
			r.expectPresses(t, "Right", at-1)
		})
	}
}

// Captions grow while the model proposes the same repeat again.
func TestFastKeyRepeatLiveReplay(t *testing.T) {
	for _, tc := range []struct {
		words, grown          string
		first, second, result int
	}{
		{"press right 3 times", "press right 3 times and press tab", 3, 3, 3},
		{"skip 3 slides", "skip 3 slides and press tab", 3, 3, 3},
		{"press right 2 times", "press right 2 times then right", 2, 2, 3},
		{"press right 3 times", "press right 3 times then right 2 times", 3, 2, 5},
	} {
		t.Run(tc.grown, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newRepeatRig()
				r.run(t, false)
				r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u"}
				for i, n := range []int{tc.first, tc.second} {
					r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u", Text: []string{tc.words, tc.grown}[i]}
					req := streamRead(t, r.requests)
					for req.Text != []string{tc.words, tc.grown}[i] {
						// The look that follows an action can still have the old words.
						r.events <- stream.Event{Kind: stream.EventTurnEnd, Live: req.Revision}
						req = streamRead(t, r.requests)
					}
					k := fastCall(fmt.Sprint("k", i), "key", keyArgs("Right", n), nil, nil)
					k.Live = req.Revision
					r.events <- k
					streamRead(t, r.writes)
					r.events <- stream.Event{Kind: stream.EventTurnEnd, Live: req.Revision}
					synctest.Wait()
				}
				r.expectPresses(t, "Right", tc.result)
			})
		})
	}
}

// Steps queued behind a repeat that failed never ran, so they are not counted.
func TestFastKeyRepeatFailureKeepsBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRepeatRig()
		r.s.MaxSteps = 5
		r.on[2] = func() error {
			time.Sleep(time.Second) // the tail is queued by now
			return errors.New("device gone")
		}
		r.run(t, true)
		r.events <- fastCall("k", "key", keyArgs("Tab", 5), nil, nil)
		for i := range 5 { // the last one is past the limit when it arrives
			r.events <- fastCall(fmt.Sprint("next", i), "key", `{"combo":"Return"}`, nil, nil)
		}
		if got := streamRead(t, r.writes); !strings.HasPrefix(got, "k true ERROR: key stopped after 1 of 5") {
			t.Fatal(got)
		}
		for range 5 {
			if got := streamRead(t, r.writes); !strings.HasSuffix(got, errBatchFailed.Error()) {
				t.Fatalf("tail: %q", got)
			}
		}
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		r.events <- fastCall("rest", "key", keyArgs("Tab", 5), nil, nil) // 2 tried, 3 left
		r.expect(t, "rest true ERROR: stopped after 5 actions")
		r.expectPresses(t, "Tab", 4)
	})
}

func TestFastKeyRepeatNeedsFocusLookup(t *testing.T) {
	broken := func() (*hypr.Window, error) { return nil, errors.New("no socket") }
	for _, tc := range []struct {
		name, combo string
		failAt      int
		want        int
	}{
		{"fails at once", "BackSpace", 1, 0},
		{"fails later", "BackSpace", 3, 2},
		{"empty workspace", "Down", 0, 4},
		{"window switch", "alt+Tab", 1, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newRepeatRig()
				var lookups int
				r.s.FocusedWindow = func() (*hypr.Window, error) {
					if lookups++; tc.failAt > 0 && lookups >= tc.failAt {
						return broken()
					}
					return nil, nil
				}
				r.run(t, true)
				r.events <- fastCall("k", "key", keyArgs(tc.combo, 4), nil, nil)
				if got := streamRead(t, r.writes); strings.Contains(got, "ERROR") != (tc.want < 4) || tc.want < 4 && !strings.HasSuffix(got, errKeyFocus.Error()) {
					t.Fatalf("result %q", got)
				}
				r.expectPresses(t, tc.combo, tc.want)
			})
		})
	}
}
