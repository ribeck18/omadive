package stream

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const emptyResponse = `{"status":"completed","output":[]}`

func completedCall(id, name, args string) string {
	return fmt.Sprintf(`{"status":"completed","output":[{"type":"function_call","status":"completed","call_id":%q,"name":%q,"arguments":%q}]}`, id, name, args)
}

func TestOpenAIResponsesTypedAndRecovery(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{SystemPrompt: "shortcuts", Tools: DesktopTools("openai"), VoiceReply: true})
	p.must(p.SendFrame(p.ctx, []byte("old image")))
	p.must(p.SendFrame(p.ctx, []byte("image")))
	p.must(p.SendText(p.ctx, "open my inbox"))
	r := p.next()
	var body responseRequest
	p.must(json.Unmarshal([]byte(r.body), &body))
	if body.Model != "gpt-6.1-terra" || body.Instructions != "shortcuts" || body.Reasoning["effort"] != "low" || len(body.Tools) != len(DesktopTools("openai")) || body.Tools[0].Type != "function" || body.Tools[0].Strict || !strings.Contains(r.body, `"store":false`) || strings.Contains(r.body, "audio") || !strings.Contains(r.body, "reasoning.encrypted_content") || !strings.Contains(r.body, "open my inbox") || !strings.Contains(r.body, imageURL([]byte("image"))) || strings.Contains(r.body, imageURL([]byte("old image"))) {
		t.Fatalf("bad request: %s", r.body)
	}
	r.respond <- `{"status":"completed","output":[{"type":"reasoning","id":"rs_test","encrypted_content":"cipher","summary":[]},{"type":"function_call","call_id":"nav","name":"open_url","arguments":"{\"url\":\"https://example.org\"}"},{"type":"function_call","call_id":"focus","name":"key","arguments":"{\"combo\":\"Tab\"}"}]}`
	if e := p.event(EventToolCall); !e.MoreInBatch || e.ID != "nav" {
		t.Fatal(e)
	}
	if e := p.event(EventToolCall); e.MoreInBatch || e.ID != "focus" {
		t.Fatal(e)
	}
	p.event(EventTurnEnd)
	p.must(p.SendToolResult(p.ctx, "nav", "open_url", "ok", true))
	p.must(p.Session.(Continuer).Continue(p.ctx))
	p.must(p.SendToolResult(p.ctx, "focus", "key", "ERROR: wrong tab", true))
	p.must(p.SendToolResult(p.ctx, "focus", "key", "repeat", true))
	p.must(p.SendFrame(p.ctx, []byte("current")))
	p.must(p.UpdateContext(p.ctx, "fresh bindings"))
	p.must(p.Session.(Continuer).Continue(p.ctx))
	p.must(p.Session.(Continuer).Continue(p.ctx))
	next := p.next()
	for _, want := range []string{"fresh bindings", "cipher", "open my inbox", `"call_id":"nav","output":"ok"`, "ERROR: wrong tab", imageURL([]byte("current")), `"effort":"medium"`} {
		if !strings.Contains(next.body, want) {
			t.Fatalf("missing %q: %s", want, next.body)
		}
	}
	if strings.Count(next.body, "function_call_output") != 2 || strings.Count(next.body, "data:image") != 1 {
		t.Fatal("bad continuation")
	}
	next.respond <- completedCall("fix", "key", `{"combo":"Ctrl+Tab"}`)
	p.event(EventToolCall)
	p.event(EventTurnEnd)
	p.must(p.SendToolResult(p.ctx, "fix", "key", "ok", false))
	last := p.next()
	if !strings.Contains(last.body, `"effort":"low"`) {
		t.Fatal("did not return to low effort")
	}
	last.respond <- `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Ready"}]}]}`
	if e := p.event(EventReply); e.Text != "Ready" {
		t.Fatal(e)
	}
	p.event(EventTurnEnd)
	p.must(p.SendText(p.ctx, "next tab"))
	next = p.next()
	if !strings.Contains(next.body, "Ready") || !strings.Contains(next.body, "next tab") {
		t.Fatal("lost follow-up context")
	}
	next.respond <- emptyResponse
	p.event(EventTurnEnd)
}

func TestOpenAIFirstDestinationDoesNotQueueBehindPreamble(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.speechStart("a")
	p.transcription(liveAck)
	live := p.Session.(LiveResponder)
	for i, words := range []string{"Open", "Open my"} {
		rev := uint64(i + 1)
		p.must(live.RespondLive(p.ctx, LiveRequest{ID: "a", Revision: rev, Text: words}))
		if e := p.event(EventTurnEnd); e.Live != rev {
			t.Fatal(e)
		}
	}
	p.must(live.RespondLive(p.ctx, LiveRequest{ID: "a", Revision: 3, Text: "Open my calendar"}))
	r := p.next()
	if !strings.Contains(r.body, "Open my calendar") || !strings.Contains(r.body, `"effort":"none"`) {
		t.Fatal(r.body)
	}
	r.respond <- completedCall("cal", "open_url", `{"url":"https://calendar.example.org"}`)
	if e := p.event(EventToolCall); e.Live != 3 || e.ID != "cal" {
		t.Fatal(e)
	}
	p.event(EventTurnEnd)
}

