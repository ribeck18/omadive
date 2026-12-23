package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// laneRig is a fast session's transport against a scripted server.
type laneRig struct {
	*openAIPeer
	w       *liveResponses
	s       *openAISession
	reports chan DecisionTiming
	http    atomic.Int32 // requests that fell back
}

type laneRequest struct {
	Type, Stream string
	Previous     string
	Generate     *bool
	raw          string
}

func newLaneRig(t *testing.T) *laneRig {
	t.Helper()
	w, peer := newResponseWire(t)
	r := &laneRig{openAIPeer: peer, w: w, reports: make(chan DecisionTiming, 512)}
	peer.conn.SetReadLimit(-1)
	w.lanes = newFastLanes(func(m DecisionTiming) { r.reports <- m })
	client := sseServer(t, func(send func(string), _ *http.Request) {
		n := r.http.Add(1)
		send(completedWith(fmt.Sprintf("http-%d", n), textMessageItem("key Tab")))
	})
	r.s = &openAISession{ctx: w.ctx, live: w, client: client, memory: NewMemory()}
	t.Cleanup(w.close)
	return r
}

func (p *openAIPeer) nextLook() laneRequest {
	p.t.Helper()
	raw := p.readResponse("response.create")
	var v struct {
		Stream   string `json:"stream_id"`
		Previous string `json:"previous_response_id"`
		Generate *bool
	}
	p.must(json.Unmarshal([]byte(raw), &v))
	return laneRequest{Stream: v.Stream, Previous: v.Previous, Generate: v.Generate, raw: raw}
}

func onLane(lane, msg string) string {
	return fmt.Sprintf(`{"stream_id":%q,%s`, lane, strings.TrimPrefix(msg, "{"))
}

func (p *openAIPeer) say(lane string, msgs ...string) {
	p.t.Helper()
	for _, msg := range msgs {
		p.send(onLane(lane, msg))
	}
}

func createdAs(id string) string {
	return fmt.Sprintf(`{"type":"response.created","response":{"id":%q}}`, id)
}

func inProgressAs(id string) string {
	return fmt.Sprintf(`{"type":"response.in_progress","response":{"id":%q}}`, id)
}

type racingLook struct {
	sink   *commandSink
	cancel context.CancelFunc
	result <-chan wireResult
	req    laneRequest
	depth  int
}

// look starts one look and waits for the server to have it.
func (r *laneRig) look(parent responseLink) *racingLook {
	r.t.Helper()
	l := r.launch(parent, "")
	l.req = r.nextLook()
	return l
}

func (r *laneRig) launch(parent responseLink, frame string) *racingLook {
	ctx, cancel := context.WithCancel(r.ctx)
	l := &racingLook{sink: newCommandSink(wireCommandParser), cancel: cancel}
	req := r.s.client.request("", "none", nil)
	req.Input = []any{userMessage("everything", frame)}
	d := decision{request: req, parent: parent, delta: []any{userMessage("only this", frame)}, sink: l.sink}
	ch := make(chan wireResult, 1)
	l.result = ch
	go func() {
		out, err := r.s.infer(ctx, nil, 0, d)
		ch <- wireResult{out, err}
	}()
	return l
}

// finish answers a look with one command and returns its link.
func (r *laneRig) finish(l *racingLook, id, command string) responseLink {
	r.t.Helper()
	r.say(l.req.Stream, createdAs(id), inProgressAs(id), completedWith(id, textMessageItem(command)))
	res := receive(r.t, l.result)
	if res.err != nil || res.out.timing.Transport != "websocket" || res.out.link.id != id {
		r.t.Fatalf("look %s: %+v", id, res)
	}
	return res.out.link
}

func (r *laneRig) silent(l *racingLook) {
	r.t.Helper()
	select {
	case e := <-l.sink.calls:
		r.t.Fatalf("a cancelled look reached the desktop: %+v", e)
	case <-l.sink.typed:
		r.t.Fatal("a cancelled look reached the desktop by typing")
	default:
	}
}

