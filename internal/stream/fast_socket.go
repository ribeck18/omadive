package stream

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The fast loop races several looks at the screen. A Responses connection
// runs one response at a time on each of its named streams, called lanes
// here, so overlapping looks share the warm socket and fork from the same
// cached parent. Only the bytes that changed since then are sent.
//
// The server cannot cancel a response. A look that lost returns right away,
// but its lane stays taken until the server is done with it. Nothing it still
// says reaches the desktop, and the other lanes never notice.
//
// With store=false the server only keeps the latest response of each lane. A
// parent is therefore always continued on another lane, and its own lane is
// the last to be used again.

const (
	laneNames  = 24 // the server accepts 32 for the life of a connection
	laneActive = 16 // the server queues any more
)

// A response nobody wants can hold its lane this long before the whole
// connection is replaced.
var laneDrain = 15 * time.Second

var (
	errLanesBusy  = errors.New("Responses lanes busy")
	errLaneClosed = errors.New("Responses socket closed")
	errNoLanes    = errors.New("Responses socket has no named streams")
)

// fastLanes is the part of liveResponses that only fast sessions have.
type fastLanes struct {
	// The server ignored or rejected stream names. Fall back to a single
	// response per connection, with HTTP for the ones that overlap.
	unsupported atomic.Bool
	report      func(DecisionTiming) // usage that no decision accounts for, may be nil

	current *laneConn // under liveResponses.mu

	mu      sync.Mutex
	conns   map[*laneConn]struct{} // including retired ones still in use
	closed  bool
	workers sync.WaitGroup // readers and reports
}

func newFastLanes(report func(DecisionTiming)) *fastLanes {
	return &fastLanes{report: report, conns: make(map[*laneConn]struct{})}
}

type laneConn struct {
	*responseConn
	writing chan struct{} // held while a message is written

	mu      sync.Mutex
	lanes   []*lane
	clock   uint64
	named   bool // the server has used our stream names
	retired bool // takes no new looks, closes after the last wanted one
}

type lane struct {
	name  string
	used  uint64    // order of last use, as a parent too
	call  *laneCall // until the server ends the response
	last  string    // response the server still has cached here
	prev  string    // the one before call, in case it has late events
	forks int       // children that the server has yet to start
}

type laneCall struct {
	lane      *lane
	parent    *lane
	parentID  string
	forking   bool // counted in parent.forks
	id        string
	started   bool
	posted    bool   // may have reached the server
	abandoned string // why nobody is waiting, discard until the server is done
	prefill   bool
	drain     *time.Timer
	since     time.Time
	effort    string
	depth     int
	usage     *DecisionTiming // once the server is done, valid commands or not
	lost      bool            // the connection or its last event broke

	events []responseEvent
	err    error // follows events, nothing is added after it
	wake   chan struct{}
}

type laneEvent struct {
	Stream string `json:"stream_id"`
	responseEvent
}

// update runs f under mu and closes a retired connection that is no longer
// needed. Losing looks don't keep it open.
func (c *laneConn) update(f func()) {
	c.mu.Lock()
	f()
	spent := c.retired && !slices.ContainsFunc(c.lanes, func(l *lane) bool {
		return l.call != nil && l.call.abandoned == ""
	})
	c.mu.Unlock()
	if spent {
		c.Close()
	}
}

func (c *laneConn) retire() { c.update(func() { c.retired = true }) }

func (c *laneConn) isRetired() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.retired
}

// Under mu.
func (c *laneConn) touch(l *lane) {
	c.clock++
	l.used = c.clock
}

// start takes a free lane. The call has a parent if the server still has the
// given response, and must otherwise send its whole input.
func (c *laneConn) start(parent string) (*laneCall, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.retired {
		return nil, errLaneClosed
	}
	var from, free *lane
	active := 0
	for _, l := range c.lanes {
		switch {
		case l.call != nil:
			active++
		case parent != "" && l.last == parent:
			from = l
		case l.forks == 0 && (free == nil || l.used < free.used):
			free = l
		}
	}
	if active >= laneActive {
		return nil, errLanesBusy
	}
	if len(c.lanes) < laneNames {
		free = &lane{name: fmt.Sprintf("look-%d", len(c.lanes)+1)}
		c.lanes = append(c.lanes, free)
	}
	if free == nil {
		return nil, errLanesBusy
	}
	call := &laneCall{lane: free, since: time.Now(), depth: 1, wake: make(chan struct{}, 1)}
	// Whatever the lane had cached is gone once it moves on.
	free.call, free.last = call, ""
	c.touch(free)
	if from != nil {
		call.parent, call.parentID, call.forking = from, parent, true
		from.forks++
		c.touch(from)
	}
	return call, nil
}

