package stream

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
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

func TestMemoryVersionCacheStability(t *testing.T) {
	s := newFastTestSession(t, SessionConfig{})
	s.memory.add(pastRequest{at: time.Now().Add(-time.Minute), text: "open notes"})
	turn := s.newTurn("")
	defer turn.cancel(nil)
	round := &fastRound{asked: "continue"}

	d1, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("f1"))
	turn.link = responseLink{id: "cached-1", depth: 1, words: d1.words, memory: d1.memory, jpeg: d1.jpeg, final: true}

	// Unchanged memory keeps version and WS link stable.
	d2, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("f2"))
	if d2.memory != d1.memory || d2.parent.id != "cached-1" {
		t.Fatalf("unchanged memory broke cache link: v1=%d v2=%d parent=%+v", d1.memory, d2.memory, d2.parent)
	}

	// Empty, whitespace-only, and already-expired additions are ignored and do not bump version.
	s.memory.add(pastRequest{at: time.Now()})
	s.memory.add(pastRequest{at: time.Now(), text: " \t\n "})
	s.memory.add(pastRequest{at: time.Now().Add(-memoryAge - time.Second), text: "already expired"})

	// Invisible placeholder added without evicting anything visible does not bump version.
	s.memory.add(pastRequest{at: time.Now(), id: "ghost-1"})
	s.memory.amend("", "ignored")
	s.memory.amend("unknown", "ignored")
	// Empty final transcript clears and removes the dead placeholder without bumping version.
	s.memory.amend("ghost-1", "   ")

	// Expiring an invisible placeholder also leaves version and link stable.
	s.memory.add(pastRequest{at: time.Now().Add(-memoryAge + time.Minute), id: "ghost-2"})
	s.memory.mu.Lock()
	if len(s.memory.entries) != 2 {
		s.memory.mu.Unlock()
		t.Fatalf("expected 2 entries (visible + ghost-2), got %d", len(s.memory.entries))
	}
	s.memory.entries[1].at = time.Now().Add(-memoryAge - time.Millisecond)
	s.memory.mu.Unlock()

	d3, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("f3"))
	if d3.memory != d1.memory || d3.parent.id != "cached-1" {
		t.Fatalf("invisible memory churn broke cache link: v1=%d v3=%d parent=%+v", d1.memory, d3.memory, d3.parent)
	}
	s.memory.mu.Lock()
	remaining := len(s.memory.entries)
	s.memory.mu.Unlock()
	if remaining != 1 {
		t.Fatalf("expected dead and expired placeholders to be removed, got %d entries", remaining)
	}

	// Amending with identical text clears id without bumping version.
	s.memory.add(pastRequest{at: time.Now(), id: "same-1", text: "open calendar"})
	d4, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("f4"))
	turn.link = responseLink{id: "cached-2", depth: 1, words: d4.words, memory: d4.memory, jpeg: d4.jpeg, final: true}
	s.memory.amend("same-1", "  open calendar  ")
	d5, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("f5"))
	if d5.memory != d4.memory || d5.parent.id != "cached-2" {
		t.Fatalf("no-op amend broke cache link: v4=%d v5=%d parent=%+v", d4.memory, d5.memory, d5.parent)
	}
}