func TestLooksRaceOnOneSocketFromTheSameParent(t *testing.T) {
	r := newLaneRig(t)
	first := r.look(responseLink{})
	if first.req.Previous != "" || first.req.Stream == "" || !strings.Contains(first.req.raw, "everything") {
		t.Fatalf("first look: %+v", first.req)
	}
	parent := r.finish(first, "root", "wait")

	// All five are with the server before it answers any of them.
	var looks []*racingLook
	lanes := map[string]bool{first.req.Stream: true}
	for range 5 {
		l := r.look(parent)
		if l.req.Previous != "root" || !strings.Contains(l.req.raw, "only this") || strings.Contains(l.req.raw, "everything") {
			t.Fatalf("did not fork: %s", l.req.raw)
		}
		if lanes[l.req.Stream] {
			t.Fatalf("lane %s is taken", l.req.Stream)
		}
		lanes[l.req.Stream] = true
		looks = append(looks, l)
	}

	// Write all commands at once, one character from each in turn.
	lines := make([]string, len(looks))
	for i, l := range looks {
		lines[i] = fmt.Sprintf("click %d00 %d50\n", i+1, i+1)
		r.say(l.req.Stream, createdAs(fmt.Sprintf("r%d", i)), inProgressAs(fmt.Sprintf("r%d", i)))
	}
	for c := range len(lines[0]) {
		for i, l := range looks {
			r.say(l.req.Stream, outputTextDelta(lines[i][c:c+1]))
		}
	}
	for i, l := range looks {
		got := receive(t, l.sink.calls)
		if want := fmt.Sprintf(`{"x":%d00,"y":%d50}`, i+1, i+1); got.Name != "click" || string(got.Args) != want {
			t.Fatalf("look %d got %s %s", i, got.Name, got.Args)
		}
	}
	for i, l := range slices.Backward(looks) {
		id := fmt.Sprintf("r%d", i)
		r.say(l.req.Stream, completedWith(id, textMessageItem(lines[i])))
		res := receive(t, l.result)
		if res.err != nil || res.out.link.id != id || res.out.timing.Depth != 2 || res.out.timing.Transport != "websocket" || len(res.out.calls) != 1 {
			t.Fatalf("look %d: %+v", i, res)
		}
	}
	if r.http.Load() != 0 {
		t.Fatal("used HTTP although the socket was free")
	}
}

func TestCancelledLookCannotTouchTheWinner(t *testing.T) {
	r := newLaneRig(t)
	parent := r.finish(r.look(responseLink{}), "root", "wait")
	winner, quiet, writing := r.look(parent), r.look(parent), r.look(parent)
	r.say(writing.req.Stream, createdAs("w"), inProgressAs("w"), outputTextDelta("click 1"))
	r.say(winner.req.Stream, createdAs("win"), inProgressAs("win"), outputTextDelta("key Tab\n"))
	receive(t, winner.sink.calls)

	// The server says nothing, but both return at once.
	quiet.cancel()
	writing.cancel()
	for _, l := range []*racingLook{quiet, writing} {
		if res := receive(t, l.result); !errors.Is(res.err, context.Canceled) || len(res.out.begun) != 0 {
			t.Fatalf("cancelled: %+v", res)
		}
	}

	// New looks stay off the lanes the server is still working on.
	next := r.look(parent)
	if s := next.req.Stream; s == quiet.req.Stream || s == writing.req.Stream || s == winner.req.Stream {
		t.Fatalf("reused busy lane %s", s)
	}

	r.say(writing.req.Stream, outputTextDelta("0 20\nkey Return\n"), completedWith("w", textMessageItem("click 10 20\nkey Return\n")))
	r.say(quiet.req.Stream, createdAs("q"), inProgressAs("q"), outputTextDelta("key Escape\n"),
		`{"type":"response.failed","response":{"id":"q","error":{"code":"server_error"}}}`)
	r.say(winner.req.Stream, outputTextDelta("type still here"), completedWith("win", textMessageItem("key Tab\ntype still here")))
	res := receive(t, winner.result)
	if res.err != nil || len(res.out.calls) != 2 || res.out.link.id != "win" {
		t.Fatalf("winner: %+v", res)
	}
	r.silent(quiet)
	r.silent(writing)
	if r.finish(next, "next", "wait"); r.http.Load() != 0 {
		t.Fatal("a cancelled look was repeated over HTTP")
	}
	// Only the one that completed has any usage.
	if m := receive(t, r.reports); m.Outcome != "drained" || len(r.reports) != 0 {
		t.Fatalf("%+v and %d more", m, len(r.reports))
	}
}

const billed = `"service_tier":"default","usage":{"input_tokens":3173,"output_tokens":9,"input_tokens_details":{"cached_tokens":3144}}`