// Under mu. The server has read the parent, so its lane may move on.
func (call *laneCall) begin() {
	call.started = true
	if call.forking {
		call.forking = false
		call.parent.forks--
	}
}

// Under mu. The server is done with this response, or never got it. The lane
// can take another look, preferably once all others have.
func (c *laneConn) end(call *laneCall, completed string) {
	call.begin()
	if call.drain != nil {
		call.drain.Stop()
	}
	l := call.lane
	l.call, l.last = nil, completed
	l.prev = cmp.Or(completed, call.id, l.prev)
	c.touch(l)
}

func (call *laneCall) signal() {
	select {
	case call.wake <- struct{}{}:
	default:
	}
}

// Under mu.
func (c *laneConn) fail(call *laneCall, err error) {
	c.end(call, "")
	call.err = err
	call.signal()
}

// failAll returns a report for each warmup that the server had begun, because
// no decision accounts for those.
func (c *laneConn) failAll(err error) (lost []DecisionTiming) {
	c.update(func() {
		c.retired = true
		for _, l := range c.lanes {
			if call := l.call; call != nil {
				if call.prefill && call.id != "" {
					lost = append(lost, DecisionTiming{Transport: "websocket", Effort: call.effort, Depth: call.depth,
						Elapsed: time.Since(call.since), Outcome: "prefill"})
				}
				call.lost = call.id != ""
				c.fail(call, err)
			}
		}
	})
	return lost
}

// abandon is called whenever a look gives up. If the server has finished the
// response anyway, that includes the usage. Otherwise the lane drains, and the
// usage is reported later with the same cause. A server that never finishes
// costs us the connection once the looks still using it are done.
func (c *laneConn) abandon(call *laneCall, cause string) (out responseOutput) {
	c.update(func() {
		out.timing = DecisionTiming{Transport: "websocket", Depth: call.depth}
		if !call.posted {
			out.timing.Transport = "skipped" // and post won't send it anymore
		}
		if call.lane.call != call {
			if call.usage != nil {
				out.timing = *call.usage
			}
			out.usageLost = call.lost
			return
		}
		call.abandoned, call.events = cause, nil
		if call.posted {
			out.timing.DrainCause = cause
		}
		call.drain = time.AfterFunc(laneDrain, func() {
			c.update(func() {
				if call.lane.call == call {
					c.retired = true
				}
			})
		})
	})
	return out
}

// post writes one request. Cancelling a WebSocket write closes the whole
// connection, so a look only gives up before its turn to write.
func (c *laneConn) post(ctx context.Context, call *laneCall, msg any) {
	select {
	case c.writing <- struct{}{}:
		defer func() { <-c.writing }()
	case <-ctx.Done():
	case <-c.ctx.Done():
	}
	send := false
	c.update(func() {
		switch {
		case call.lane.call != call: // failed while waiting
		case ctx.Err() != nil || c.ctx.Err() != nil || call.abandoned != "" || c.retired:
			c.fail(call, errLaneClosed)
		default:
			send, call.posted = true, true
		}
	})
	if send && c.send(c.ctx, msg) != nil {
		c.Close() // the reader reports this to every lane, after their events
	}
}

func (c *laneConn) take(call *laneCall) ([]responseEvent, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	events := call.events
	call.events = nil
	return events, call.err
}

