package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

type syncFakeKeys struct {
	mu          sync.Mutex
	log         []string
	holdStarted chan string
	holdEnded   chan string
}

func (k *syncFakeKeys) rec(s string) {
	k.mu.Lock()
	k.log = append(k.log, s)
	k.mu.Unlock()
}

func (k *syncFakeKeys) snapshot() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.log)
}

func (k *syncFakeKeys) Click(b input.Button, n int) error {
	k.rec(fmt.Sprintf("click%d", n))
	return nil
}
func (k *syncFakeKeys) Press(b input.Button) error   { k.rec("press"); return nil }
func (k *syncFakeKeys) Release(b input.Button) error { k.rec("release"); return nil }
func (k *syncFakeKeys) Scroll(dx, dy int) error {
	k.rec(fmt.Sprintf("scroll %d,%d", dx, dy))
	return nil
}
func (k *syncFakeKeys) Combo(combo string) error { k.rec("combo " + combo); return nil }
func (k *syncFakeKeys) HoldCombo(ctx context.Context, combo string, d time.Duration) error {
	k.rec("hold-start " + combo)
	if k.holdStarted != nil {
		k.holdStarted <- combo
	}
	sleepCtx(ctx, d)
	k.rec("hold-release " + combo)
	if k.holdEnded != nil {
		k.holdEnded <- combo
	}
	return context.Cause(ctx)
}

type fastRig struct {
	*streamRig
	skeys         *syncFakeKeys
	fast          bool
	continueCalls atomic.Int32
	pauseCalls    chan bool
	requests      chan stream.LiveRequest
	updatesLive   chan stream.LiveRequest
}

func newFastRig(fast bool) *fastRig {
	f := &fastRig{
		streamRig:   newStreamRig(),
		skeys:       &syncFakeKeys{},
		fast:        fast,
		pauseCalls:  make(chan bool, 16),
		requests:    make(chan stream.LiveRequest, 32),
		updatesLive: make(chan stream.LiveRequest, 32),
	}
	f.s.Session = f
	f.s.Hands.Keys = f.skeys
	return f
}

func (f *fastRig) startRun(t *testing.T, typed bool) (context.CancelCauseFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(t.Context())
	done := make(chan error, 1)
	if typed {
		f.text <- "go"
	}
	go func() { done <- f.s.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(nil); streamRead(t, done) })
	f.expect(t, "frame "+string(f.Latest().JPEG))
	if typed {
		f.expect(t, "text go")
	}
	return cancel, done
}

func (f *fastRig) FastLoop() bool { return f.fast }
func (f *fastRig) SetPaused(paused bool) {
	f.pauseCalls <- paused
	_ = f.write(fmt.Sprintf("session-pause %t", paused))
}
func (f *fastRig) Continue(context.Context) error {
	f.continueCalls.Add(1)
	return f.write("continue")
}

// fastLiveRig also implements LiveResponder, LiveUpdater, and SpeechFinalizer.
type fastLiveRig struct {
	*fastRig
	voiceID string
}

func newFastLiveRig() *fastLiveRig {
	r := &fastLiveRig{fastRig: newFastRig(true)}
	r.s.Session = r
	return r
}

func (r *fastLiveRig) RespondLive(_ context.Context, req stream.LiveRequest) error {
	r.requests <- req
	return nil
}

func (r *fastLiveRig) UpdateLive(_ context.Context, req stream.LiveRequest) {
	r.updatesLive <- req
}

func (r *fastLiveRig) FinalizeSpeech(_ context.Context, id, progress, done string) error {
	return r.write(fmt.Sprintf("final %s [%s] %q", id, progress, done))
}

func encodeSolidJPEG(t *testing.T, w, h int, shade uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	c := color.RGBA{R: shade, G: shade, B: shade, A: 255}
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func fastCall(id, name, args string, frame []byte, inv <-chan struct{}) stream.Event {
	return stream.Event{
		Kind:        stream.EventToolCall,
		ID:          id,
		Name:        name,
		Args:        json.RawMessage(args),
		MoreInBatch: true,
		Frame:       frame,
		Invalidated: inv,
	}
}

func TestFastLoopMethodSafety(t *testing.T) {
	var nilRun *streamRun
	if nilRun.fastLoop() {
		t.Fatal("nil streamRun must not report fastLoop")
	}
	if (&streamRun{}).fastLoop() {
		t.Fatal("nil StreamSession must not report fastLoop")
	}
	if (&streamRun{StreamSession: &StreamSession{}}).fastLoop() {
		t.Fatal("nil Session must not report fastLoop")
	}
	nonFast := newFastRig(false)
	if (&streamRun{StreamSession: &nonFast.s}).fastLoop() {
		t.Fatal("FastLoop()==false must not report fastLoop")
	}
	fast := newFastRig(true)
	if !(&streamRun{StreamSession: &fast.s}).fastLoop() {
		t.Fatal("FastLoop()==true must report fastLoop")
	}
}

func TestFastLoopImmediateACKNoContinueNoDuplicateDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFastRig(true)
		r.s.FrameInterval = 200 * time.Millisecond
		var doneCount atomic.Int32
		doneCh := make(chan struct{}, 4)
		r.s.OnEvent = func(e Event) {
			if e.Kind == "done" {
				doneCount.Add(1)
				doneCh <- struct{}{}
			}
		}
		r.run(t, true)

		start := time.Now()
		r.events <- fastCall("a", "key", `{"combo":"Tab"}`, nil, nil)
		r.events <- fastCall("b", "key", `{"combo":"Escape"}`, nil, nil)
		r.events <- fastCall("c", "done", `{}`, nil, nil)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}

		r.expect(t, "a true ok", "b true ok", "c true ok")
		streamRead(t, doneCh)
		if elapsed := time.Since(start); elapsed > 0 {
			t.Fatalf("fast responder stalled %s waiting for page", elapsed)
		}

		// A trailing TurnEnd must never emit a duplicate done.
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		synctest.Wait()
		if got := doneCount.Load(); got != 1 {
			t.Fatalf("expected 1 done event, got %d", got)
		}
		if got := r.continueCalls.Load(); got != 0 {
			t.Fatalf("fast mode called Continue %d times", got)
		}
		if !slices.Equal(r.skeys.snapshot(), []string{"combo Tab", "combo Escape"}) {
			t.Fatalf("unexpected key order: %v", r.skeys.snapshot())
		}
	})
}

