package stream

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/coder/websocket/wsjson"
)

func startPreview(t *testing.T, p *openAIPeer, ctx context.Context) (string, <-chan error) {
	t.Helper()
	res := make(chan error, 1)
	go func() {
		args, err := p.Session.(Previewer).Preview(ctx, PreviewRequest{
			Text: "open the browser", Tool: ToolDecl{Name: "prepare"},
		})
		if err == nil && string(args) != `{"op":"launch"}` {
			err = fmt.Errorf("bad answer %q", args)
		}
		res <- err
	}()
	var wire struct {
		Type     string
		EventID  string `json:"event_id"`
		Response struct {
			Conversation string
			Metadata     map[string]string
			Input        []json.RawMessage
			Tools        []ToolDecl
		}
	}
	p.must(wsjson.Read(p.ctx, p.conn, &wire))
	r := wire.Response
	if wire.Type != "response.create" || r.Conversation != "none" || wire.EventID == "" || r.Metadata["omadive_check"] != wire.EventID || len(r.Input) != 1 || len(r.Tools) != 1 || r.Tools[0].Name != "prepare" {
		t.Fatal(wire)
	}
	return wire.EventID, res
}

func TestPreviewIsIndependentOfDefaultConversation(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{})
	id, res := startPreview(t, p, p.ctx)
	p.send(fmt.Sprintf(`{"type":"response.created","response":{"id":"side","metadata":{"omadive_check":%q}}}`, id))
	p.send(`{"type":"response.output_text.delta","response_id":"side","delta":"hidden"}`)
	p.must(p.SendText(p.ctx, "hello"))
	p.read("conversation.item.create")
	p.read("response.create")
	p.send(`{"type":"response.created","response":{"id":"main"}}`)
	p.send(`{"type":"response.output_text.delta","response_id":"main","delta":"visible"}`)
	p.send(`{"type":"response.done","response":{"id":"side","status":"completed","output":[{"type":"function_call","name":"prepare","arguments":"{\"op\":\"launch\"}"}]}}`)
	p.send(`{"type":"response.done","response":{"id":"main","status":"completed"}}`)
	if e := p.event(EventReply); e.Text != "visible" {
		t.Fatal(e)
	}
	p.event(EventTurnEnd)
	p.must(<-res)
}

func TestPreviewFailureOrLateCallCannotAuthorizeTools(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{})
	id, res := startPreview(t, p, p.ctx)
	p.send(fmt.Sprintf(`{"type":"error","error":{"event_id":%q,"code":"rejected"}}`, id))
	if err := <-res; err == nil {
		t.Fatal("preview error lost")
	}
	ctx, cancel := context.WithCancel(p.ctx)
	id, res = startPreview(t, p, ctx)
	cancel()
	if err := <-res; err != context.Canceled {
		t.Fatal(err)
	}
	p.send(fmt.Sprintf(`{"type":"response.done","response":{"id":"late","metadata":{"omadive_check":%q},"status":"completed","output":[{"type":"function_call","call_id":"bad","name":"shell","arguments":"{}"}]}}`, id))
	// Replayed completions can omit metadata. Still never treat their
	// output as belonging to the foreground conversation.
	p.send(`{"type":"response.done","response":{"id":"late","status":"completed","output":[{"type":"function_call","call_id":"bad","name":"shell","arguments":"{}"}]}}`)
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"ok"}`)
	p.event(EventSpeechStart)
}

func TestRejectOversizedPreviewBeforeWriting(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{})
	_, err := p.Session.(Previewer).Preview(t.Context(), PreviewRequest{JPEG: make([]byte, 1<<20)})
	if err == nil {
		t.Fatal("unexpected full-size image on preview path")
	}
	p.must(p.SendText(t.Context(), "hello"))
	p.read("conversation.item.create")
	p.read("response.create")
}

func TestOpenAIPreviewReplayCannotEnterPrimaryConversation(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{})
	for i := range 80 {
		p.send(fmt.Sprintf(`{"type":"response.done","response":{"id":"side%d","status":"completed","metadata":{"omadive_check":"omadive_check_%d"}}}`, i, i))
	}
	p.send(`{"type":"response.output_text.delta","response_id":"side0","delta":"late side reply"}`)
	p.send(`{"type":"response.done","response":{"id":"side0","status":"completed","output":[{"type":"function_call","call_id":"late","name":"key","arguments":"{}"}]}}`)
	p.send(`{"type":"response.output_text.delta","response_id":"main","delta":"primary"}`)
	if e := p.event(EventReply); e.Text != "primary" {
		t.Fatalf("expired verification leaked into primary: %+v", e)
	}
}
