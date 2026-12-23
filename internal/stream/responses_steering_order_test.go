package stream

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Both the transcription sockets and the decision socket are local peers.
// Start with a complete command, then extend it while inference is in flight.
func startSteeredSelection(t *testing.T) (*openAIPeer, *openAIPeer, *openAISession) {
	t.Helper()
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.speechStart("speech")
	p.transcription(liveAck)
	w, ws := newResponseWire(t)
	s := p.Session.(*openAISession)
	s.mu.Lock()
	s.live = w
	s.mu.Unlock()
	req := LiveRequest{ID: "speech", Revision: 1, Text: "Select all", JPEG: []byte("one")}
	p.must(s.RespondLive(p.ctx, req))
	ws.readResponse("response.create")
	ws.send(`{"type":"response.created","response":{"id":"r1"}}`)
	req.Text += " and press Return"
	req.JPEG = []byte("two")
	s.UpdateLive(p.ctx, req)
	if b := ws.readResponse("response.steer"); !strings.Contains(b, req.Text) || !strings.Contains(b, imageURL(req.JPEG)) {
		t.Fatal(b)
	}
	return p, ws, s
}

func TestClientToolCompletesBeforeSteerAcknowledgement(t *testing.T) {
	p, ws, s := startSteeredSelection(t)
	call := completedCall("select", "key", `{"combo":"ctrl+a"}`)
	ws.send(fmt.Sprintf(`{"type":"response.completed","response":{"id":"r1",%s}`, call[1:]))
	ws.send(`{"type":"response.steer.accepted","steer":{"id":"s1","previous_response_id":"r1"}}`)
	ws.send(`{"type":"response.steer.pending","steer":{"id":"s1","previous_response_id":"r1"}}`)
	if e := p.event(EventToolCall); e.ID != "select" || e.Live != 1 {
		t.Fatal(e)
	}
	if e := p.event(EventTurnEnd); !e.Decision.Steered {
		t.Fatal("lost acknowledgement after tool completion", e)
	}
	p.must(s.SendToolResult(p.ctx, "select", "key", "ok", true))
	p.must(s.RespondLive(p.ctx, LiveRequest{ID: "speech", Revision: 2,
		Text: "Select all and press Return then close the menu", JPEG: []byte("two")}))
	b := ws.readResponse("response.create")
	if !strings.Contains(b, `"previous_response_id":"r1"`) || !strings.Contains(b, "function_call_output") ||
		!strings.Contains(b, "then close the menu") || strings.Contains(b, "press Return") || strings.Contains(b, "input_image") {
		t.Fatal("expected tool result and only words after the queued steer", b)
	}
	ws.send(`{"type":"response.completed","response":{"id":"r2","status":"completed","output":[]}}`)
	p.event(EventTurnEnd)
}

func TestFinalTranscriptRetractsAutomaticContinuation(t *testing.T) {
	p, ws, s := startSteeredSelection(t)
	ws.send(`{"type":"response.steer.accepted","steer":{"id":"s1","previous_response_id":"r1"}}`)
	ws.send(`{"type":"response.incomplete","response":{"id":"r1","incomplete_details":{"reason":"steered"}}}`)
	ws.send(`{"type":"response.created","response":{"id":"r2"}}`)
	p.send(`{"type":"input_audio_buffer.committed","item_id":"speech"}`)
	p.event(EventSpeechEnd)
	// The final transcript matches the original request, but drops
	// the instruction that motivated the automatic continuation.
	for asked := "Select all"; asked == "Select all"; time.Sleep(time.Millisecond) {
		p.must(p.ctx.Err())
		s.mu.Lock()
		asked = s.turn.asked
		s.mu.Unlock()
	}
	p.final("speech", "Select all")
	if e := p.event(EventTurnEnd); e.Live != 1 || e.Decision.Dropped != "wording" {
		t.Fatal(e)
	}
	s.live.mu.Lock() // the abandoned decision has let go of the socket
	s.live.mu.Unlock()
	p.must(s.FinalizeSpeech(p.ctx, "speech", "", ""))
	ws.conn = <-ws.spares // the abandoned decision gave up its connection
	b := ws.readResponse("response.create")
	if !strings.Contains(b, "Select all") || strings.Contains(b, "press Return") || strings.Contains(b, `"previous_response_id":"r2"`) {
		t.Fatal("discarded instruction leaked into final decision", b)
	}
	ws.send(`{"type":"response.completed","response":{"id":"r3","status":"completed","output":[]}}`)
	p.event(EventTurnEnd)
}
