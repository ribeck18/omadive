package agent

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/stream"
)

// Speech can end after "Can you" was captioned. The rest arrives later, and the
// session answers all of it. That must not count as something new being said,
// which would cut the wait short and drop the key press after it.
func TestLateCaptionDoesNotInterruptItsOwnWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const words = "Can you wait ten seconds and press Tab"
		r := newFastLiveRig()
		heard := make(chan string, 8)
		r.s.OnStream = func(e stream.Event) {
			if e.Kind == stream.EventLiveTranscript {
				heard <- e.Text
			}
		}
		r.run(t, false)
		r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u1"}
		r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u1", Text: "Can you"}
		req := streamRead(t, r.requests)
		r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u1"}
		r.events <- stream.Event{Kind: stream.EventTurnEnd, Live: req.Revision}
		r.expect(t, `final u1 [] ""`)

		r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "other", Text: "stale", Words: "stale"}
		r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u1", Text: words, Words: words}
		wait := fastCall("w1", "wait", `{"mode":"time","max_seconds":10}`, nil, nil)
		key := fastCall("k1", "key", `{"combo":"Tab"}`, nil, nil)
		wait.Asked, wait.Stale, key.Asked, key.Stale = words, true, words, true
		r.events <- wait
		r.events <- key
		time.Sleep(9 * time.Second)
		synctest.Wait()
		if len(r.writes) != 0 {
			t.Fatalf("interrupted by its own words: %s", <-r.writes)
		}
		time.Sleep(time.Second)
		r.expect(t, "w1 true Waited 10 s.", "k1 true ok")
		if keys := r.skeys.snapshot(); !slices.Equal(keys, []string{"combo Tab"}) {
			t.Fatalf("pressed %v", keys)
		}
		if len(heard) != 2 || <-heard != "Can you" || <-heard != words {
			t.Fatal("late caption was not shown")
		}
	})
}