func billedAs(id, text string) string {
	return fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"status":"completed",%s,"output":[%s]}}`, id, billed, textMessageItem(text))
}

func checkBilled(t *testing.T, m DecisionTiming) {
	t.Helper()
	if m.Transport != "websocket" || m.ServiceTier != "default" || m.Effort != "none" || m.Depth != 1 || m.Elapsed <= 0 ||
		m.InputTokens == nil || *m.InputTokens != 3173 || *m.OutputTokens != 9 || *m.CachedTokens != 3144 {
		t.Fatalf("usage: %+v", m)
	}
}

func TestEveryLaneAccountsForItsUsageOnce(t *testing.T) {
	quiet := func(r *laneRig) {
		r.t.Helper()
		r.w.lanes.close()
		if len(r.reports) != 0 {
			r.t.Fatalf("counted twice: %+v", <-r.reports)
		}
	}
	t.Run("completed", func(t *testing.T) {
		r := newLaneRig(t)
		l := r.look(responseLink{})
		r.say(l.req.Stream, billedAs("r1", "wait"))
		if res := receive(t, l.result); res.err != nil || *res.out.timing.InputTokens != 3173 {
			t.Fatalf("%+v", res)
		}
		quiet(r)
	})
	t.Run("invalid commands", func(t *testing.T) {
		r := newLaneRig(t)
		l := r.look(responseLink{})
		r.say(l.req.Stream, billedAs("r1", "nonsense"))
		res := receive(t, l.result)
		if !errors.Is(res.err, errInvalidOutput) {
			t.Fatalf("%+v", res)
		}
		checkBilled(t, res.out.timing)
		quiet(r)
	})
	t.Run("cancelled before it completed", func(t *testing.T) {
		r := newLaneRig(t)
		l := r.look(responseLink{})
		l.cancel()
		if res := receive(t, l.result); res.out.timing.InputTokens != nil {
			t.Fatalf("%+v", res)
		}
		r.say(l.req.Stream, createdAs("r1"), inProgressAs("r1"), billedAs("r1", "key Tab"))
		m := receive(t, r.reports)
		checkBilled(t, m)
		if m.Outcome != "drained" {
			t.Fatalf("%+v", m)
		}
		quiet(r)
	})
	t.Run("cancelled after it completed", func(t *testing.T) {
		r := newLaneRig(t)
		// The response ends while the look is still busy with its first line.
		parsing, resume := make(chan struct{}), make(chan struct{})
		sink := newCommandSink(func(line string) (Event, error) {
			close(parsing)
			<-resume
			return wireCommandParser(line)
		})
		ctx, cancel := context.WithCancel(r.ctx)
		defer cancel()
		result := make(chan wireResult, 1)
		go func() {
			out, err := r.w.respond(ctx, decision{request: r.s.client.request("", "none", nil), sink: sink})
			result <- wireResult{out, err}
		}()
		r.say(r.nextLook().Stream, createdAs("r1"), inProgressAs("r1"), outputTextDelta("key Tab\n"))
		receive(t, parsing)
		c := r.w.lanes.current
		r.say(c.lanes[0].name, billedAs("r1", "key Tab\n"))
		for ended := false; !ended; time.Sleep(time.Millisecond) {
			c.mu.Lock()
			ended = c.lanes[0].call == nil
			c.mu.Unlock()
		}
		cancel()
		close(resume)
		res := receive(t, result)
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("%+v", res)
		}
		checkBilled(t, res.out.timing)
		quiet(r)
	})
	t.Run("prefill", func(t *testing.T) {
		r := newLaneRig(t)
		ch := wireDecision(t, r.w, decision{request: r.s.client.request("", "none", nil), prefill: true})
		req := r.nextLook()
		if req.Generate == nil || *req.Generate {
			t.Fatalf("generates: %s", req.raw)
		}
		r.say(req.Stream, `{"type":"response.completed","response":{"id":"p","status":"completed",`+billed+`,"output":[]}}`)
		res := receive(t, ch)
		if res.err != nil || len(res.out.items) != 0 {
			t.Fatalf("%+v", res)
		}
		m := receive(t, r.reports)
		checkBilled(t, m)
		if m.Outcome != "prefill" {
			t.Fatalf("%+v", m)
		}
		// The first look continues from it on another lane.
		if l := r.look(res.out.link); l.req.Previous != "p" || l.req.Stream == req.Stream {
			t.Fatalf("no continuation: %+v", l.req)
		}
		quiet(r)
	})
	t.Run("slow log", func(t *testing.T) {
		r := newLaneRig(t)
		release := make(chan struct{})
		r.w.lanes.report = func(DecisionTiming) { <-release }
		defer close(release)
		loser, winner := r.look(responseLink{}), r.look(responseLink{})
		loser.cancel()
		receive(t, loser.result)
		r.say(loser.req.Stream, billedAs("r1", "wait"))
		r.finish(winner, "r2", "key Tab")
	})
}

func TestLaneNeverMixesResponses(t *testing.T) {
	r := newLaneRig(t)
	streamed, whole := r.look(responseLink{}), r.look(responseLink{})
	r.say(streamed.req.Stream, createdAs("a"), inProgressAs("b"), outputTextDelta("key Return\n"), completedWith("b", textMessageItem("key Return\n")))
	r.say(whole.req.Stream, createdAs("c"), inProgressAs("d"), completedWith("c", textMessageItem("key Return")))
	for _, l := range []*racingLook{streamed, whole} {
		if res := receive(t, l.result); !errors.Is(res.err, errInvalidOutput) || len(res.out.calls) != 0 {
			t.Fatalf("mixed two responses: %+v", res)
		}
		r.silent(l)
	}
	// Response a is still running for all we know.
	c := r.w.lanes.current
	c.mu.Lock()
	taken := c.lanes[0].call != nil
	c.mu.Unlock()
	if !taken || r.http.Load() != 0 {
		t.Fatalf("taken=%t, %d HTTP requests", taken, r.http.Load())
	}
}

// Cancelling a WebSocket write closes the connection. A loser may be halfway
// through sending its screenshot when another look wins.
func TestCancellingAWriteKeepsTheSocket(t *testing.T) {
	r := newLaneRig(t)
	winner := r.look(responseLink{})
	r.say(winner.req.Stream, createdAs("win"), inProgressAs("win"), outputTextDelta("key Tab\n"))
	receive(t, winner.sink.calls)

	// The server doesn't read, so this one is stuck and the next one waits.
	stuck := r.launch(responseLink{}, strings.Repeat("x", 8<<20))
	r.w.mu.Lock()
	c := r.w.lanes.current
	r.w.mu.Unlock()
	for len(c.writing) == 0 {
		time.Sleep(time.Millisecond)
	}
	waiting := r.launch(responseLink{}, "never sent")
	for active := 0; active < 3; time.Sleep(time.Millisecond) {
		active = 0
		c.mu.Lock()
		for _, l := range c.lanes {
			if l.call != nil {
				active++
			}
		}
		c.mu.Unlock()
	}
	stuck.cancel()
	waiting.cancel()
	for _, l := range []*racingLook{stuck, waiting} {
		if res := receive(t, l.result); !errors.Is(res.err, context.Canceled) {
			t.Fatalf("cancelled: %+v", res)
		}
	}

	if _, b, err := r.conn.Read(r.ctx); err != nil || len(b) < 8<<20 {
		t.Fatalf("expected the rest of the stuck look, got %d bytes, %v", len(b), err)
	}
	last := r.look(responseLink{})
	if strings.Contains(last.req.raw, "never sent") {
		t.Fatal("sent a look that was cancelled while it waited")
	}
	r.finish(last, "last", "wait")
	r.finish(winner, "win", "key Tab\n")
	if r.http.Load() != 0 {
		t.Fatal("fell back to HTTP")
	}
}

func TestParentOutlivesALongWait(t *testing.T) {
	r := newLaneRig(t)
	root := r.look(responseLink{})
	parent := r.finish(root, "root", "key Tab")
	lanes := make(map[string]bool)
	for i := range 3 * laneNames {
		l := r.look(parent)
		if l.req.Previous != "root" || l.req.Stream == root.req.Stream {
			t.Fatalf("look %d lost its parent: %+v", i, l.req)
		}
		lanes[l.req.Stream] = true
		r.finish(l, fmt.Sprintf("r%d", i), "wait")
	}
	if len(lanes) > laneNames {
		t.Fatalf("used %d names", len(lanes))
	}
}

func TestParentLaneIsTheLastToBeReused(t *testing.T) {
	c := &laneConn{}
	start := func(parent string) *laneCall {
		t.Helper()
		call, err := c.start(parent)
		if err != nil {
			t.Fatal(err)
		}
		return call
	}
	deliver := func(call *laneCall, kind, id string) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.deliver(call, responseEvent{Type: kind, Response: responseData{ID: id}}, nil)
	}
	root := start("")
	deliver(root, "response.completed", "root")
	// Looks with nothing to continue leave a parent alone while it is in use.
	for i := range 3 * laneNames {
		deliver(start(""), "response.completed", fmt.Sprint("other-", i))
		fork := start("root")
		if fork.parent != root.lane {
			t.Fatalf("lost its parent after %d other looks", i+1)
		}
		deliver(fork, "response.completed", fmt.Sprint("fork-", i))
	}
	fork := start("root")
	if fork.parent != root.lane {
		t.Fatal("no parent")
	}
	deliver(fork, "response.created", "fork")
	// Everything else has been used since, more than once.
	for i := range 3 * laneNames {
		call := start("")
		if call.lane == root.lane || call.lane == fork.lane {
			t.Fatal("took a lane that is still needed")
		}
		deliver(call, "response.completed", fmt.Sprint(i))
	}
	deliver(fork, "response.in_progress", "fork")
	if call := start(""); call.lane != root.lane {
		t.Fatalf("lane stayed reserved, got %s", call.lane.name)
	}
}

func TestLaneFallbacks(t *testing.T) {
	overHTTP := func(r *laneRig, l *racingLook) {
		r.t.Helper()
		if res := receive(r.t, l.result); res.err != nil || res.out.timing.Transport != "http-fallback" || len(res.out.calls) != 1 {
			r.t.Fatalf("want HTTP, got %+v", res)
		}
	}

	t.Run("lost parent", func(t *testing.T) {
		r := newLaneRig(t)
		parent := r.finish(r.look(responseLink{}), "root", "wait")
		lost, other := r.look(parent), r.look(parent)
		r.say(other.req.Stream, createdAs("o"), inProgressAs("o"), outputTextDelta("key Tab\n"))
		receive(t, other.sink.calls)
		r.say(lost.req.Stream, `{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"previous_response_not_found","param":"previous_response_id"}}`)
		overHTTP(r, lost)
		// Later looks don't ask for it again, on the same socket.
		full := r.look(parent)
		if full.req.Previous != "" || !strings.Contains(full.req.raw, "everything") {
			t.Fatalf("still forks: %s", full.req.raw)
		}
		link := r.finish(full, "new", "wait")
		if link.depth != 1 {
			t.Fatalf("depth %d", link.depth)
		}
		if again := r.look(link); again.req.Previous != "new" {
			t.Fatalf("no new chain: %+v", again.req)
		}
		r.finish(other, "o", "key Tab\n")
	})

	t.Run("failed lane leaves the rest alone", func(t *testing.T) {
		r := newLaneRig(t)
		bad, begun, invalid, rejected, garbled, good := r.look(responseLink{}), r.look(responseLink{}), r.look(responseLink{}), r.look(responseLink{}), r.look(responseLink{}), r.look(responseLink{})
		r.say(begun.req.Stream, outputTextDelta("key Tab\n"))
		receive(t, begun.sink.calls)
		failed := `{"type":"response.failed","response":{"error":{"code":"server_error"}}}`
		r.say(bad.req.Stream, failed)
		r.say(begun.req.Stream, failed)
		r.say(invalid.req.Stream, outputTextDelta("nonsense\n"))
		r.say(rejected.req.Stream, `{"type":"error","error":{"code":"insufficient_quota"}}`)
		r.say(garbled.req.Stream, `{"type":"response.output_text.delta","output_index":"zero","delta":"key Escape\n"}`)
		overHTTP(r, bad)
		overHTTP(r, garbled)
		r.silent(garbled)
		if res := receive(t, begun.result); res.err == nil || len(res.out.begun) != 1 {
			t.Fatalf("begun: %+v", res)
		}
		if res := receive(t, invalid.result); !errors.Is(res.err, errInvalidOutput) {
			t.Fatalf("invalid: %+v", res)
		}
		if res := receive(t, rejected.result); !errors.Is(res.err, errProviderRejected) {
			t.Fatalf("rejected: %+v", res)
		}
		r.finish(good, "good", "wait")
		if n := r.http.Load(); n != 2 {
			t.Fatalf("%d HTTP requests, want 2", n)
		}
	})

	t.Run("socket lost", func(t *testing.T) {
		r := newLaneRig(t)
		begun, early := r.look(responseLink{}), r.look(responseLink{})
		r.say(early.req.Stream, outputTextDelta("click 1"))
		r.say(begun.req.Stream, outputTextDelta("type hello"))
		expectText(t, receive(t, begun.sink.typed), "hello")
		r.conn.CloseNow()
		overHTTP(r, early)
		if res := receive(t, begun.result); res.err == nil || len(res.out.begun) != 1 {
			t.Fatalf("begun: %+v", res)
		}
		if n := r.http.Load(); n != 1 {
			t.Fatalf("%d HTTP requests, want 1", n)
		}
		r.takeSpare()
		r.finish(r.look(responseLink{id: "gone", depth: 1}), "r2", "wait")
	})

	t.Run("hourly limit", func(t *testing.T) {
		r := newLaneRig(t)
		running := r.look(responseLink{})
		r.say(running.req.Stream, createdAs("r1"), inProgressAs("r1"), outputTextDelta("key Tab\n"))
		receive(t, running.sink.calls)
		refused := r.look(responseLink{})
		r.send(`{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"websocket_connection_limit_reached"}}`)
		overHTTP(r, refused)
		old := r.conn
		r.takeSpare()
		r.finish(r.look(responseLink{}), "r2", "wait")
		// The old connection closes only once its last look is done.
		spare := r.conn
		r.conn = old
		link := r.finish(running, "r1", "key Tab\n")
		if _, _, err := old.Read(r.ctx); err == nil || r.ctx.Err() != nil {
			t.Fatalf("old connection still open: %v", err)
		}
		r.conn = spare
		if l := r.look(link); l.req.Previous != "" {
			t.Fatal("continued a response from another connection")
		}
	})

	t.Run("no free lane", func(t *testing.T) {
		r := newLaneRig(t)
		var looks []*racingLook
		for range laneActive {
			looks = append(looks, r.look(responseLink{}))
		}
		overHTTP(r, r.launch(responseLink{}, ""))
		looks[0].cancel()
		receive(t, looks[0].result)
		overHTTP(r, r.launch(responseLink{}, "")) // the server isn't done with it
		r.finish(looks[1], "r1", "wait")
		r.finish(r.look(responseLink{}), "r2", "wait")
	})

	for name, reply := range map[string]string{
		"names ignored":  createdAs("r1"),
		"names rejected": `{"type":"error","error":{"type":"invalid_request_error","code":"unknown_parameter","param":"stream_id"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newLaneRig(t)
			a, b := r.look(responseLink{}), r.look(responseLink{})
			r.send(reply)
			overHTTP(r, a)
			overHTTP(r, b)
			// Back to one response per connection, and HTTP for the rest.
			r.takeSpare()
			var l *racingLook
			for l == nil {
				l = r.launch(responseLink{}, "")
				select {
				case <-l.result: // the spare was not in place yet
					l = nil
				case <-time.After(50 * time.Millisecond):
				}
			}
			if req := r.nextLook(); req.Stream != "" {
				t.Fatalf("still names streams: %s", req.raw)
			}
			overHTTP(r, r.launch(responseLink{}, ""))
			r.send(completedWith("r2", textMessageItem("wait")))
			if res := receive(t, l.result); res.err != nil || res.out.timing.Transport != "websocket" {
				t.Fatalf("single socket: %+v", res)
			}
		})
	}
}

