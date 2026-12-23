package stream

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// speak sends a whole utterance without live captions.
func (p *openAIPeer) speak(id, text string) {
	p.t.Helper()
	p.speechStart(id)
	p.send(fmt.Sprintf(`{"type":"input_audio_buffer.committed","item_id":%q}`, id))
	p.event(EventSpeechEnd)
	p.final(id, text)
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, id, "", ""))
}

func TestMemoryKeepsInterruptedRequests(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.speak("a", "Find the email from Dana")
	p.next() // no answer before a typed request replaces it
	p.must(p.SendText(p.ctx, "Now reply to it"))
	b := p.next().body
	if !strings.Contains(b, `interrupted before it finished] \"Find the email from Dana\"`) || !strings.Contains(b, "Now reply to it") {
		t.Fatal(b)
	}
}

func (p *openAIPeer) resumes(id, before string) {
	p.t.Helper()
	p.send(fmt.Sprintf(`{"type":"input_audio_buffer.speech_started","item_id":%q}`, id))
	if e := p.event(EventSpeechStart); !e.Continues || e.ID != id || e.Words != before {
		p.t.Fatalf("speech did not continue the request: %+v", e)
	}
}

// The final words of the first half can arrive after the second half begins.
func TestPauseJoinsWordsTranscribedLate(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.speechStart("a")
	p.send(`{"type":"input_audio_buffer.committed","item_id":"a"}`)
	p.event(EventSpeechEnd)
	p.resumes("b", "")
	p.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"a","transcript":"Open GitHub"}`)
	if e := p.event(EventTranscript); e.ID != "a" || e.Words != "Open GitHub" {
		t.Fatal(e)
	}
	p.send(`{"type":"input_audio_buffer.committed","item_id":"b"}`)
	p.event(EventSpeechEnd)
	p.final("b", "and go to my pull requests")
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "b", "", ""))
	if b := p.next().body; !strings.Contains(b, "Open GitHub and go to my pull requests") {
		t.Fatal(b)
	}
}

// The user pauses while the model is still deciding. That decision must act,
// and the added words are decided right after its result.
func TestPauseNeverCancelsADecision(t *testing.T) {
	decisions := make(chan DecisionTiming, 8)
	heard := make(chan Heard, 8)
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true,
		OnDecision: func(m DecisionTiming) { decisions <- m }, OnHeard: func(h Heard) { heard <- h }})
	p.speak("a", "Open a new doc")
	first := p.next()
	p.resumes("b", "Open a new doc")
	p.send(`{"type":"input_audio_buffer.committed","item_id":"b"}`)
	p.event(EventSpeechEnd)
	p.final("b", "and write a story")
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "b", "", ""))
	select {
	case <-first.cancelled:
		t.Fatal("a pause cancelled the decision")
	default:
	}
	first.respond <- completedCall("doc", "open_url", `{"url":"docs.new","last":true}`)
	if e := p.event(EventToolCall); !e.Stale || e.Asked != "Open a new doc" {
		t.Fatal("the first step could end the longer request", e)
	}
	p.event(EventTurnEnd)
	p.must(p.SendToolResult(p.ctx, "doc", "open_url", "opened", true))
	p.must(p.Session.(Continuer).Continue(p.ctx))
	next := p.next()
	if !strings.Contains(next.body, "Open a new doc and write a story") || !strings.Contains(next.body, "opened") {
		t.Fatal(next.body)
	}
	next.respond <- completedCall("d", "done", `{}`)
	if e := p.event(EventToolCall); e.Stale {
		t.Fatal(e)
	}
	p.event(EventTurnEnd)
	p.must(p.SendToolResult(p.ctx, "d", "done", "ok", true))
	p.speechStart("c") // finished, so this is a new request
	if m := <-decisions; m.Outcome != "completed" || m.Words != "Open a new doc" || len(m.Calls) != 1 || m.Calls[0] != "open_url" {
		t.Fatal(m)
	}
	if a, b := <-heard, <-heard; a.Continues || !b.Continues || b.Text != "and write a story" {
		t.Fatal(a, b)
	}
}

// The executor stops without another decision at its step limit.
func TestSpeechDoesNotReviveAnAbandonedRequest(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.must(p.SendText(p.ctx, "click forever"))
	p.next().respond <- completedCall("k", "key", `{"combo":"Tab"}`)
	p.event(EventToolCall)
	p.event(EventTurnEnd)
	p.must(p.SendToolResult(p.ctx, "k", "key", "ERROR: stopped after 40 actions", true))
	s := p.Session.(*openAISession)
	s.mu.Lock()
	fresh := s.turn.continues()
	s.turn.worked = time.Now().Add(-time.Minute)
	s.mu.Unlock()
	if !fresh {
		t.Fatal("a request between two steps counted as abandoned")
	}
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"next"}`)
	if e := p.event(EventSpeechStart); e.Continues || e.ID != "next" {
		t.Fatal("speech revived an abandoned request", e)
	}
}

