package stream

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
)

func testPipe(t *testing.T, slots int) eventPipe {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return eventPipe{ctx, cancel, make(chan Event, slots)}
}

func numbered(i int) Event { return Event{Kind: EventToolCall, ID: strconv.Itoa(i)} }

func wantNumbered(t *testing.T, p eventPipe, from, to int) {
	t.Helper()
	for i := from; i < to; i++ {
		if e := <-p.out; e.ID != strconv.Itoa(i) || e.Kind != EventToolCall {
			t.Fatalf("event %d out of order: %+v", i, e)
		}
	}
}

func (q *eventQueue) idle() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return !q.pumping && q.pending == nil
}

func TestEventQueueKeepsOrderAndStopsWhenDrained(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testPipe(t, 4)
		var q eventQueue
		for i := range 3 {
			q.push(p, numbered(i))
		}
		if !q.idle() {
			t.Fatal("queued an event that fits in the channel")
		}
		for i := 3; i < 100; i++ {
			q.push(p, numbered(i)) // blocks the whole bubble if it waits
		}
		wantNumbered(t, p, 0, 60)
		for i := 100; i < 120; i++ {
			q.push(p, numbered(i))
		}
		wantNumbered(t, p, 60, 120)
		synctest.Wait()
		if !q.idle() {
			t.Fatal("goroutine left behind an empty queue")
		}
		// It has to start again for the next burst.
		for i := range 20 {
			q.push(p, numbered(i))
		}
		wantNumbered(t, p, 0, 20)
	})
}

func TestEventQueueKeepsEachProducersOrder(t *testing.T) {
	p := testPipe(t, 2)
	var q eventQueue
	const producers, each = 4, 50 // below the limit even if nothing is read
	var wg sync.WaitGroup
	for n := range producers {
		wg.Go(func() {
			for i := range each {
				q.push(p, Event{Kind: EventToolCall, Name: strconv.Itoa(n), Live: uint64(i)})
			}
		})
	}
	next := make(map[string]uint64)
	for range producers * each {
		e := <-p.out
		if e.Live != next[e.Name] {
			t.Fatalf("producer %s: got %d, want %d", e.Name, e.Live, next[e.Name])
		}
		next[e.Name]++
	}
	wg.Wait()
}

func TestEventQueueOverflowEndsTheSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testPipe(t, 4)
		var q eventQueue
		for i := range 10 * maxQueuedEvents {
			q.push(p, numbered(i))
		}
		q.mu.Lock()
		queued := len(q.pending)
		q.mu.Unlock()
		if queued > maxQueuedEvents+1 {
			t.Fatalf("queue grew to %d events", queued)
		}
		if p.ctx.Err() != nil {
			t.Fatal("ended before the error could be delivered")
		}
		last := 0
		for e := range p.out {
			if e.Kind == EventError {
				if !errors.Is(e.Err, errEventBacklog) {
					t.Fatal(e.Err)
				}
				break
			}
			if e.ID != strconv.Itoa(last) {
				t.Fatalf("lost an event before the error: got %s, want %d", e.ID, last)
			}
			last++
		}
		if last < maxQueuedEvents {
			t.Fatalf("gave up after %d events", last)
		}
		<-p.ctx.Done()
		q.close(p)
		if e, ok := <-p.out; ok {
			t.Fatalf("event after the last one: %+v", e)
		}
	})
}

func TestEventQueueDropsOnlyObsoleteEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testPipe(t, 1)
		var q eventQueue
		q.push(p, numbered(0)) // fills the channel
		// Replaced requests must never use up the limit.
		for range 5 {
			replaced := make(chan struct{})
			for range maxQueuedEvents - 10 {
				q.push(p, Event{Kind: EventToolCall, ID: "old", Obsolete: replaced})
			}
			close(replaced)
			q.push(p, Event{Kind: EventTextStart})
		}
		current := make(chan struct{})
		q.push(p, Event{Kind: EventToolCall, ID: "new", Obsolete: current})
		wantNumbered(t, p, 0, 1)
		for range 5 {
			if e := <-p.out; e.Kind != EventTextStart {
				t.Fatalf("expected a request boundary, got %+v", e)
			}
		}
		if e := <-p.out; e.ID != "new" {
			t.Fatalf("lost the current request: %+v", e)
		}
	})
}

func TestEventQueueReleasesObsoleteEventInHand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testPipe(t, 0)
		var q eventQueue
		replaced := make(chan struct{})
		q.push(p, Event{Kind: EventToolCall, ID: "old", Obsolete: replaced})
		synctest.Wait() // already waiting for the executor
		q.push(p, numbered(1))
		close(replaced)
		synctest.Wait()
		wantNumbered(t, p, 1, 2)
	})
}

func TestEventQueueOfferNeverOvertakes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testPipe(t, 3)
		var q eventQueue
		partial := Event{Kind: EventLiveTranscript, Text: "open"}
		if !q.offer(p, partial) || !q.offer(p, partial) {
			t.Fatal("refused with room to spare")
		}
		if q.offer(p, partial) {
			t.Fatal("took the last free slot")
		}
		for i := range 3 {
			q.push(p, numbered(i))
		}
		<-p.out
		<-p.out
		synctest.Wait() // all three calls now fit in the channel
		wantNumbered(t, p, 0, 2)
		if !q.offer(p, partial) {
			t.Fatal("still refusing after the queue drained")
		}
		wantNumbered(t, p, 2, 3)
		if e := <-p.out; e.Kind != EventLiveTranscript {
			t.Fatalf("partial overtook a queued event: %+v", e)
		}

		// One event in hand and nothing pending is still a backlog.
		for i := range 4 {
			q.push(p, numbered(i))
		}
		synctest.Wait()
		if q.offer(p, partial) {
			t.Fatal("passed the event in hand")
		}
		wantNumbered(t, p, 0, 4)
	})
}

func TestEventQueueFinishDeliversBeforeCancelling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, backlog := range []int{0, 2, 40} {
			p := testPipe(t, 2)
			var q eventQueue
			for i := range backlog {
				q.push(p, numbered(i))
			}
			failed := errors.New("socket closed")
			q.finish(p, Event{Kind: EventError, Err: failed})
			q.push(p, Event{Kind: EventTurnEnd})
			synctest.Wait()
			if stuck := backlog >= 2; stuck != (p.ctx.Err() == nil) {
				t.Fatalf("backlog %d: session error %v", backlog, p.ctx.Err())
			}
			wantNumbered(t, p, 0, backlog)
			if e := <-p.out; e.Err != failed {
				t.Fatalf("backlog %d hid the error: %+v", backlog, e)
			}
			<-p.ctx.Done()
			q.close(p)
			if e, ok := <-p.out; ok {
				t.Fatalf("event after the error: %+v", e)
			}
		}
	})
}

func TestEventQueueCloseDuringPushes(t *testing.T) {
	for range 200 {
		p := testPipe(t, 1)
		var q eventQueue
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				for i := range 40 {
					q.push(p, numbered(i))
					q.offer(p, numbered(i))
				}
			})
		}
		<-p.out
		p.cancel()
		q.close(p) // nobody reads anymore. Must neither hang nor panic
		wg.Wait()
		for range p.out {
		}
	}
}