func TestOpenAISpeechLeadIn(t *testing.T) {
	for _, s := range []string{"Can you", "Please open a new", "Okay, go to the", "I want you to click on", "Go ahead and launch"} {
		if !speechLeadIn.MatchString(s) {
			t.Errorf("would block the next words behind %q", s)
		}
	}
	for _, s := range []string{"Undo", "Back", "Scroll", "Go back", "Go up", "New tab", "Open Gmail and", "Open a new browser window", "click Next", "Click OK"} {
		if speechLeadIn.MatchString(s) {
			t.Errorf("would suppress %q", s)
		}
	}
}

func TestOpenAICommitCancelsStaleProposal(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.speechStart("a")
	p.transcription(liveAck)
	live := p.Session.(LiveResponder)
	p.must(live.RespondLive(p.ctx, LiveRequest{ID: "a", Revision: 1, Text: "Open Chrome", Focus: "Desktop"}))
	stale := p.next()
	if !strings.Contains(stale.body, "Open Chrome") || !strings.Contains(stale.body, "Desktop") {
		t.Fatal(stale.body)
	}
	p.send(`{"type":"input_audio_buffer.committed","item_id":"a"}`)
	p.event(EventSpeechEnd)
	p.final("a", "Open Firefox instead")
	if e := p.event(EventTurnEnd); e.Live != 1 {
		t.Fatal(e)
	}
	select {
	case <-stale.cancelled:
	case <-p.ctx.Done():
		t.Fatal("late proposal still running")
	}
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "a", ""))
	r := p.next()
	if strings.Contains(r.body, "Chrome") || !strings.Contains(r.body, "Firefox") {
		t.Fatal(r.body)
	}
	r.respond <- completedCall("f", "launch", `{"app":"Firefox"}`)
	if e := p.event(EventToolCall); e.Live != 0 || e.ID != "f" {
		t.Fatal(e)
	}
	p.event(EventTurnEnd)
}

func TestOpenAIProposalAcrossSpeechEnd(t *testing.T) {
	for _, tc := range []struct {
		name, final string
		held, reuse bool
	}{
		{"transcript first", "Open Chrome", false, true},
		{"proposal first", "Open Chrome", true, true},
		{"ASR punctuation", "open Chrome.", true, true},
		{"correction", "Open Firefox instead", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
			p.speechStart("a")
			p.transcription(liveAck)
			p.must(p.Session.(LiveResponder).RespondLive(p.ctx, LiveRequest{ID: "a", Revision: 1, Text: "Open Chrome"}))
			r := p.next()
			p.send(`{"type":"input_audio_buffer.committed","item_id":"a"}`)
			p.event(EventSpeechEnd)
			proposal := completedCall("chrome", "launch", `{"app":"Chrome"}`)
			if tc.held {
				r.respond <- proposal
				// Ensure the HTTP worker finished before sending the transcript.
				s := p.Session.(*openAISession)
				for {
					s.mu.Lock()
					held := s.turn.held != nil
					s.mu.Unlock()
					if held {
						break
					}
					select {
					case e := <-p.Events():
						t.Fatalf("premature event %+v", e)
					case <-p.ctx.Done():
						t.Fatal("response was lost")
					case <-time.After(time.Millisecond):
					}
				}
			}
			p.final("a", tc.final)
			if !tc.held {
				r.respond <- proposal
			}
			if tc.reuse {
				if e := p.event(EventToolCall); e.Live != 1 || e.ID != "chrome" {
					t.Fatal(e)
				}
				p.must(p.SendToolResult(p.ctx, "chrome", "launch", "ok", true))
			}
			if e := p.event(EventTurnEnd); e.Live != 1 {
				t.Fatal(e)
			}
			p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "a", ""))
			next := p.next()
			if !strings.Contains(next.body, tc.final) || strings.Contains(next.body, "function_call_output") != tc.reuse {
				t.Fatal(next.body)
			}
			next.respond <- emptyResponse
			p.event(EventTurnEnd)
		})
	}
}

func TestOpenAILateYieldDoesNotFinishRequest(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.speechStart("a")
	p.transcription(liveAck)
	p.must(p.Session.(LiveResponder).RespondLive(p.ctx, LiveRequest{ID: "a", Revision: 1, Text: "My calendar"}))
	r := p.next()
	p.send(`{"type":"input_audio_buffer.committed","item_id":"a"}`)
	p.event(EventSpeechEnd)
	r.respond <- completedCall("yield", "done", `{}`)
	if e := p.event(EventTurnEnd); e.Live != 1 {
		t.Fatal(e)
	}
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "a", ""))
	p.final("a", "My calendar")
	next := p.next()
	if !strings.Contains(next.body, "Final spoken request") || strings.Contains(next.body, "yield") {
		t.Fatal(next.body)
	}
	next.respond <- emptyResponse
	p.event(EventTurnEnd)
}

