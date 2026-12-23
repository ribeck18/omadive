package stream

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const emptyResponse = `{"status":"completed","output":[]}`

func completedCall(id, name, args string) string {
	return fmt.Sprintf(`{"status":"completed","output":[{"type":"function_call","status":"completed","call_id":%q,"name":%q,"arguments":%q}]}`, id, name, args)
}

func TestOpenAIResponsesTypedAndRecovery(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{SystemPrompt: "shortcuts", Tools: DesktopTools("openai", true), VoiceReply: true})
	p.must(p.SendFrame(p.ctx, []byte("old image")))
	p.must(p.SendFrame(p.ctx, []byte("image")))
	p.must(p.SendText(p.ctx, "open my inbox"))
	r := p.next()
	var body responseRequest
	p.must(json.Unmarshal([]byte(r.body), &body))
	if body.Model != "gpt-6.1-terra" || body.Instructions != "shortcuts" || body.Reasoning["effort"] != "low" || len(body.Tools) != len(DesktopTools("openai", true)) || body.Tools[0].Type != "function" || body.Tools[0].Strict || !strings.Contains(r.body, `"store":false`) || strings.Contains(r.body, "audio") || !strings.Contains(r.body, "reasoning.encrypted_content") || !strings.Contains(r.body, "open my inbox") || !strings.Contains(r.body, imageURL([]byte("image"))) || strings.Contains(r.body, imageURL([]byte("old image"))) {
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
	for _, want := range []string{"fresh bindings", "cipher", "open my inbox", `"call_id":"nav","output":"ok"`, "ERROR: wrong tab", imageURL([]byte("current")), `"effort":"low"`} {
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
	if !strings.Contains(r.body, "Open my calendar") || !strings.Contains(r.body, `"effort":"low"`) {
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
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "a", "", ""))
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
		{"added words", "Open Chrome and then my calendar", false, true},
		{"added words later", "Open Chrome and then my calendar", true, true},
		{"correction", "Open Firefox instead", false, false},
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
				// No need to wait for the final wording to start.
				if e := p.event(EventToolCall); e.Live != 1 || e.ID != "chrome" {
					t.Fatal(e)
				}
				p.event(EventTurnEnd)
			}
			p.final("a", tc.final)
			if !tc.held {
				r.respond <- proposal
			}
			if !tc.held {
				if tc.reuse {
					if e := p.event(EventToolCall); e.Live != 1 || e.ID != "chrome" {
						t.Fatal(e)
					}
				}
				if e := p.event(EventTurnEnd); e.Live != 1 {
					t.Fatal(e)
				}
			}
			if tc.reuse {
				p.must(p.SendToolResult(p.ctx, "chrome", "launch", "ok", true))
			}
			p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "a", "", ""))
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
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "a", "", ""))
	p.final("a", "My calendar")
	next := p.next()
	if !strings.Contains(next.body, "Final spoken request") || strings.Contains(next.body, "yield") {
		t.Fatal(next.body)
	}
	next.respond <- emptyResponse
	p.event(EventTurnEnd)
}

func TestSpeechContinuesWorkAndTypingReplacesIt(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.must(p.SendText(p.ctx, "first"))
	old := p.next()
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"more"}`)
	if e := p.event(EventSpeechStart); !e.Continues || e.Words != "first" {
		t.Fatal(e)
	}
	p.transcription(liveAck)
	respond := p.Session.(LiveResponder).RespondLive
	if err := respond(p.ctx, LiveRequest{ID: "more", Revision: 1, Text: "first and more"}); err != ErrLiveBusy {
		t.Fatal("new words displaced work in progress", err)
	}
	old.respond <- completedCall("old", "key", `{"combo":"Tab"}`)
	call := p.event(EventToolCall)
	p.event(EventTurnEnd)
	select {
	case <-call.Obsolete:
		t.Fatal("speech made an earlier action obsolete")
	default:
	}
	p.must(p.SendToolResult(p.ctx, "old", "key", "tabbed", true))
	p.must(respond(p.ctx, LiveRequest{ID: "more", Revision: 2, Text: "first and more"}))
	req := p.next()
	if !strings.Contains(req.body, "tabbed") || !strings.Contains(req.body, "first and more") {
		t.Fatal(req.body)
	}
	p.must(p.SendText(p.ctx, "replacement task"))
	select {
	case <-req.cancelled:
	case <-p.ctx.Done():
		t.Fatal("typed request did not replace the old one")
	}
	<-call.Obsolete
	next := p.next()
	if !strings.Contains(next.body, `interrupted before it finished] \"first and more\"`) || !strings.Contains(next.body, "replacement task") {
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
	if err := c.validate(t.Context(), DesktopTools("openai", true)); err == nil || !strings.Contains(err.Error(), "307") {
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

func TestOpenAIThinkingNeverIncreases(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{})
	p.must(p.SendText(p.ctx, "several steps"))
	for i := range 8 {
		r := p.next()
		if !strings.Contains(r.body, `"effort":"low"`) {
			t.Fatalf("round %d changed the thinking level", i)
		}
		id, result := fmt.Sprint(i), "ok"
		if i%2 == 1 {
			result = "ERROR: failed"
		}
		r.respond <- completedCall(id, "key", `{"combo":"Tab"}`)
		p.event(EventToolCall)
		p.event(EventTurnEnd)
		p.must(p.SendToolResult(p.ctx, id, "key", result, true))
		p.must(p.Session.(Continuer).Continue(p.ctx))
	}
	p.next().respond <- emptyResponse
	p.event(EventTurnEnd)
}

func TestOpenAIEmptyFinalSpeechRequiresNoAction(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.speechStart("noise")
	p.transcription(liveAck)
	p.send(`{"type":"input_audio_buffer.committed","item_id":"noise"}`)
	p.event(EventSpeechEnd)
	p.final("noise", "")
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "noise", "", ""))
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
	go func() { done <- p.Session.(*openAISession).client.validate(p.ctx, DesktopTools("openai", true)) }()
	r := p.next()
	if strings.Contains(r.body, "private") || strings.Contains(r.body, "input_image") ||
		!strings.Contains(r.body, `"tool_choice":"none"`) || !strings.Contains(r.body, `"name":"click_icon"`) {
		t.Fatal("setup must validate tools with synthetic text only")
	}
	r.respond <- emptyResponse
	p.must(<-done)
}

// The screen can change while the model decides. A wait has to compare with
// the image the model was given.
func TestCallsCarryTheImageTheyWereDecidedOn(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{Tools: DesktopTools("openai", true)})
	p.must(p.SendFrame(p.ctx, []byte("loading")))
	p.must(p.SendText(p.ctx, "open the report"))
	r := p.next()
	p.must(p.SendFrame(p.ctx, []byte("loaded")))
	r.respond <- completedCall("w", "wait", `{"mode":"settled","max_seconds":5}`)
	if e := p.event(EventToolCall); string(e.Frame) != "loading" {
		t.Fatalf("%q", e.Frame)
	}
	p.event(EventTurnEnd)
	p.must(p.SendToolResult(p.ctx, "w", "wait", "The screen settled after 0 s.", false))
	r = p.next()
	if !strings.Contains(r.body, imageURL([]byte("loaded"))) {
		t.Fatal(r.body)
	}
	r.respond <- completedCall("d", "done", `{}`)
	if e := p.event(EventToolCall); string(e.Frame) != "loaded" {
		t.Fatalf("%q", e.Frame)
	}
}