func TestFastLoopFalsePreservesNonFastBehaviorAndIgnoresPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFastRig(false)
		ptrAct := make(chan struct{}, 2)
		r.s.PointerActivity = ptrAct
		var onPauseCalled atomic.Int32
		r.s.OnPause = func(bool) { onPauseCalled.Add(1) }
		r.run(t, true)

		// PointerActivity must be ignored when FastLoop() is false.
		ptrAct <- struct{}{}
		synctest.Wait()
		if onPauseCalled.Load() != 0 || len(r.pauseCalls) != 0 {
			t.Fatal("non-fast session reacted to PointerActivity")
		}

		start := time.Now()
		r.events <- call("k", "key", `{"combo":"Tab"}`)
		r.expect(t, "k true ok")
		r.expect(t, "continue")
		if time.Since(start) < 400*time.Millisecond {
			t.Fatal("non-fast session skipped static-screen Continue wait")
		}
		if r.continueCalls.Load() != 1 {
			t.Fatalf("expected 1 Continue call, got %d", r.continueCalls.Load())
		}
	})
}

func TestFastLoopFailureDropsSameBatchTailBeforeNextStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFastRig(true)
		var doneCount atomic.Int32
		doneCh := make(chan struct{}, 4)
		r.s.OnEvent = func(e Event) {
			if e.Kind == "done" {
				doneCount.Add(1)
				doneCh <- struct{}{}
			}
		}
		var typed []string
		r.s.Hands.TypeText = func(_ context.Context, s string) error {
			typed = append(typed, s)
			return nil
		}
		r.run(t, true)

		// Batch 1: bad click fails; queued type, key and done must all drop with ERROR.
		r.events <- fastCall("bad", "click", `{"x":10,"y":1001}`, nil, nil)
		r.events <- fastCall("t1", "type", `{"text":"should not type"}`, nil, nil)
		r.events <- fastCall("k1", "key", `{"combo":"Return"}`, nil, nil)
		r.events <- fastCall("d1", "done", `{}`, nil, nil)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}

		r.expect(t, "bad true ERROR", "t1 true ERROR", "k1 true ERROR", "d1 true ERROR")
		synctest.Wait()
		if len(typed) != 0 || len(r.skeys.snapshot()) != 0 || doneCount.Load() != 0 {
			t.Fatalf("failed batch executed tail or finished: typed=%v keys=%v done=%d", typed, r.skeys.snapshot(), doneCount.Load())
		}

		// Batch 2 (after EventTurnEnd) recovers cleanly.
		r.events <- fastCall("k2", "key", `{"combo":"Tab"}`, nil, nil)
		r.events <- fastCall("d2", "done", `{}`, nil, nil)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		r.expect(t, "k2 true ok", "d2 true ok")
		streamRead(t, doneCh)
		if !slices.Equal(r.skeys.snapshot(), []string{"combo Tab"}) || doneCount.Load() != 1 {
			t.Fatalf("recovery failed: keys=%v done=%d", r.skeys.snapshot(), doneCount.Load())
		}
	})
}

func TestFastLoopUnmovedScrollDropsQueuedDoneForRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFastRig(true)
		newScriptedScreen(r.streamRig) // static thumbnails -> checkedScroll reports unmoved
		r.s.GroundClicks = true
		var doneCount atomic.Int32
		doneCh := make(chan struct{}, 4)
		r.s.OnEvent = func(e Event) {
			if e.Kind == "done" {
				doneCount.Add(1)
				doneCh <- struct{}{}
			}
		}
		r.run(t, true)

		r.events <- fastCall("sc", "scroll", `{"dx":0,"dy":5}`, nil, nil)
		r.events <- fastCall("d1", "done", `{}`, nil, nil)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}

		scrollOut := streamRead(t, r.writes)
		if !strings.HasPrefix(scrollOut, "sc true Scrolled, but nothing on screen moved") {
			t.Fatalf("unexpected scroll result: %q", scrollOut)
		}
		r.expect(t, "d1 true ERROR")
		synctest.Wait()
		if doneCount.Load() != 0 {
			t.Fatalf("unmoved scroll + done prematurely completed task (%d done)", doneCount.Load())
		}

		// Next batch recovers with Page_Down + done.
		r.events <- fastCall("pg", "key", `{"combo":"Page_Down"}`, nil, nil)
		r.events <- fastCall("d2", "done", `{}`, nil, nil)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		r.expect(t, "pg true ok", "d2 true ok")
		streamRead(t, doneCh)
		if !slices.Contains(r.skeys.snapshot(), "combo Page_Down") || doneCount.Load() != 1 {
			t.Fatalf("expected recovery Page_Down and 1 done, keys=%v done=%d", r.skeys.snapshot(), doneCount.Load())
		}
	})
}

