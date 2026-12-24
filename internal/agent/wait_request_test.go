package agent

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/stream"
)

func TestRequestedWait(t *testing.T) {
	for _, tc := range []struct {
		said string
		want time.Duration
	}{
		{"wait ten seconds", 10 * time.Second},
		{"Wait ten seconds and press Tab", 10 * time.Second},
		{"wait 10 more seconds", 10 * time.Second},
		{"wait another ten seconds", 10 * time.Second},
		{"wait for 10s", 10 * time.Second},
		{"wait 500ms then click Save", 500 * time.Millisecond},
		{"wait 1.5 minutes", 90 * time.Second},
		{"wait twenty-five seconds", 25 * time.Second},
		{"wait one hundred twenty seconds", 120 * time.Second},
		{"wait two and a half minutes", 150 * time.Second},
		{"wait a minute and 30 seconds", 90 * time.Second},
		{"wait half a minute", 30 * time.Second},
		{"pause for a second", time.Second},
		{"wait an hour", time.Hour},
		{"wait a couple of seconds", 2 * time.Second},
		{"hold on for five seconds", 5 * time.Second},
		{"in 3 seconds press Return", 3 * time.Second},
		{"press Tab, then after 3 seconds press Return", 3 * time.Second},
		{"wait 5 seconds, click Save and wait 10 seconds", 15 * time.Second},
		{"wait 99 hours", time.Hour},
		// A duration by itself is not a request to wait.
		{"open the 10 minute video", 0},
		{"type meet in 30 minutes", 0},
		{"set a 5 minute timer", 0},
		{"press F1 for 5 seconds", 0},
		{"Click the second button", 0},
		{"Open a second browser window", 0},
		{"wait for the 10 minute video to load", 0},
		{"wait until the page loads", 0},
		{"wait for the page to load in 10 seconds", 0},
		{"wait 10", 0},
		{"wait 0 seconds", 0},
		{"Open meeting minutes", 0},
		{"", 0},
	} {
		if got := requestedWait(tc.said); got != tc.want {
			t.Errorf("requestedWait(%q) = %v, want %v", tc.said, got, tc.want)
		}
	}
}

// fastWaitRig is a speech rig that runs the fast loop.
type fastWaitRig struct{ *speechRig }

func (fastWaitRig) FastLoop() bool { return true }

func newFastWaitRig() *speechRig {
	r := newSpeechRig()
	r.s.Session = fastWaitRig{r}
	return r
}

const timedWait = `{"mode":"time","max_seconds":10}`

func startTimedWait(t *testing.T, said string, calls ...stream.Event) *speechRig {
	t.Helper()
	r := newFastWaitRig()
	r.run(t, false)
	r.start("voice")
	r.partial(said)
	r.respond(r.expectRequest(t, said), calls...)
	return r
}

func TestFastWaitIsCappedToTheRequestAndNotRepeated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startTimedWait(t, "wait ten seconds and press Tab",
			call("w1", "wait", `{"mode":"time","max_seconds":600}`),
			call("w2", "wait", timedWait),
			call("k", "key", `{"combo":"Tab"}`))
		time.Sleep(9 * time.Second)
		synctest.Wait()
		if len(r.writes) != 0 {
			t.Fatal("the wait ended before ten seconds")
		}
		time.Sleep(time.Second + waitPoll)
		r.expect(t, "w1 true Waited 10 s.", "w2 true Already waited 10 s as asked. Do not wait again.")
	})
}

func TestFastNoiseDoesNotEndATimedWait(t *testing.T) {
	// The final caption of noise carries the old words, or none at all.
	for _, words := range []string{"wait ten seconds", ""} {
		synctest.Test(t, func(t *testing.T) {
			r := startTimedWait(t, "wait ten seconds", call("w", "wait", timedWait))
			r.commit()
			time.Sleep(300 * time.Millisecond)
			// The microphone starts and stops on noise. Nothing was said.
			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "noise", Continues: true, Words: "wait ten seconds"}
			time.Sleep(2 * time.Second)
			r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "noise"}
			r.events <- stream.Event{Kind: stream.EventTranscript, ID: "noise", Final: true, Words: words}
			synctest.Wait()
			if len(r.writes) != 0 {
				t.Fatalf("noise ended the wait: %d writes", len(r.writes))
			}
			time.Sleep(8 * time.Second)
			r.expect(t, "w true Waited 10 s.")
		})
	}
}

func TestFastNewWordsStopATimedWaitAndSayWhatIsLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startTimedWait(t, "wait ten seconds", call("w", "wait", timedWait))
		r.commit()
		time.Sleep(3 * time.Second)
		r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "more", Continues: true, Words: "wait ten seconds"}
		synctest.Wait()
		if len(r.writes) != 0 {
			t.Fatal("speech without words ended the wait")
		}
		r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "more", Text: "actually open it"}
		r.expect(t, "w true The wait stopped after 3 s because the user said more. 7 s of the 10 s wait remained.")
	})
}

func TestFastStopCaptionEndsATimedWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startTimedWait(t, "wait ten seconds", call("w", "wait", timedWait))
		r.commit()
		time.Sleep(4 * time.Second)
		r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "stop", Continues: true, Words: "wait ten seconds"}
		r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "stop", Text: "Stop."}
		r.expect(t, "w true The wait stopped after 4 s because the user said more. 6 s of the 10 s wait remained.")
	})
}

func TestFastCancelledTimedWaitReportsWhatIsLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newStreamRig()
		newScriptedScreen(r)
		r.s.Session = fastWaitRig{newSpeechRig()}
		j := waitJob(t, r, timedWait)
		j.waitBudget = 10 * time.Second
		ctx, cancel := context.WithCancel(j.ctx)
		j.ctx = ctx
		go func() {
			time.Sleep(3 * time.Second) // a stop, or the user's pointer
			cancel()
		}()
		run := streamRun{StreamSession: &r.s}
		run.perform(j)
		if want := "The wait was cancelled after 3 s. 7 s of the 10 s wait remained."; j.result != want {
			t.Fatalf("result %q, want %q", j.result, want)
		}
		// What ran counts against the request.
		if got := time.Duration(j.request.waitSpent.Load()); got != 3*time.Second {
			t.Fatalf("spent %v", got)
		}
	})
}