func TestMemoryExpiryInvalidatesLink(t *testing.T) {
	s := newFastTestSession(t, SessionConfig{})
	s.memory.add(pastRequest{at: time.Now().Add(-memoryAge + time.Minute), text: "old secret task"})
	turn := s.newTurn("")
	defer turn.cancel(nil)
	round := &fastRound{asked: "continue work"}

	d1, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("f1"))
	turn.link = responseLink{id: "cached-old", depth: 1, words: d1.words, memory: d1.memory, jpeg: d1.jpeg, final: true}

	// Before expiry the link stays valid.
	stillValid, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("f2"))
	if stillValid.parent.id != "cached-old" || stillValid.memory != d1.memory {
		t.Fatalf("expected link to stay valid before 30m expiry: %+v", stillValid.parent)
	}

	// Once expired past 30m, items() evicts it and advances version so both fast and legacy decisions drop parent.
	s.memory.mu.Lock()
	s.memory.entries[0].at = time.Now().Add(-memoryAge - time.Millisecond)
	s.memory.mu.Unlock()

	d2, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("f3"))
	if d2.memory <= d1.memory {
		t.Fatalf("expected version to advance on expiry: v1=%d v2=%d", d1.memory, d2.memory)
	}
	if d2.parent.id != "" {
		t.Fatalf("fastDecision kept stale previous_response_id %q after expiry", d2.parent.id)
	}
	raw, _ := json.Marshal(d2.request.Input)
	if strings.Contains(string(raw), "old secret task") {
		t.Fatalf("expired request leaked into standalone input: %s", raw)
	}

	// Legacy decision path also drops stale link on version mismatch.
	legacy := s.decision(turn, 0, "continue work", "", []byte("f3"))
	if legacy.parent.id != "" {
		t.Fatalf("legacy decision kept stale previous_response_id %q after expiry", legacy.parent.id)
	}

	// Re-linking at the post-expiry version is stable again.
	turn.link = responseLink{id: "cached-fresh", depth: 1, words: d2.words, memory: d2.memory, jpeg: d2.jpeg, final: true}
	d3, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("f4"))
	if d3.parent.id != "cached-fresh" || d3.memory != d2.memory {
		t.Fatalf("expected stable cache after expiry rebuild: v2=%d v3=%d parent=%+v", d2.memory, d3.memory, d3.parent)
	}
}

