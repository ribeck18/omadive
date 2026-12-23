package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
)

func sendWireEvents(p *openAIPeer, events ...string) {
	for _, e := range events {
		if p.conn.Write(p.ctx, websocket.MessageText, []byte(e)) != nil {
			return
		}
	}
}

func startWireCall(w *liveResponses, run func(context.Context) (responseOutput, error)) (<-chan wireResult, func()) {
	ctx, cancel := context.WithCancel(w.ctx)
	ch := make(chan wireResult, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		out, err := run(ctx)
		ch <- wireResult{out, err}
	}()
	return ch, func() {
		cancel()
		<-done
	}
}

func phasedItem(id, phase, status, content string) string {
	return fmt.Sprintf(`{"id":%q,"type":"message","role":"assistant","status":%q,"phase":%q,"content":[%s]}`, id, status, phase, content)
}

func phasedText(id, phase, text string) string {
	return phasedItem(id, phase, "completed", fmt.Sprintf(`{"type":"output_text","text":%s}`, quote(text)))
}

func phasedAdded(i int, id, phase string) string {
	return fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":%s}`, i, phasedItem(id, phase, "in_progress", ""))
}

// The API can return a commentary message and then a final answer that says
// the same thing again. The first message's click must run exactly once, with
// no retry, and the error must name the order without quoting the provider.
func TestCommandWireNeverRunsASecondMessage(t *testing.T) {
	const click = "click 12 34\n"
	const after = "command stream event after message completed: "
	message := func(i int, id, phase, text string) []string {
		return []string{phasedAdded(i, id, phase), outputTextDeltaAt(i, 0, id, text), itemDone(i, phasedText(id, phase, text))}
	}
	first := message(0, "msg_secret1", "commentary", click)
	added := after + "response.output_item.added output=1 phase=final_answer, completed output=0 phase=commentary, same_id=false"

	for name, tc := range map[string]struct {
		events []string
		want   string
	}{
		"same click restated":    {message(1, "msg_secret2", "final_answer", click), added},
		"click aimed again":      {message(1, "msg_secret2", "final_answer", "click 13 35\n"), added},
		"different command":      {message(1, "msg_secret2", "final_answer", "key Return\n"), added},
		"empty final answer":     {message(1, "msg_secret2", "final_answer", ""), added},
		"split across messages":  {message(1, "msg_secret2", "final_answer", "34\n"), added},
		"unknown phase redacted": {message(1, "msg_secret2", "secret words", "key Return\n"), after + "response.output_item.added output=1 phase=unknown, completed output=0 phase=commentary, same_id=false"},
		"no phases":              {message(1, "msg_secret2", "", "key Return\n"), after + "response.output_item.added output=1 phase=unset, completed output=0 phase=commentary, same_id=false"},
		"repeated done":          {[]string{first[2]}, after + "response.output_item.done output=0 phase=commentary, completed output=0 phase=commentary, same_id=true"},
		"late delta":             {[]string{first[1]}, after + "response.output_text.delta output=0 phase=unset, completed output=0 phase=commentary, same_id=true"},
		"unannounced delta":      {[]string{outputTextDeltaAt(1, 0, "msg_secret2", "key Return\n")}, after + "response.output_text.delta output=1 phase=unset, completed output=0 phase=commentary, same_id=false"},
		"refusal":                {[]string{refusalDeltaAt(1, 0, "msg_secret2", "secret words")}, after + "response.refusal.delta output=1 phase=unset, completed output=0 phase=commentary, same_id=false"},
		"only in the snapshot":   {[]string{completedWith("r1", phasedText("msg_secret1", "commentary", click), phasedText("msg_secret2", "final_answer", "key Return\n"))}, "multiple message items in command response"},
	} {
		check := func(t *testing.T, sink *commandSink, res wireResult) {
			t.Helper()
			if !errors.Is(res.err, errInvalidOutput) || !strings.HasSuffix(res.err.Error(), ": "+tc.want) {
				t.Fatalf("got error %v, want %s", res.err, tc.want)
			}
			if s := res.err.Error(); strings.Contains(s, "secret") || strings.Contains(s, "click") {
				t.Fatalf("error quotes the provider: %s", s)
			}
			if len(res.out.calls) != 0 || len(res.out.begun) != 1 || res.out.begun[0].Name != "click" || len(sink.calls) != 1 || len(sink.typed) != 0 {
				t.Fatalf("calls=%d begun=%+v sink=%d typed=%d, want one click", len(res.out.calls), res.out.begun, len(sink.calls), len(sink.typed))
			}
		}
		events := append(first[:len(first):len(first)], tc.events...)

		t.Run("ws/"+name, func(t *testing.T) {
			w, p := newResponseWire(t)
			defer w.close()
			var retries atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { retries.Add(1) }))
			defer server.Close()
			s := &openAISession{ctx: w.ctx, live: w, client: newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"}), memory: NewMemory()}
			sink := newCommandSink(wireCommandParser)
			ch, stop := startWireCall(w, func(ctx context.Context) (responseOutput, error) {
				return s.infer(ctx, nil, 0, decision{request: s.client.request("", "none", nil), sink: sink})
			})
			defer stop()
			p.readResponse("response.create")
			sendWireEvents(p, append([]string{`{"type":"response.created","response":{"id":"r1"}}`}, events...)...)
			check(t, sink, receive(t, ch))
			if n := retries.Load(); n != 0 {
				t.Fatalf("%d HTTP retries after an exposed click", n)
			}
		})

		t.Run("sse/"+name, func(t *testing.T) {
			var requests atomic.Int32
			c := sseServer(t, func(send func(string), _ *http.Request) {
				requests.Add(1)
				for _, e := range events {
					send(e)
				}
			})
			sink := newCommandSink(wireCommandParser)
			out, err := c.stream(t.Context(), c.request("", "none", nil), sink)
			check(t, sink, wireResult{out, err})
			if n := requests.Load(); n != 1 {
				t.Fatalf("%d requests, want 1", n)
			}
		})
	}

	// Without a stream nothing has run yet, so nothing may run at all.
	t.Run("not streamed", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, fmt.Sprintf(`{"id":"r1","status":"completed","output":[%s,%s]}`,
				phasedText("msg_1", "commentary", click), phasedText("msg_2", "final_answer", click)))
		}))
		defer server.Close()
		c := newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"})
		sink := newCommandSink(wireCommandParser)
		out, err := c.stream(t.Context(), c.request("", "none", nil), sink)
		if !errors.Is(err, errInvalidOutput) || len(out.calls) != 0 || len(out.begun) != 0 || len(sink.calls) != 0 {
			t.Fatalf("got err=%v calls=%d begun=%d sink=%d", err, len(out.calls), len(out.begun), len(sink.calls))
		}
	})

	t.Run("one phased message still streams", func(t *testing.T) {
		gate := make(chan struct{})
		var closeGate sync.Once
		release := func() { closeGate.Do(func() { close(gate) }) }
		c := sseServer(t, func(send func(string), r *http.Request) {
			send(phasedAdded(0, "msg_1", "final_answer"))
			send(outputTextDeltaAt(0, 0, "msg_1", click))
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
			send(outputTextDeltaAt(0, 0, "msg_1", "done"))
			send(itemDone(0, phasedText("msg_1", "final_answer", click+"done")))
			send(completedWith("r1", phasedText("msg_1", "final_answer", click+"done")))
		})
		ctx, cancel := context.WithCancel(t.Context())
		sink := newCommandSink(wireCommandParser)
		ch := make(chan wireResult, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			out, err := c.stream(ctx, c.request("", "none", nil), sink)
			ch <- wireResult{out, err}
		}()
		defer func() {
			cancel()
			release()
			<-done
		}()
		early := receive(t, sink.calls) // before the message has finished
		release()
		res := receive(t, ch)
		if res.err != nil || early.Name != "click" || len(res.out.begun) != 1 || len(res.out.calls) != 2 || res.out.calls[1].Name != "done" {
			t.Fatalf("got early=%s %+v", early.Name, res)
		}
	})
}

