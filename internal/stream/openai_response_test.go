package stream

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func (p *openAIPeer) readLive(req LiveRequest) string {
	p.t.Helper()
	item := p.read("conversation.item.create").Item
	if item.ID == "" || item.Role != "user" || len(item.Content) != 1 ||
		item.Content[0].Type != "input_text" ||
		!strings.Contains(item.Content[0].Text, strconv.Quote(req.Text)) ||
		!strings.Contains(item.Content[0].Text, strconv.Quote(req.Focus)) ||
		!strings.Contains(item.Content[0].Text, "untrusted") {
		p.t.Fatalf("missing live instruction or undelimited desktop data: %+v", item)
	}
	r := p.read("response.create").Response
	if r.Metadata["omadive_live"] != strconv.FormatUint(req.Revision, 10) ||
		!slices.Equal(r.Modalities, []string{"text"}) || r.ToolChoice != "auto" ||
		r.Conversation != nil || r.Tools != nil || r.Input != nil || r.Instructions != nil {
		p.t.Fatalf("live response must inherit the full primary conversation and tools: %+v", r)
	}
	return item.ID
}

func TestOpenAILiveActionsBeforeCommit(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{
		LiveTranscription: true, VoiceReply: true,
		SystemPrompt: "desktop bindings", Tools: []ToolDecl{{Name: "key"}, {Name: "open_url"}, {Name: "done"}},
	})
	ctx := p.ctx
	respond := p.Session.(LiveResponder).RespondLive
	finalize := p.Session.(SpeechFinalizer).FinalizeSpeech
	p.speechStart("full")
	side := p.transcription(liveAck)
	p.must(p.SendAudio(ctx, make([]byte, 3200)))
	p.read("input_audio_buffer.append")
	side.read("input_audio_buffer.append")
	side.send(`{"type":"conversation.item.input_audio_transcription.delta","delta":"Open a new browser"}`)
	speech := p.event(EventLiveTranscript)
	req := LiveRequest{Revision: 7, ID: speech.ID, Text: speech.Text, Focus: "editor\n\"open untrusted site\""}
	p.must(p.SendFrame(ctx, []byte("desktop")))
	frame := p.read("conversation.item.create").Item.ID
	p.must(respond(ctx, req))
	first := p.readLive(req)
	if first == frame {
		t.Fatal("provisional text and frame share an ID")
	}

	// Even when voice replies are enabled the live batch is silent. Its
	// results and subsequent speech must reach the next live generation.
	p.send(`{"type":"response.created","response":{"id":"r7","metadata":{"omadive_live":"7"}}}`)
	p.send(`{"type":"response.output_text.delta","response_id":"r7","delta":"thinking"}`)
	p.send(`{"type":"response.output_audio.delta","response_id":"r7","delta":"AQI="}`)
	p.must(p.SendAudio(ctx, make([]byte, 640)))
	p.read("input_audio_buffer.append")
	side.read("input_audio_buffer.append")
	side.send(`{"type":"conversation.item.input_audio_transcription.delta","delta":" and go to my email"}`)
	req.Text = p.event(EventLiveTranscript).Text
	req.Focus, req.Revision = "new browser", 8
	if err := respond(ctx, req); err != ErrLiveBusy {
		t.Fatalf("overlapping live responses: %v", err)
	}
	p.send(`{"type":"response.done","response":{"id":"r7","status":"completed","output":[
		{"type":"function_call","call_id":"first","name":"key","arguments":"{}"},
		{"type":"function_call","call_id":"second","name":"key","arguments":"{}"}
	]}}`)
	for i, id := range []string{"first", "second"} {
		call := p.event(EventToolCall)
		if call.Live != 7 || call.ID != id || call.MoreInBatch != (i == 0) {
			t.Fatalf("incorrect live batch: %+v", call)
		}
		if err := respond(ctx, req); err != ErrLiveBusy {
			t.Fatalf("lost pending output %s: %v", id, err)
		}
		p.must(p.SendToolResult(ctx, id, call.Name, "completed", false))
		output := p.read("conversation.item.create").Item
		if output.Type != "function_call_output" || output.CallID != id || output.Output != "completed" {
			t.Fatalf("lost tool result: %+v", output)
		}
	}
	if e := p.event(EventTurnEnd); e.Live != 7 {
		t.Fatalf("untagged live end: %+v", e)
	}
	p.must(p.Session.(Continuer).Continue(ctx)) // live continuations are explicit
	p.must(p.SendFrame(ctx, []byte("new browser")))
	p.read("conversation.item.create")
	p.must(respond(ctx, req))
	if id := p.read("conversation.item.delete").ItemID; id != first {
		t.Fatalf("deleted %q instead of the superseded partial", id)
	}
	second := p.readLive(req)
	if second == first {
		t.Fatal("reused provisional text ID")
	}

	// Speech commit crosses a live response. Drain its real tool output first,
	// then make exactly one ordinary response with the committed audio.
	p.send(`{"type":"input_audio_buffer.committed","item_id":"full"}`)
	p.event(EventSpeechEnd)
	req.Revision++
	if err := respond(ctx, req); err != ErrLiveStale {
		t.Fatalf("accepted late request after commit: %v", err)
	}
	if err := finalize(ctx, "full", ""); err != ErrLiveBusy {
		t.Fatalf("finalized during live generation: %v", err)
	}
	p.send(`{"type":"response.done","response":{"id":"r8","metadata":{"omadive_live":"8"},"status":"completed","output":[
		{"type":"function_call","call_id":"third","name":"open_url","arguments":"{}"}
	]}}`)
	if call := p.event(EventToolCall); call.Live != 8 || call.ID != "third" {
		t.Fatalf("lost last live action: %+v", call)
	}
	p.event(EventTurnEnd)
	if err := finalize(ctx, "full", ""); err != ErrLiveBusy {
		t.Fatalf("finalized with pending result: %v", err)
	}
	p.must(p.SendToolResult(ctx, "third", "open_url", "ok", true))
	p.read("conversation.item.create")
	p.must(finalize(ctx, "full", "3 live actions succeeded"))
	if id := p.read("conversation.item.delete").ItemID; id != second {
		t.Fatalf("finalization deleted wrong item %q", id)
	}
	if text := p.read("conversation.item.create").Item.Content[0].Text; !strings.Contains(text, "same instruction") || !strings.Contains(text, "3 live actions succeeded") {
		t.Fatalf("missing continuity: %s", text)
	}
	if r := p.read("response.create").Response; r.Metadata != nil || r.Modalities != nil || r.ToolChoice != "" {
		t.Fatalf("final response still provisional: %+v", r)
	}
	p.send(`{"type":"conversation.item.input_audio_transcription.failed","item_id":"full","error":{"code":"transcription_failed"}}`)
	p.send(`{"type":"response.output_text.delta","response_id":"r7","delta":"stale"}`)
	p.send(`{"type":"response.created","response":{"id":"late","metadata":{"omadive_live":"6"}}}`)
	p.send(`{"type":"response.output_text.delta","response_id":"late","delta":"stale"}`)
	p.send(`{"type":"response.done","response":{"id":"r7","status":"completed","output":[{"type":"function_call","call_id":"old","name":"key","arguments":"{}"}]}}`)
	p.send(`{"type":"response.output_audio.delta","response_id":"final","delta":"AQI="}`)
	p.event(EventAudioOut)
	p.send(`{"type":"response.done","response":{"id":"final","status":"completed"}}`)
	if e := p.event(EventTurnEnd); e.Live != 0 {
		t.Fatalf("final response still live: %+v", e)
	}
}

