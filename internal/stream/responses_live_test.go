package stream

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

// The mock uses the real Responses WebSocket framing, independently of the
// two transcription connections used by the daemon test.
func newResponseWire(t *testing.T) (*liveResponses, *openAIPeer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	// The client only opens its spare after the first handshake finishes.
	accepted, spares := make(chan *websocket.Conn, 1), make(chan *websocket.Conn, 8)
	var dials atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("missing authentication")
		}
		ready := accepted
		if dials.Add(1) > 1 {
			ready = spares
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return // the client went away during the handshake
		}
		defer c.CloseNow()
		select {
		case ready <- c:
		case <-ctx.Done():
		}
		<-ctx.Done()
	}))
	// A peer that stops reading has to block the client after a few megabytes.
	server.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		_ = c.(*net.TCPConn).SetReadBuffer(256 << 10)
		return ctx
	}
	server.Start()
	wire := &liveResponses{ctx: ctx, url: server.URL, key: "test-key"}
	t.Cleanup(server.Close)
	t.Cleanup(cancel)
	wire.warm()
	select {
	case c := <-accepted:
		return wire, &openAIPeer{ctx: ctx, t: t, conn: c, spares: spares}
	case <-ctx.Done():
		t.Fatal("no Responses connection")
		return nil, nil
	}
}

func (p *openAIPeer) readResponse(kind string) string {
	p.t.Helper()
	_, b, err := p.conn.Read(p.ctx)
	p.must(err)
	var e struct{ Type string }
	p.must(json.Unmarshal(b, &e))
	if e.Type != kind {
		p.t.Fatalf("wanted %s, got %s", kind, b)
	}
	return string(b)
}

type wireResult struct {
	out responseOutput
	err error
}

func TestFastProcessingIsOptionalAndReportsActualTier(t *testing.T) {
	for _, fast := range []bool{false, true} {
		w, peer := newResponseWire(t)
		cfg := SessionConfig{OpenAIFastMode: fast}
		req := newResponsesClient("", cfg).request("rules", "low", nil)
		req.Input = []any{userMessage("Select all", "")}
		ch := wireDecision(t, w, decision{request: req})
		b := peer.readResponse("response.create")
		if strings.Contains(b, "service_tier") != fast || fast && !strings.Contains(b, `"service_tier":"fast"`) {
			t.Fatal(b)
		}
		// Even an opted-in request can be served on the default tier.
		peer.send(`{"type":"response.completed","response":{"id":"r1","status":"completed","service_tier":"default","output":[]}}`)
		if result := <-ch; result.err != nil || result.out.timing.ServiceTier != "default" {
			t.Fatal(result)
		}
		p := newOpenAIPeer(t, cfg)
		p.must(p.Session.(TextTurnSender).SendTextTurn(p.ctx, "Select all"))
		p.event(EventTextStart)
		r := p.next()
		if strings.Contains(r.body, "service_tier") != fast || fast && !strings.Contains(r.body, `"service_tier":"fast"`) {
			t.Fatal(r.body)
		}
		r.respond <- `{"status":"completed","service_tier":"fast","output":[]}`
		if m := p.event(EventTurnEnd).Decision; m.ServiceTier != "fast" {
			t.Fatal(m)
		}
	}
}

func wireDecision(t *testing.T, w *liveResponses, d decision) <-chan wireResult {
	t.Helper()
	ch := make(chan wireResult, 1)
	go func() {
		out, err := w.respond(w.ctx, d)
		ch <- wireResult{out, err}
	}()
	return ch
}

