package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type commandSink struct {
	*recordingSink
	parse func(string) (Event, error)
}

func newCommandSink(parse func(string) (Event, error)) *commandSink {
	return &commandSink{recordingSink: newRecordingSink(), parse: parse}
}

func (s *commandSink) commandParser() func(string) (Event, error) { return s.parse }

func wireCommandParser(line string) (Event, error) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "```") {
		return Event{}, nil
	}
	cmd, rest, _ := strings.Cut(trimmed, " ")
	rest = strings.TrimSpace(rest)
	switch cmd {
	case "click":
		parts := strings.Fields(rest)
		if len(parts) < 2 {
			return Event{}, errors.New("click needs x y")
		}
		x, err1 := strconv.ParseFloat(parts[0], 64)
		y, err2 := strconv.ParseFloat(parts[1], 64)
		if err1 != nil || err2 != nil {
			return Event{}, errors.New("click bad coords")
		}
		args, _ := json.Marshal(map[string]any{"x": x, "y": y})
		return Event{Kind: EventToolCall, Name: "click", Args: args}, nil
	case "key":
		if rest == "" {
			return Event{}, errors.New("key needs combo")
		}
		args, _ := json.Marshal(map[string]string{"combo": rest})
		return Event{Kind: EventToolCall, Name: "key", Args: args}, nil
	case "type":
		if rest == "" {
			return Event{}, errors.New("type needs text")
		}
		var dec typeEscapeDecoder
		text := dec.feed(rest) + dec.flush()
		args, _ := json.Marshal(map[string]string{"text": text})
		return Event{Kind: EventToolCall, Name: "type", Args: args}, nil
	case "wait":
		if rest != "" {
			return Event{}, errors.New("unexpected wait args")
		}
		return Event{Kind: EventToolCall, Name: "yield", Args: json.RawMessage(`{}`)}, nil
	case "done":
		return Event{Kind: EventToolCall, Name: "done", Args: json.RawMessage(`{}`)}, nil
	default:
		return Event{}, fmt.Errorf("unknown command %q", cmd)
	}
}

func outputTextDelta(delta string) string {
	return outputTextDeltaAt(0, 0, "", delta)
}

func outputTextDeltaAt(outIdx, contentIdx int, itemID, delta string) string {
	if itemID != "" {
		return fmt.Sprintf(`{"type":"response.output_text.delta","output_index":%d,"content_index":%d,"item_id":%q,"delta":%s}`, outIdx, contentIdx, itemID, quote(delta))
	}
	return fmt.Sprintf(`{"type":"response.output_text.delta","output_index":%d,"content_index":%d,"delta":%s}`, outIdx, contentIdx, quote(delta))
}

func refusalDelta(delta string) string {
	return refusalDeltaAt(0, 0, "", delta)
}

func refusalDeltaAt(outIdx, contentIdx int, itemID, delta string) string {
	if itemID != "" {
		return fmt.Sprintf(`{"type":"response.refusal.delta","output_index":%d,"content_index":%d,"item_id":%q,"delta":%s}`, outIdx, contentIdx, itemID, quote(delta))
	}
	return fmt.Sprintf(`{"type":"response.refusal.delta","output_index":%d,"content_index":%d,"delta":%s}`, outIdx, contentIdx, quote(delta))
}

func textMessageItem(text string) string {
	return fmt.Sprintf(`{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":%s}]}`, quote(text))
}

func refusalMessageItem(refusal string) string {
	return fmt.Sprintf(`{"type":"message","role":"assistant","status":"completed","content":[{"type":"refusal","refusal":%s}]}`, quote(refusal))
}

func mixedMessageItem(text, refusal string) string {
	return fmt.Sprintf(`{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":%s},{"type":"refusal","refusal":%s}]}`, quote(text), quote(refusal))
}