func TestFastLoopInvalidatedCancelsExecutionAndKeepsDeliveryACKAfterHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFastLiveRig()
		entered := make(chan struct{})
		r.s.Hands.TypeText = func(ctx context.Context, _ string) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		}
		var doneCount, replyCount atomic.Int32
		doneCh := make(chan struct{}, 4)
		r.s.OnEvent = func(e Event) {
			switch e.Kind {
			case "done":
				doneCount.Add(1)
				doneCh <- struct{}{}
			case "reply":
				replyCount.Add(1)
			}
		}
		r.run(t, false)

		// Complete speech handoff so subsequent calls run at Live==0.
		r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u1"}
		r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u1"}
		r.expect(t, `final u1 [] ""`)

		inv := make(chan struct{})
		frameA := r.Latest().JPEG
		r.events <- fastCall("t1", "type", `{"text":"stale words"}`, frameA, inv)
		r.events <- fastCall("c1", "click", clickArgs, frameA, inv)
		r.events <- fastCall("d1", "done", `{"say":"stale"}`, frameA, inv)
		r.events <- stream.Event{Kind: stream.EventTurnEnd, Invalidated: inv}

		streamRead(t, entered)
		// Close Invalidated while t1 is running and c1, d1 are queued.
		close(inv)

		// All three must ACK promptly with ERROR via preserved delivery context.
		r.expect(t, "t1 true ERROR", "c1 true ERROR", "d1 true ERROR")
		synctest.Wait()
		if len(r.skeys.snapshot()) != 0 || doneCount.Load() != 0 || replyCount.Load() != 0 {
			t.Fatalf("invalidated batch leaked desktop or UI effects: keys=%v done=%d reply=%d", r.skeys.snapshot(), doneCount.Load(), replyCount.Load())
		}

		// Pre-invalidated queued events (including click, done, reply, TurnEnd) must also be suppressed.
		r.events <- fastCall("c2", "click", clickArgs, frameA, inv)
		r.events <- fastCall("d2", "done", `{}`, frameA, inv)
		r.events <- stream.Event{Kind: stream.EventReply, Text: "obsolete reply", Invalidated: inv}
		r.events <- stream.Event{Kind: stream.EventTurnEnd, Invalidated: inv}
		r.expect(t, "c2 true ERROR", "d2 true ERROR")
		synctest.Wait()
		if len(r.skeys.snapshot()) != 0 || doneCount.Load() != 0 || replyCount.Load() != 0 {
			t.Fatalf("pre-invalidated events executed or emitted UI: keys=%v done=%d reply=%d", r.skeys.snapshot(), doneCount.Load(), replyCount.Load())
		}

		// Fresh batch on the same kept request still executes and completes.
		freshInv := make(chan struct{})
		r.events <- fastCall("k1", "key", `{"combo":"Tab"}`, frameA, freshInv)
		r.events <- fastCall("d3", "done", `{}`, frameA, freshInv)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		r.expect(t, "k1 true ok", "d3 true ok")
		streamRead(t, doneCh)
		if !slices.Equal(r.skeys.snapshot(), []string{"combo Tab"}) || doneCount.Load() != 1 {
			t.Fatalf("fresh post-invalidation batch failed: keys=%v done=%d", r.skeys.snapshot(), doneCount.Load())
		}
	})
}

func TestFastLoopInvalidatedRaceBeforeDoneRespondNeverFinishesTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFastRig(true)
		r.blockResult = make(chan struct{})
		var doneCount atomic.Int32
		doneCh := make(chan struct{}, 4)
		r.s.OnEvent = func(e Event) {
			if e.Kind == "done" {
				doneCount.Add(1)
				doneCh <- struct{}{}
			}
		}
		executed := make(chan string, 4)
		r.s.OnTiming = func(tm StreamTiming) { executed <- tm.ID }
		r.run(t, true)

		inv := make(chan struct{})
		// Block SendToolResult on k1 so d1 executes into r.results BEFORE respond() handles d1.
		r.events <- fastCall("k1", "key", `{"combo":"Tab"}`, nil, inv)
		r.events <- fastCall("d1", "done", `{}`, nil, inv)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		if got := streamRead(t, executed); got != "k1" {
			t.Fatal(got)
		}
		if got := streamRead(t, executed); got != "d1" {
			t.Fatal(got)
		}

		// Invalidate d1 after execute() ran but before respond() releases it.
		close(inv)
		close(r.blockResult)
		r.expect(t, "k1 true ok", "d1 true ERROR")
		synctest.Wait()
		if doneCount.Load() != 0 {
			t.Fatalf("raced invalidated done finished task: done=%d", doneCount.Load())
		}

		// The task must still be alive and accept the replacement batch.
		r.events <- fastCall("k2", "key", `{"combo":"Escape"}`, nil, nil)
		r.events <- fastCall("d2", "done", `{}`, nil, nil)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		r.expect(t, "k2 true ok", "d2 true ok")
		streamRead(t, doneCh)
		if !slices.Equal(r.skeys.snapshot(), []string{"combo Tab", "combo Escape"}) || doneCount.Load() != 1 {
			t.Fatalf("replacement batch failed: keys=%v done=%d", r.skeys.snapshot(), doneCount.Load())
		}
	})
}

func TestFastLoopPointerPauseBetweenReplyAndTurnEnd(t *testing.T) {
	for _, final := range []bool{true, false} {
		t.Run(fmt.Sprintf("final=%t", final), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newFastRig(true)
				moved := make(chan struct{})
				r.s.PointerActivity = moved
				r.s.OnPause = func(p bool) { _ = r.write(fmt.Sprintf("on-pause %t", p)) }
				r.s.OnEvent = func(e Event) {
					if e.Kind == "reply" || e.Kind == "done" {
						_ = r.write(e.Kind)
					}
				}
				r.s.FreshFrame = func(context.Context) (*screen.Shot, error) {
					s := *r.Latest()
					s.StartedAt, s.TakenAt = time.Now(), time.Now()
					return &s, nil
				}
				r.run(t, true)
				r.events <- stream.Event{Kind: stream.EventReply, Text: "I couldn't complete this step."}
				r.expect(t, "reply")
				moved <- struct{}{}
				r.expect(t, "session-pause true", "on-pause true")
				r.events <- stream.Event{Kind: stream.EventTurnEnd, Final: final}
				if final {
					// The provider stopped recovery. Release once, without
					// taking another picture or waiting for the quiet timer.
					r.expect(t, "on-pause false", "session-pause false", "done")
					time.Sleep(pointerPauseQuiet + time.Millisecond)
					r.text <- "next task"
					r.expect(t, "text next task")
				} else {
					// A provisional or interrupted reply still needs a fresh look.
					time.Sleep(pointerPauseQuiet + time.Millisecond)
					r.expect(t, "frame A", "on-pause false", "session-pause false")
				}
				r.events <- fastCall("key", "key", `{"combo":"Tab"}`, nil, nil)
				r.events <- fastCall("finish", "done", "{}", nil, nil)
				r.expect(t, "key true ok", "finish true ok", "done")
			})
		})
	}
}

