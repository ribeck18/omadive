package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// recordingSink logs what the desktop would see, in order.
type recordingSink struct {
	calls   chan Event
	typed   chan *TextStream
	decline bool
}

func newRecordingSink() *recordingSink {
	return &recordingSink{calls: make(chan Event, 8), typed: make(chan *TextStream, 8)}
}
func (s *recordingSink) call(e Event) { s.calls <- e }
func (s *recordingSink) typing(string) *TextStream {
	if s.decline {
		return nil
	}
	t := NewTextStream()
	s.typed <- t
	return t
}

func quote(s string) string { b, _ := json.Marshal(s); return string(b) }

func itemAdded(i int, id, name string) string {
	return fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":{"type":"function_call","status":"in_progress","call_id":%q,"name":%q,"arguments":""}}`, i, id, name)
}
func argsDelta(i int, delta string) string {
	return fmt.Sprintf(`{"type":"response.function_call_arguments.delta","output_index":%d,"delta":%s}`, i, quote(delta))
}
func callItem(id, name, args string) string {
	return fmt.Sprintf(`{"type":"function_call","status":"completed","call_id":%q,"name":%q,"arguments":%s}`, id, name, quote(args))
}
func itemDone(i int, item string) string {
	return fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, i, item)
}
func completedWith(id string, items ...string) string {
	return fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"status":"completed","output":[%s]}}`, id, strings.Join(items, ","))
}

func nextText(t *testing.T, s *TextStream) (string, *TextEnd) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	text, end, err := s.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return text, end
}

func expectText(t *testing.T, s *TextStream, want string) {
	t.Helper()
	var got string
	for len(got) < len(want) {
		text, end := nextText(t, s)
		if end != nil {
			t.Fatalf("ended after %q, want %q", got, want)
		}
		got += text
	}
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("nothing arrived")
	}
	panic("unreachable")
}

func shorten(t *testing.T, v *time.Duration, d time.Duration) {
	old := *v
	*v = d
	t.Cleanup(func() { *v = old })
}

func TestTypedTextArrivesBeforeTheResponseEnds(t *testing.T) {
	w, p := newResponseWire(t)
	defer w.close()
	sink := newRecordingSink()
	ch := wireDecision(t, w, decision{words: "write", sink: sink})
	p.readResponse("response.create")
	p.send(`{"type":"response.created","response":{"id":"r1"}}`)
	p.send(itemAdded(1, "t", "type"))
	p.send(argsDelta(1, `{"last":true,"text":"Once `))
	s := receive(t, sink.typed)
	expectText(t, s, "Once ")
	p.send(argsDelta(1, `upon\n a`))
	expectText(t, s, "upon\n a")
	args := `{"last":true,"text":"Once upon\n a time"}`
	item := callItem("t", "type", args)
	p.send(itemDone(1, item)) // the server may skip deltas
	expectText(t, s, " time")
	p.send(completedWith("r1", `{"type":"reasoning"}`, item))
	res := receive(t, ch)
	if res.err != nil || res.out.open != s || len(res.out.begun) != 1 || res.out.begun[0].Typing != s ||
		len(res.out.calls) != 1 || string(res.out.calls[0].Args) != args || res.out.first <= 0 || res.out.link.id != "r1" {
		t.Fatalf("%+v", res)
	}
	s.Finish(TextEnd{Last: true}) // left to the caller
	if _, end := nextText(t, s); end == nil || !end.Last || end.More {
		t.Fatal(end)
	}
}

