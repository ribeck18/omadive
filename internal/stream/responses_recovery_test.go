package stream

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"
)

func TestLiveUpgradeCancellationDoesNotDisableTheNextTurn(t *testing.T) {
	started := make(chan struct{})
	first, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		select {
		case <-started:
			c, err := websocket.Accept(w, req, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.CloseNow()
			// The spare connection stays idle until the client closes it.
			if _, _, err = c.Read(req.Context()); err == nil {
				err = c.Write(req.Context(), websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"r1","status":"completed","output":[]}}`))
				if err != nil {
					t.Error(err)
				}
			}
		default:
			close(started)
			<-req.Context().Done()
		}
	}))
	defer server.Close()
	w := &liveResponses{ctx: t.Context(), url: server.URL, key: "test-key"}
	defer w.close()
	done := make(chan error, 1)
	go func() {
		_, err := w.respond(first, decision{prefill: true})
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("upgrade outlived its turn: %v", err)
	}
	if _, err := w.respond(t.Context(), decision{words: "new request"}); err != nil {
		t.Fatalf("cancellation disabled next upgrade: %v", err)
	}
}

func TestIncompleteDecisionCannotTriggerARetry(t *testing.T) {
	p, wire := recoveryPeers(t)
	s := p.Session.(*openAISession)
	p.must(s.RespondLive(p.ctx, LiveRequest{ID: "voice", Revision: 1, Text: "Press Tab"}))
	wire.readResponse("response.create")
	wire.send(`{"type":"response.completed","response":{"id":"bad","status":"completed","output":[{"type":"function_call","name":"key","call_id":"tab","arguments":"{}"},{"type":"function_call","name":"key","call_id":"tab","arguments":"{}"}]}}`)
	select {
	case e := <-p.Events():
		if e.Kind != EventError || !errors.Is(e.Err, errInvalidOutput) {
			t.Fatal("invalid batch reached executor", e)
		}
	case <-p.requests:
		t.Fatal("retried an invalid model output")
	case <-p.ctx.Done():
		t.Fatal("response stalled")
	}
}

// Join the loopback HTTP and WebSocket peers after VAD setup so each test
// controls exactly when its active decision loses the connection.
func recoveryPeers(t *testing.T) (*openAIPeer, *openAIPeer) {
	t.Helper()
	w, wire := newResponseWire(t)
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.speechStart("voice")
	p.transcription(liveAck)
	s := p.Session.(*openAISession)
	s.mu.Lock()
	s.live = w
	s.mu.Unlock()
	return p, wire
}

func TestResponsesSocketLossReplaysContextOnly(t *testing.T) {
	p, wire := recoveryPeers(t)
	s := p.Session.(*openAISession)
	req := LiveRequest{ID: "voice", Revision: 1, Text: "Select all", JPEG: []byte("old")}
	p.must(s.RespondLive(p.ctx, req))
	wire.readResponse("response.create")
	first := completedCall("select", "key", `{"combo":"ctrl+a"}`)
	wire.send(fmt.Sprintf(`{"type":"response.completed","response":{"id":"r1",%s}`, first[1:]))
	p.event(EventToolCall)
	p.event(EventTurnEnd)
	p.must(p.SendToolResult(p.ctx, "select", "key", "selected", true))

	req.Revision++
	req.Text += " and copy"
	req.JPEG = []byte("current")
	p.must(s.RespondLive(p.ctx, req))
	if b := wire.readResponse("response.create"); !strings.Contains(b, `"previous_response_id":"r1"`) {
		t.Fatalf("missing continuation: %s", b)
	}
	wire.send(`{"type":"response.created","response":{"id":"r2"}}`)
	wire.send(`{"type":"response.function_call_arguments.delta","delta":"partial"}`)
	wire.conn.CloseNow()
	fallback := p.next()
	if strings.Contains(fallback.body, "previous_response_id") || !strings.Contains(fallback.body, req.Text) ||
		strings.Count(fallback.body, "function_call_output") != 1 || !strings.Contains(fallback.body, "selected") ||
		strings.Count(fallback.body, "input_image") != 1 || !strings.Contains(fallback.body, imageURL(req.JPEG)) {
		t.Fatalf("fallback lost or duplicated context: %s", fallback.body)
	}
	fallback.respond <- completedCall("copy", "key", `{"combo":"ctrl+c"}`)
	if e := p.event(EventToolCall); e.Live != req.Revision || e.ID != "copy" {
		t.Fatalf("expected only the remaining action, got %+v", e)
	}
	p.event(EventTurnEnd)
}

func TestResponsesInterruptionRetiresOldDecision(t *testing.T) {
	for _, mode := range []string{"socket", "fallback"} {
		t.Run(mode, func(t *testing.T) {
			p, wire := recoveryPeers(t)
			s := p.Session.(*openAISession)
			p.must(s.RespondLive(p.ctx, LiveRequest{ID: "voice", Revision: 1, Text: "Press return"}))
			wire.readResponse("response.create")
			wire.send(`{"type":"response.created","response":{"id":"r1"}}`)
			var old postedRequest
			if mode == "fallback" {
				wire.conn.CloseNow()
				old = p.next()
			}
			p.must(p.SendText(p.ctx, "New instruction"))
			stale := completedCall("old", "key", `{"combo":"Return"}`)
			if mode == "fallback" {
				select {
				case <-old.cancelled:
				case <-p.ctx.Done():
					t.Fatal("interrupted HTTP fallback kept running")
				}
				old.respond <- stale
			} else {
				// Either the late result or the socket close can win.
				_ = wire.conn.Write(wire.ctx, websocket.MessageText, []byte(fmt.Sprintf(
					`{"type":"response.completed","response":{"id":"r1",%s}`, stale[1:])))
			}
			next := p.next()
			if !strings.Contains(next.body, "New instruction") || strings.Count(next.body, "Press return") != 1 ||
				!strings.Contains(next.body, `interrupted before it finished] \"Press return\"`) {
				t.Fatalf("old decision leaked or retried: %s", next.body)
			}
			next.respond <- completedCall("new", "key", `{"combo":"Tab"}`)
			if e := p.event(EventToolCall); e.ID != "new" || e.Live != 0 {
				t.Fatal(e)
			}
			p.event(EventTurnEnd)
			s.workers.Wait()
			if len(p.Events()) != 0 || len(p.requests) != 0 {
				t.Fatal("an interrupted proposal escaped after the replacement")
			}
		})
	}
}