func TestCancelledDecisionReportsItsOwnWords(t *testing.T) {
	decisions := make(chan DecisionTiming, 8)
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true, OnDecision: func(m DecisionTiming) { decisions <- m }})
	p.speechStart("a")
	p.transcription(liveAck)
	p.must(p.Session.(LiveResponder).RespondLive(p.ctx, LiveRequest{ID: "a", Revision: 1, Text: "press F1"}))
	p.next()
	p.send(`{"type":"input_audio_buffer.committed","item_id":"a"}`)
	p.event(EventSpeechEnd)
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "a", "", ""))
	p.final("a", "Press F12")
	p.next()
	select {
	case m := <-decisions:
		if m.Outcome != "cancelled" || m.Reason != "wording changed" || m.Words != "press F1" {
			t.Fatal(m)
		}
	case <-p.ctx.Done():
		t.Fatal("cancelled decision left no trace")
	}
}

func TestCancelledDecisionIsReported(t *testing.T) {
	decisions := make(chan DecisionTiming, 8)
	p := newOpenAIPeer(t, SessionConfig{OnDecision: func(m DecisionTiming) { decisions <- m }})
	p.must(p.SendText(p.ctx, "first"))
	p.next()
	p.must(p.SendText(p.ctx, "second"))
	select {
	case m := <-decisions:
		if m.Outcome != "cancelled" || m.Reason != "typed request" || m.Words != "first" {
			t.Fatal(m)
		}
	case <-p.ctx.Done():
		t.Fatal("cancelled decision left no trace")
	}
}

func TestStillAsks(t *testing.T) {
	for _, c := range []struct {
		live, final string
		want        bool
	}{
		{"open google docs", "Open Google Docs. And write a story, actually make it long.", true},
		{"write about a dog", "Write about a dogs", true},
		{"write about a cat", "Write about a car", false},
		{"write about a wizard", "Write about a wizards", true},
		{"press F1", "Press F12", false},
		{"write a story about about five hundred words", "Write a story of about 500 words about a fox.", true},
		{"turn on the light", "Turn off the light", false},
		{"copy it to the desktop", "Copy it from the desktop", false},
		{"a story of about five hundred words about a keeper who finds a robot on", "A story of about 500 words about a keeper who finds a robot on the beach.", true},
		{"write one thousand two hundred and fifty words", "Write 1,250 words, please.", true},
		{"set it to twenty-five percent", "Set it to 25 percent", true},
		{"set it to twenty five percent", "Set it to 25 percent", true},
		{"open the last fifteen", "Open the last 15 emails.", true},
		{"open the last fifteen", "Open the last 50 emails.", false},
		{"write five hundred words", "Write 600 words", false},
		{"write five", "Write 500 words", false},
		{"press one two three", "Press 6", false},
		{"open Chrome", "Open Firefox instead", false},
		{"send it", "Don't send it", false},
		{"send it", "Send it. Never mind.", false},
	} {
		if got := StillAsks(c.live, c.final); got != c.want {
			t.Errorf("StillAsks(%q, %q) = %t", c.live, c.final, got)
		}
	}
}