func TestCallsKeepTheirOrderAroundTypedText(t *testing.T) {
	w, p := newResponseWire(t)
	defer w.close()
	sink := newRecordingSink()
	ch := wireDecision(t, w, decision{words: "write", sink: sink})
	p.readResponse("response.create")
	key := callItem("k", "key", `{"combo":"ctrl+n"}`)
	typ := callItem("t", "type", `{"submit":true,"text":"hi"}`)
	end := callItem("e", "key", `{"combo":"ctrl+s"}`)
	p.send(itemAdded(0, "k", "key"))
	p.send(itemDone(0, key))
	p.send(itemAdded(1, "t", "type"))
	if e := receive(t, sink.calls); e.ID != "k" || !e.MoreInBatch || string(e.Args) != `{"combo":"ctrl+n"}` {
		t.Fatal(e)
	}
	p.send(argsDelta(1, `{"submit":true,"text":"hi"}`))
	s := receive(t, sink.typed)
	expectText(t, s, "hi")
	p.send(itemDone(1, typ))
	p.send(itemAdded(2, "e", "key"))
	if _, end := nextText(t, s); end == nil || !end.More || !end.Submit || end.Last || end.Err != nil {
		t.Fatal(end)
	}
	p.send(itemDone(2, end))
	p.send(completedWith("r", key, typ, end))
	res := receive(t, ch)
	if res.err != nil || res.out.open != nil || len(res.out.begun) != 2 || len(res.out.calls) != 3 || len(sink.calls) != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestDeclinedTextAndSingleCallsWaitForTheResponse(t *testing.T) {
	w, p := newResponseWire(t)
	defer w.close()
	sink := newRecordingSink()
	sink.decline = true
	ch := wireDecision(t, w, decision{words: "write", sink: sink})
	p.readResponse("response.create")
	item := callItem("t", "type", `{"text":"hi"}`)
	p.send(itemAdded(0, "t", "type"))
	p.send(argsDelta(0, `{"text":"h`))
	p.send(argsDelta(0, `i"}`))
	p.send(itemDone(0, item))
	p.send(completedWith("r", item))
	if res := receive(t, ch); res.err != nil || len(res.out.begun) != 0 || res.out.open != nil || len(res.out.calls) != 1 {
		t.Fatalf("%+v", res)
	}
}

func TestLongOutputOutlivesTheIdleLimit(t *testing.T) {
	shorten(t, &responseIdle, 250*time.Millisecond)
	w, p := newResponseWire(t)
	defer w.close()
	sink := newRecordingSink()
	start := time.Now()
	ch := wireDecision(t, w, decision{words: "write", sink: sink})
	p.readResponse("response.create")
	p.send(itemAdded(0, "t", "type"))
	p.send(argsDelta(0, `{"text":"`))
	for range 15 {
		p.send(argsDelta(0, "word "))
		time.Sleep(50 * time.Millisecond)
	}
	p.send(argsDelta(0, `"}`))
	item := callItem("t", "type", `{"text":"`+strings.Repeat("word ", 15)+`"}`)
	p.send(itemDone(0, item))
	p.send(completedWith("r", item))
	if res := receive(t, ch); res.err != nil || time.Since(start) < 2*responseIdle {
		t.Fatal(res.err, time.Since(start))
	}
	expectText(t, receive(t, sink.typed), strings.Repeat("word ", 15))
}

// Text that was typed must never be typed again by a retry over HTTP.
func TestNothingIsRetriedAfterTextHasBegun(t *testing.T) {
	item := callItem("t", "type", `{"text":"half"}`)
	for name, fail := range map[string]func(*openAIPeer){
		"idle":       func(*openAIPeer) {},
		"closed":     func(p *openAIPeer) { p.conn.CloseNow() },
		"failed":     func(p *openAIPeer) { p.send(`{"type":"response.failed"}`) },
		"incomplete": func(p *openAIPeer) { p.send(`{"type":"response.incomplete","response":{"id":"r"}}`) },
		"changed":    func(p *openAIPeer) { p.send(itemDone(0, callItem("t", "type", `{"text":"other"}`))) },
		"missing":    func(p *openAIPeer) { p.send(completedWith("r")) },
		"unfinished": func(p *openAIPeer) { p.send(completedWith("r", strings.Replace(item, "completed", "incomplete", 1))) },
	} {
		t.Run(name, func(t *testing.T) {
			if name == "idle" {
				shorten(t, &responseIdle, 100*time.Millisecond)
			}
			w, p := newResponseWire(t)
			defer w.close()
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("retried") }))
			defer server.Close()
			s := &openAISession{ctx: w.ctx, live: w, client: newResponsesClient(server.URL, SessionConfig{}), memory: NewMemory()}
			sink := newRecordingSink()
			ch := make(chan wireResult, 1)
			go func() {
				out, err := s.infer(w.ctx, &desktopTurn{}, 0, decision{words: "write", sink: sink})
				ch <- wireResult{out, err}
			}()
			p.readResponse("response.create")
			p.send(itemAdded(0, "t", "type"))
			p.send(argsDelta(0, `{"text":"half`))
			expectText(t, receive(t, sink.typed), "half")
			fail(p)
			if res := receive(t, ch); res.err == nil || len(res.out.begun) != 1 || res.out.open == nil {
				t.Fatalf("%+v", res)
			}
		})
	}
}

