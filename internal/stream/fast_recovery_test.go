package stream

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const stepRejected = "ERROR: the target changed before the click"

func TestSameStep(t *testing.T) {
	for _, c := range []struct {
		name string
		a, b Event
		want bool
	}{
		{"nearby and relabelled", call("click", `{"x":500,"y":300,"label":"Save"}`), call("click", `{"x":504,"y":297,"label":"Save file"}`), true},
		{"another place", call("click", `{"x":500,"y":300,"label":"Delete"}`), call("click", `{"x":500,"y":340,"label":"Delete"}`), false},
		{"another button", call("click", `{"x":500,"y":300}`), call("click", `{"x":500,"y":300,"button":"right"}`), false},
		{"another key", call("key", `{"combo":"Tab"}`), call("key", `{"combo":"Return"}`), false},
		{"same key", call("key", `{"combo":"Tab"}`), call("key", `{"combo":"Tab"}`), true},
		{"cut text", call("type", `{"text":"hel"}`), call("type", `{"text":"hello"}`), true},
		{"another text", call("type", `{"text":"hello"}`), call("type", `{"text":"help"}`), false},
		{"unknown text", call("type", ``), call("type", `{"text":"hello"}`), false},
		{"without arguments", call("monitors", `{}`), call("monitors", ``), true},
	} {
		if sameStep(c.a, c.b) != c.want || sameStep(c.b, c.a) != c.want {
			t.Errorf("%s: want %v", c.name, c.want)
		}
	}
}

// batchOf builds a finished batch from a command line and its result each.
func batchOf(asked string, steps ...string) *fastBatch {
	b := &fastBatch{asked: asked}
	for i := 0; i < len(steps); i += 2 {
		e := Event{Name: steps[i]}
		if steps[i] != "monitors" {
			var err error
			if e, err = testFastParser(steps[i]); err != nil {
				panic(err)
			}
		}
		b.records = append(b.records, fastActionRecord{call: e, result: steps[i+1], done: true})
	}
	return b
}

func TestFastRecoveryCounts(t *testing.T) {
	save := []string{"click Save", stepRejected}
	lead := append([]string{"key Tab", "ok"}, save...)
	cut := []string{"click Save", "ERROR: " + CutPaused}
	for _, c := range []struct {
		name    string
		batches [][]string
		efforts string
		spent   bool
	}{
		{"same step", [][]string{save, save, save}, "low medium low", true},
		{"repeated lead-in", [][]string{lead, lead, lead}, "low medium low", true},
		{"new step before it", [][]string{save, lead}, "low low", false},
		{"success in between", [][]string{save, save, {"key Tab", "ok"}, save}, "low medium low low", false},
		{"other step", [][]string{save, {"click Cancel", stepRejected}}, "low low", false},
		{"alternating", [][]string{save, {"click Cancel", stepRejected}, save, {"click Cancel", stepRejected}, save}, "low low medium medium low", true},
		{"cut by the user", [][]string{save, cut, cut, cut}, "low low low low", false},
		{"looking around", [][]string{save, {"monitors", "one"}, save}, "low low medium", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var r fastRecovery
			var got []string
			for _, b := range c.batches {
				got = append(got, r.record(batchOf("save it", b...)))
			}
			if have := strings.Join(got, " "); have != c.efforts {
				t.Errorf("efforts %q, want %q", have, c.efforts)
			}
			if r.spent("save it") != c.spent {
				t.Errorf("spent = %v", !c.spent)
			}
			if r.spent("save it as a copy") {
				t.Error("failures carried over to other words")
			}
		})
	}
}

// stuckOn lets the same click fail until just before the last attempt.
func (r *fastRig) stuckOn(result string) {
	r.Helper()
	for i := range 2 {
		d := r.look(does("", "click Save"))
		if i == 1 {
			wantNone(r.T, "second try", lastMessage(r.T, d.request.Input), fastRetryNudge)
		}
		r.effort("low")
		r.ran("click", result)
	}
}