// Without lanes, respond reads the connection itself. No lane reader may be
// left on it or show up later.
func TestLeavingLanesNeverSharesAReader(t *testing.T) {
	single := func(r *laneRig) {
		r.t.Helper()
		for range 5 {
			ch := wireDecision(r.t, r.w, decision{request: r.s.client.request("", "none", nil), sink: newCommandSink(wireCommandParser)})
			if req := r.nextLook(); req.Stream != "" {
				r.t.Fatalf("still names streams: %s", req.raw)
			}
			r.send(completedWith("r", textMessageItem("wait")))
			if res := receive(r.t, ch); res.err != nil || res.out.link.id != "r" {
				r.t.Fatalf("lost its response to another reader: %+v", res)
			}
		}
	}
	t.Run("look waiting for the lock", func(t *testing.T) {
		r := newLaneRig(t)
		first := r.look(responseLink{})
		r.w.mu.Lock()
		waiting := r.launch(responseLink{}, "")
		time.Sleep(20 * time.Millisecond) // past the first check
		r.send(createdAs("unnamed"))
		if res := receive(t, first.result); res.out.timing.Transport != "http-fallback" {
			t.Fatalf("%+v", res)
		}
		r.w.mu.Unlock()
		if res := receive(t, waiting.result); res.out.timing.Transport != "http-fallback" {
			t.Fatalf("%+v", res)
		}
		r.w.mu.Lock()
		_ = r.w.connectReady()
		r.w.mu.Unlock()
		r.takeSpare()
		single(r)
	})
	t.Run("found on a retired connection", func(t *testing.T) {
		r := newLaneRig(t)
		first := r.look(responseLink{})
		old := r.w.lanes.current
		old.retire()
		oldPeer := r.conn
		r.takeSpare()
		second := r.look(responseLink{}) // on the next connection, by name
		spare := r.conn
		r.conn = oldPeer
		r.send(createdAs("unnamed"))
		receive(t, first.result)
		for !r.w.lanes.unsupported.Load() {
			time.Sleep(time.Millisecond)
		}
		r.takeSpare() // the third one, for single responses
		single(r)
		r.conn = spare
		r.finish(second, "r2", "wait")
	})
}