func TestCommandWireSSEStreamingAndNonStream(t *testing.T) {
	t.Run("sse", func(t *testing.T) {
		gate := make(chan struct{})
		var reqBody atomic.Value
		c := sseServer(t, func(send func(string), r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			reqBody.Store(string(b))
			send(`{"type":"response.created","response":{"id":"r_sse"}}`)
			send(outputTextDelta("click 100 "))
			send(outputTextDelta("200\n"))
			send(outputTextDelta("type hello "))
			<-gate
			send(outputTextDelta("world\nkey Return"))
			send(completedWith("r_sse", textMessageItem("click 100 200\ntype hello world\nkey Return")))
		})
		sink := newCommandSink(wireCommandParser)
		req := c.request("", "none", DesktopTools("openai", true))
		req.ToolChoice = "required"
		req.Input = []any{userMessage("do it", "")}
		ch := make(chan wireResult, 1)
		go func() {
			out, err := c.stream(t.Context(), req, sink)
			ch <- wireResult{out, err}
		}()

		firstCall := receive(t, sink.calls)
		if firstCall.Name != "click" || !firstCall.MoreInBatch || firstCall.ID == "" {
			t.Fatalf("unexpected streamed call: %+v", firstCall)
		}
		ts := receive(t, sink.typed)
		expectText(t, ts, "hello ")
		close(gate)
		expectText(t, ts, "world")
		if _, end := nextText(t, ts); end == nil || end.Err != nil || !end.More {
			t.Fatalf("unexpected type stream end: %+v", end)
		}

		res := receive(t, ch)
		if res.err != nil {
			t.Fatalf("unexpected stream error: %v", res.err)
		}
		body, _ := reqBody.Load().(string)
		if strings.Contains(body, `"tools"`) || strings.Contains(body, `"tool_choice"`) || strings.Contains(body, `"instructions"`) {
			t.Fatalf("plaintext SSE request leaked tools/tool_choice/instructions: %s", body)
		}
		if len(res.out.calls) != 3 || res.out.calls[0].Name != "click" || res.out.calls[1].Name != "type" || res.out.calls[2].Name != "key" {
			t.Fatalf("unexpected final calls: %+v", res.out.calls)
		}
		if len(res.out.begun) != 2 || res.out.begun[0].ID != firstCall.ID || res.out.begun[1].Name != "type" {
			t.Fatalf("unexpected begun calls: %+v", res.out.begun)
		}
		if res.out.first <= 0 || res.out.open != nil {
			t.Fatalf("unexpected first=%v open=%v", res.out.first, res.out.open)
		}
	})

	t.Run("non-stream HTTP", func(t *testing.T) {
		var reqBody atomic.Value
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			reqBody.Store(string(b))
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"r_plain","status":"completed","output":[%s]}`, textMessageItem("click 10 20\nkey Tab"))
		}))
		defer server.Close()

		c := newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"})
		req := c.request("", "none", DesktopTools("openai", true))
		req.ToolChoice = "required"
		sink := newCommandSink(wireCommandParser)
		out, err := c.stream(t.Context(), req, sink)
		if err != nil {
			t.Fatalf("non-stream HTTP error: %v", err)
		}
		body, _ := reqBody.Load().(string)
		if strings.Contains(body, `"tools"`) || strings.Contains(body, `"tool_choice"`) || strings.Contains(body, `"instructions"`) {
			t.Fatalf("plaintext HTTP request leaked tools/tool_choice/instructions: %s", body)
		}
		if len(out.calls) != 2 || out.calls[0].Name != "click" || out.calls[1].Name != "key" {
			t.Fatalf("unexpected non-stream calls: %+v", out.calls)
		}
		if len(out.begun) != 0 || len(sink.calls) != 0 || out.first <= 0 {
			t.Fatalf("unexpected begun=%d sink=%d first=%v", len(out.begun), len(sink.calls), out.first)
		}
	})
}

func TestCommandWireWSStreamingChain24EffortAndTyped(t *testing.T) {
	if maxLiveChain != 24 {
		t.Fatalf("maxLiveChain = %d, want 24", maxLiveChain)
	}
	w, peer := newResponseWire(t)
	defer w.close()

	client := newResponsesClient("", SessionConfig{APIKey: "test-key"})
	var parent responseLink
	for turn := 1; turn <= 25; turn++ {
		effort := "none"
		if turn%3 == 0 {
			effort = "low"
		}
		sink := newCommandSink(wireCommandParser)
		req := client.request("", effort, DesktopTools("openai", true))
		req.ToolChoice = "auto"
		req.Input = []any{userMessage(fmt.Sprintf("full-%d", turn), "")}

		d := decision{
			request: req,
			parent:  parent,
			sink:    sink,
			final:   true,
			// d.words intentionally empty to verify typed turns link safely too.
		}
		if turn > 1 {
			d.delta = []any{
				map[string]any{"type": "configuration_update", "reasoning": map[string]string{"effort": effort}},
				userMessage(fmt.Sprintf("delta-%d", turn), ""),
			}
		}

		// Ensure parent.results has spare capacity so we detect accidental mutation.
		if len(d.parent.results) > 0 {
			backing := make([]any, len(d.parent.results), len(d.parent.results)+4)
			copy(backing, d.parent.results)
			backing[0] = d.parent.results[0]
			d.parent.results = backing
		}
		beforeResults := append([]any(nil), d.parent.results...)

		ch := wireDecision(t, w, d)
		raw := peer.readResponse("response.create")
		if strings.Contains(raw, `"tools"`) || strings.Contains(raw, `"tool_choice"`) || strings.Contains(raw, `"instructions"`) {
			t.Fatalf("turn %d leaked tools/tool_choice/instructions: %s", turn, raw)
		}
		wantLinked := turn > 1 && turn <= maxLiveChain
		if wantLinked {
			if !strings.Contains(raw, fmt.Sprintf(`"previous_response_id":%q`, parent.id)) {
				t.Fatalf("turn %d missing previous_response_id %q: %s", turn, parent.id, raw)
			}
			if !strings.Contains(raw, fmt.Sprintf("delta-%d", turn)) || strings.Contains(raw, fmt.Sprintf("full-%d", turn)) {
				t.Fatalf("turn %d sent wrong input: %s", turn, raw)
			}
		} else {
			if strings.Contains(raw, `"previous_response_id"`) {
				t.Fatalf("turn %d unexpectedly linked: %s", turn, raw)
			}
			if !strings.Contains(raw, fmt.Sprintf("full-%d", turn)) {
				t.Fatalf("turn %d missing full input: %s", turn, raw)
			}
		}

		id := fmt.Sprintf("r%d", turn)
		peer.send(fmt.Sprintf(`{"type":"response.created","response":{"id":%q}}`, id))
		cmdLine := fmt.Sprintf("click %d %d\n", turn*10, turn*5)
		if turn == 1 {
			peer.send(outputTextDelta(cmdLine))
			got := receive(t, sink.calls)
			if got.Name != "click" || !got.MoreInBatch {
				t.Fatalf("turn 1 streamed call = %+v", got)
			}
			peer.send(outputTextDelta("type hi"))
			ts := receive(t, sink.typed)
			expectText(t, ts, "hi")
			peer.send(completedWith(id, textMessageItem(cmdLine+"type hi")))
			if _, end := nextText(t, ts); end == nil || end.Err != nil || end.More {
				t.Fatalf("turn 1 type end = %+v", end)
			}
		} else {
			peer.send(outputTextDelta(cmdLine))
			receive(t, sink.calls)
			peer.send(completedWith(id, textMessageItem(cmdLine)))
		}

		res := receive(t, ch)
		if res.err != nil {
			t.Fatalf("turn %d error: %v", turn, res.err)
		}
		wantDepth := turn
		if turn == 25 {
			wantDepth = 1
		}
		if res.out.timing.Transport != "websocket" || res.out.timing.Depth != wantDepth || res.out.link.id != id || res.out.first <= 0 {
			t.Fatalf("turn %d bad metadata: %+v", turn, res.out)
		}
		if len(d.parent.results) != len(beforeResults) {
			t.Fatalf("turn %d mutated parent.results", turn)
		}
		parent = res.out.link
		parent.results = []any{userMessage(fmt.Sprintf("result-%d", turn), "")}
	}
}

func TestCommandWireAbortReportsBegunAndUnblocksTyping(t *testing.T) {
	t.Run("ws", func(t *testing.T) {
		for name, abortFn := range map[string]func(*openAIPeer, context.CancelFunc){
			"closed": func(p *openAIPeer, _ context.CancelFunc) { p.conn.CloseNow() },
			"failed": func(p *openAIPeer, _ context.CancelFunc) {
				p.send(`{"type":"response.failed","response":{"error":{"code":"server_error"}}}`)
			},
			"incomplete": func(p *openAIPeer, _ context.CancelFunc) {
				p.send(`{"type":"response.incomplete","response":{"id":"r1"}}`)
			},
			"cancelled": func(_ *openAIPeer, cancel context.CancelFunc) { cancel() },
			"idle":      func(*openAIPeer, context.CancelFunc) {},
		} {
			t.Run(name, func(t *testing.T) {
				if name == "idle" {
					shorten(t, &responseIdle, 80*time.Millisecond)
				}
				w, p := newResponseWire(t)
				defer w.close()
				ctx, cancel := context.WithCancel(w.ctx)
				defer cancel()
				sink := newCommandSink(wireCommandParser)
				ch := make(chan wireResult, 1)
				go func() {
					out, err := w.respond(ctx, decision{sink: sink})
					ch <- wireResult{out, err}
				}()
				p.readResponse("response.create")
				p.send(`{"type":"response.created","response":{"id":"r1"}}`)
				p.send(outputTextDelta("click 20 30\ntype partial"))
				receive(t, sink.calls)
				ts := receive(t, sink.typed)
				expectText(t, ts, "partial")

				abortFn(p, cancel)
				_, end := nextText(t, ts)
				if end == nil || end.Err == nil {
					t.Fatalf("expected typing abort error, got %+v", end)
				}
				res := receive(t, ch)
				if res.err == nil {
					t.Fatal("expected stream abort error")
				}
				if name == "idle" && !errors.Is(res.err, errResponseIdle) {
					t.Fatalf("expected errResponseIdle, got %v", res.err)
				}
				if name == "cancelled" && !errors.Is(res.err, context.Canceled) {
					t.Fatalf("expected context.Canceled, got %v", res.err)
				}
				if len(res.out.begun) != 2 || res.out.begun[0].Name != "click" || res.out.begun[1].Name != "type" ||
					string(res.out.begun[1].Args) != `{"text":"partial"}` || res.out.first <= 0 {
					t.Fatalf("bad abort report: %+v", res.out)
				}
			})
		}
	})

	t.Run("sse", func(t *testing.T) {
		shorten(t, &responseIdle, 80*time.Millisecond)
		for name, serve := range map[string]func(func(string), *http.Request, <-chan struct{}){
			"early": func(send func(string), _ *http.Request, goOn <-chan struct{}) {
				send(outputTextDelta("click 20 30\ntype partial"))
				<-goOn
			},
			"idle": func(send func(string), r *http.Request, goOn <-chan struct{}) {
				send(outputTextDelta("click 20 30\ntype partial"))
				<-goOn
				<-r.Context().Done()
			},
			"failed": func(send func(string), _ *http.Request, goOn <-chan struct{}) {
				send(outputTextDelta("click 20 30\ntype partial"))
				<-goOn
				send(`{"type":"error","code":"overloaded"}`)
			},
		} {
			t.Run(name, func(t *testing.T) {
				goOn := make(chan struct{})
				c := sseServer(t, func(send func(string), r *http.Request) { serve(send, r, goOn) })
				sink := newCommandSink(wireCommandParser)
				ch := make(chan wireResult, 1)
				go func() {
					out, err := c.stream(t.Context(), c.request("", "none", nil), sink)
					ch <- wireResult{out, err}
				}()
				receive(t, sink.calls)
				ts := receive(t, sink.typed)
				expectText(t, ts, "partial")
				close(goOn)

				_, end := nextText(t, ts)
				if end == nil || end.Err == nil {
					t.Fatalf("expected SSE typing abort error, got %+v", end)
				}
				res := receive(t, ch)
				if res.err == nil {
					t.Fatal("expected SSE abort error")
				}
				if name == "idle" && !errors.Is(res.err, errResponseIdle) {
					t.Fatalf("expected errResponseIdle, got %v", res.err)
				}
				if len(res.out.begun) != 2 || string(res.out.begun[1].Args) != `{"text":"partial"}` || res.out.first <= 0 {
					t.Fatalf("bad SSE abort report: %+v", res.out)
				}
			})
		}
	})
}

func TestCommandWireRefusalNeverExecutes(t *testing.T) {
	t.Run("ws pure refusal", func(t *testing.T) {
		w, p := newResponseWire(t)
		defer w.close()
		sink := newCommandSink(wireCommandParser)
		ch := wireDecision(t, w, decision{sink: sink})
		p.readResponse("response.create")
		p.send(`{"type":"response.created","response":{"id":"r_ref"}}`)
		p.send(refusalDelta("click 500 500\nkey Return\n"))
		p.send(completedWith("r_ref", refusalMessageItem("click 500 500\nkey Return\n")))
		res := receive(t, ch)
		if res.err != nil {
			t.Fatalf("unexpected error on refusal: %v", res.err)
		}
		if len(res.out.calls) != 0 || len(res.out.begun) != 0 || len(sink.calls) != 0 || res.out.first != 0 {
			t.Fatalf("executed refusal content: %+v", res.out)
		}
		if !strings.Contains(res.out.text, "click 500 500") {
			t.Fatalf("lost refusal text: %q", res.out.text)
		}
	})

	t.Run("sse pure refusal", func(t *testing.T) {
		c := sseServer(t, func(send func(string), _ *http.Request) {
			send(refusalDelta("click 500 500\n"))
			send(completedWith("r_ref", refusalMessageItem("click 500 500\n")))
		})
		sink := newCommandSink(wireCommandParser)
		out, err := c.stream(t.Context(), c.request("", "none", nil), sink)
		if err != nil {
			t.Fatalf("unexpected SSE refusal error: %v", err)
		}
		if len(out.calls) != 0 || len(out.begun) != 0 || len(sink.calls) != 0 || out.first != 0 {
			t.Fatalf("executed SSE refusal content: %+v", out)
		}
		if !strings.Contains(out.text, "click 500 500") {
			t.Fatalf("lost SSE refusal text: %q", out.text)
		}
	})

	t.Run("non-stream HTTP refusal", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"r_ref","status":"completed","output":[%s]}`, refusalMessageItem("click 500 500\nkey Return"))
		}))
		defer server.Close()
		c := newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"})
		sink := newCommandSink(wireCommandParser)
		out, err := c.stream(t.Context(), c.request("", "none", nil), sink)
		if err != nil {
			t.Fatalf("unexpected HTTP refusal error: %v", err)
		}
		if len(out.calls) != 0 || len(out.begun) != 0 || len(sink.calls) != 0 || out.first != 0 {
			t.Fatalf("executed non-stream refusal content: %+v", out)
		}
	})

	t.Run("mixed output_text and refusal fails closed", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"r_mix","status":"completed","output":[%s]}`, mixedMessageItem("click 10 20\n", "key Return\n"))
		}))
		defer server.Close()
		c := newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"})
		sink := newCommandSink(wireCommandParser)
		out, err := c.stream(t.Context(), c.request("", "none", nil), sink)
		if !errors.Is(err, errInvalidOutput) {
			t.Fatalf("expected errInvalidOutput on mixed output_text/refusal, got %v", err)
		}
		if len(out.calls) != 0 || len(out.begun) != 0 || len(sink.calls) != 0 {
			t.Fatalf("mixed refusal executed calls: %+v", out)
		}
	})

	t.Run("streamed output_text replaced by refusal fails", func(t *testing.T) {
		c := sseServer(t, func(send func(string), _ *http.Request) {
			send(outputTextDelta("click 10 20\n"))
			send(completedWith("r_swap", refusalMessageItem("click 10 20\n")))
		})
		sink := newCommandSink(wireCommandParser)
		out, err := c.stream(t.Context(), c.request("", "none", nil), sink)
		if !errors.Is(err, errInvalidOutput) {
			t.Fatalf("expected errInvalidOutput, got %v", err)
		}
		if len(out.calls) != 0 || len(out.begun) != 1 {
			t.Fatalf("bad swap result: %+v", out)
		}
	})
}

func TestCommandWireRejectsMalformedDifferentSuffixAndFunctionCalls(t *testing.T) {
	cases := map[string]struct {
		serve     func(send func(string))
		wantBegun int
	}{
		"malformed delta": {
			serve: func(send func(string)) {
				send(outputTextDelta("click 10 20\n"))
				send(outputTextDelta("nonsense arg\n"))
			},
			wantBegun: 1,
		},
		"malformed completed suffix": {
			serve: func(send func(string)) {
				send(outputTextDelta("click 10 20\n"))
				send(completedWith("r1", textMessageItem("click 10 20\nnonsense arg")))
			},
			wantBegun: 1,
		},
		"different completed suffix": {
			serve: func(send func(string)) {
				send(outputTextDelta("click 10 20\nkey Tab"))
				send(completedWith("r1", textMessageItem("click 10 20\nkey Return")))
			},
			wantBegun: 1,
		},
		"function_call delta rejected": {
			serve: func(send func(string)) {
				send(itemAdded(0, "c1", "key"))
			},
			wantBegun: 0,
		},
		"function_call completed rejected": {
			serve: func(send func(string)) {
				send(completedWith("r1", callItem("c1", "key", `{"combo":"Tab"}`)))
			},
			wantBegun: 0,
		},
	}

	for name, tc := range cases {
		t.Run("ws/"+name, func(t *testing.T) {
			w, p := newResponseWire(t)
			defer w.close()
			sink := newCommandSink(wireCommandParser)
			ch := wireDecision(t, w, decision{sink: sink})
			p.readResponse("response.create")
			p.send(`{"type":"response.created","response":{"id":"r1"}}`)
			tc.serve(p.send)
			res := receive(t, ch)
			if !errors.Is(res.err, errInvalidOutput) {
				t.Fatalf("expected errInvalidOutput, got %v", res.err)
			}
			if len(res.out.calls) != 0 || len(res.out.begun) != tc.wantBegun {
				t.Fatalf("unexpected calls=%d begun=%d (want %d)", len(res.out.calls), len(res.out.begun), tc.wantBegun)
			}
		})

		t.Run("sse/"+name, func(t *testing.T) {
			c := sseServer(t, func(send func(string), _ *http.Request) {
				send(`{"type":"response.created","response":{"id":"r1"}}`)
				tc.serve(send)
			})
			sink := newCommandSink(wireCommandParser)
			out, err := c.stream(t.Context(), c.request("", "none", nil), sink)
			if !errors.Is(err, errInvalidOutput) {
				t.Fatalf("expected errInvalidOutput, got %v", err)
			}
			if len(out.calls) != 0 || len(out.begun) != tc.wantBegun {
				t.Fatalf("unexpected calls=%d begun=%d (want %d)", len(out.calls), len(out.begun), tc.wantBegun)
			}
		})
	}
}

func TestCommandWireNoDuplicateOnFallback(t *testing.T) {
	t.Run("no fallback after command begun", func(t *testing.T) {
		for name, fail := range map[string]func(*openAIPeer){
			"closed":     func(p *openAIPeer) { p.conn.CloseNow() },
			"failed":     func(p *openAIPeer) { p.send(`{"type":"response.failed"}`) },
			"incomplete": func(p *openAIPeer) { p.send(`{"type":"response.incomplete","response":{"id":"r1"}}`) },
			"malformed":  func(p *openAIPeer) { p.send(outputTextDelta("badcmd\n")) },
		} {
			t.Run(name, func(t *testing.T) {
				w, p := newResponseWire(t)
				defer w.close()
				var httpHits atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
					httpHits.Add(1)
					t.Error("unexpected HTTP fallback after command began")
				}))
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
				p.send(outputTextDelta("click 100 200\n"))
				if got := receive(t, sink.calls); got.Name != "click" {
					t.Fatalf("unexpected call: %+v", got)
				}
				fail(p)
				res := receive(t, ch)
				if res.err == nil || len(res.out.begun) != 1 || httpHits.Load() != 0 {
					t.Fatalf("res=%+v httpHits=%d", res, httpHits.Load())
				}
			})
		}
	})

	t.Run("no fallback after typing begun", func(t *testing.T) {
		w, p := newResponseWire(t)
		defer w.close()
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("unexpected HTTP fallback after typing began")
		}))
		defer server.Close()
		s := &openAISession{ctx: w.ctx, live: w, client: newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"}), memory: NewMemory()}
		sink := newCommandSink(wireCommandParser)
		ch := make(chan wireResult, 1)
		go func() {
			out, err := s.infer(w.ctx, nil, 0, decision{request: s.client.request("", "none", nil), sink: sink})
			ch <- wireResult{out, err}
		}()
		p.readResponse("response.create")
		p.send(outputTextDelta("type hello"))
		ts := receive(t, sink.typed)
		expectText(t, ts, "hello")
		p.conn.CloseNow()
		if _, end := nextText(t, ts); end == nil || end.Err == nil {
			t.Fatalf("expected aborted typing stream, got %+v", end)
		}
		res := receive(t, ch)
		if res.err == nil || len(res.out.begun) != 1 {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("no fallback on invalid output before begun", func(t *testing.T) {
		w, p := newResponseWire(t)
		defer w.close()
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Error("unexpected HTTP fallback on invalid output")
		}))
		defer server.Close()
		s := &openAISession{ctx: w.ctx, live: w, client: newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"}), memory: NewMemory()}
		sink := newCommandSink(wireCommandParser)
		ch := make(chan wireResult, 1)
		go func() {
			out, err := s.infer(w.ctx, nil, 0, decision{request: s.client.request("", "none", nil), sink: sink})
			ch <- wireResult{out, err}
		}()
		p.readResponse("response.create")
		p.send(outputTextDelta("bogus_cmd\n"))
		res := receive(t, ch)
		if !errors.Is(res.err, errInvalidOutput) || len(res.out.begun) != 0 {
			t.Fatalf("unexpected result: %+v", res)
		}
	})

	t.Run("transport failure before begun falls back cleanly without duplicating", func(t *testing.T) {
		w, p := newResponseWire(t)
		defer w.close()
		httpClient := sseServer(t, func(send func(string), _ *http.Request) {
			send(outputTextDelta("click 100 200\n"))
			send(completedWith("r_http", textMessageItem("click 100 200\n")))
		})
		s := &openAISession{ctx: w.ctx, live: w, client: httpClient, memory: NewMemory()}
		sink := newCommandSink(wireCommandParser)
		ch := make(chan wireResult, 1)
		go func() {
			out, err := s.infer(w.ctx, nil, 0, decision{request: httpClient.request("", "none", nil), sink: sink})
			ch <- wireResult{out, err}
		}()
		p.readResponse("response.create")
		p.send(outputTextDelta("click 10")) // incomplete line, not exposed
		p.conn.CloseNow()

		got := receive(t, sink.calls)
		if got.Name != "click" {
			t.Fatalf("unexpected fallback call: %+v", got)
		}
		res := receive(t, ch)
		if res.err != nil || res.out.timing.Transport != "http-fallback" || len(res.out.calls) != 1 || len(sink.calls) != 0 {
			t.Fatalf("unexpected fallback result: %+v", res)
		}
	})
}

func TestCommandWireInferFallbackSkipsLegacySteerAndSiblingsRace(t *testing.T) {
	t.Run("skips legacy latest steer and t.saw mutation", func(t *testing.T) {
		w, p := newResponseWire(t)
		defer w.close()
		var gotBody atomic.Value
		httpClient := sseServer(t, func(send func(string), r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			gotBody.Store(string(b))
			send(completedWith("r_http", textMessageItem("key Return")))
		})
		origSaw := []byte("original-saw")
		turn := &desktopTurn{
			latest: LiveRequest{Revision: 7, Text: "MUTATED STEER TEXT", JPEG: []byte("new-jpeg")},
			saw:    origSaw,
		}
		s := &openAISession{ctx: w.ctx, live: w, client: httpClient, turn: turn, memory: NewMemory()}
		req := httpClient.request("", "none", nil)
		req.Input = []any{userMessage("ORIGINAL SNAPSHOT", "")}
		sink := newCommandSink(wireCommandParser)
		ch := make(chan wireResult, 1)
		go func() {
			out, err := s.infer(w.ctx, turn, 7, decision{request: req, words: "ORIGINAL SNAPSHOT", sink: sink})
			ch <- wireResult{out, err}
		}()
		p.readResponse("response.create")
		p.conn.CloseNow()

		res := receive(t, ch)
		if res.err != nil || res.out.timing.Transport != "http-fallback" || res.out.applied != "" {
			t.Fatalf("unexpected result: %+v", res)
		}
		body, _ := gotBody.Load().(string)
		if !strings.Contains(body, "ORIGINAL SNAPSHOT") || strings.Contains(body, "MUTATED STEER TEXT") {
			t.Fatalf("fast fallback ran legacy steer rebuild: %s", body)
		}
		if string(turn.saw) != string(origSaw) {
			t.Fatalf("fast fallback mutated t.saw to %q", turn.saw)
		}
	})

	t.Run("siblings race over HTTP SSE without waiting for busy socket", func(t *testing.T) {
		w, p := newResponseWire(t)
		defer w.close()
		httpClient := sseServer(t, func(send func(string), _ *http.Request) {
			send(completedWith("r_sib2", textMessageItem("click 50 60")))
		})
		s := &openAISession{ctx: w.ctx, live: w, client: httpClient, memory: NewMemory()}

		sink1 := newCommandSink(wireCommandParser)
		ch1 := make(chan wireResult, 1)
		go func() {
			out, err := s.infer(w.ctx, nil, 0, decision{request: httpClient.request("", "none", nil), sink: sink1})
			ch1 <- wireResult{out, err}
		}()
		// Sibling 1 is now holding w.mu waiting on the WS server.
		p.readResponse("response.create")

		// Sibling 2 must finish immediately over HTTP SSE without waiting for sibling 1.
		sink2 := newCommandSink(wireCommandParser)
		out2, err2 := s.infer(w.ctx, nil, 0, decision{request: httpClient.request("", "none", nil), sink: sink2})
		if err2 != nil || out2.timing.Transport != "http-fallback" || len(out2.calls) != 1 {
			t.Fatalf("sibling 2 did not race over HTTP SSE: out=%+v err=%v", out2, err2)
		}

		// Now finish sibling 1 on WS.
		p.send(completedWith("r_sib1", textMessageItem("key Tab")))
		res1 := receive(t, ch1)
		if res1.err != nil || res1.out.timing.Transport != "websocket" || len(res1.out.calls) != 1 {
			t.Fatalf("sibling 1 failed on WS: %+v", res1)
		}
	})
}

func TestCommandWireFastSinkSkipsPendingSpareAndReconnectsInBackground(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	releaseUpgrade := make(chan struct{})
	wsAccepted := make(chan *websocket.Conn, 4)
	var wsDials atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			fmt.Fprintf(w, "data: %s\n\n", completedWith("r_http", textMessageItem("key Tab")))
			w.(http.Flusher).Flush()
			return
		}
		if wsDials.Add(1) == 1 {
			select {
			case <-releaseUpgrade:
			case <-r.Context().Done():
				return
			}
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		select {
		case wsAccepted <- c:
		case <-ctx.Done():
		}
		<-ctx.Done()
	}))
	defer server.Close()

	live := &liveResponses{ctx: ctx, url: strings.Replace(server.URL, "http", "ws", 1), key: "test-key"}
	defer live.close()
	// Start a slow in-progress spare upgrade (no primary conn yet).
	live.mu.Lock()
	live.prepareSpare()
	live.mu.Unlock()

	client := newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"})
	s := &openAISession{ctx: ctx, live: live, client: client, memory: NewMemory()}

	// Must NOT block on the in-progress spare upgrade; falls back to HTTP SSE immediately.
	start := time.Now()
	out, err := s.infer(ctx, nil, 0, decision{request: client.request("", "none", nil), sink: newCommandSink(wireCommandParser)})
	if err != nil || out.timing.Transport != "http-fallback" || len(out.calls) != 1 {
		t.Fatalf("expected immediate HTTP SSE fallback, got out=%+v err=%v", out, err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("blocked on in-progress spare upgrade for %v", elapsed)
	}

	// Release the background upgrade and wait for it to finish.
	close(releaseUpgrade)
	var wsConn *websocket.Conn
	select {
	case wsConn = <-wsAccepted:
	case <-ctx.Done():
		t.Fatal("background spare never finished upgrading")
	}
	// Wait until spare.done closes so takeReadySpare observes it ready.
	live.mu.Lock()
	spare := live.spare
	live.mu.Unlock()
	if spare != nil {
		<-spare.done
	}

	// Next fast-sink decision must promote the warm spare and use WebSocket.
	peer := &openAIPeer{ctx: ctx, t: t, conn: wsConn}
	ch := make(chan wireResult, 1)
	go func() {
		out, err := s.infer(ctx, nil, 0, decision{request: client.request("", "none", nil), sink: newCommandSink(wireCommandParser)})
		ch <- wireResult{out, err}
	}()
	peer.readResponse("response.create")
	peer.send(completedWith("r_ws", textMessageItem("click 10 20")))
	res := receive(t, ch)
	if res.err != nil || res.out.timing.Transport != "websocket" || len(res.out.calls) != 1 {
		t.Fatalf("expected warm WS after background reconnect, got %+v", res)
	}
}

func TestCommandWireFastSinkTriggersBackgroundReconnectWhenCold(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	wsAccepted := make(chan *websocket.Conn, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			fmt.Fprintf(w, "data: %s\n\n", completedWith("r_http", textMessageItem("key Tab")))
			w.(http.Flusher).Flush()
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		select {
		case wsAccepted <- c:
		case <-ctx.Done():
		}
		<-ctx.Done()
	}))
	defer server.Close()

	// Completely cold liveResponses (conn == nil, spare == nil).
	live := &liveResponses{ctx: ctx, url: strings.Replace(server.URL, "http", "ws", 1), key: "test-key"}
	defer live.close()
	client := newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"})
	s := &openAISession{ctx: ctx, live: live, client: client, memory: NewMemory()}

	out, err := s.infer(ctx, nil, 0, decision{request: client.request("", "none", nil), sink: newCommandSink(wireCommandParser)})
	if err != nil || out.timing.Transport != "http-fallback" {
		t.Fatalf("expected immediate HTTP fallback when cold, got out=%+v err=%v", out, err)
	}
	// Background reconnect must have been kicked off by connectReady.
	var wsConn *websocket.Conn
	select {
	case wsConn = <-wsAccepted:
	case <-ctx.Done():
		t.Fatal("cold fast sink did not start background WS reconnect")
	}
	live.mu.Lock()
	spare := live.spare
	live.mu.Unlock()
	if spare != nil {
		<-spare.done
	}

	peer := &openAIPeer{ctx: ctx, t: t, conn: wsConn}
	ch := make(chan wireResult, 1)
	go func() {
		out, err := s.infer(ctx, nil, 0, decision{request: client.request("", "none", nil), sink: newCommandSink(wireCommandParser)})
		ch <- wireResult{out, err}
	}()
	peer.readResponse("response.create")
	peer.send(completedWith("r_ws2", textMessageItem("done")))
	res := receive(t, ch)
	if res.err != nil || res.out.timing.Transport != "websocket" {
		t.Fatalf("expected WS on next turn after background reconnect, got %+v", res)
	}
}

func TestSetFastModeConcurrentWithPreviewAndHTTP(t *testing.T) {
	var seenFast, seenDefault atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body := string(b)
		if strings.Contains(body, `"service_tier":"fast"`) {
			seenFast.Add(1)
		} else if !strings.Contains(body, `"service_tier"`) {
			seenDefault.Add(1)
		} else {
			t.Errorf("unexpected service_tier in %s", body)
		}
		if strings.Contains(body, `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			fmt.Fprintf(w, "data: %s\n\n", completedWith("r_http", textMessageItem("done")))
			w.(http.Flusher).Flush()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, completedCall("v1", "verify", `{"match":true}`))
	}))
	defer server.Close()

	sess, err := (OpenAI{ResponsesURL: server.URL}).Connect(t.Context(), SessionConfig{APIKey: "test-key", OpenAIFastMode: false})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	s := sess.(*openAISession)

	// Deterministic check: toggling SetFastMode updates Preview per-request tier without mutating s.client.
	if _, err := s.Preview(t.Context(), PreviewRequest{Instructions: "check", Text: "btn", Tool: ToolDecl{Name: "verify"}}); err != nil {
		t.Fatal(err)
	}
	if seenDefault.Load() != 1 || seenFast.Load() != 0 || s.client.fast {
		t.Fatalf("initial tier mismatch: default=%d fast=%d client.fast=%t", seenDefault.Load(), seenFast.Load(), s.client.fast)
	}
	s.SetFastMode(true)
	if _, err := s.Preview(t.Context(), PreviewRequest{Instructions: "check", Text: "btn", Tool: ToolDecl{Name: "verify"}}); err != nil {
		t.Fatal(err)
	}
	if seenFast.Load() != 1 || s.client.fast {
		t.Fatalf("updated tier mismatch or mutated client: fast=%d client.fast=%t", seenFast.Load(), s.client.fast)
	}

	// Concurrent stress test under -race: SetFastMode vs Preview vs HTTP SSE infer.
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 40 {
			s.SetFastMode(i%2 == 0)
			time.Sleep(time.Millisecond)
		}
	})
	for range 4 {
		wg.Go(func() {
			for range 10 {
				if _, err := s.Preview(t.Context(), PreviewRequest{Instructions: "check", Text: "btn", Tool: ToolDecl{Name: "verify"}}); err != nil {
					t.Errorf("preview failed: %v", err)
					return
				}
			}
		})
	}
	for range 4 {
		wg.Go(func() {
			for range 10 {
				req := s.requestClient().request("", "none", nil)
				req.Input = []any{userMessage("check", "")}
				if _, err := s.infer(t.Context(), nil, 0, decision{request: req, sink: newCommandSink(wireCommandParser)}); err != nil {
					t.Errorf("infer failed: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
	if s.client.fast {
		t.Fatal("s.client.fast was mutated")
	}
}

func TestCommandWireFullAssistantFramingWithReasoningItem(t *testing.T) {
	run := func(t *testing.T, send func(string)) {
		t.Helper()
		send(`{"type":"response.created","response":{"id":"r_full"}}`)
		send(`{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_1","type":"reasoning","status":"in_progress"}}`)
		send(`{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","status":"completed"}}`)
		send(`{"type":"response.output_item.added","output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","status":"in_progress","content":[]}}`)
		send(`{"type":"response.content_part.added","output_index":1,"content_index":0,"item_id":"msg_1","part":{"type":"output_text","text":""}}`)
		send(outputTextDeltaAt(1, 0, "msg_1", "click 10 20\n"))
		send(outputTextDeltaAt(1, 0, "msg_1", "key Return"))
		send(`{"type":"response.output_text.done","output_index":1,"content_index":0,"item_id":"msg_1","text":"click 10 20\nkey Return"}`)
		send(`{"type":"response.content_part.done","output_index":1,"content_index":0,"item_id":"msg_1","part":{"type":"output_text","text":"click 10 20\nkey Return"}}`)
		send(`{"type":"response.output_item.done","output_index":1,"item":{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"click 10 20\nkey Return"}]}}`)
		send(completedWith("r_full",
			`{"id":"rs_1","type":"reasoning","status":"completed"}`,
			`{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"click 10 20\nkey Return"}]}`,
		))
	}

	t.Run("sse", func(t *testing.T) {
		c := sseServer(t, func(send func(string), _ *http.Request) { run(t, send) })
		sink := newCommandSink(wireCommandParser)
		out, err := c.stream(t.Context(), c.request("", "low", nil), sink)
		if err != nil {
			t.Fatalf("valid framed SSE failed: %v", err)
		}
		if len(out.calls) != 2 || len(out.begun) != 1 || out.calls[0].Name != "click" || out.calls[1].Name != "key" {
			t.Fatalf("unexpected framed SSE output: %+v", out)
		}
	})

	t.Run("ws", func(t *testing.T) {
		w, p := newResponseWire(t)
		defer w.close()
		sink := newCommandSink(wireCommandParser)
		ch := wireDecision(t, w, decision{sink: sink})
		p.readResponse("response.create")
		run(t, p.send)
		res := receive(t, ch)
		if res.err != nil {
			t.Fatalf("valid framed WS failed: %v", res.err)
		}
		if len(res.out.calls) != 2 || len(res.out.begun) != 1 || res.out.calls[0].Name != "click" || res.out.calls[1].Name != "key" {
			t.Fatalf("unexpected framed WS output: %+v", res.out)
		}
	})
}

func TestCommandWireFailsClosedOnBoundariesInterleavingAndIncomplete(t *testing.T) {
	streamCases := map[string]struct {
		serve     func(send func(string))
		wantBegun int
	}{
		"split across two content parts": {
			serve: func(send func(string)) {
				send(outputTextDeltaAt(0, 0, "m1", "key Ret"))
				send(outputTextDeltaAt(0, 1, "m1", "urn\n"))
			},
		},
		"split across two content parts with intervening refusal": {
			serve: func(send func(string)) {
				send(outputTextDeltaAt(0, 0, "m1", "key Ret"))
				send(refusalDeltaAt(0, 1, "m1", "I cannot do that"))
				send(outputTextDeltaAt(0, 2, "m1", "urn\n"))
			},
		},
		"split across two assistant messages": {
			serve: func(send func(string)) {
				send(outputTextDeltaAt(0, 0, "m1", "key Ret"))
				send(outputTextDeltaAt(1, 0, "m2", "urn\n"))
			},
		},
		"interleaved refusal content part after output_text": {
			serve: func(send func(string)) {
				send(`{"type":"response.content_part.added","output_index":0,"content_index":0,"item_id":"m1","part":{"type":"output_text","text":""}}`)
				send(outputTextDeltaAt(0, 0, "m1", "key Ret"))
				send(`{"type":"response.content_part.added","output_index":0,"content_index":1,"item_id":"m1","part":{"type":"refusal","refusal":""}}`)
			},
		},
		"output_text after refusal delta": {
			serve: func(send func(string)) {
				send(refusalDeltaAt(0, 0, "m1", "refused"))
				send(outputTextDeltaAt(0, 1, "m1", "key Return\n"))
			},
		},
		"mismatched item_id on same index": {
			serve: func(send func(string)) {
				send(`{"type":"response.output_item.added","output_index":0,"item":{"id":"m1","type":"message","role":"assistant","status":"in_progress","content":[]}}`)
				send(outputTextDeltaAt(0, 0, "m2", "key Return\n"))
			},
		},
		"non-assistant message role": {
			serve: func(send func(string)) {
				send(`{"type":"response.output_item.added","output_index":0,"item":{"id":"m1","type":"message","role":"user","status":"in_progress","content":[]}}`)
			},
		},
		"incomplete message status on item done": {
			serve: func(send func(string)) {
				send(outputTextDeltaAt(0, 0, "m1", "key Ret"))
				send(`{"type":"response.output_item.done","output_index":0,"item":{"id":"m1","type":"message","role":"assistant","status":"incomplete","content":[{"type":"output_text","text":"key Ret"}]}}`)
			},
		},
		"delta after output_text done": {
			serve: func(send func(string)) {
				send(outputTextDeltaAt(0, 0, "m1", "key Ret"))
				send(`{"type":"response.output_text.done","output_index":0,"content_index":0,"item_id":"m1","text":"key Ret"}`)
				send(outputTextDeltaAt(0, 0, "m1", "urn\n"))
			},
		},
		"completed message index mismatch": {
			serve: func(send func(string)) {
				send(outputTextDeltaAt(0, 0, "m1", "key Return\n"))
				send(completedWith("r1",
					`{"id":"rs_1","type":"reasoning","status":"completed"}`,
					`{"id":"m1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"key Return\n"}]}`,
				))
			},
			wantBegun: 1,
		},
		"interleaving after exposed command reports begun": {
			serve: func(send func(string)) {
				send(outputTextDeltaAt(0, 0, "m1", "click 10 20\n"))
				send(outputTextDeltaAt(0, 1, "m1", "key Return\n"))
			},
			wantBegun: 1,
		},
	}

	for name, tc := range streamCases {
		t.Run("ws/"+name, func(t *testing.T) {
			w, p := newResponseWire(t)
			defer w.close()
			sink := newCommandSink(wireCommandParser)
			ch := wireDecision(t, w, decision{sink: sink})
			p.readResponse("response.create")
			p.send(`{"type":"response.created","response":{"id":"r1"}}`)
			tc.serve(p.send)
			res := receive(t, ch)
			if !errors.Is(res.err, errInvalidOutput) {
				t.Fatalf("expected errInvalidOutput, got %v", res.err)
			}
			if len(res.out.calls) != 0 || len(res.out.begun) != tc.wantBegun || len(sink.calls) != tc.wantBegun {
				t.Fatalf("unexpected calls=%d begun=%d sink=%d (want begun %d)", len(res.out.calls), len(res.out.begun), len(sink.calls), tc.wantBegun)
			}
		})

		t.Run("sse/"+name, func(t *testing.T) {
			c := sseServer(t, func(send func(string), _ *http.Request) {
				send(`{"type":"response.created","response":{"id":"r1"}}`)
				tc.serve(send)
			})
			sink := newCommandSink(wireCommandParser)
			out, err := c.stream(t.Context(), c.request("", "none", nil), sink)
			if !errors.Is(err, errInvalidOutput) {
				t.Fatalf("expected errInvalidOutput, got %v", err)
			}
			if len(out.calls) != 0 || len(out.begun) != tc.wantBegun || len(sink.calls) != tc.wantBegun {
				t.Fatalf("unexpected calls=%d begun=%d sink=%d (want begun %d)", len(out.calls), len(out.begun), len(sink.calls), tc.wantBegun)
			}
		})
	}

	// Completion-only / non-stream HTTP fail-closed checks.
	completionCases := map[string]string{
		"two output_text parts":                          `{"id":"r1","status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"key Ret"},{"type":"output_text","text":"urn\n"}]}]}`,
		"two output_text parts with intervening refusal": `{"id":"r1","status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"key Ret"},{"type":"refusal","refusal":"no"},{"type":"output_text","text":"urn\n"}]}]}`,
		"two assistant messages":                         `{"id":"r1","status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"key Ret"}]},{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"urn\n"}]}]}`,
		"incomplete message status":                      `{"id":"r1","status":"completed","output":[{"type":"message","role":"assistant","status":"incomplete","content":[{"type":"output_text","text":"key Return\n"}]}]}`,
		"incomplete reasoning status":                    `{"id":"r1","status":"completed","output":[{"type":"reasoning","status":"incomplete"},{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"key Return\n"}]}]}`,
		"non-assistant role":                             `{"id":"r1","status":"completed","output":[{"type":"message","role":"user","status":"completed","content":[{"type":"output_text","text":"key Return\n"}]}]}`,
		"unknown content part":                           `{"id":"r1","status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"key Return\n"},{"type":"audio","text":""}]}]}`,
	}

	for name, body := range completionCases {
		t.Run("completion-only/"+name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, body)
			}))
			defer server.Close()
			c := newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"})
			sink := newCommandSink(wireCommandParser)
			out, err := c.stream(t.Context(), c.request("", "none", nil), sink)
			if !errors.Is(err, errInvalidOutput) {
				t.Fatalf("expected errInvalidOutput, got %v", err)
			}
			if len(out.calls) != 0 || len(out.begun) != 0 || len(sink.calls) != 0 {
				t.Fatalf("completion-only executed invalid output: %+v", out)
			}
		})
	}

	t.Run("no HTTP retry when interleaving occurs after output exposure", func(t *testing.T) {
		w, p := newResponseWire(t)
		defer w.close()
		var httpHits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			httpHits.Add(1)
			t.Error("unexpected HTTP retry after exposed command")
		}))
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
		p.send(outputTextDeltaAt(0, 0, "m1", "click 10 20\n"))
		receive(t, sink.calls)
		p.send(outputTextDeltaAt(0, 1, "m1", "key Return\n"))
		res := receive(t, ch)
		if !errors.Is(res.err, errInvalidOutput) || len(res.out.begun) != 1 || httpHits.Load() != 0 {
			t.Fatalf("unexpected result=%+v httpHits=%d", res, httpHits.Load())
		}
	})
}