func TestFastLoopEndsAfterThreeFailures(t *testing.T) {
	for _, result := range []string{stepRejected, "ok"} { // "ok" with a still screen
		t.Run(result, func(t *testing.T) {
			r := newFastRig(t)
			if err := r.s.SendText(r.s.ctx, "save it"); err != nil {
				t.Fatal(err)
			}
			r.stuckOn(result)
			wantAll(t, "third try", lastMessage(t, r.look(does("", "click Save")).request.Input), fastRetryNudge)
			r.effort("medium")
			r.ran("click", result)
			if e := fastWaitEvent(t, r.s, EventReply); e.Text != fastBlocked {
				t.Fatalf("reply %q", e.Text)
			}
			if e := fastWaitEvent(t, r.s, EventTurnEnd); !e.Final {
				t.Fatal("the end is not marked as final")
			}
			r.frame("moved")
			r.noLook("gave up")
			if !r.finished() {
				t.Fatal("not finished")
			}
		})
	}
}

// Another way that works puts the request back to low.
func TestFastLoopAlternativeResetsRecovery(t *testing.T) {
	r := newFastRig(t)
	if err := r.s.SendText(r.s.ctx, "save it"); err != nil {
		t.Fatal(err)
	}
	r.stuckOn(stepRejected)
	r.look(does("", "key ctrl+s"))
	r.effort("medium")
	e := fastWaitEvent(t, r.s, EventToolCall)
	r.frame("saved")
	r.ack(e, "ok")
	r.look(does("", "click Save"))
	r.effort("low")
	r.ran("click", stepRejected)
	r.nextEffort("low")
}

// A slow reaction to a click is progress, though it looked like none.
func TestFastLoopLateScreenChangeIsProgress(t *testing.T) {
	r := newFastRig(t)
	if err := r.s.SendText(r.s.ctx, "save it"); err != nil {
		t.Fatal(err)
	}
	r.stuckOn("ok")
	r.look(waits)
	r.effort("medium")
	// The one-time nudge runs after the stalled wait; answering wait again leaves it watching.
	r.look(waits)
	r.effort("low")
	r.frame("dialog")
	r.look(does("", "click Save"))
	r.effort("none")
	r.ran("click", stepRejected)
	r.nextEffort("low")
}

// A wait after a failure means there is nothing to fix right now. Watching a
// moving screen must not go on at the raised effort.
func TestFastLoopWatchesAtInstantAfterWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := scriptLooks(t)
		p.moveScreen()
		p.must(p.SendText(p.ctx, "save it"))
		first := receive(t, p.looks)
		first.answer <- wireResult{out: does("", "click Save")(first.decision)}
		receive(t, p.ended)
		e := fastWaitEvent(t, p.openAISession, EventToolCall)
		p.must(p.SendToolResult(p.ctx, e.ID, e.Name, stepRejected, true))
		// The one after the failure, and the one that questions its wait.
		for range 2 {
			low := receive(t, p.looks)
			if lookEffort(low) != fastEffortLow {
				t.Fatalf("effort %q after a failure", lookEffort(low))
			}
			p.yield(low)
		}
		watched := 0
		for range 3 {
			p.moveScreen()
			time.Sleep(4 * fastLookInterval)
			for synctest.Wait(); len(p.looks) > 0; synctest.Wait() {
				l := <-p.looks
				if lookEffort(l) != fastEffortNone {
					t.Fatalf("watching at %q", lookEffort(l))
				}
				p.yield(l)
				watched++
			}
		}
		if watched == 0 {
			t.Fatal("stopped watching")
		}
	})
}

// Until the final transcript confirms the words, a stuck request only waits.
func TestFastLoopStuckBeforeFinalTranscript(t *testing.T) {
	for _, final := range []string{"click Save.", "click Cancel"} {
		t.Run(final, func(t *testing.T) {
			r := newFastRig(t)
			r.speak("a")
			r.s.heardLive("a", "click Save")
			r.stopTalking("a")
			r.handOff("a", "", "")
			r.stuckOn(stepRejected)
			r.look(does("", "click Save"))
			r.effort("medium")
			r.ran("click", stepRejected)
			r.noLook("stuck")
			if r.finished() {
				t.Fatal("finished before the final transcript")
			}
			fastSpeakFinal(t, r.s, "a", final)
			if final == "click Cancel" {
				r.look(waits)
				r.effort("low")
				return
			}
			fastWaitEvent(t, r.s, EventReply)
			if e := fastWaitEvent(t, r.s, EventTurnEnd); !e.Final || !r.finished() {
				t.Fatal("did not end")
			}
		})
	}
}