// Under mu. Returns the usage of a response if no decision will. An event that
// is not intact, or not from this response, fails the look. It never gets to
// see that event or a later one.
func (c *laneConn) deliver(call *laneCall, e responseEvent, malformed error) (report *DecisionTiming) {
	if id := e.Response.ID; id != "" && call.id != "" && id != call.id {
		// The one we asked for may still be running. Keep the lane taken.
		if call.abandoned == "" && call.err == nil {
			call.err = fmt.Errorf("%w: unexpected response ID", errInvalidOutput)
			call.signal()
		}
		return nil
	}
	call.id = cmp.Or(call.id, e.Response.ID)
	if malformed != nil {
		e.Response.Usage = nil // whatever was decoded can't be trusted
	}
	// These report even missing usage. A failure without any is free.
	if e.Type == "response.completed" || e.Type == "response.incomplete" || e.Type == "response.failed" && e.Response.Usage != nil {
		m := e.Response.observedTiming()
		m.Transport, m.Effort, m.Depth, m.Elapsed = "websocket", call.effort, call.depth, time.Since(call.since)
		call.usage = &m
		if call.prefill || call.abandoned != "" {
			r := m
			r.Outcome, r.DrainCause = "drained", call.abandoned
			if call.prefill {
				r.Outcome, r.DrainCause = "prefill", ""
			}
			report = &r
		}
	}
	call.lost = malformed != nil // unless it goes on
	switch e.Type {
	case "response.created", "response.queued":
		// Its parent has yet to be read.
	case "response.completed":
		c.end(call, e.Response.ID)
	case "response.failed", "response.incomplete", "error":
		switch cmp.Or(e.Response.Error.Code, e.Error.Code, e.Code) {
		case "previous_response_not_found":
			// Later looks send everything and start a new chain.
			if p := call.parent; p != nil && p.last == call.parentID {
				p.last = ""
			}
		case "websocket_stream_limit_reached":
			c.retired = true
		}
		c.end(call, "")
	default:
		call.begin()
	}
	if call.abandoned != "" || call.err != nil {
		return report
	}
	if malformed != nil {
		call.err = errors.New("Responses socket: malformed event")
	} else {
		call.events = append(call.events, e)
	}
	call.signal()
	return report
}

// route hands an event to the response it belongs to.
func (c *laneConn) route(e laneEvent, malformed error) (report *DecisionTiming) {
	c.update(func() {
		c.named = true
		i := slices.IndexFunc(c.lanes, func(l *lane) bool { return l.name == e.Stream })
		if i < 0 || c.lanes[i].call == nil {
			return
		}
		l := c.lanes[i]
		if id := e.Response.ID; id != "" && id == l.prev {
			return
		}
		report = c.deliver(l.call, e.responseEvent, malformed)
	})
	return report
}

// unnamed handles an event for the connection as a whole. It reports false if
// the server doesn't know about lanes, since we always name ours.
func (c *laneConn) unnamed(e responseEvent, raw []byte) bool {
	if e.Type != "error" {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.named || !strings.HasPrefix(e.Type, "response.")
	}
	var detail struct{ Error struct{ Param string } }
	_ = json.Unmarshal(raw, &detail)
	if detail.Error.Param == "stream_id" {
		return false
	}
	// Such as the hourly connection limit. A request that hasn't started was
	// refused. Let the others finish.
	c.update(func() {
		c.retired = true
		for _, l := range c.lanes {
			if l.call != nil && !l.call.started {
				c.deliver(l.call, e, nil)
			}
		}
	})
	return true
}

// Under mu. Never waits for a handshake.
func (w *liveResponses) laneConn() (*laneConn, error) {
	f := w.lanes
	if f.unsupported.Load() {
		return nil, errNoLanes // since the caller checked, see leaveLanes
	}
	if c := f.current; c != nil && c.isRetired() {
		// It closes itself. Its last looks may still be running.
		if w.conn == c.responseConn {
			w.conn = nil
		}
		f.current = nil
	}
	if err := w.connectReady(); err != nil {
		return nil, err
	}
	if c := f.current; c != nil && c.responseConn == w.conn {
		return c, nil
	}
	c := &laneConn{responseConn: w.conn, writing: make(chan struct{}, 1)}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, errLaneClosed
	}
	f.current = c
	f.conns[c] = struct{}{}
	f.workers.Go(func() { w.readLanes(c) })
	return c, nil
}

// Under mu, once lanes are unsupported. Every connection has one reader, so
// respond can't use one that a laneConn still reads. No other can follow it:
// laneConn makes the same check under mu.
func (w *liveResponses) leaveLanes() {
	c := w.lanes.current
	if c == nil {
		return
	}
	w.lanes.current = nil
	if w.conn == c.responseConn {
		w.conn = nil
	}
	c.retire()
}

// readLanes is the only reader of a connection.
func (w *liveResponses) readLanes(c *laneConn) {
	f := w.lanes
	reason := errLaneClosed
read:
	for raw := range c.incoming {
		var e laneEvent
		err := json.Unmarshal(raw, &e)
		switch {
		case e.Stream != "":
			if m := c.route(e, err); m != nil && f.report != nil {
				// The winner may be next. Don't make it wait for the log.
				f.workers.Go(func() { f.report(*m) })
			}
		case err != nil:
			reason = errors.New("Responses socket: malformed event")
			break read
		case !c.unnamed(e.responseEvent, raw):
			reason = errNoLanes
			break read
		}
	}
	c.Close()
	<-c.gone
	if reason == errNoLanes {
		f.unsupported.Store(true)
	}
	for _, m := range c.failAll(reason) {
		if f.report != nil {
			f.report(m)
		}
	}

	f.mu.Lock()
	delete(f.conns, c)
	closed := f.closed
	f.mu.Unlock()
	// Have the spare in place before the next look. If the lock is taken,
	// whoever holds it finds this connection closed.
	if !closed && w.ctx.Err() == nil && w.mu.TryLock() {
		if w.conn == c.responseConn {
			_ = w.connectReady()
		}
		w.mu.Unlock()
	}
}