func TestWSDefinitiveProviderErrorsSkipHTTPFallback(t *testing.T) {
	definitive := map[string]string{
		"credit_balance_exhausted response.failed": `{"type":"response.failed","response":{"error":{"code":"credit_balance_exhausted","type":"insufficient_quota","message":"secret-key balance empty"}}}`,
		"credit_balance_exhausted error event":     `{"type":"error","error":{"code":"credit_balance_exhausted","message":"no credits"}}`,
		"insufficient_quota code":                  `{"type":"error","code":"insufficient_quota"}`,
		"invalid_api_key auth error":               `{"type":"error","error":{"code":"invalid_api_key","type":"authentication_error"}}`,
	}

	for name, event := range definitive {
		t.Run(name, func(t *testing.T) {
			w, p := newResponseWire(t)
			defer w.close()
			var httpHits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				httpHits.Add(1)
				t.Error("retried definitive provider failure over HTTP")
			}))
			defer server.Close()
			s := &openAISession{ctx: w.ctx, live: w, client: newResponsesClient(server.URL, SessionConfig{APIKey: "secret-key"}), memory: NewMemory()}
			sink := newCommandSink(wireCommandParser)
			ch := make(chan wireResult, 1)
			go func() {
				out, err := s.infer(w.ctx, nil, 0, decision{request: s.client.request("", "none", nil), sink: sink})
				ch <- wireResult{out, err}
			}()
			p.readResponse("response.create")
			p.send(event)
			res := receive(t, ch)
			if !errors.Is(res.err, errProviderRejected) {
				t.Fatalf("expected errProviderRejected, got %v", res.err)
			}
			if strings.Contains(res.err.Error(), "secret-key") {
				t.Fatalf("leaked key in error: %v", res.err)
			}
			if httpHits.Load() != 0 {
				t.Fatalf("expected 0 HTTP fallback hits, got %d", httpHits.Load())
			}
		})
	}

	t.Run("transient server_error still falls back to HTTP", func(t *testing.T) {
		w, p := newResponseWire(t)
		defer w.close()
		httpClient := sseServer(t, func(send func(string), _ *http.Request) {
			send(completedWith("r_http", textMessageItem("key Tab")))
		})
		s := &openAISession{ctx: w.ctx, live: w, client: httpClient, memory: NewMemory()}
		sink := newCommandSink(wireCommandParser)
		ch := make(chan wireResult, 1)
		go func() {
			out, err := s.infer(w.ctx, nil, 0, decision{request: httpClient.request("", "none", nil), sink: sink})
			ch <- wireResult{out, err}
		}()
		p.readResponse("response.create")
		p.send(`{"type":"response.failed","response":{"error":{"code":"server_error","type":"server_error"}}}`)
		res := receive(t, ch)
		if res.err != nil || res.out.timing.Transport != "http-fallback" || len(res.out.calls) != 1 {
			t.Fatalf("transient WS failure did not fall back to HTTP: %+v", res)
		}
	})
}