func TestSubtleKeysDoNotStallOrStrike(t *testing.T) {
	for _, combo := range []string{"ctrl+c", "ctrl+shift+c", "super+c", "ctrl+Insert"} {
		t.Run("copy/"+combo, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := scriptLooks(t)
				p.must(p.SendFrame(p.ctx, []byte("same")))
				p.must(p.SendText(p.ctx, "copy selection"))
				for range 3 {
					l := receive(t, p.looks)
					if lookEffort(l) != fastEffortLow {
						t.Fatalf("%s escalated to %q", combo, lookEffort(l))
					}
					ev := call("key", `{"combo":"`+combo+`"}`)
					p.end(l, calls(ev)(l.decision), nil)
					got := fastWaitEvent(t, p.openAISession, EventToolCall)
					fastWaitEvent(t, p.openAISession, EventTurnEnd)
					t0 := time.Now()
					p.must(p.SendToolResult(p.ctx, got.ID, got.Name, "ok", true))
					synctest.Wait()
					select {
					case next := <-p.looks:
						if waited := time.Since(t0); waited >= fastRecoveryDelay {
							t.Fatalf("%s stalled for %s", combo, waited)
						}
						p.looks <- next
					default:
						t.Fatalf("%s did not look immediately on unchanged screen", combo)
					}
				}
				p.mu.Lock()
				strikes := len(p.turn.recovery.failed)
				finished := p.turn.finished
				p.mu.Unlock()
				if strikes != 0 || finished {
					t.Fatalf("%s recorded strikes=%d finished=%v", combo, strikes, finished)
				}
			})
		})
	}

	t.Run("caret/Down_waits_for_80ms_frame_change", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := scriptLooks(t)
			p.must(p.SendFrame(p.ctx, []byte("before")))
			p.must(p.SendText(p.ctx, "move down in the list"))
			l := receive(t, p.looks)
			ev := call("key", `{"combo":"Down"}`)
			p.end(l, calls(ev)(l.decision), nil)
			got := fastWaitEvent(t, p.openAISession, EventToolCall)
			fastWaitEvent(t, p.openAISession, EventTurnEnd)
			p.must(p.SendToolResult(p.ctx, got.ID, got.Name, "ok", true))
			synctest.Wait()
			if len(p.looks) != 0 {
				t.Fatal("key Down looked immediately on pre-press frame instead of waiting for change")
			}
			time.Sleep(80 * time.Millisecond)
			p.must(p.SendFrame(p.ctx, []byte("after-down")))
			synctest.Wait()
			next := receive(t, p.looks)
			if string(next.jpeg) != "after-down" {
				t.Fatalf("got frame %q, want after-down", next.jpeg)
			}
			p.mu.Lock()
			strikes := len(p.turn.recovery.failed)
			p.mu.Unlock()
			if strikes != 0 {
				t.Fatalf("strikes = %d, want 0", strikes)
			}
		})
	})

	for _, combo := range []string{"Left", "Right", "Up", "Down", "Home", "End", "ctrl+Left"} {
		t.Run("caret_no_change/"+combo, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := scriptLooks(t)
				p.must(p.SendFrame(p.ctx, []byte("same")))
				p.must(p.SendText(p.ctx, "move caret"))
				for range 3 {
					l := receive(t, p.looks)
					if lookEffort(l) != fastEffortLow {
						t.Fatalf("%s escalated to %q", combo, lookEffort(l))
					}
					ev := call("key", `{"combo":"`+combo+`"}`)
					p.end(l, calls(ev)(l.decision), nil)
					got := fastWaitEvent(t, p.openAISession, EventToolCall)
					fastWaitEvent(t, p.openAISession, EventTurnEnd)
					t0 := time.Now()
					p.must(p.SendToolResult(p.ctx, got.ID, got.Name, "ok", true))
					synctest.Wait()
					if len(p.looks) != 0 {
						t.Fatalf("%s looked immediately without waiting briefly for visual change", combo)
					}
					time.Sleep(fastRecoveryDelay - time.Millisecond)
					synctest.Wait()
					select {
					case next := <-p.looks:
						if waited := time.Since(t0); waited >= fastRecoveryDelay {
							t.Fatalf("%s waited full recovery delay %s", combo, waited)
						}
						p.looks <- next
					default:
						t.Fatalf("%s did not look after shorter wait", combo)
					}
				}
				p.mu.Lock()
				strikes := len(p.turn.recovery.failed)
				futile := p.turn.recovery.futile()
				finished := p.turn.finished
				p.mu.Unlock()
				if strikes != 0 || futile || finished {
					t.Fatalf("%s recorded strikes=%d futile=%v finished=%v", combo, strikes, futile, finished)
				}
			})
		})
	}
	for _, combo := range []string{"Return", "alt+Left", "ctrl+Tab"} {
		t.Run("visual/"+combo, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := scriptLooks(t)
				p.must(p.SendFrame(p.ctx, []byte("same")))
				p.must(p.SendText(p.ctx, "press "+combo))
				l := receive(t, p.looks)
				ev := call("key", `{"combo":"`+combo+`"}`)
				p.end(l, calls(ev)(l.decision), nil)
				got := fastWaitEvent(t, p.openAISession, EventToolCall)
				fastWaitEvent(t, p.openAISession, EventTurnEnd)
				p.must(p.SendToolResult(p.ctx, got.ID, got.Name, "ok", true))
				synctest.Wait()
				if len(p.looks) != 0 {
					t.Fatalf("%s looked before recovery delay", combo)
				}
				time.Sleep(fastRecoveryDelay)
				synctest.Wait()
				receive(t, p.looks)
				p.mu.Lock()
				strikes := len(p.turn.recovery.failed)
				p.mu.Unlock()
				if strikes != 1 {
					t.Fatalf("%s strikes=%d, want 1", combo, strikes)
				}
			})
		})
	}
}

