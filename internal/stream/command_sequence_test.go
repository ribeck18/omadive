package stream

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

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
			ch := make(chan wireResult, 1)
			go func() {
				out, err := s.infer(w.ctx, nil, 0, decision{request: s.client.request("", "none", nil), sink: sink})
				ch <- wireResult{out, err}
			}()
			p.readResponse("response.create")
			p.send(`{"type":"response.created","response":{"id":"r1"}}`)
			for _, e := range events {
				p.send(e)
			}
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
		c := sseServer(t, func(send func(string), _ *http.Request) {
			send(phasedAdded(0, "msg_1", "final_answer"))
			send(outputTextDeltaAt(0, 0, "msg_1", click))
			<-gate
			send(outputTextDeltaAt(0, 0, "msg_1", "done"))
			send(itemDone(0, phasedText("msg_1", "final_answer", click+"done")))
			send(completedWith("r1", phasedText("msg_1", "final_answer", click+"done")))
		})
		sink := newCommandSink(wireCommandParser)
		ch := make(chan wireResult, 1)
		go func() {
			out, err := c.stream(t.Context(), c.request("", "none", nil), sink)
			ch <- wireResult{out, err}
		}()
		early := receive(t, sink.calls) // before the message has finished
		close(gate)
		res := receive(t, ch)
		if res.err != nil || early.Name != "click" || len(res.out.begun) != 1 || len(res.out.calls) != 2 || res.out.calls[1].Name != "done" {
			t.Fatalf("got early=%s %+v", early.Name, res)
		}
	})
}