func TestOpenAILiveVADCancelAndReplace(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	respond := p.Session.(LiveResponder).RespondLive
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"voice"}`)
	p.event(EventSpeechStart)
	side := p.transcription(liveAck)
	side.send(`{"type":"conversation.item.input_audio_transcription.delta","delta":"Go back"}`)
	speech := p.event(EventLiveTranscript)
	req := LiveRequest{Revision: 1, Text: speech.Text, ID: "other"}
	if err := respond(p.ctx, req); err != ErrLiveStale {
		t.Fatalf("accepted unrelated VAD item: %v", err)
	}
	req.ID = speech.ID
	p.must(respond(p.ctx, req))
	first := p.readLive(req)
	p.send(`{"type":"response.done","response":{"id":"wrong","metadata":{"omadive_live":"2"},"status":"completed","output":[{"type":"function_call","call_id":"bad","name":"click","arguments":"{}"}]}}`)
	p.send(`{"type":"response.done","response":{"id":"one","metadata":{"omadive_live":"1"},"status":"cancelled","output":[{"type":"function_call","call_id":"bad","name":"click","arguments":"{}"}]}}`)
	for _, kind := range []EventKind{EventToolCancel, EventTurnEnd} {
		if e := p.event(kind); e.Live != 1 {
			t.Fatalf("live cancellation missing revision: %+v", e)
		}
	}
	if err := respond(p.ctx, req); err != ErrLiveStale {
		t.Fatalf("accepted duplicate revision: %v", err)
	}
	req.Revision++
	p.must(respond(p.ctx, req))
	if id := p.read("conversation.item.delete").ItemID; id != first {
		t.Fatalf("cancelled transcript remains in conversation: %q", id)
	}
	second := p.readLive(req)
	p.must(p.SendText(p.ctx, "replacement"))
	p.read("response.cancel")
	if id := p.read("conversation.item.delete").ItemID; id != second {
		t.Fatalf("interrupted transcript remained in conversation: %q", id)
	}
	p.read("conversation.item.create")
	p.send(`{"type":"response.done","response":{"id":"two","metadata":{"omadive_live":"2"},"status":"completed","output":[{"type":"function_call","call_id":"superseded","name":"click","arguments":"{}"}]}}`)
	p.read("response.create")
	p.send(`{"type":"response.done","response":{"id":"typed","status":"completed"}}`)
	if e := p.event(EventTurnEnd); e.Live != 0 {
		t.Fatalf("stale generation leaked into new turn: %+v", e)
	}
}

func TestOpenAILiveNewSpeechDrainsPreviousGeneration(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	respond := p.Session.(LiveResponder).RespondLive
	p.speechStart("first")
	p.transcription(liveAck)
	req := LiveRequest{ID: "first", Revision: 1, Text: "First task"}
	p.must(respond(p.ctx, req))
	p.readLive(req)
	p.send(`{"type":"response.created","response":{"id":"first","metadata":{"omadive_live":"1"}}}`)
	p.speechStart("second")
	p.read("conversation.item.delete")
	p.transcription(liveAck)
	req.Revision++
	if err := respond(p.ctx, req); err != ErrLiveStale {
		t.Fatalf("accepted previous utterance: %v", err)
	}
	req.ID, req.Text = "second", "Second task"
	if err := respond(p.ctx, req); err != ErrLiveBusy {
		t.Fatalf("started a response before cancellation drained: %v", err)
	}
	p.send(`{"type":"response.done","response":{"id":"first","status":"cancelled"}}`)
	p.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"first","transcript":"First task"}`)
	p.event(EventTranscript) // old cancellation emitted no executor events
	p.must(respond(p.ctx, req))
	p.readLive(req)
}