// takeSpare moves the script to the connection that was opened ahead.
func (r *laneRig) takeSpare() {
	r.t.Helper()
	r.conn = receive(r.t, r.spares)
	r.conn.SetReadLimit(-1)
	for {
		r.w.mu.Lock()
		s := r.w.spare
		r.w.mu.Unlock()
		if s != nil {
			<-s.done
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func TestLaneDrainIsBounded(t *testing.T) {
	shorten(t, &laneDrain, 30*time.Millisecond)
	r := newLaneRig(t)
	winner, loser := r.look(responseLink{}), r.look(responseLink{})
	r.say(winner.req.Stream, createdAs("win"), inProgressAs("win"), outputTextDelta("key Tab\n"))
	receive(t, winner.sink.calls)
	loser.cancel()
	receive(t, loser.result)
	r.w.mu.Lock()
	c := r.w.lanes.current
	r.w.mu.Unlock()
	for !c.isRetired() {
		time.Sleep(time.Millisecond)
	}
	// The next look uses the spare while the winner finishes.
	old := r.conn
	r.takeSpare()
	r.finish(r.look(responseLink{}), "r2", "wait")
	r.conn = old
	r.finish(winner, "win", "key Tab\n")
	if _, _, err := old.Read(r.ctx); err == nil || r.ctx.Err() != nil {
		t.Fatalf("old connection still open: %v", err)
	}
}

func TestClosingEndsEveryLane(t *testing.T) {
	r := newLaneRig(t)
	loser, a, b := r.look(responseLink{}), r.look(responseLink{}), r.look(responseLink{})
	loser.cancel()
	receive(t, loser.result)
	c := r.w.lanes.current
	r.s.client.endpoint = "http://127.0.0.1:1"
	r.w.lanes.close() // returns only once the reader has
	select {
	case <-c.gone:
	default:
		t.Fatal("still reading")
	}
	for _, l := range []*racingLook{a, b} {
		if res := receive(t, l.result); res.err == nil {
			t.Fatalf("finished after close: %+v", res)
		}
	}
	if _, err := r.w.respond(r.ctx, decision{request: r.s.client.request("", "none", nil), sink: newCommandSink(wireCommandParser)}); err == nil {
		t.Fatal("accepted a look after close")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.lanes {
		if l.call != nil {
			t.Fatalf("%s is still taken", l.name)
		}
	}
}

// strictLanes answers like the documented server. It keeps only the latest
// response of every lane and refuses anything past its limits.
type strictLanes struct {
	mu     sync.Mutex
	cached map[string]string // lane to response
	active map[string]bool
	seq    int
	broken []string
}

func (s *strictLanes) serve(ctx context.Context, c *websocket.Conn, rng *rand.Rand) {
	c.SetReadLimit(-1)
	for {
		_, raw, err := c.Read(ctx)
		if err != nil {
			return
		}
		var req struct {
			Stream   string `json:"stream_id"`
			Previous string `json:"previous_response_id"`
		}
		_ = json.Unmarshal(raw, &req)
		pause := func() time.Duration { return time.Duration(rng.IntN(3000)) * time.Microsecond }
		queued, writing, ending := pause(), pause(), pause()
		s.mu.Lock()
		s.seq++
		id := fmt.Sprintf("r%d", s.seq)
		if s.active[req.Stream] {
			s.broken = append(s.broken, "overlap on "+req.Stream)
		}
		s.active[req.Stream] = true
		s.cached[req.Stream] = s.cached[req.Stream] // counts names
		if len(s.active) > 16 || len(s.cached) > 32 {
			s.broken = append(s.broken, "too many lanes")
		}
		s.mu.Unlock()
		go func() {
			send := func(msg string) { _ = c.Write(ctx, websocket.MessageText, []byte(onLane(req.Stream, msg))) }
			send(createdAs(id))
			time.Sleep(queued)
			s.mu.Lock()
			found := req.Previous == ""
			for lane, last := range s.cached {
				found = found || last == req.Previous && lane != req.Stream
			}
			if !found {
				s.broken = append(s.broken, "lost parent "+req.Previous)
			}
			s.cached[req.Stream] = ""
			s.mu.Unlock()
			send(inProgressAs(id))
			// Everything a look says names the response it belongs to.
			line := "key " + id + "\n"
			send(outputTextDelta(line[:3]))
			time.Sleep(writing)
			send(outputTextDelta(line[3:]))
			time.Sleep(ending)
			s.mu.Lock()
			s.cached[req.Stream] = id
			delete(s.active, req.Stream)
			s.mu.Unlock()
			send(completedWith(id, textMessageItem(line)))
		}()
	}
}

func TestLanesUnderChurn(t *testing.T) {
	r := newLaneRig(t)
	server := &strictLanes{cached: make(map[string]string), active: make(map[string]bool)}
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	go server.serve(ctx, r.conn, rand.New(rand.NewPCG(1, 2)))

	var parent responseLink
	forked := 0
	for round := range 60 {
		var looks []*racingLook
		first := make(chan int, 5)
		for i := range 5 {
			l := r.launch(parent, "")
			looks = append(looks, l)
			go func() {
				select {
				case e := <-l.sink.calls:
					l.sink.calls <- e
					first <- i
				case <-ctx.Done():
				}
			}()
			time.Sleep(200 * time.Microsecond)
		}
		won := receive(t, first)
		for i, l := range looks {
			if i != won {
				l.cancel()
			}
		}
		for i, l := range looks {
			res := receive(t, l.result)
			if i != won {
				continue // it may have completed before it was cancelled
			}
			if res.err != nil || res.out.timing.Transport != "websocket" {
				t.Fatalf("round %d: %+v", round, res)
			}
			// A mixup would run a command of another response.
			if got := string(receive(t, l.sink.calls).Args); got != fmt.Sprintf(`{"combo":%q}`, res.out.link.id) {
				t.Fatalf("round %d: %s belongs to another look than %s", round, got, res.out.link.id)
			}
			parent = res.out.link
			parent.results = []any{userMessage("done", "")}
			if parent.depth > 1 {
				forked++
			}
		}
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.broken) != 0 {
		t.Fatalf("broke the server's rules: %q", server.broken)
	}
	// The chain restarts by itself every maxLiveChain responses.
	if forked < 55 || r.http.Load() != 0 {
		t.Fatalf("forked %d times, %d HTTP requests", forked, r.http.Load())
	}
}

// fastLaneSession is a whole session whose Responses socket is scripted. The
// channel has the connection that was dialed first. The spare can overtake it.
func fastLaneSession(t *testing.T, upgrade <-chan struct{}) (*openAISession, *openAIPeer, chan string, chan *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	first, posts := make(chan *websocket.Conn, 1), make(chan string, 4)
	var dials atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			posts <- string(b)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: %s\n\n", completedWith("http", textMessageItem("key Tab")))
			return
		}
		n := dials.Add(1)
		select {
		case <-upgrade:
		case <-ctx.Done():
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		if n == 1 {
			first <- c
		}
		<-ctx.Done()
	}))
	t.Cleanup(server.Close)
	t.Cleanup(cancel)
	session, err := (OpenAI{ResponsesURL: "ws" + strings.TrimPrefix(server.URL, "http")}).Connect(ctx, SessionConfig{
		APIKey: "test-key", SystemPrompt: "fast prompt", Tools: DesktopTools("openai", true), ParseCommand: testFastParser,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	p := &openAIPeer{t: t, ctx: ctx, Session: session}
	s := session.(*openAISession)
	select {
	case <-upgrade:
		<-s.live.ready
		p.conn = receive(t, first)
	default:
	}
	return s, p, posts, first
}

func closedChan() chan struct{} { c := make(chan struct{}); close(c); return c }

func TestSessionLooksOverlapOnTheWarmSocket(t *testing.T) {
	shorten(t, &fastLookInterval, 5*time.Millisecond)
	s, p, posts, _ := fastLaneSession(t, closedChan())
	p.must(s.SendFrame(p.ctx, []byte("screen-1")))
	p.must(s.SendText(p.ctx, "press tab"))
	one := p.nextLook()
	time.Sleep(6 * time.Millisecond)
	p.must(s.SendFrame(p.ctx, []byte("screen-2")))
	two := p.nextLook()
	if one.Stream == two.Stream || !strings.Contains(two.raw, imageURL([]byte("screen-2"))) {
		t.Fatalf("no overlap: %s", two.raw)
	}

	// The later look wins. The first one catches up too late.
	p.say(two.Stream, createdAs("r2"), inProgressAs("r2"), outputTextDelta("key Tab\n"))
	ev := fastWaitEvent(t, s, EventToolCall)
	if ev.Name != "key" || string(ev.Frame) != "screen-2" {
		t.Fatalf("winner: %+v", ev)
	}
	p.say(one.Stream, createdAs("r1"), inProgressAs("r1"), outputTextDelta("key Escape\n"), completedWith("r1", textMessageItem("key Escape\n")))
	p.say(two.Stream, completedWith("r2", textMessageItem("key Tab\n")))
	if end := fastWaitEvent(t, s, EventTurnEnd); end.Decision.Transport != "websocket" {
		t.Fatalf("turn end: %+v", end.Decision)
	}
	p.must(s.SendToolResult(p.ctx, ev.ID, ev.Name, "pressed", false))
	p.must(s.SendFrame(p.ctx, []byte("screen-3")))

	// The next step continues the winner, on a lane of its own.
	three := p.nextLook()
	if three.Previous != "r2" || three.Stream == two.Stream || strings.Contains(three.raw, "fast prompt") || !strings.Contains(three.raw, "pressed") {
		t.Fatalf("not a continuation: %s", three.raw)
	}
	// It fails halfway. What it still writes must not run.
	p.say(three.Stream, createdAs("r3"), inProgressAs("r3"), outputTextDelta("key Down\n"))
	ev = fastWaitEvent(t, s, EventToolCall)
	p.must(s.SendToolResult(p.ctx, ev.ID, ev.Name, "ERROR: no window", false))
	four := p.nextLook()
	p.say(three.Stream, outputTextDelta("key Up\n"), completedWith("r3", textMessageItem("key Down\nkey Up\n")))
	p.say(four.Stream, createdAs("r4"), inProgressAs("r4"), completedWith("r4", textMessageItem("done")))
	if ev = fastWaitEvent(t, s, EventToolCall); ev.Name != "done" {
		t.Fatalf("ran the rest of a failed step: %+v", ev)
	}
	if len(posts) != 0 {
		t.Fatalf("used HTTP: %s", <-posts)
	}
}