func TestMemoryOutlivesTheConnection(t *testing.T) {
	m := NewMemory()
	p := newOpenAIPeer(t, SessionConfig{Memory: m})
	p.must(p.SendText(p.ctx, "open the budget"))
	p.next().respond <- completedCall("open", "open_url", `{"url":"example.test","last":true}`)
	p.event(EventToolCall)
	p.event(EventTurnEnd)
	p.must(p.SendToolResult(p.ctx, "open", "open_url", "opened", true))
	p.must(p.SendText(p.ctx, "sort the table"))
	p.next().respond <- completedCall("sort", "key", `{"combo":"F5"}`)
	p.event(EventToolCall)
	p.event(EventTurnEnd)
	p.Close()
	p.Close()

	p = newOpenAIPeer(t, SessionConfig{Memory: m})
	p.must(p.SendText(p.ctx, "undo that"))
	b := p.next().body
	for _, want := range []string{`, finished] \"open the budget\"`, `interrupted before it finished] \"sort the table\"`, "example.test", "undo that"} {
		if strings.Count(b, want) != 1 {
			t.Fatalf("expected %q once in %s", want, b)
		}
	}
	// The API rejects a call without an output.
	if strings.Count(b, `"type":"function_call"`) != 2 || strings.Count(b, `"type":"function_call_output"`) != 2 {
		t.Fatal(b)
	}
}

func TestMemoryIsBounded(t *testing.T) {
	m := NewMemory()
	m.add(pastRequest{at: time.Now().Add(-memoryAge - time.Second), text: "expired"})
	for i := range 40 {
		m.add(pastRequest{at: time.Now(), text: fmt.Sprint("request ", i)})
	}
	items, _ := m.items()
	if len(items) != memoryRequests || !strings.Contains(fmt.Sprint(items[0]), "request 16") {
		t.Fatal(len(items), items[0])
	}
	m.add(pastRequest{at: time.Now(), text: "large", items: []any{strings.Repeat("x", memoryBytes)}})
	if items, _ = m.items(); len(items) != 2 {
		t.Fatal("kept more than the size limit", len(items))
	}
	m = NewMemory()
	m.add(pastRequest{at: time.Now().Add(-memoryAge - time.Second), text: "expired"})
	if items, _ = m.items(); len(items) != 0 {
		t.Fatal("kept an expired request")
	}
}

func TestSameWords(t *testing.T) {
	for _, c := range []struct {
		live, final string
		want        bool
	}{
		{"scroll down", "Scroll down.", true},
		{"Click on compose", "Click on Compose.", true},
		{"switch to workspace two", "Switch to workspace 2.", true},
		{"scroll", "Scroll down.", false},
		{"open example.com", "Open example com", false},
		{"set it to 1.5", "Set it to 15.", false},
		{"press F1", "Press F12.", false},
		{"delete it", "Don't delete it.", false},
		{"", "", false},
	} {
		if got := SameWords(c.live, c.final); got != c.want {
			t.Errorf("SameWords(%q, %q) = %t", c.live, c.final, got)
		}
	}
}