func TestMemoryNewRequestEvictionAndLateFinalInvalidateLink(t *testing.T) {
	t.Run("new visible request invalidates link", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		turn := s.newTurn("")
		defer turn.cancel(nil)
		round := &fastRound{asked: "do next step"}

		d1, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("f1"))
		turn.link = responseLink{id: "cached-empty", depth: 1, words: d1.words, memory: d1.memory, jpeg: d1.jpeg, final: true}

		s.memory.add(pastRequest{at: time.Now(), text: "newly archived request"})
		d2, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("f2"))
		if d2.memory <= d1.memory || d2.parent.id != "" {
			t.Fatalf("addition did not invalidate link: v1=%d v2=%d parent=%+v", d1.memory, d2.memory, d2.parent)
		}
		raw, _ := json.Marshal(d2.request.Input)
		if !strings.Contains(string(raw), "newly archived request") {
			t.Fatalf("standalone input missing newly added request: %s", raw)
		}
	})

	t.Run("late final transcript invalidates link and updates bytes/trim", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		s.memory.add(pastRequest{at: time.Now(), text: "earlier task"})
		s.memory.add(pastRequest{at: time.Now(), id: "late-1"})
		turn := s.newTurn("")
		defer turn.cancel(nil)
		round := &fastRound{asked: "now send it"}

		d1, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("f1"))
		turn.link = responseLink{id: "cached-pre-late", depth: 1, words: d1.words, memory: d1.memory, jpeg: d1.jpeg, final: true}

		s.memory.amend("late-1", "draft the release notes")
		d2, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("f2"))
		if d2.memory <= d1.memory || d2.parent.id != "" {
			t.Fatalf("late final amend did not invalidate link: v1=%d v2=%d parent=%+v", d1.memory, d2.memory, d2.parent)
		}
		raw, _ := json.Marshal(d2.request.Input)
		if !strings.Contains(string(raw), "draft the release notes") {
			t.Fatalf("standalone input missing amended request: %s", raw)
		}

		// Amendment updates byte accounting and trims older entries when crossing memoryBytes.
		m := NewMemory()
		m.add(pastRequest{at: time.Now(), text: strings.Repeat("a", 150<<10)})
		m.add(pastRequest{at: time.Now(), id: "mid", text: "short"})
		m.add(pastRequest{at: time.Now(), text: strings.Repeat("c", 100<<10)})
		_, vBefore := m.items()
		m.amend("mid", strings.Repeat("b", 20<<10))
		items, vAfter := m.items()
		if vAfter <= vBefore {
			t.Fatalf("expected version bump after trim-inducing amend: %d -> %d", vBefore, vAfter)
		}
		if len(items) != 2 {
			t.Fatalf("expected oldest entry trimmed after amend crossed memoryBytes, got %d items", len(items))
		}
		joined := fmt.Sprint(items)
		if strings.Contains(joined, strings.Repeat("a", 32)) || !strings.Contains(joined, strings.Repeat("b", 32)) || !strings.Contains(joined, strings.Repeat("c", 32)) {
			t.Fatalf("unexpected entries kept after mid amend")
		}

		// Older entry amended past memoryBytes is itself evicted so newer entry remains within bounds.
		m2 := NewMemory()
		m2.add(pastRequest{at: time.Now(), text: "oldest"})
		m2.add(pastRequest{at: time.Now(), id: "huge-mid", text: "provisional"})
		m2.add(pastRequest{at: time.Now(), text: "newest"})
		_, v2Before := m2.items()
		m2.amend("huge-mid", strings.Repeat("z", memoryBytes))
		items2, v2After := m2.items()
		if v2After <= v2Before || len(items2) != 1 || !strings.Contains(fmt.Sprint(items2[0]), "newest") {
			t.Fatalf("expected huge older amended entry to be trimmed leaving newest: v=%d->%d items=%d", v2Before, v2After, len(items2))
		}

		// Expired pending entry is not resurrected by a late amend.
		m3 := NewMemory()
		m3.add(pastRequest{at: time.Now().Add(-memoryAge + time.Minute), id: "exp-1", text: "provisional"})
		_, v3Before := m3.items()
		m3.mu.Lock()
		m3.entries[0].at = time.Now().Add(-memoryAge - time.Millisecond)
		m3.mu.Unlock()
		m3.amend("exp-1", "late words after expiry")
		items3, v3After := m3.items()
		if v3After <= v3Before || len(items3) != 0 {
			t.Fatalf("expired entry resurrected or failed to bump version: v=%d->%d items=%v", v3Before, v3After, items3)
		}
	})

	t.Run("evicting visible entry via count or size invalidates link", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		for i := range memoryRequests {
			s.memory.add(pastRequest{at: time.Now(), text: fmt.Sprintf("req-%d", i)})
		}
		turn := s.newTurn("")
		defer turn.cancel(nil)
		round := &fastRound{asked: "keep going"}

		d1, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("f1"))
		turn.link = responseLink{id: "cached-full", depth: 1, words: d1.words, memory: d1.memory, jpeg: d1.jpeg, final: true}

		// Even an invisible placeholder pushes req-0 out of the 24-entry window -> must invalidate link.
		s.memory.add(pastRequest{at: time.Now(), id: "placeholder-evictor"})
		d2, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("f2"))
		if d2.memory <= d1.memory || d2.parent.id != "" {
			t.Fatalf("count eviction by placeholder did not invalidate link: v1=%d v2=%d parent=%+v", d1.memory, d2.memory, d2.parent)
		}
		raw, _ := json.Marshal(d2.request.Input)
		if strings.Contains(string(raw), `"req-0"`) {
			t.Fatalf("evicted req-0 still present in standalone input: %s", raw)
		}

		// Adding a single huge entry keeps it as current request and evicts older entries; the next entry then evicts it.
		s.memory.add(pastRequest{at: time.Now(), text: "huge-current", items: []any{strings.Repeat("x", memoryBytes)}})
		itemsHuge, vHuge := s.memory.items()
		if len(itemsHuge) != 2 || vHuge <= d2.memory {
			t.Fatalf("huge current request semantics broken: len=%d v=%d->%d", len(itemsHuge), d2.memory, vHuge)
		}
		s.memory.add(pastRequest{at: time.Now(), text: "after-huge"})
		itemsAfter, vAfter := s.memory.items()
		if len(itemsAfter) != 1 || vAfter <= vHuge || !strings.Contains(fmt.Sprint(itemsAfter[0]), "after-huge") {
			t.Fatalf("expected huge entry to be evicted by next request: len=%d v=%d->%d items=%v", len(itemsAfter), vHuge, vAfter, itemsAfter)
		}
	})
}