func TestFastLoopPointerPauseExtendsTimerAndResumesAfterStaticFreshFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFastRig(true)
		ptrAct := make(chan struct{}, 4)
		r.s.PointerActivity = ptrAct
		var onPauses []bool
		r.s.OnPause = func(p bool) {
			onPauses = append(onPauses, p)
			_ = r.write(fmt.Sprintf("on-pause %t", p))
		}
		var freshCalls atomic.Int32
		r.s.FreshFrame = func(ctx context.Context) (*screen.Shot, error) {
			freshCalls.Add(1)
			// Static screen: identical JPEG bytes as initial frame, but genuinely new post-quiet Shot.
			s := *r.Latest()
			s.StartedAt, s.TakenAt = time.Now(), time.Now()
			return &s, nil
		}
		entered := make(chan struct{})
		r.s.Hands.TypeText = func(ctx context.Context, _ string) error {
			close(entered)
			<-ctx.Done()
			return ctx.Err()
		}
		var doneCount atomic.Int32
		doneCh := make(chan struct{}, 2)
		r.s.OnEvent = func(e Event) {
			if e.Kind == "done" {
				doneCount.Add(1)
				doneCh <- struct{}{}
			}
		}
		r.run(t, true)

		// Start typing with queued Return and done.
		r.events <- fastCall("t1", "type", `{"text":"hello"}`, nil, nil)
		r.events <- fastCall("k1", "key", `{"combo":"Return"}`, nil, nil)
		r.events <- fastCall("d1", "done", `{}`, nil, nil)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		streamRead(t, entered)

		// Physical mouse movement pauses immediately and cancels running + queued work.
		ptrAct <- struct{}{}
		// The session hears of the pause before any result can start another look.
		// Its callback and the results are independent of each other.
		r.expect(t, "session-pause true")
		var results []string
		for range 4 {
			if w := streamRead(t, r.writes); w != "on-pause true" {
				id, out, _ := strings.Cut(w, " true ")
				if !strings.HasPrefix(out, "ERROR:") {
					t.Fatalf("unexpected write during pause: %q", w)
				}
				results = append(results, id)
			}
		}
		if !slices.Equal(results, []string{"t1", "k1", "d1"}) {
			t.Fatalf("cancelled results = %v, want t1 k1 d1 in order", results)
		}
		if len(r.skeys.snapshot()) != 0 || doneCount.Load() != 0 {
			t.Fatalf("paused work ran: keys=%v done=%d", r.skeys.snapshot(), doneCount.Load())
		}

		// Repeated activity at 1.5s extends the 2s quiet timer to 3.5s.
		time.Sleep(1500 * time.Millisecond)
		ptrAct <- struct{}{}
		synctest.Wait()

		// At 2.5s (1s after second movement), must still be paused with no FreshFrame yet.
		time.Sleep(1 * time.Second)
		synctest.Wait()
		if freshCalls.Load() != 0 || len(r.writes) != 0 {
			t.Fatalf("resumed too early: freshCalls=%d writes=%d", freshCalls.Load(), len(r.writes))
		}

		// At 3.5s (2s after second movement), requests FreshFrame, pushes it through
		// normal frame tracker BEFORE OnPause(false) and SetPaused(false).
		time.Sleep(1 * time.Second)
		r.expect(t, "frame A", "on-pause false", "session-pause false")
		if freshCalls.Load() != 1 {
			t.Fatalf("expected 1 FreshFrame call, got %d", freshCalls.Load())
		}

		// Task stayed alive and completes on subsequent actions.
		r.events <- fastCall("k2", "key", `{"combo":"Tab"}`, nil, nil)
		r.events <- fastCall("d2", "done", `{}`, nil, nil)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		r.expect(t, "k2 true ok", "d2 true ok")
		streamRead(t, doneCh)
		if !slices.Equal(onPauses, []bool{true, false}) || !slices.Equal(r.skeys.snapshot(), []string{"combo Tab"}) {
			t.Fatalf("onPauses=%v keys=%v", onPauses, r.skeys.snapshot())
		}
	})
}

func TestFastLoopPointerPauseCancelsExecutingHoldAndReleasesKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFastRig(true)
		r.skeys.holdStarted = make(chan string, 1)
		r.skeys.holdEnded = make(chan string, 1)
		ptrAct := make(chan struct{}, 2)
		r.s.PointerActivity = ptrAct
		r.s.FreshFrame = func(context.Context) (*screen.Shot, error) {
			s := *r.Latest()
			s.JPEG = []byte("after-hold-pause")
			s.StartedAt, s.TakenAt = time.Now(), time.Now()
			return &s, nil
		}
		r.startRun(t, true)

		r.events <- fastCall("h1", "hold_key", `{"combo":"w","ms":5000}`, nil, nil)
		r.events <- fastCall("k1", "key", `{"combo":"Return"}`, nil, nil)
		r.events <- fastCall("d1", "done", `{}`, nil, nil)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}

		if got := streamRead(t, r.skeys.holdStarted); got != "w" {
			t.Fatal(got)
		}
		// Pause while key hold is active: hold cancels and releases immediately, queued Return & done drop.
		ptrAct <- struct{}{}
		if got := streamRead(t, r.skeys.holdEnded); got != "w" {
			t.Fatal(got)
		}
		r.expect(t, "session-pause true", "h1 true ERROR", "k1 true ERROR", "d1 true ERROR")
		if got := r.skeys.snapshot(); !slices.Equal(got, []string{"hold-start w", "hold-release w"}) {
			t.Fatalf("unexpected keys after paused hold: %v", got)
		}

		// After 2s quiet, fresh frame arrives before unpausing.
		time.Sleep(2 * time.Second)
		r.expect(t, "frame after-hold-pause", "session-pause false")
	})
}