func TestPreviewTelemetryFastOnly(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), `"effort":"low"`) {
			t.Errorf("preview did not keep low effort: %s", string(b))
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{
			"id":"resp_prev",
			"status":"completed",
			"service_tier":"fast",
			"reasoning":{"effort":"low"},
			"usage":{
				"input_tokens":412,
				"output_tokens":19,
				"total_tokens":431,
				"input_tokens_details":{"cached_tokens":128,"cache_write_tokens":0},
				"output_tokens_details":{"reasoning_tokens":7}
			},
			"output":[{"type":"function_call","status":"completed","call_id":"v1","name":"verify","arguments":"{\"match\":true}"}]
		}`)
	}))
	defer server.Close()

	t.Run("fast session reports safe preview decision telemetry", func(t *testing.T) {
		var mu sync.Mutex
		var got []DecisionTiming
		sess, err := (OpenAI{ResponsesURL: server.URL}).Connect(t.Context(), SessionConfig{
			APIKey:         "test-key",
			OpenAIFastMode: true,
			ParseCommand:   wireCommandParser,
			OnDecision: func(m DecisionTiming) {
				mu.Lock()
				got = append(got, m)
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		args, err := sess.(Previewer).Preview(t.Context(), PreviewRequest{
			Instructions: "verify secret crop",
			Text:         "private user target text",
			JPEG:         []byte("raw-jpeg-bytes"),
			Tool:         ToolDecl{Name: "verify"},
		})
		if err != nil || string(args) != `{"match":true}` {
			t.Fatalf("preview failed: args=%s err=%v", args, err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(got) != 1 {
			t.Fatalf("got %d preview decisions, want 1", len(got))
		}
		m := got[0]
		if m.Transport != "preview" || m.Outcome != "completed" || m.Reason != "" ||
			m.ServiceTier != "fast" || m.Effort != "low" || m.Planning != "none" ||
			m.Elapsed <= 0 || m.Words != "" || len(m.Calls) != 1 || m.Calls[0] != "verify" {
			t.Fatalf("unexpected preview decision timing: %+v", m)
		}
		if m.InputTokens == nil || *m.InputTokens != 412 ||
			m.OutputTokens == nil || *m.OutputTokens != 19 ||
			m.CachedTokens == nil || *m.CachedTokens != 128 ||
			m.CacheWriteTokens == nil || *m.CacheWriteTokens != 0 ||
			m.ReasoningTokens == nil || *m.ReasoningTokens != 7 ||
			m.TotalTokens == nil || *m.TotalTokens != 431 {
			t.Fatalf("missing or wrong preview usage telemetry: %+v", m)
		}
	})

	t.Run("legacy session does not emit OnDecision for preview", func(t *testing.T) {
		var count atomic.Int32
		sess, err := (OpenAI{ResponsesURL: server.URL}).Connect(t.Context(), SessionConfig{
			APIKey: "test-key",
			OnDecision: func(DecisionTiming) {
				count.Add(1)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		args, err := sess.(Previewer).Preview(t.Context(), PreviewRequest{
			Instructions: "verify",
			Text:         "target",
			JPEG:         []byte("crop"),
			Tool:         ToolDecl{Name: "verify"},
		})
		if err != nil || string(args) != `{"match":true}` {
			t.Fatalf("legacy preview failed: args=%s err=%v", args, err)
		}
		if count.Load() != 0 {
			t.Fatalf("legacy preview emitted %d OnDecision events, want 0", count.Load())
		}
	})

	t.Run("fast session reports failed and cancelled preview safely without input-limit noise", func(t *testing.T) {
		var mu sync.Mutex
		var got []DecisionTiming
		var mode atomic.Int32 // 0 = bad tool, 1 = cancelled before returning
		cancelMe := make(chan struct{})
		gate := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if mode.Load() == 1 {
				close(cancelMe)
				<-gate
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{
				"id":"resp_prev2",
				"status":"completed",
				"service_tier":"default",
				"usage":{"input_tokens":50,"output_tokens":5,"total_tokens":55},
				"output":[{"type":"function_call","status":"completed","call_id":"v2","name":"wrong_tool","arguments":"{}"}]
			}`)
		}))
		defer srv.Close()

		sess, err := (OpenAI{ResponsesURL: srv.URL}).Connect(t.Context(), SessionConfig{
			APIKey:       "secret-preview-key",
			ParseCommand: wireCommandParser,
			OnDecision: func(m DecisionTiming) {
				mu.Lock()
				got = append(got, m)
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer sess.Close()

		// Oversized input rejected locally must NOT emit an API decision.
		if _, err := sess.(Previewer).Preview(t.Context(), PreviewRequest{JPEG: make([]byte, 161<<10), Tool: ToolDecl{Name: "verify"}}); err == nil {
			t.Fatal("expected input limit error")
		}
		mu.Lock()
		if len(got) != 0 {
			mu.Unlock()
			t.Fatalf("local limit rejection emitted %d decisions", len(got))
		}
		mu.Unlock()

		// Unexpected tool -> Outcome="failed" with billable usage and effective Effort="low".
		if _, err := sess.(Previewer).Preview(t.Context(), PreviewRequest{Instructions: "check", Text: "sensitive", Tool: ToolDecl{Name: "verify"}}); err == nil {
			t.Fatal("expected unexpected preview error")
		}

		// Cancelled mid-flight -> Outcome="cancelled" without leaking key or words.
		mode.Store(1)
		cctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := sess.(Previewer).Preview(cctx, PreviewRequest{Instructions: "check", Text: "sensitive", Tool: ToolDecl{Name: "verify"}})
			done <- err
		}()
		<-cancelMe
		cancel()
		close(gate)
		if err := <-done; err == nil {
			t.Fatal("expected cancellation error")
		}

		mu.Lock()
		defer mu.Unlock()
		if len(got) != 2 {
			t.Fatalf("got %d decisions, want 2: %+v", len(got), got)
		}
		if got[0].Transport != "preview" || got[0].Outcome != "failed" || got[0].Effort != "low" ||
			got[0].Words != "" || got[0].InputTokens == nil || *got[0].InputTokens != 50 {
			t.Fatalf("bad failed preview telemetry: %+v", got[0])
		}
		if got[1].Transport != "preview" || got[1].Outcome != "cancelled" || got[1].Effort != "low" ||
			got[1].Words != "" || strings.Contains(got[1].Reason, "secret-preview-key") {
			t.Fatalf("bad cancelled preview telemetry: %+v", got[1])
		}
	})
}