func TestOpenAINewInputInterruptsResponses(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.must(p.SendText(p.ctx, "first"))
	old := p.next()
	p.speechStart("new")
	select {
	case <-old.cancelled:
	case <-p.ctx.Done():
		t.Fatal("speech did not cancel previous request")
	}
	p.transcription(liveAck)
	p.must(p.Session.(LiveResponder).RespondLive(p.ctx, LiveRequest{ID: "new", Revision: 1, Text: "new speech"}))
	req := p.next()
	req.respond <- completedCall("old", "key", `{"combo":"Tab"}`)
	call := p.event(EventToolCall)
	p.event(EventTurnEnd)
	p.must(p.SendText(p.ctx, "replacement task"))
	select {
	case <-call.Obsolete:
	default:
		t.Fatal("queued proposal survived interruption")
	}
	p.must(p.SendToolResult(p.ctx, "old", "key", "late", false))
	next := p.next()
	if strings.Contains(next.body, "late") || strings.Contains(next.body, "new speech") || !strings.Contains(next.body, "replacement task") {
		t.Fatal(next.body)
	}
	next.respond <- emptyResponse
	p.event(EventTurnEnd)
}

func TestOpenAIRejectsIncompleteOrDuplicateToolBatch(t *testing.T) {
	for _, body := range []string{
		`{"status":"incomplete","output":[{"type":"function_call","name":"key","call_id":"x","arguments":"{}"}]}`,
		`{"status":"completed","output":[{"type":"function_call","name":"key","call_id":"x","arguments":"{}"},{"type":"function_call","name":"key","call_id":"x","arguments":"{}"}]}`,
		`{"status":"completed","output":[{"type":"function_call","name":"key","call_id":"x","arguments":"{}","status":"incomplete"}]}`,
		`{"status":"failed","error":{"code":"bad","message":"test-key"}}`,
	} {
		p := newOpenAIPeer(t, SessionConfig{})
		p.must(p.SendText(p.ctx, "test"))
		p.next().respond <- body
		if e := p.event(EventError); e.Err == nil || strings.Contains(e.Err.Error(), "test-key") {
			t.Fatal(e)
		}
	}
}

func TestOpenAIResponsesRejectsRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			t.Error("followed redirect")
		}
		http.Redirect(w, r, "/other", 307)
	}))
	defer server.Close()
	c := newResponsesClient(server.URL, SessionConfig{APIKey: "not-real"})
	if err := c.validate(t.Context(), DesktopTools("openai")); err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatal(err)
	}
}

func TestOpenAIHistoryBounded(t *testing.T) {
	var h []exchange
	for i := range 200 {
		h = remember(h, []any{i})
	}
	if len(h) != 24 || h[0].items[0] != 176 {
		t.Fatal("history failed to evict oldest exchanges")
	}
}

func TestOpenAIReasoningFollowsActionRounds(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{})
	p.must(p.SendText(p.ctx, "several steps"))
	for i, effort := range []string{"low", "low", "low", "medium"} {
		r := p.next()
		if !strings.Contains(r.body, `"effort":"`+effort+`"`) {
			t.Fatalf("round %d should use %s", i, effort)
		}
		id := fmt.Sprint(i)
		r.respond <- completedCall(id, "key", `{"combo":"Tab"}`)
		p.event(EventToolCall)
		p.event(EventTurnEnd)
		p.must(p.SendToolResult(p.ctx, id, "key", "ok", true))
		if i != 3 {
			p.must(p.Session.(Continuer).Continue(p.ctx))
		}
	}
	p.must(p.SendText(p.ctx, "another task"))
	r := p.next()
	if !strings.Contains(r.body, `"effort":"low"`) {
		t.Fatal("new task inherited old effort")
	}
	r.respond <- emptyResponse
	p.event(EventTurnEnd)
}

func TestOpenAIEmptyFinalSpeechRequiresNoAction(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.speechStart("noise")
	p.transcription(liveAck)
	p.send(`{"type":"input_audio_buffer.committed","item_id":"noise"}`)
	p.event(EventSpeechEnd)
	p.final("noise", "")
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "noise", ""))
	p.event(EventTurnEnd)
	select {
	case <-p.requests:
		t.Fatal("sent an empty turn for inference")
	default:
	}
}

func TestOpenAIValidationSendsOnlySyntheticText(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{SystemPrompt: "private preferences"})
	p.must(p.SendFrame(p.ctx, []byte("private desktop")))
	done := make(chan error, 1)
	go func() { done <- p.Session.(*openAISession).client.validate(p.ctx, DesktopTools("openai")) }()
	r := p.next()
	if strings.Contains(r.body, "private") || strings.Contains(r.body, "input_image") ||
		!strings.Contains(r.body, `"tool_choice":"none"`) || !strings.Contains(r.body, `"name":"click_icon"`) {
		t.Fatal("setup must validate tools with synthetic text only")
	}
	r.respond <- emptyResponse
	p.must(<-done)
}