func TestFastLoopPointerPauseNeverResumesFromStaleOrFailedFrame(t *testing.T) {
	t.Run("transient FreshFrame error retries and resumes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newFastRig(true)
			ptrAct := make(chan struct{}, 2)
			r.s.PointerActivity = ptrAct
			var attempts atomic.Int32
			r.s.FreshFrame = func(context.Context) (*screen.Shot, error) {
				if attempts.Add(1) == 1 {
					return nil, errors.New("temporary wayland error")
				}
				s := *r.Latest()
				s.JPEG = []byte("fresh-after-retry")
				s.StartedAt, s.TakenAt = time.Now(), time.Now()
				return &s, nil
			}
			r.run(t, true)
			ptrAct <- struct{}{}
			r.expect(t, "session-pause true")
			time.Sleep(2*time.Second + resumeCaptureRetry)
			r.expect(t, "frame fresh-after-retry", "session-pause false")
			if attempts.Load() != 2 {
				t.Fatalf("expected 2 FreshFrame attempts, got %d", attempts.Load())
			}
		})
	})

	t.Run("persistent FreshFrame failure reports error and never unpauses", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newFastRig(true)
			ptrAct := make(chan struct{}, 2)
			r.s.PointerActivity = ptrAct
			wantErr := errors.New("capture broken")
			r.s.FreshFrame = func(context.Context) (*screen.Shot, error) {
				return nil, wantErr
			}
			_, done := r.run(t, true)
			ptrAct <- struct{}{}
			r.expect(t, "session-pause true")
			time.Sleep(3 * time.Second)
			err := streamRead(t, done)
			if !errors.Is(err, wantErr) {
				t.Fatalf("expected %v, got %v", wantErr, err)
			}
			for len(r.writes) > 0 {
				if w := <-r.writes; w == "session-pause false" {
					t.Fatal("unpaused after failed FreshFrame")
				}
			}
		})
	})

	t.Run("stale pre-quiet snapshot never resumes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newFastRig(true)
			ptrAct := make(chan struct{}, 2)
			r.s.PointerActivity = ptrAct
			staleShot := *r.Latest() // captured BEFORE pause quiet ended
			r.s.FreshFrame = func(context.Context) (*screen.Shot, error) {
				cp := staleShot
				return &cp, nil
			}
			_, done := r.run(t, true)
			ptrAct <- struct{}{}
			r.expect(t, "session-pause true")
			time.Sleep(3 * time.Second)
			err := streamRead(t, done)
			if err == nil {
				t.Fatal("expected error when FreshFrame only returns stale pre-quiet shot")
			}
			for len(r.writes) > 0 {
				if w := <-r.writes; w == "session-pause false" {
					t.Fatal("unpaused from stale pre-quiet shot")
				}
			}
		})
	})

	t.Run("static screen without FreshFrame fails closed without deadlock or stale resume", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newFastRig(true)
			ptrAct := make(chan struct{}, 2)
			r.s.PointerActivity = ptrAct
			_, done := r.run(t, true)
			ptrAct <- struct{}{}
			r.expect(t, "session-pause true")
			time.Sleep(3 * time.Second)
			err := streamRead(t, done)
			if err == nil {
				t.Fatal("expected error when no post-quiet frame arrives")
			}
			for len(r.writes) > 0 {
				if w := <-r.writes; w == "session-pause false" {
					t.Fatal("unpaused from stale Screen.Latest() on static screen")
				}
			}
		})
	})
}

func TestFastLoopPointerPauseCanceledTasksNeverResume(t *testing.T) {
	for _, mode := range []string{"ctx-cancel", "voice-stop", "tool-cancel"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newFastRig(true)
				ptrAct := make(chan struct{}, 2)
				r.s.PointerActivity = ptrAct
				var freshCalls atomic.Int32
				r.s.FreshFrame = func(context.Context) (*screen.Shot, error) {
					freshCalls.Add(1)
					s := *r.Latest()
					s.StartedAt, s.TakenAt = time.Now(), time.Now()
					return &s, nil
				}
				var unpaused atomic.Int32
				r.s.OnPause = func(p bool) {
					if !p {
						unpaused.Add(1)
					}
				}
				cancel, done := r.run(t, true)
				ptrAct <- struct{}{}
				r.expect(t, "session-pause true")
				time.Sleep(500 * time.Millisecond)

				switch mode {
				case "ctx-cancel":
					cancel(context.Canceled)
					if err := streamRead(t, done); !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
				case "voice-stop":
					r.events <- stream.Event{Kind: stream.EventTranscript, Text: "stop", Final: true}
					if err := streamRead(t, done); !errors.Is(err, ErrVoiceStop) {
						t.Fatal(err)
					}
				case "tool-cancel":
					r.events <- stream.Event{Kind: stream.EventToolCancel}
					time.Sleep(5 * time.Second)
					synctest.Wait()
					cancel(nil)
					streamRead(t, done)
				}

				if freshCalls.Load() != 0 || unpaused.Load() != 0 {
					t.Fatalf("canceled task resumed: freshCalls=%d unpaused=%d", freshCalls.Load(), unpaused.Load())
				}
				for len(r.writes) > 0 {
					if w := <-r.writes; w == "session-pause false" {
						t.Fatal("SetPaused(false) called on canceled task")
					}
				}
			})
		})
	}
}

func TestFastLoopPointerActivityDuringInFlightFreshFrameExtendsQuiet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFastRig(true)
		ptrAct := make(chan struct{}, 4)
		r.s.PointerActivity = ptrAct
		firstEntered := make(chan struct{})
		firstCancelled := make(chan struct{})
		var calls atomic.Int32
		r.s.FreshFrame = func(ctx context.Context) (*screen.Shot, error) {
			if calls.Add(1) == 1 {
				close(firstEntered)
				<-ctx.Done()
				close(firstCancelled)
				return nil, ctx.Err()
			}
			s := *r.Latest()
			s.JPEG = []byte("after-second-quiet")
			s.StartedAt, s.TakenAt = time.Now(), time.Now()
			return &s, nil
		}
		r.run(t, true)

		ptrAct <- struct{}{}
		r.expect(t, "session-pause true")
		time.Sleep(2 * time.Second)
		streamRead(t, firstEntered)

		// Mouse moves again while FreshFrame is in flight.
		ptrAct <- struct{}{}
		streamRead(t, firstCancelled)
		synctest.Wait()
		if len(r.writes) != 0 {
			t.Fatalf("unexpected write during re-extended pause: %q", <-r.writes)
		}

		time.Sleep(2 * time.Second)
		r.expect(t, "frame after-second-quiet", "session-pause false")
	})
}

func TestFastLoopMonitorActionRefreshesNewDisplayAndDropsBatchTail(t *testing.T) {
	t.Run("different pixels", func(t *testing.T) { testFastLoopMonitorAction(t, 210) })
	t.Run("same pixels", func(t *testing.T) { testFastLoopMonitorAction(t, 120) })
}

