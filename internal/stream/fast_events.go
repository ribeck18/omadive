package stream

import (
	"context"
	"errors"
	"slices"
	"sync"
)

// The executor takes events off the channel promptly, so this only fills when
// it has stopped. It accepts at most 64 unfinished calls, far fewer than this.
const maxQueuedEvents = 256

var errEventBacklog = errors.New("desktop stopped reading session events")

// eventQueue holds events that don't fit in the session's channel, in order.
// Producers hold session locks, so none of its methods ever wait: a pause or a
// new request must get those locks however far behind the executor is.
//
// The zero value is ready. A goroutine exists only while events are queued.
type eventQueue struct {
	mu      sync.Mutex
	pending []Event
	pumping bool // the pump has an event in hand or pending. Nothing may overtake it
	ended   bool // no further events are accepted
	pump    sync.WaitGroup
}

// eventPipe is where a queue delivers. The session owns all of it.
type eventPipe struct {
	ctx    context.Context
	cancel context.CancelFunc // ends the session after its last event
	out    chan Event
}

// push delivers e after everything pushed before it.
func (q *eventQueue) push(p eventPipe, e Event) { q.add(p, e, false) }

// finish delivers e as the last event, then ends the session.
func (q *eventQueue) finish(p eventPipe, e Event) { q.add(p, e, true) }

func (q *eventQueue) add(p eventPipe, e Event, last bool) {
	if p.ctx.Err() != nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ended {
		return
	}
	if !q.pumping {
		select {
		case p.out <- e:
			if last {
				q.ended = true
				p.cancel()
			}
			return
		default:
		}
	}
	if len(q.pending) >= maxQueuedEvents {
		q.pending = slices.DeleteFunc(q.pending, Event.obsolete)
	}
	if !last && len(q.pending) >= maxQueuedEvents {
		// Losing a single call or boundary would change what the rest mean.
		// End the session instead, after the events that are still in order.
		e, last = Event{Kind: EventError, Err: errEventBacklog}, true
	}
	q.pending = append(q.pending, e)
	q.ended = last
	if !q.pumping {
		q.pumping = true
		q.pump.Go(func() { q.run(p) })
	}
}

// offer delivers e only if the executor is keeping up. It leaves one slot free
// and never passes a queued event, so the caller can replace e and try again.
func (q *eventQueue) offer(p eventPipe, e Event) bool {
	if p.ctx.Err() != nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.ended || q.pumping || len(p.out) >= cap(p.out)-1 {
		return false
	}
	select {
	case p.out <- e:
		return true
	default:
		return false
	}
}

func (q *eventQueue) run(p eventPipe) {
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			q.pumping, q.pending = false, nil
			ended := q.ended
			q.mu.Unlock()
			if ended {
				p.cancel()
			}
			return
		}
		e := q.pending[0]
		q.pending[0] = Event{} // release its image
		q.pending = q.pending[1:]
		q.mu.Unlock()
		if e.obsolete() {
			continue
		}
		select {
		case p.out <- e:
		case <-e.Obsolete:
		case <-p.ctx.Done():
			return
		}
	}
}

// close ends the event stream once the session is cancelled. Events that were
// not delivered by then are dropped, later ones ignored.
func (q *eventQueue) close(p eventPipe) {
	q.mu.Lock()
	q.ended = true
	q.mu.Unlock()
	q.pump.Wait()
	q.mu.Lock()
	q.pending = nil
	q.mu.Unlock()
	close(p.out)
}

// obsolete events belong to a request that was replaced. The executor skips
// them. An invalidated call is different: it still needs its result.
func (e Event) obsolete() bool {
	select {
	case <-e.Obsolete:
		return true
	default:
		return false
	}
}