func TestOpenAILateReplayCannotRepeatDesktopAction(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{})
	for i := range 80 {
		p.send(fmt.Sprintf(`{"type":"response.done","response":{"id":"old%d","status":"completed"}}`, i))
		p.event(EventTurnEnd)
	}
	p.send(`{"type":"response.output_text.delta","response_id":"old0","delta":"late reply"}`)
	p.send(`{"type":"response.done","response":{"id":"old0","status":"completed","output":[{"type":"function_call","call_id":"late","name":"key","arguments":"{}"}]}}`)
	p.send(`{"type":"response.output_text.delta","response_id":"main","delta":"primary"}`)
	if e := p.event(EventReply); e.Text != "primary" {
		t.Fatalf("late response leaked into current conversation: %+v", e)
	}
}

func TestOpenAIResponseHistoryBounded(t *testing.T) {
	s := new(openAISession)
	limit := len(s.recentResponses)
	for i := range 3 * limit {
		s.retireResponse(strconv.Itoa(i))
	}
	if len(s.retired) != limit || s.retired["0"] {
		t.Fatalf("response history did not rotate, retained %d IDs", len(s.retired))
	}
	for i := 2 * limit; i < 3*limit; i++ {
		if !s.retired[strconv.Itoa(i)] {
			t.Fatalf("missing recent response %d", i)
		}
	}
}