func testFastLoopMonitorAction(t *testing.T, shade2 uint8) {
	synctest.Test(t, func(t *testing.T) {
		r := newFastRig(true)
		mon1 := hypr.Monitor{ID: 1, Name: "DP-1", Width: 2560, Height: 1440, Scale: 2, X: 0, Y: 0, Focused: true}
		mon2 := hypr.Monitor{ID: 2, Name: "DP-2", Width: 1920, Height: 1080, Scale: 1, X: 2560, Y: 0, Focused: false}
		shot1 := &screen.Shot{
			JPEG: encodeSolidJPEG(t, 320, 180, 120), Width: 320, Height: 180,
			Monitor: mon1, StartedAt: time.Now(), TakenAt: time.Now(),
		}
		r.latest.Store(shot1)

		var monMu sync.Mutex
		focusedName := "DP-1"
		r.s.Hands.Monitors = func() ([]hypr.Monitor, error) {
			monMu.Lock()
			defer monMu.Unlock()
			m1, m2 := mon1, mon2
			m1.Focused = focusedName == "DP-1"
			m2.Focused = focusedName == "DP-2"
			return []hypr.Monitor{m1, m2}, nil
		}
		r.s.Hands.FocusMonitor = func(_ context.Context, name string) error {
			monMu.Lock()
			focusedName = name
			monMu.Unlock()
			return nil
		}

		shot2JPEG := encodeSolidJPEG(t, 320, 180, shade2)
		mon2Focused := mon2
		mon2Focused.Focused = true
		r.s.FreshFrame = func(context.Context) (*screen.Shot, error) {
			time.Sleep(time.Millisecond)
			s := &screen.Shot{
				JPEG: shot2JPEG, Width: 320, Height: 180,
				Monitor: mon2Focused, StartedAt: time.Now(), TakenAt: time.Now(),
			}
			r.latest.Store(s)
			return s, nil
		}

		var doneCount atomic.Int32
		doneCh := make(chan struct{}, 2)
		r.s.OnEvent = func(e Event) {
			if e.Kind == "done" {
				doneCount.Add(1)
				doneCh <- struct{}{}
			}
		}
		r.startRun(t, true)
		r.events <- fastCall("m1", "monitor", `{"target":"DP-2"}`, shot1.JPEG, nil)
		r.events <- fastCall("c1", "click", clickArgs, shot1.JPEG, nil)
		r.events <- fastCall("d1", "done", `{}`, shot1.JPEG, nil)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}

		// Fresh frame of mon2 must be sent STRICTLY BEFORE monitor's ACK!
		r.expect(t, "frame "+string(shot2JPEG))
		monAck := streamRead(t, r.writes)
		if !strings.HasPrefix(monAck, "m1 true focused monitor") {
			t.Fatalf("unexpected monitor ack: %q", monAck)
		}
		r.expect(t, "c1 true ERROR", "d1 true ERROR")
		if len(r.skeys.snapshot()) != 0 || doneCount.Load() != 0 {
			t.Fatalf("same-batch tail after monitor ran: keys=%v done=%d", r.skeys.snapshot(), doneCount.Load())
		}

		// A stale buffered frame from mon1 must not overwrite mon2.
		stale := *shot1
		stale.JPEG = []byte("stale-mon1")
		r.frames <- &stale
		synctest.Wait()
		if len(r.writes) != 0 {
			t.Fatalf("stale mon1 frame sent after switch: %q", <-r.writes)
		}

		// Clicking on mon2 using mon2's exact e.Frame lands on mon2 coordinates.
		r.events <- fastCall("c2", "click", `{"x":500,"y":500}`, shot2JPEG, nil)
		r.events <- fastCall("d2", "done", `{}`, shot2JPEG, nil)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		r.expect(t, "c2 true ok", "d2 true ok")
		streamRead(t, doneCh)
		if x, y, _ := r.ptr.CursorPos(); x != 2560+960 || y != 540 {
			t.Fatalf("expected click on mon2 at 3520,540, got %g,%g", x, y)
		}
	})
}

func TestFastLoopPointClickSawExactFrameAndFailClosed(t *testing.T) {
	t.Run("exact e.Frame JPEG with matching metadata", func(t *testing.T) {
		r := newFastRig(true)
		mon := hypr.Monitor{ID: 1, Name: "DP-1", Width: 2560, Height: 1440, Scale: 2, X: 0, Y: 0, Focused: true}
		jpegA := encodeSolidJPEG(t, 320, 180, 140)
		jpegB := encodeSolidJPEG(t, 320, 180, 200)
		shotA := &screen.Shot{JPEG: jpegA, Width: 320, Height: 180, Monitor: mon, StartedAt: time.Now(), TakenAt: time.Now()}
		r.latest.Store(shotA)
		r.s.GroundClicks = true
		r.s.CapturePoint = func(_ context.Context, m hypr.Monitor) (*screen.Shot, error) {
			return &screen.Shot{JPEG: jpegA, Width: 320, Height: 180, Monitor: m, StartedAt: time.Now(), TakenAt: time.Now()}, nil
		}
		r.startRun(t, true)

		// Advance latest frame to B, but click referencing exact older Frame A.
		shotB := &screen.Shot{JPEG: jpegB, Width: 320, Height: 180, Monitor: mon, StartedAt: time.Now().Add(time.Millisecond), TakenAt: time.Now().Add(time.Millisecond)}
		r.latest.Store(shotB)
		r.frames <- shotB
		r.expect(t, "frame "+string(jpegB))

		r.events <- fastCall("c1", "click", `{"x":500,"y":500}`, jpegA, nil)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		r.expect(t, "c1 true click dispatched")
		if len(r.skeys.snapshot()) != 1 {
			t.Fatalf("expected click dispatched on exact e.Frame A, keys=%v", r.skeys.snapshot())
		}
	})

	for _, tc := range []struct {
		name      string
		ambiguous bool
		frame     []byte
	}{
		{"nil frame", false, nil},
		{"unknown frame", false, []byte("never-sent")},
		{"ambiguous frame across outputs", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newFastRig(true)
			mon1 := hypr.Monitor{ID: 1, Name: "DP-1", Width: 2560, Height: 1440, Scale: 2, X: 0, Y: 0}
			mon2 := hypr.Monitor{ID: 2, Name: "DP-2", Width: 1920, Height: 1080, Scale: 1, X: 2560, Y: 0}
			shared := encodeSolidJPEG(t, 320, 180, 150)
			shot1 := &screen.Shot{JPEG: shared, Width: 320, Height: 180, Monitor: mon1, StartedAt: time.Now(), TakenAt: time.Now()}
			r.latest.Store(shot1)
			r.startRun(t, true)

			frameArg := tc.frame
			if tc.ambiguous {
				shot2 := &screen.Shot{JPEG: shared, Width: 320, Height: 180, Monitor: mon2, StartedAt: time.Now().Add(time.Millisecond), TakenAt: time.Now().Add(time.Millisecond)}
				r.latest.Store(shot2)
				r.frames <- shot2
				r.expect(t, "frame "+string(shared))
				frameArg = shared
			}

			r.events <- fastCall("c1", "click", `{"x":500,"y":500}`, frameArg, nil)
			r.events <- stream.Event{Kind: stream.EventTurnEnd}
			r.expect(t, "c1 true ERROR")
			if len(r.skeys.snapshot()) != 0 {
				t.Fatalf("click did not fail closed for %s: %v", tc.name, r.skeys.snapshot())
			}
		})
	}
}