// close returns once nothing is left that could report usage.
func (f *fastLanes) close() {
	f.mu.Lock()
	f.closed = true
	conns := make([]*laneConn, 0, len(f.conns))
	for c := range f.conns {
		conns = append(conns, c)
	}
	f.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
	f.workers.Wait()
}

// respondLane is respond for looks that overlap. It leaves steering out: the
// fast loop takes another look instead. Any error before a command has begun
// is safe to repeat over HTTP, unless the request itself was at fault.
func (w *liveResponses) respondLane(ctx context.Context, d decision) (out responseOutput, err error) {
	if err := ctx.Err(); err != nil {
		out.timing.Transport = "skipped"
		return out, err
	}
	w.mu.Lock()
	c, err := w.laneConn()
	w.mu.Unlock()
	if err != nil {
		return out, err
	}
	parent := ""
	if p := d.parent; p.depth < maxLiveChain && (len(p.results) > 0 || len(d.delta) > 0) {
		parent = p.id
	}
	call, err := c.start(parent)
	if err != nil {
		return out, err
	}
	create := struct {
		Type     string `json:"type"`
		Stream   string `json:"stream_id"`
		Previous string `json:"previous_response_id,omitempty"`
		Generate *bool  `json:"generate,omitempty"`
		responseRequest
	}{Type: "response.create", Stream: call.lane.name, responseRequest: d.request}
	// Plaintext command sessions never send JSON function declarations.
	create.Tools, create.ToolChoice = nil, ""
	if d.prefill {
		create.Generate = new(bool)
	}
	depth := 1
	if call.parent != nil {
		create.Previous = call.parentID
		create.Input = d.linkedInput()
		depth += d.parent.depth
	}
	c.mu.Lock()
	call.depth, call.effort, call.prefill = depth, lastConfigEffort(d.request.Input), d.prefill
	c.mu.Unlock()

	calls := newCallReader(d.sink)
	fail := func(err error) (responseOutput, error) {
		cause := "failed"
		if ctx.Err() != nil {
			cause = "cancelled"
		}
		return c.abandon(call, cause), err
	}
	defer func() {
		if err != nil {
			calls.abort(err)
		}
		calls.report(&out)
	}()
	go c.post(ctx, call, create)

	idle := time.NewTimer(responseIdle)
	defer idle.Stop()
	for {
		select {
		case <-ctx.Done():
			return fail(ctx.Err())
		case <-idle.C:
			c.retire()
			return fail(errResponseIdle)
		case <-call.wake:
		}
		events, failed := c.take(call)
		for _, e := range events {
			// Another look may have won since these arrived.
			if err := ctx.Err(); err != nil {
				return fail(err)
			}
			idle.Reset(responseIdle)
			switch e.Type {
			case "response.completed":
				if e.Response.ID == "" {
					return fail(fmt.Errorf("%w: unexpected response ID", errInvalidOutput))
				}
				done, err := calls.complete(e.Response)
				if err != nil {
					return fail(err)
				}
				done.link = responseLink{id: e.Response.ID, depth: depth, words: d.words, memory: d.memory, jpeg: d.jpeg, final: d.final}
				done.timing.Transport, done.timing.Depth = "websocket", depth
				return done, nil
			case "response.incomplete":
				return fail(fmt.Errorf("%w: incomplete response", errInvalidOutput))
			case "response.failed", "error":
				return fail(socketFailure(e, w.key))
			default:
				if err := calls.event(e); err != nil {
					return fail(err)
				}
			}
		}
		if failed != nil {
			if err := ctx.Err(); err != nil {
				return fail(err)
			}
			return fail(failed)
		}
	}
}

// laneUsage reports tokens that belong to no decision. A look that lost is
// still billed, but its cancellation was reported before the server was done.
func (s *openAISession) laneUsage(m DecisionTiming) {
	if s.onDecision == nil {
		return
	}
	m.Planning = "none"
	s.onDecision(m)
}