func TestDecisionSurvivesPunctuationAndAddedWords(t *testing.T) {
	for _, call := range [][2]string{
		{"scroll", `{"dx":0,"dy":5}`}, {"type", `{"text":"hello"}`}, {"shell", `{"command":"ls"}`}, {"browser", `{"op":"eval","js":"1"}`},
	} {
		for _, first := range []string{"decision", "transcript"} {
			for _, final := range []string{"Do the thing.", "Do the thing. And then write a story about it."} {
				t.Run(call[0]+" "+first+" "+final, func(t *testing.T) {
					p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
					p.speechStart("a")
					p.transcription(liveAck)
					p.must(p.Session.(LiveResponder).RespondLive(p.ctx, LiveRequest{ID: "a", Revision: 1, Text: "do the thing"}))
					r := p.next()
					p.send(`{"type":"input_audio_buffer.committed","item_id":"a"}`)
					p.event(EventSpeechEnd)
					if first == "transcript" {
						p.final("a", final)
					}
					r.respond <- completedCall("c", call[0], call[1])
					p.event(EventToolCall)
					if e := p.event(EventTurnEnd); e.Decision.Dropped != "" {
						t.Fatal(e)
					}
				})
			}
		}
	}
}

func TestCompletedLiveActionSkipsTheFinalDecision(t *testing.T) {
	for _, tc := range []struct {
		final string
		skip  bool
	}{{"Scroll down.", true}, {"Scroll down and click Send.", false}} {
		p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
		p.speechStart("a")
		p.send(`{"type":"input_audio_buffer.committed","item_id":"a"}`)
		p.event(EventSpeechEnd)
		p.final("a", tc.final)
		p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "a", "", "scroll down"))
		if !tc.skip {
			p.next()
			continue
		}
		if e := p.event(EventTurnEnd); e.Live != 0 || e.Decision.Transport != "skipped" {
			t.Fatal(e)
		}
		if len(p.requests) != 0 {
			t.Fatal("asked the model about a finished request")
		}
	}
}

func TestCancelledDecisionSwitchesToTheSpareConnection(t *testing.T) {
	w, first := newResponseWire(t)
	defer w.close()
	second := &openAIPeer{t: t, ctx: first.ctx, conn: <-first.spares}
	<-w.spare.done

	turn, cancel := context.WithCancel(first.ctx)
	result := make(chan error, 1)
	go func() { _, err := w.respond(turn, decision{words: "old"}); result <- err }()
	first.readResponse("response.create")
	cancel()
	if err := <-result; err == nil {
		t.Fatal("cancelled decision succeeded")
	}
	ch := wireDecision(t, w, decision{words: "new"})
	second.readResponse("response.create") // already open, no handshake
	second.send(`{"type":"response.completed","response":{"id":"r","status":"completed","output":[]}}`)
	if res := <-ch; res.err != nil {
		t.Fatal(res.err)
	}
	<-first.spares // and another one replaces the spare
}

func TestSteeredDecisionMatchesTheFinalWords(t *testing.T) {
	p, wire := recoveryPeers(t)
	s := p.Session.(*openAISession)
	p.must(s.RespondLive(p.ctx, LiveRequest{ID: "voice", Revision: 1, Text: "scroll"}))
	wire.readResponse("response.create")
	wire.send(`{"type":"response.created","response":{"id":"r1"}}`)
	s.UpdateLive(p.ctx, LiveRequest{ID: "voice", Revision: 1, Text: "scroll down"})
	wire.readResponse("response.steer")
	wire.send(`{"type":"response.steer.accepted","steer":{"previous_response_id":"r1"}}`)
	wire.send(`{"type":"response.incomplete","response":{"id":"r1","incomplete_details":{"reason":"steered"}}}`)
	wire.send(`{"type":"response.created","response":{"id":"r2"}}`)
	for applied := ""; applied != "scroll down"; time.Sleep(time.Millisecond) {
		p.must(p.ctx.Err())
		s.mu.Lock()
		applied = s.turn.asked
		s.mu.Unlock()
	}
	p.send(`{"type":"input_audio_buffer.committed","item_id":"voice"}`)
	p.event(EventSpeechEnd)
	p.final("voice", "Scroll down.")
	call := completedCall("c", "scroll", `{"dx":0,"dy":5}`)
	wire.send(fmt.Sprintf(`{"type":"response.completed","response":{"id":"r2",%s}`, call[1:]))
	if e := p.event(EventToolCall); e.LiveText != "scroll down" {
		t.Fatal(e)
	}
}