func TestFastLoopLiveSpeechUncappedScreenLooksAndDirectFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFastLiveRig()
		r.run(t, false)
		r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "v1"}
		r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "v1", Text: "click Ready when it appears"}

		req := streamRead(t, r.requests)
		// During the active revision, new frames go to SendFrame directly without
		// spamming frame-only UpdateLive calls.
		s1 := *r.Latest()
		s1.JPEG, s1.StartedAt, s1.TakenAt = []byte("during-rev"), time.Now().Add(time.Millisecond), time.Now().Add(time.Millisecond)
		r.latest.Store(&s1)
		r.frames <- &s1
		r.expect(t, "frame during-rev")
		synctest.Wait()
		if len(r.updatesLive) != 0 {
			t.Fatalf("fast mode sent frame-only UpdateLive during active revision: %+v", <-r.updatesLive)
		}

		// Yield and release revision via EventTurnEnd: "during-rev" triggers the next look immediately.
		r.events <- stream.Event{Kind: stream.EventToolCall, ID: "y0", Name: "yield", Args: json.RawMessage(`{}`), Live: req.Revision, MoreInBatch: true}
		r.events <- stream.Event{Kind: stream.EventTurnEnd, Live: req.Revision}
		r.expect(t, "y0 true ok")

		reqDuring := streamRead(t, r.requests)
		if string(reqDuring.JPEG) != "during-rev" {
			t.Fatalf("expected queued during-rev frame, got %q", reqDuring.JPEG)
		}
		r.events <- stream.Event{Kind: stream.EventToolCall, ID: "yd", Name: "yield", Args: json.RawMessage(`{}`), Live: reqDuring.Revision, MoreInBatch: true}
		r.events <- stream.Event{Kind: stream.EventTurnEnd, Live: reqDuring.Revision}
		r.expect(t, "yd true ok")

		// 5 MORE consecutive changed frames must ALL trigger new live looks (6 total, never capped at 2).
		for i := range 5 {
			frameName := fmt.Sprintf("page-%d", i+1)
			s := *r.Latest()
			s.JPEG = []byte(frameName)
			s.StartedAt = time.Now().Add(time.Duration(i+2) * time.Millisecond)
			s.TakenAt = s.StartedAt
			r.latest.Store(&s)
			r.frames <- &s
			r.expect(t, "frame "+frameName)

			next := streamRead(t, r.requests)
			if string(next.JPEG) != frameName {
				t.Fatalf("look %d got frame %q, want %q", i+1, next.JPEG, frameName)
			}
			// Identical heartbeat frame after yielding must NOT trigger another look.
			id := fmt.Sprintf("y%d", i+1)
			r.events <- stream.Event{Kind: stream.EventToolCall, ID: id, Name: "yield", Args: json.RawMessage(`{}`), Live: next.Revision, MoreInBatch: true}
			r.events <- stream.Event{Kind: stream.EventTurnEnd, Live: next.Revision}
			r.expect(t, id+" true ok")
			synctest.Wait()

			hb := s
			hb.StartedAt = s.StartedAt.Add(time.Microsecond)
			hb.TakenAt = hb.StartedAt
			r.frames <- &hb
			r.expect(t, "frame "+frameName)
			synctest.Wait()
			if len(r.requests) != 0 {
				t.Fatalf("heartbeat frame triggered spurious look after %s", frameName)
			}
		}
	})
}

func TestFastLoopSpeechCorrectionAfterCommittedCaption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFastLiveRig()
		r.run(t, false)
		r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u1"}
		r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u1", Text: "Press F1"}
		req := streamRead(t, r.requests)

		// Commit speech BEFORE any tool call arrives (t.called == false, t.revision != 0).
		r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u1"}
		r.events <- stream.Event{Kind: stream.EventTranscript, ID: "u1", Text: "Press F12", Words: "Press F12", Final: true}
		synctest.Wait()

		// A stale F1 call arriving for the committed live revision must be invalidated and never pressed.
		r.events <- stream.Event{Kind: stream.EventToolCall, ID: "old", Name: "key", Args: json.RawMessage(`{"combo":"F1"}`), Live: req.Revision, MoreInBatch: true}
		r.events <- stream.Event{Kind: stream.EventTurnEnd, Live: req.Revision}
		r.expect(t, "old true ERROR")
		if len(r.skeys.snapshot()) != 0 {
			t.Fatalf("stale F1 executed after committed caption correction: %v", r.skeys.snapshot())
		}
	})
}