func TestMultiLineBatchKeepsInitialBeforeFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := scriptLooks(t)
		p.must(p.SendFrame(p.ctx, []byte("before")))
		p.must(p.SendText(p.ctx, "focus and submit"))
		l := receive(t, p.looks)

		// First line streams out and moves the screen before the second line arrives.
		c1 := Event{Kind: EventToolCall, ID: "c1", Name: "click", Args: []byte(`{"label":"Input"}`)}
		l.sink.call(c1)
		e1 := fastWaitEvent(t, p.openAISession, EventToolCall)
		p.must(p.SendFrame(p.ctx, []byte("after-click")))

		// Second line arrives after the screen already changed; it produces no further pixel change.
		c2 := Event{Kind: EventToolCall, ID: "c2", Name: "key", Args: []byte(`{"combo":"Return"}`)}
		l.sink.call(c2)
		e2 := fastWaitEvent(t, p.openAISession, EventToolCall)
		p.end(l, responseOutput{calls: []Event{c1, c2}, begun: []Event{c1, c2}}, nil)
		fastWaitEvent(t, p.openAISession, EventTurnEnd)

		t0 := time.Now()
		p.must(p.SendToolResult(p.ctx, e1.ID, e1.Name, "ok", true))
		p.must(p.SendToolResult(p.ctx, e2.ID, e2.Name, "ok", true))
		synctest.Wait()
		select {
		case <-p.looks:
			if waited := time.Since(t0); waited >= fastRecoveryDelay {
				t.Fatalf("multi-line batch stalled for %s", waited)
			}
		default:
			t.Fatal("multi-line batch stalled waiting for recovery timer despite earlier visual change")
		}
	})
}
