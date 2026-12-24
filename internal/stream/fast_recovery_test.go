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
		{"success in between", [][]string{save, save, {"key Tab", "ok"}, save}, "low medium none low", false},
		{"other step", [][]string{save, {"click Cancel", stepRejected}}, "low low", false},
		{"alternating", [][]string{save, {"click Cancel", stepRejected}, save, {"click Cancel", stepRejected}, save}, "low low medium medium low", true},
		{"cut by the user", [][]string{save, cut, cut, cut}, "low none none none", false},
		{"looking around", [][]string{save, {"monitors", "one"}, save}, "low none medium", false},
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
	for i, effort := range []string{"none", "low"} {
		d := r.look(does("", "click Save"))
		if i == 1 {
			wantNone(r.T, "second try", lastMessage(r.T, d.request.Input), fastRetryNudge)
		}
		r.effort(effort)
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

// Another way that works puts the request back to instant.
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
	r.effort("none")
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
				r.effort("none")
				return
			}
			fastWaitEvent(t, r.s, EventReply)
			if e := fastWaitEvent(t, r.s, EventTurnEnd); !e.Final || !r.finished() {
				t.Fatal("did not end")
			}
		})
	}
}