func TestFastLoopDurationWaitShellSleepGuardAndProvisionalTenSeconds(t *testing.T) {
	t.Run("rejects unrequested timed wait and shell sleep", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newFastRig(true)
			var ranShell atomic.Int32
			r.s.Hands.Run = func(context.Context, string, ...string) (string, error) {
				ranShell.Add(1)
				return "ok", nil
			}
			r.run(t, false)
			r.text <- "Wait until the Ready button appears and click the second option"
			r.expect(t, "text Wait until the Ready button appears and click the second option")

			// Unrequested wait MS must be rejected immediately and drop queued click/done.
			start := time.Now()
			r.events <- fastCall("w1", "wait", `{"mode":"time","max_seconds":5}`, nil, nil)
			r.events <- fastCall("c1", "key", `{"combo":"Return"}`, nil, nil)
			r.events <- fastCall("d1", "done", `{}`, nil, nil)
			r.events <- stream.Event{Kind: stream.EventTurnEnd}
			r.expect(t, "w1 true ERROR", "c1 true ERROR", "d1 true ERROR")
			if time.Since(start) > 0 {
				t.Fatalf("unrequested wait slept for %s", time.Since(start))
			}

			// Unrequested shell sleep must also be rejected consistently without invoking bash.
			r.events <- fastCall("s1", "shell", `{"command":"sleep 3"}`, nil, nil)
			r.events <- stream.Event{Kind: stream.EventTurnEnd}
			r.expect(t, "s1 true ERROR")

			// Compound shell sleep must also be rejected without invoking bash.
			r.events <- fastCall("s2", "shell", `{"command":"sleep 1 && echo hi"}`, nil, nil)
			r.events <- stream.Event{Kind: stream.EventTurnEnd}
			r.expect(t, "s2 true ERROR")

			// Normal shell command mentioning sleep as an argument still works.
			r.events <- fastCall("s3", "shell", `{"command":"echo sleep 5"}`, nil, nil)
			r.events <- stream.Event{Kind: stream.EventTurnEnd}
			r.expect(t, "s3 true ok")

			if ranShell.Load() != 1 || len(r.skeys.snapshot()) != 0 {
				t.Fatalf("shell runs=%d keys=%v", ranShell.Load(), r.skeys.snapshot())
			}
		})
	})

	t.Run("provisional wait ten seconds completes full duration before final caption", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newFastLiveRig()
			var doneCount atomic.Int32
			doneCh := make(chan struct{}, 2)
			r.s.OnEvent = func(e Event) {
				if e.Kind == "done" {
					doneCount.Add(1)
					doneCh <- struct{}{}
				}
			}
			r.run(t, false)

			// Spoken request commits with live caption while final transcript is still withheld.
			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u1"}
			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u1", Text: "Wait ten seconds and press Tab"}
			req := streamRead(t, r.requests)
			r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u1"}
			r.events <- stream.Event{Kind: stream.EventTurnEnd, Live: req.Revision}
			r.expect(t, `final u1 [] ""`)

			// Session starts provisional round (Live==0, Stale==true) before final arrives.
			start := time.Now()
			w := fastCall("w1", "wait", `{"mode":"time","max_seconds":10}`, nil, nil)
			w.Stale = true
			w.Asked = "Wait ten seconds and press Tab"
			k := fastCall("k1", "key", `{"combo":"Tab"}`, nil, nil)
			k.Stale = true
			k.Asked = "Wait ten seconds and press Tab"
			r.events <- w
			r.events <- k
			r.events <- stream.Event{Kind: stream.EventTurnEnd}

			// Matching final arrives 1s into the wait: must NOT abort the 10s wait!
			time.Sleep(time.Second)
			r.events <- stream.Event{Kind: stream.EventTranscript, ID: "u1", Text: "Wait ten seconds and press Tab.", Words: "Wait ten seconds and press Tab.", Final: true}
			synctest.Wait()
			if len(r.writes) != 0 || len(r.skeys.snapshot()) != 0 {
				t.Fatalf("provisional 10s wait ended early at %s: writes=%d keys=%v", time.Since(start), len(r.writes), r.skeys.snapshot())
			}

			// Wait finishes at 10s and then presses Tab.
			time.Sleep(9 * time.Second)
			r.expect(t, "w1 true Waited 10 s.", "k1 true ok")
			if took := time.Since(start); took < 10*time.Second {
				t.Fatalf("wait finished early: %s", took)
			}
			if !slices.Equal(r.skeys.snapshot(), []string{"combo Tab"}) {
				t.Fatalf("expected Tab after wait, got %v", r.skeys.snapshot())
			}
			// Final silent TurnEnd completes cleanly once.
			r.events <- stream.Event{Kind: stream.EventTurnEnd}
			streamRead(t, doneCh)
			if doneCount.Load() != 1 {
				t.Fatalf("expected 1 done, got %d", doneCount.Load())
			}
		})
	})

	t.Run("requested shell sleep translates consistently to timed wait without bash", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newFastRig(true)
			r.s.Hands.Run = func(context.Context, string, ...string) (string, error) {
				t.Error("shell sleep unexpectedly invoked bash")
				return "", nil
			}
			r.run(t, false)
			r.text <- "Wait 10 seconds and press Escape"
			r.expect(t, "text Wait 10 seconds and press Escape")

			start := time.Now()
			r.events <- fastCall("s1", "shell", `{"command":"sleep 10"}`, nil, nil)
			r.events <- fastCall("k1", "key", `{"combo":"Escape"}`, nil, nil)
			r.events <- stream.Event{Kind: stream.EventTurnEnd}

			time.Sleep(5 * time.Second)
			synctest.Wait()
			if len(r.writes) != 0 || len(r.skeys.snapshot()) != 0 {
				t.Fatalf("translated 10s sleep finished early at %s", time.Since(start))
			}
			time.Sleep(5 * time.Second)
			r.expect(t, "s1 true Waited 10 s.", "k1 true ok")
			if !slices.Equal(r.skeys.snapshot(), []string{"combo Escape"}) {
				t.Fatalf("keys=%v", r.skeys.snapshot())
			}
		})
	})
}

func TestRequestsDurationClassification(t *testing.T) {
	yes := []string{
		"Wait ten seconds and click Save",
		"wait 10 seconds",
		"wait 10s",
		"wait 500ms",
		"wait 1.5 minutes",
		"wait a second and click Save",
		"pause for one second",
		"wait half a minute",
		"wait an hour",
		"in 3 seconds press Return",
		"wait twenty-five seconds",
	}
	for _, s := range yes {
		if !requestsDuration(s) {
			t.Errorf("requestsDuration(%q) = false, want true", s)
		}
	}
	no := []string{
		"",
		"Wait until the Ready button appears, click it",
		"Wait for the page to load and click Submit",
		"Click the second button",
		"Open a second browser window",
		"Open GitHub and go to my pull requests",
		"Open meeting minutes",
		"Scroll down to the second section",
		"Press F1",
	}
	for _, s := range no {
		if requestsDuration(s) {
			t.Errorf("requestsDuration(%q) = true, want false", s)
		}
	}
}