func TestSteeringAndIncrementalDesktop(t *testing.T) {
	for _, mode := range []string{"pending", "automatic", "completed-first", "unsupported"} {
		t.Run(mode, func(t *testing.T) {
			w, p := newResponseWire(t)
			updates := make(chan LiveRequest, 2)
			d := decision{request: responseRequest{Model: terraModel, Instructions: "rules", Input: []any{userMessage("prior", imageURL([]byte("a")))}}, words: "select", updates: updates}
			ch := wireDecision(t, w, d)
			b := p.readResponse("response.create")
			if !strings.Contains(b, "prior") || !strings.Contains(b, `"store":false`) {
				t.Fatal(b)
			}
			p.send(`{"type":"response.created","response":{"id":"r1"}}`)
			updates <- LiveRequest{Text: "select the", JPEG: []byte("b")}
			updates <- LiveRequest{Text: "select the title", JPEG: []byte("c")}
			b = p.readResponse("response.steer")
			if !strings.Contains(b, `"previous_response_id":"r1"`) || !strings.Contains(b, "select the title") || !strings.Contains(b, imageURL([]byte("c"))) {
				t.Fatal(b)
			}
			if mode == "unsupported" {
				p.send(`{"type":"response.steer.failed","steer":{"previous_response_id":"r1"},"error":{"code":"steering_not_supported"}}`)
			} else {
				p.send(`{"type":"response.steer.accepted","steer":{"id":"s1","previous_response_id":"r1"}}`)
			}
			id := "r1"
			switch mode {
			case "automatic", "completed-first":
				if mode == "automatic" {
					p.send(`{"type":"response.incomplete","response":{"id":"r1","incomplete_details":{"reason":"steered"}}}`)
				} else {
					p.send(`{"type":"response.completed","response":{"id":"r1","status":"completed","output":[]}}`)
				}
				id = "r2"
				p.send(`{"type":"response.created","response":{"id":"r2"}}`)
				if mode == "automatic" {
					// A slow successor must not be interrupted by exactly
					// the same steering input that created it.
					time.Sleep(250 * time.Millisecond)
				}
			}
			p.send(`{"type":"response.function_call_arguments.delta","delta":"partial"}`)
			select {
			case <-ch:
				t.Fatal("partial response dispatched")
			default:
			}
			call := completedCall("select", "key", `{"combo":"ctrl+a"}`)
			p.send(fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,%s}`, id, call[1:]))
			res := <-ch
			if res.err != nil || len(res.out.calls) != 1 || res.out.link.id != id || res.out.timing.Steered != (mode != "unsupported") {
				t.Fatalf("response %v %v", res.out, res.err)
			}
			if mode == "pending" {
				p.send(`{"type":"response.steer.pending","steer":{"previous_response_id":"r1"}}`)
			}
			d.parent = res.out.link
			d.parent.results = []any{map[string]string{"type": "function_call_output", "call_id": "select", "output": "ok"}}
			d.delta = []any{userMessage("next words", imageURL([]byte("d")))}
			ch = wireDecision(t, w, d)
			b = p.readResponse("response.create")
			if strings.Contains(b, "prior") || !strings.Contains(b, `"previous_response_id":"`+id+`"`) ||
				!strings.Contains(b, "function_call_output") || !strings.Contains(b, "next words") || strings.Count(b, "input_image") != 1 {
				t.Fatal(b)
			}
			p.send(`{"type":"response.completed","response":{"id":"r3","status":"completed","output":[]}}`)
			if res = <-ch; res.err != nil || res.out.link.id != "r3" {
				t.Fatal(res.err, res.out.link)
			}
		})
	}
}

func TestResponsesCacheBoundAndIncompleteCall(t *testing.T) {
	w, p := newResponseWire(t)
	w.lastID = "r3"
	d := decision{request: responseRequest{Input: []any{"replay"}}, parent: responseLink{id: "r3", depth: maxLiveChain}}
	ch := wireDecision(t, w, d)
	if b := p.readResponse("response.create"); strings.Contains(b, "previous_response_id") || !strings.Contains(b, "replay") {
		t.Fatal(b)
	}
	p.send(`{"type":"response.completed","response":{"id":"r4","status":"completed","output":[{"type":"function_call","status":"incomplete","name":"key","call_id":"x","arguments":"{}"}]}}`)
	if got := <-ch; got.err == nil || len(got.out.calls) != 0 {
		t.Fatalf("executed incomplete call: %+v", got)
	}
}

func TestLivePrefixAndChangedInputsOnly(t *testing.T) {
	w, p := newResponseWire(t)
	s := &openAISession{live: w, client: newResponsesClient("", SessionConfig{}), ctx: w.ctx, prompt: "rules", tools: DesktopTools("openai", true), memory: NewMemory()}
	turn := s.newTurn("spoken")
	defer turn.cancel(nil)
	s.prefill(turn)
	b := p.readResponse("response.create")
	if !strings.Contains(b, `"generate":false`) || strings.Contains(b, "input_image") || !strings.Contains(b, "rules") {
		t.Fatal(b)
	}
	p.send(`{"type":"response.completed","response":{"id":"warm","status":"completed","output":[]}}`)
	s.workers.Wait()
	d := s.decision(turn, 1, "Press Tab", "Editor", []byte("one"))
	ch := wireDecision(t, w, d)
	b = p.readResponse("response.create")
	if !strings.Contains(b, `"previous_response_id":"warm"`) || !strings.Contains(b, "Press Tab") || !strings.Contains(b, "input_image") {
		t.Fatal(b)
	}
	p.send(`{"type":"response.completed","response":{"id":"step","status":"completed","output":[]}}`)
	res := <-ch
	if res.err != nil {
		t.Fatal(res.err)
	}
	turn.link = res.out.link
	d = s.decision(turn, 2, "Press Tab and select all", "Editor", []byte("one"))
	ch = wireDecision(t, w, d)
	b = p.readResponse("response.create")
	if !strings.Contains(b, `"previous_response_id":"step"`) || strings.Contains(b, "Press Tab") || !strings.Contains(b, "and select all") || strings.Contains(b, "input_image") {
		t.Fatal(b)
	}
	p.send(`{"type":"response.completed","response":{"id":"second","status":"completed","output":[]}}`)
	res = <-ch
	if res.err != nil {
		t.Fatal(res.err)
	}
	turn.link = res.out.link
	d = s.decision(turn, 3, "Select only the first line", "Editor", []byte("two"))
	ch = wireDecision(t, w, d)
	b = p.readResponse("response.create")
	if !strings.Contains(b, "Select only the first line") || !strings.Contains(b, imageURL([]byte("two"))) {
		t.Fatal(b)
	}
	p.send(`{"type":"response.completed","response":{"id":"third","status":"completed","output":[]}}`)
	if res = <-ch; res.err != nil {
		t.Fatal(res.err)
	}
}

func TestSpeechCanBeatTheResponsesHandshake(t *testing.T) {
	for _, first := range []string{"words", "socket"} {
		t.Run(first, func(t *testing.T) {
			allow := make(chan struct{})
			wire := make(chan *websocket.Conn, 1)
			var dials atomic.Int32
			p, err := connectOpenAITransport(t, SessionConfig{LiveTranscription: true}, liveAck, func(w http.ResponseWriter, r *http.Request) {
				first := dials.Add(1) == 1
				select {
				case <-allow:
				case <-r.Context().Done():
					return
				}
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				if first { // the spare can overtake it
					wire <- conn
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			s := p.Session.(*openAISession)
			p.speechStart("speech")
			asr := p.transcription(liveAck)
			// Both audio connections work while the third socket is blocked.
			p.must(p.SendAudio(p.ctx, make([]byte, 800)))
			p.read("input_audio_buffer.append")
			asr.read("input_audio_buffer.append")
			asr.send(`{"type":"conversation.item.input_audio_transcription.delta","delta":"Press Tab"}`)
			caption := p.event(EventLiveTranscript)
			req := LiveRequest{ID: caption.ID, Revision: 1, Text: caption.Text, JPEG: []byte("editor")}
			if first == "words" {
				p.must(s.RespondLive(p.ctx, req))
				fallback := p.next()
				fallback.respond <- completedCall("tab", "key", `{"combo":"Tab"}`)
				p.event(EventToolCall)
				if e := p.event(EventTurnEnd); e.Decision.Transport != "http-fallback" {
					t.Fatal(e)
				}
				p.must(s.SendToolResult(p.ctx, "tab", "key", "ok", true))
				req.Revision++
				req.Text += " and copy"
			}
			close(allow)
			ws := &openAIPeer{ctx: p.ctx, t: t}
			select {
			case ws.conn = <-wire:
				defer ws.conn.CloseNow()
			case <-p.ctx.Done():
				t.Fatal("no Responses connection")
			}
			if first == "socket" {
				if b := ws.readResponse("response.create"); !strings.Contains(b, `"generate":false`) || strings.Contains(b, "input_image") {
					t.Fatal("expected prefill only", b)
				}
				ws.send(`{"type":"response.completed","response":{"id":"warm","status":"completed","output":[]}}`)
			}
			s.workers.Wait()
			p.must(s.RespondLive(p.ctx, req))
			b := ws.readResponse("response.create")
			if !strings.Contains(b, req.Text) || !strings.Contains(b, imageURL(req.JPEG)) ||
				strings.Contains(b, `"previous_response_id":"warm"`) != (first == "socket") ||
				strings.Contains(b, "function_call_output") != (first == "words") {
				t.Fatal("wrong continuation after upgrade", b)
			}
			ws.send(`{"type":"response.completed","response":{"id":"ok","status":"completed","output":[]}}`)
			if e := p.event(EventTurnEnd); e.Decision.Transport != "websocket" {
				t.Fatal(e)
			}
		})
	}
}

func TestPreparedStepRequiresSuccessAndCurrentInstruction(t *testing.T) {
	for _, mode := range []string{"failed", "corrected", "unverified", "commit"} {
		t.Run(mode, func(t *testing.T) {
			p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
			p.speechStart("speech")
			p.transcription(liveAck)
			s := p.Session.(*openAISession)
			req := LiveRequest{ID: "speech", Revision: 1, Text: "Select the text"}
			p.must(s.RespondLive(p.ctx, req))
			p.next().respond <- completedCall("select", "key", `{"combo":"ctrl+a"}`)
			p.event(EventToolCall)
			p.event(EventTurnEnd)
			req.Text += " and open the instructions"
			s.UpdateLive(p.ctx, req)
			r := p.next()
			if !strings.Contains(r.body, "Action in progress") || strings.Contains(r.body, "function_call_output") {
				t.Fatal(r.body)
			}
			if mode == "unverified" {
				r.respond <- completedCall("bad", "type", `{"text":"private"}`)
			} else {
				r.respond <- completedCall("proposal", "open_url", `{"url":"example.org"}`)
			}
			result := "ok"
			switch mode {
			case "failed":
				result = "ERROR: editor closed"
			case "corrected":
				req.Text = "Open a different set of instructions"
				req.Superseded = true
				s.UpdateLive(p.ctx, req)
				req.Superseded = false
			case "commit":
				p.send(`{"type":"input_audio_buffer.committed","item_id":"speech"}`)
				p.event(EventSpeechEnd)
				p.final("speech", req.Text)
			}
			p.must(s.SendToolResult(p.ctx, "select", "key", result, true))
			if mode == "commit" {
				p.must(s.FinalizeSpeech(p.ctx, "speech", "", ""))
			} else {
				req.Revision++
				p.must(s.RespondLive(p.ctx, req))
			}
			select {
			case next := <-p.requests:
				if !strings.Contains(next.body, req.Text) || !strings.Contains(next.body, "function_call_output") || strings.Contains(next.body, "proposal") {
					t.Fatal("unconfirmed work polluted the new request")
				}
				next.respond <- emptyResponse
				p.event(EventTurnEnd)
			case e := <-p.Events():
				t.Fatalf("dispatched unsafe plan %+v", e)
			case <-p.ctx.Done():
				t.Fatal("no fresh decision after discarding plan")
			}
		})
	}
}

func TestPreparedStepCancelledByMoreWordsOnlyOncePerBatch(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.speechStart("speech")
	p.transcription(liveAck)
	s := p.Session.(*openAISession)
	req := LiveRequest{ID: "speech", Revision: 1, Text: "Select the text"}
	p.must(s.RespondLive(p.ctx, req))
	p.next().respond <- completedCall("select", "key", `{"combo":"ctrl+a"}`)
	p.event(EventToolCall)
	p.event(EventTurnEnd)
	req.Text += " and open the project site"
	s.UpdateLive(p.ctx, req)
	r := p.next()
	req.Text += " in another window"
	s.UpdateLive(p.ctx, req)
	select {
	case <-r.cancelled:
	case <-p.ctx.Done():
		t.Fatal("continued predicting for stale words")
	}
	req.Text += " and show the title"
	s.UpdateLive(p.ctx, req)
	s.workers.Wait()
	if len(p.requests) != 0 {
		t.Fatal("more than one prediction for one pending batch")
	}
	p.must(s.SendToolResult(p.ctx, "select", "key", "ok", true))
	req.Revision++
	p.must(s.RespondLive(p.ctx, req))
	next := p.next()
	if !strings.Contains(next.body, req.Text) || !strings.Contains(next.body, "function_call_output") {
		t.Fatal("missing current instruction or tool result")
	}
	next.respond <- emptyResponse
	if e := p.event(EventTurnEnd); e.Decision.Planning != "cancelled" {
		t.Fatal(e)
	}
}

func TestPreparedStepMustBeReadyAndStillGrounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const button = `{"label":"Rename"}`
		for _, tc := range []struct {
			name, tool, args string
			ok               bool
		}{
			{"current label", "click", button, true},
			{"already clicking", "click", button, false},
			{"new window", "click", button, false},
			{"unknown window", "click", button, false},
			{"changed title", "click", button, false},
			{"changed pixels", "click", button, false},
			{"pointer", "click", `{"x":10,"y":20}`, false},
			{"submit", "key", `{"combo":"Return"}`, false},
			{"element number", "browser", `{"op":"click","element":4}`, false},
			{"current tab", "browser", `{"op":"navigate","url":"example.org"}`, true},
			{"changed tab", "browser", `{"op":"navigate","url":"example.org"}`, false},
			{"independent", "open_url", `{"url":"example.org"}`, true},
			{"old link", "open_url", `{"url":"example.org"}`, false},
			{"changed instruction", "launch", `{"app":"notes"}`, false},
			{"not ready", "launch", `{"app":"notes"}`, false},
		} {
			ctx, cancel := context.WithCancel(t.Context())
			p := &preparedStep{input: LiveRequest{Text: "new words", Focus: "title", Window: "a", JPEG: []byte("a")}, cancel: cancel, result: make(chan responseOutput, 1)}
			d := decision{words: p.input.Text, focus: p.input.Focus, window: p.input.Window, jpeg: p.input.JPEG}
			switch tc.name {
			case "already clicking":
				p.pending = []Event{{Name: "click"}}
			case "new window":
				d.window = "b"
			case "unknown window":
				p.input.Window, d.window = "", ""
			case "changed title", "changed tab":
				d.focus = "new title"
			case "independent":
				d.words, p.input.Text = "open example.org", "open example.org"
				d.jpeg = []byte("b")
			case "changed pixels", "old link":
				d.jpeg = []byte("b")
			case "changed instruction":
				d.words += " instead"
			}
			if tc.name != "not ready" {
				p.result <- responseOutput{calls: []Event{{Name: tc.tool, Args: json.RawMessage(tc.args)}}}
			}
			start := time.Now()
			if _, ok := p.take(ctx, d); ok != tc.ok || ctx.Err() == nil || time.Since(start) != 0 {
				t.Errorf("%s: accepted=%t, cancelled=%t, wait=%v", tc.name, ok, ctx.Err() != nil, time.Since(start))
			}
		}
	})
}