func TestCancelledDecisionReportsBegunText(t *testing.T) {
	w, p := newResponseWire(t)
	defer w.close()
	ctx, cancel := context.WithCancel(w.ctx)
	sink := newRecordingSink()
	ch := make(chan wireResult, 1)
	go func() { out, err := w.respond(ctx, decision{sink: sink}); ch <- wireResult{out, err} }()
	p.readResponse("response.create")
	p.send(itemAdded(0, "t", "type"))
	p.send(argsDelta(0, `{"text":"half`))
	receive(t, sink.typed)
	cancel()
	if res := receive(t, ch); !errors.Is(res.err, context.Canceled) || len(res.out.begun) != 1 || res.out.open == nil {
		t.Fatalf("%+v", res)
	}
}

func TestSteerJustBeforeACall(t *testing.T) {
	item := callItem("t", "type", `{"text":"new"}`)
	begin := func(t *testing.T) (*openAIPeer, *recordingSink, <-chan wireResult, chan LiveRequest) {
		w, p := newResponseWire(t)
		t.Cleanup(w.close)
		sink, updates := newRecordingSink(), make(chan LiveRequest, 1)
		ch := wireDecision(t, w, decision{words: "write", sink: sink, updates: updates})
		p.readResponse("response.create")
		p.send(`{"type":"response.created","response":{"id":"r1"}}`)
		updates <- LiveRequest{Text: "write new"}
		p.readResponse("response.steer")
		return p, sink, ch, updates
	}
	const accepted = `{"type":"response.steer.accepted","steer":{"previous_response_id":"r1"}}`
	t.Run("interrupts", func(t *testing.T) {
		p, sink, ch, _ := begin(t)
		p.send(accepted)
		p.send(itemAdded(0, "old", "type"))
		p.send(argsDelta(0, `{"text":"ol`))
		p.send(`{"type":"response.incomplete","response":{"id":"r1","incomplete_details":{"reason":"steered"}}}`)
		p.send(`{"type":"response.created","response":{"id":"r2"}}`)
		p.send(itemAdded(0, "t", "type"))
		p.send(argsDelta(0, `{"text":"new"}`))
		expectText(t, receive(t, sink.typed), "new")
		p.send(completedWith("r2", item))
		if res := receive(t, ch); res.err != nil || !res.out.timing.Steered || res.out.applied != "write new" || len(res.out.begun) != 1 {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("queues", func(t *testing.T) {
		p, sink, ch, _ := begin(t)
		p.send(itemAdded(0, "t", "type"))
		p.send(argsDelta(0, `{"text":"new"}`))
		p.send(completedWith("r1", item))
		p.send(accepted) // trails the call
		res := receive(t, ch)
		if res.err != nil || len(sink.typed) != 0 || len(res.out.calls) != 1 || res.out.link.words != "write new" {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("types once settled", func(t *testing.T) {
		shorten(t, &steerSettle, 50*time.Millisecond)
		p, sink, ch, _ := begin(t)
		p.send(accepted)
		p.send(itemAdded(0, "t", "type"))
		p.send(argsDelta(0, `{"text":"n`))
		time.Sleep(60 * time.Millisecond)
		p.send(argsDelta(0, `ew"}`))
		expectText(t, receive(t, sink.typed), "new")
		p.send(completedWith("r1", item))
		if res := receive(t, ch); res.err != nil || res.out.open == nil {
			t.Fatalf("%+v", res)
		}
	})
}

func TestNoSteerOnceACallIsBeingWritten(t *testing.T) {
	w, p := newResponseWire(t)
	defer w.close()
	sink, updates := newRecordingSink(), make(chan LiveRequest, 1)
	ch := wireDecision(t, w, decision{words: "write", sink: sink, updates: updates})
	p.readResponse("response.create")
	p.send(`{"type":"response.created","response":{"id":"r1"}}`)
	p.send(itemAdded(0, "t", "type"))
	p.send(argsDelta(0, `{"text":"a`))
	receive(t, sink.typed)
	updates <- LiveRequest{Text: "write more"}
	time.Sleep(300 * time.Millisecond) // past the steering interval
	item := callItem("t", "type", `{"text":"a"}`)
	p.send(completedWith("r1", item))
	if res := receive(t, ch); res.err != nil || res.out.timing.Steered {
		t.Fatalf("%+v", res)
	}
	ch = wireDecision(t, w, decision{words: "next"})
	p.readResponse("response.create") // not a steer
	p.send(completedWith("r2"))
	if res := receive(t, ch); res.err != nil {
		t.Fatal(res.err)
	}
}

func sseServer(t *testing.T, serve func(send func(string), r *http.Request)) responsesClient {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		serve(func(s string) {
			var e struct{ Type string }
			_ = json.Unmarshal([]byte(s), &e)
			fmt.Fprintf(w, ": keep-alive\n\nevent: %s\ndata: %s\n\n", e.Type, s)
			w.(http.Flusher).Flush()
		}, r)
	}))
	t.Cleanup(server.Close)
	return newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"})
}

func TestResponsesStreamOverHTTP(t *testing.T) {
	more := make(chan struct{})
	item := callItem("t", "type", `{"text":"one two"}`)
	c := sseServer(t, func(send func(string), r *http.Request) {
		if b, _ := io.ReadAll(r.Body); !strings.Contains(string(b), `"stream":true`) || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error(string(b))
		}
		send(itemAdded(0, "t", "type"))
		send(argsDelta(0, `{"text":"one`))
		<-more
		send(argsDelta(0, ` two"}`))
		send(itemDone(0, item))
		send(completedWith("r", item))
	})
	sink := newRecordingSink()
	ch := make(chan wireResult, 1)
	go func() {
		out, err := c.stream(t.Context(), c.request("", "low", nil), sink)
		ch <- wireResult{out, err}
	}()
	s := receive(t, sink.typed)
	expectText(t, s, "one")
	close(more)
	expectText(t, s, " two")
	if res := receive(t, ch); res.err != nil || res.out.open != s || len(res.out.calls) != 1 {
		t.Fatalf("%+v", res)
	}
}

func TestResponsesStreamFailuresOverHTTP(t *testing.T) {
	shorten(t, &responseIdle, 100*time.Millisecond)
	for name, test := range map[string]struct {
		serve func(func(string), *http.Request)
		want  string
	}{
		"idle":  {func(send func(string), r *http.Request) { send(itemAdded(0, "t", "type")); <-r.Context().Done() }, "stopped sending"},
		"early": {func(send func(string), _ *http.Request) { send(itemAdded(0, "t", "type")) }, "ended early"},
		"failed": {func(send func(string), _ *http.Request) {
			send(`{"type":"error","code":"overloaded","message":"private words"}`)
		}, "overloaded"},
	} {
		t.Run(name, func(t *testing.T) {
			c := sseServer(t, test.serve)
			_, err := c.stream(t.Context(), c.request("", "low", nil), newRecordingSink())
			if err == nil || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), "private") {
				t.Fatal(err)
			}
		})
	}
	// An endpoint without streaming still answers.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"id":"r","status":"completed","output":[%s]}`, callItem("k", "key", `{"combo":"Tab"}`))
	}))
	defer server.Close()
	c := newResponsesClient(server.URL, SessionConfig{})
	if out, err := c.stream(t.Context(), c.request("", "low", nil), newRecordingSink()); err != nil || len(out.calls) != 1 || len(out.begun) != 0 {
		t.Fatal(out, err)
	}
	redirect := httptest.NewServer(http.RedirectHandler(server.URL, http.StatusTemporaryRedirect))
	defer redirect.Close()
	c = newResponsesClient(redirect.URL, SessionConfig{})
	if _, err := c.stream(t.Context(), c.request("", "low", nil), newRecordingSink()); err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatal(err)
	}
}
