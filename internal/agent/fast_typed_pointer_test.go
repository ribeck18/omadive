package agent

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

// orderedFastRig reports the provider boundary of typed requests, so the task
// is not authorized until its TextStart event arrives.
type orderedFastRig struct{ *fastRig }

func (r orderedFastRig) SendTextTurn(ctx context.Context, text string) error {
	return r.SendText(ctx, text)
}

// gatedScreen holds the first frame back, the way a cold start does.
type gatedScreen struct {
	*fastRig
	gate chan struct{}
}

func (g gatedScreen) Latest() *screen.Shot {
	<-g.gate
	return g.fastRig.Latest()
}

func newTypedPointerRig() (*fastRig, chan struct{}, *[]bool) {
	r := newFastRig(true)
	ptr := make(chan struct{}, 4)
	r.s.PointerActivity = ptr
	onPauses := new([]bool)
	r.s.OnPause = func(p bool) {
		*onPauses = append(*onPauses, p)
		_ = r.write(fmt.Sprintf("on-pause %t", p))
	}
	r.s.FreshFrame = func(context.Context) (*screen.Shot, error) {
		s := *r.Latest()
		s.StartedAt, s.TakenAt = time.Now(), time.Now()
		return &s, nil
	}
	return r, ptr, onPauses
}

// Pointer movement while a typed task waits for its provider boundary must
// pause it. Neither the pause nor the TextStart that follows may drop it.
func TestFastLoopPointerPausesTypedTaskAwaitingTextStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, ptr, onPauses := newTypedPointerRig()
		r.s.Session = orderedFastRig{r}
		r.startRun(t, true)

		ptr <- struct{}{}
		r.expect(t, "session-pause true", "on-pause true")

		// The boundary arrives while the user is still moving the pointer.
		r.events <- stream.Event{Kind: stream.EventTextStart}
		synctest.Wait()
		if len(r.writes) != 0 || !slices.Equal(*onPauses, []bool{true}) {
			t.Fatalf("TextStart unpaused the task: writes=%d onPauses=%v", len(r.writes), *onPauses)
		}
		r.events <- fastCall("late", "key", `{"combo":"Tab"}`, nil, nil)
		r.expect(t, "late true ERROR")
		if got := r.skeys.snapshot(); len(got) != 0 {
			t.Fatalf("paused task acted: %v", got)
		}

		// Two quiet seconds, then a fresh view and the task goes on.
		time.Sleep(2 * time.Second)
		r.expect(t, "frame A", "on-pause false", "session-pause false")
		if !slices.Equal(*onPauses, []bool{true, false}) {
			t.Fatalf("onPauses=%v", *onPauses)
		}
	})
}

// A typed task already queued but still waiting for the first frame owns the
// desktop too. The pause survives the restart that hands the task over.
func TestFastLoopPointerPausesTypedTaskAwaitingFirstFrame(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, ptr, onPauses := newTypedPointerRig()
		gate := make(chan struct{})
		r.s.Screen = gatedScreen{r, gate}
		r.text <- "go"
		ctx, cancel := context.WithCancelCause(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.s.Run(ctx); close(done) }()
		t.Cleanup(func() { cancel(nil); streamRead(t, done) })
		var once sync.Once
		release := func() { once.Do(func() { close(gate) }) }
		t.Cleanup(release) // runs first, so a failure cannot leave Run parked

		ptr <- struct{}{}
		r.expect(t, "session-pause true", "on-pause true")

		release() // the first frame, then the queued task
		r.expect(t, "frame A", "text go")
		synctest.Wait()
		if len(r.writes) != 0 || !slices.Equal(*onPauses, []bool{true}) {
			t.Fatalf("restart dropped the pause: writes=%d onPauses=%v", len(r.writes), *onPauses)
		}
		r.events <- fastCall("late", "key", `{"combo":"Tab"}`, nil, nil)
		r.expect(t, "late true ERROR")
		if got := r.skeys.snapshot(); len(got) != 0 {
			t.Fatalf("paused task acted: %v", got)
		}

		time.Sleep(2 * time.Second)
		r.expect(t, "frame A", "on-pause false", "session-pause false")
	})
}

// Without a typed request, speech or work in flight there is no task, so a
// moved pointer must not invent one.
func TestFastLoopPointerIgnoredWhileIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, ptr, onPauses := newTypedPointerRig()
		r.startRun(t, false)
		ptr <- struct{}{}
		time.Sleep(3 * time.Second)
		synctest.Wait()
		if len(r.writes) != 0 || len(*onPauses) != 0 {
			t.Fatalf("idle pointer move paused: writes=%d onPauses=%v", len(r.writes), *onPauses)
		}
	})
}