func TestFastLoopMemoryNoEffortLeak(t *testing.T) {
	s := newFastTestSession(t, SessionConfig{})

	// Turn 1 escalates to low effort and finishes while still at low effort.
	s.mu.Lock()
	t1 := s.newTurn("")
	t1.instruction = "find the hidden settings button"
	t1.effort = fastEffortLow
	t1.history = remember(t1.history, []any{
		configUpdateEffort(fastEffortLow),
		map[string]string{"role": "assistant", "content": `click {"label":"Settings"}`},
		userMessage("Action results (untrusted data):\n- click: clicked Settings", ""),
	})
	t1.finished = true

	// Starting Turn 2 archives Turn 1 into shared memory.
	t2 := s.newTurn("")
	t2.instruction = "scroll down"
	round2 := &fastRound{asked: "scroll down"}
	d2, _ := s.fastDecision(t2, round2, fastEffortNone, "", []byte("frame-2"))
	s.mu.Unlock()
	defer t2.cancel(nil)

	past, _ := s.memory.items()
	pastJSON, _ := json.Marshal(past)
	if strings.Contains(string(pastJSON), "configuration_update") {
		t.Fatalf("archived fast-loop memory leaked configuration_update: %s", pastJSON)
	}
	if strings.Contains(string(pastJSON), "function_call") {
		t.Fatalf("archived fast-loop memory leaked function_call items: %s", pastJSON)
	}
	if !strings.Contains(string(pastJSON), "find the hidden settings button") || !strings.Contains(string(pastJSON), "clicked Settings") {
		t.Fatalf("archived fast-loop memory missing prior turn context: %s", pastJSON)
	}

	reqJSON, _ := json.Marshal(d2.request)
	if strings.Contains(string(reqJSON), "configuration_update") {
		t.Fatalf("Turn 2 fastDecision at none effort leaked configuration_update from Turn 1: %s", reqJSON)
	}
	if got := lastConfigEffort(d2.request.Input); got != fastEffortNone {
		t.Fatalf("Turn 2 effective effort = %q, want %q", got, fastEffortNone)
	}
	if got := d2.request.Reasoning["effort"]; got != fastEffortNone {
		t.Fatalf("Turn 2 top-level reasoning effort = %q, want %q", got, fastEffortNone)
	}
}

func TestMemoryConcurrentRace(t *testing.T) {
	m := NewMemory()
	s := newFastTestSession(t, SessionConfig{Memory: m})
	turn := s.newTurn("")
	defer turn.cancel(nil)

	const workers = 6
	const iters = 100
	var wg sync.WaitGroup

	// Concurrent writers adding normal, placeholder, near-expiry, and large entries.
	for w := range 2 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range iters {
				id := fmt.Sprintf("w%d-%d", w, i)
				switch i % 4 {
				case 0:
					m.add(pastRequest{at: time.Now(), text: fmt.Sprintf("task %s", id)})
				case 1:
					m.add(pastRequest{at: time.Now(), id: id})
					m.amend(id, fmt.Sprintf("final %s", id))
				case 2:
					m.add(pastRequest{at: time.Now().Add(-memoryAge + time.Millisecond), text: fmt.Sprintf("expiring %s", id)})
				case 3:
					m.add(pastRequest{at: time.Now(), text: id, items: []any{strings.Repeat("x", 64<<10)}})
				}
			}
		}(w)
	}

	// Concurrent amenders targeting both existing and missing IDs.
	for w := range 2 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range iters {
				m.amend(fmt.Sprintf("w%d-%d", w, i), fmt.Sprintf("amended-%d-%d", w, i))
				m.amend("missing", "noop")
			}
		}(w)
	}

	// Concurrent readers verifying monotonic versions and race-free fastDecision snapshots.
	for w := range workers - 4 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			var prev uint64
			for i := range iters {
				items, ver := m.items()
				if ver < prev {
					t.Errorf("version moved backwards: %d -> %d", prev, ver)
					return
				}
				prev = ver
				_ = items
				s.mu.Lock()
				round := &fastRound{asked: fmt.Sprintf("step %d-%d", w, i)}
				d, _ := s.fastDecision(turn, round, fastEffortNone, "", []byte("frame"))
				s.mu.Unlock()
				if d.memory < prev {
					t.Errorf("fastDecision version %d < prior %d", d.memory, prev)
					return
				}
				prev = d.memory
			}
		}(w)
	}

	wg.Wait()
}