// Malformed events must fail before their text can click, press or type
// anything. Once something has run, nothing may be retried or added.
func TestCommandWireRejectsWrongPartOrResponse(t *testing.T) {
	const key = "key Return\n"
	for name, tc := range map[string]struct {
		events []string
		begun  int
	}{
		"first key in second part":     {[]string{outputTextDeltaAt(0, 1, "m1", key), completedWith("a", textMessageItem(key))}, 0},
		"first type in second part":    {[]string{outputTextDeltaAt(0, 1, "m1", "type partial"), completedWith("a", textMessageItem("type partial"))}, 0},
		"second part announced":        {[]string{`{"type":"response.content_part.added","output_index":0,"content_index":1,"item_id":"m1","part":{"type":"output_text","text":""}}`}, 0},
		"second part text done":        {[]string{`{"type":"response.output_text.done","output_index":0,"content_index":1,"item_id":"m1","text":"key Return\n"}`}, 0},
		"second part content done":     {[]string{`{"type":"response.content_part.done","output_index":0,"content_index":1,"item_id":"m1","part":{"type":"output_text","text":"key Return\n"}}`}, 0},
		"in progress as another":       {[]string{createdAs("a"), inProgressAs("b"), outputTextDelta(key), completedWith("a", textMessageItem(key))}, 0},
		"created twice":                {[]string{createdAs("a"), createdAs("b"), outputTextDelta(key), completedWith("b", textMessageItem(key))}, 0},
		"first named in progress":      {[]string{inProgressAs("a"), createdAs("b"), outputTextDelta(key), completedWith("a", textMessageItem(key))}, 0},
		"empty created keeps bound id": {[]string{inProgressAs("a"), createdAs(""), inProgressAs("b"), outputTextDelta(key), completedWith("b", textMessageItem(key))}, 0},
		"failed as another":            {[]string{createdAs("a"), `{"type":"response.failed","response":{"id":"b","error":{"code":"server_error"}}}`, outputTextDelta(key), completedWith("a", textMessageItem(key))}, 0},
		"completed as another":         {[]string{createdAs("a"), completedWith("b", textMessageItem(key))}, 0},
		"changed after a key ran":      {[]string{createdAs("a"), outputTextDelta(key), completedWith("b", textMessageItem(key+"key Tab"))}, 1},
	} {
		check := func(t *testing.T, sink *commandSink, res wireResult) {
			t.Helper()
			if !errors.Is(res.err, errInvalidOutput) || len(res.out.calls) != 0 || len(res.out.begun) != tc.begun || len(sink.calls) != tc.begun || len(sink.typed) != 0 {
				t.Fatalf("err=%v calls=%d begun=%d sink=%d typed=%d, want %d begun", res.err, len(res.out.calls), len(res.out.begun), len(sink.calls), len(sink.typed), tc.begun)
			}
		}
		t.Run("ws/"+name, func(t *testing.T) {
			w, p := newResponseWire(t)
			defer w.close()
			sink := newCommandSink(wireCommandParser)
			ch, stop := startWireCall(w, func(ctx context.Context) (responseOutput, error) {
				return w.respond(ctx, decision{sink: sink})
			})
			defer stop()
			p.readResponse("response.create")
			sendWireEvents(p, tc.events...)
			check(t, sink, receive(t, ch))
		})
		t.Run("sse/"+name, func(t *testing.T) {
			c := sseServer(t, func(send func(string), _ *http.Request) {
				for _, e := range tc.events {
					send(e)
				}
			})
			sink := newCommandSink(wireCommandParser)
			out, err := c.stream(t.Context(), c.request("", "none", nil), sink)
			check(t, sink, wireResult{out, err})
		})
	}

	t.Run("ws/no http retry", func(t *testing.T) {
		for name, tc := range map[string]struct {
			events []string
			begun  int
		}{
			"wrong part":        {[]string{outputTextDeltaAt(0, 1, "m1", key)}, 0},
			"wrong in progress": {[]string{createdAs("a"), inProgressAs("b"), outputTextDelta(key)}, 0},
			"wrong completed":   {[]string{createdAs("a"), outputTextDelta(key), completedWith("b", textMessageItem(key+"key Tab"))}, 1},
		} {
			t.Run(name, func(t *testing.T) {
				w, p := newResponseWire(t)
				defer w.close()
				var retries atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { retries.Add(1) }))
				defer server.Close()
				s := &openAISession{ctx: w.ctx, live: w, client: newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"}), memory: NewMemory()}
				sink := newCommandSink(wireCommandParser)
				ch, stop := startWireCall(w, func(ctx context.Context) (responseOutput, error) {
					return s.infer(ctx, nil, 0, decision{request: s.client.request("", "none", nil), sink: sink})
				})
				defer stop()
				p.readResponse("response.create")
				sendWireEvents(p, tc.events...)
				res := receive(t, ch)
				if !errors.Is(res.err, errInvalidOutput) || len(res.out.calls) != 0 || len(res.out.begun) != tc.begun || len(sink.calls) != tc.begun || retries.Load() != 0 {
					t.Fatalf("err=%v calls=%d begun=%d sink=%d retries=%d, want %d begun", res.err, len(res.out.calls), len(res.out.begun), len(sink.calls), retries.Load(), tc.begun)
				}
			})
		}
	})

	t.Run("changed after typing started", func(t *testing.T) {
		events := []string{createdAs("a"), outputTextDelta("type partial"), completedWith("b", textMessageItem("type partial\nkey Tab"))}
		check := func(t *testing.T, sink *commandSink, res wireResult) {
			t.Helper()
			if !errors.Is(res.err, errInvalidOutput) || len(res.out.calls) != 0 || len(res.out.begun) != 1 || res.out.begun[0].Name != "type" || string(res.out.begun[0].Args) != `{"text":"partial"}` || len(sink.calls) != 0 {
				t.Fatalf("err=%v calls=%d begun=%+v sink=%d", res.err, len(res.out.calls), res.out.begun, len(sink.calls))
			}
			ts := receive(t, sink.typed)
			expectText(t, ts, "partial")
			if _, end := nextText(t, ts); end == nil || !errors.Is(end.Err, errInvalidOutput) {
				t.Fatalf("expected aborted typing stream with errInvalidOutput, got %+v", end)
			}
		}
		t.Run("ws", func(t *testing.T) {
			w, p := newResponseWire(t)
			defer w.close()
			sink := newCommandSink(wireCommandParser)
			ch, stop := startWireCall(w, func(ctx context.Context) (responseOutput, error) {
				return w.respond(ctx, decision{sink: sink})
			})
			defer stop()
			p.readResponse("response.create")
			sendWireEvents(p, events...)
			check(t, sink, receive(t, ch))
		})
		t.Run("sse", func(t *testing.T) {
			c := sseServer(t, func(send func(string), _ *http.Request) {
				for _, e := range events {
					send(e)
				}
			})
			sink := newCommandSink(wireCommandParser)
			out, err := c.stream(t.Context(), c.request("", "none", nil), sink)
			check(t, sink, wireResult{out, err})
		})
	})
}
