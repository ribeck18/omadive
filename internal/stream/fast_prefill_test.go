package stream

import (
	"strings"
	"testing"
	"time"
)

func fastPrefillRig(t *testing.T) (*laneRig, *openAISession, laneRequest) {
	t.Helper()
	r := newLaneRig(t)
	s := newFastTestSession(t, SessionConfig{SystemPrompt: "my prompt", LocalCommand: openSite})
	s.live = r.w
	s.client = r.s.client
	s.live.ready = closedChan()
	// The transcript of an earlier request is still missing.
	s.memory.add(pastRequest{at: time.Now(), id: "prev"})
	fastSpeakStart(t, s, "a")
	fastWaitEvent(t, s, EventSpeechStart)
	p := r.nextLook()
	if p.Generate == nil || *p.Generate || p.Stream == "" || p.Previous != "" || !strings.Contains(p.raw, "my prompt") || !strings.Contains(p.raw, "prompt_cache_breakpoint") || strings.Contains(p.raw, "tools") || strings.Contains(p.raw, "image") {
		t.Fatalf("bad prefill %s", p.raw)
	}
	return r, s, p
}

func sendPrefillCaption(t *testing.T, s *openAISession, rev uint64, words string) {
	t.Helper()
	s.heardLive("a", words)
	if err := s.RespondLive(s.ctx, LiveRequest{ID: "a", Revision: rev, Text: words}); err != nil {
		t.Fatal(err)
	}
}

func TestPrefillPreservesLocalCommands(t *testing.T) {
	for _, mode := range []string{"before", "during", "after", "fail-after"} {
		t.Run(mode, func(t *testing.T) {
			r, s, p := fastPrefillRig(t)
			doneWarm := func() { r.say(p.Stream, completedWith("warm")); s.workers.Wait() }
			if mode == "before" {
				doneWarm()
			}
			sendPrefillCaption(t, s, 1, "open my gmail")
			e := fastWaitEvent(t, s, EventToolCall)
			fastWaitEvent(t, s, EventTurnEnd)
			if mode == "during" {
				doneWarm()
			}
			result := "opened via local action"
			if mode == "fail-after" {
				result = "ERROR: failed local action"
			}
			if err := s.SendToolResult(s.ctx, e.ID, e.Name, result, false); err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(mode, "after") {
				doneWarm()
			}
			sendPrefillCaption(t, s, 2, "open my gmail then search for plans")
			d := r.nextLook()
			if !strings.Contains(d.raw, result) || !strings.Contains(d.raw, "open_url") || !strings.Contains(d.raw, "assistant") || !strings.Contains(d.raw, "gmail") {
				t.Fatalf("lost action or result, payload %s", d.raw)
			}
			if strings.Contains(result, "ERROR:") && d.Previous != "" {
				t.Fatalf("failed action resurrected warm link %s", d.raw)
			}
		})
	}
}

func TestPrefillRequiresCurrentContext(t *testing.T) {
	for _, mode := range []string{"ready", "prompt", "memory", "pause", "pause-resume", "expiry"} {
		t.Run(mode, func(t *testing.T) {
			r, s, p := fastPrefillRig(t)
			switch mode {
			case "prompt":
				r.must(s.UpdateContext(s.ctx, "updated prompt"))
			case "memory":
				s.memory.amend("prev", "updated-memory")
			case "expiry":
				s.memory.amend("prev", "past-memory")
				s.memory.mu.Lock()
				s.memory.entries[0].at = time.Now().Add(-31 * time.Minute)
				s.memory.mu.Unlock()
			case "pause":
				s.SetPaused(true)
			case "pause-resume":
				s.SetPaused(true)
				s.SetPaused(false)
			}
			r.say(p.Stream, completedWith("warm"))
			s.workers.Wait()
			s.SetPaused(false)
			sendPrefillCaption(t, s, 1, "click the third line")
			d := r.nextLook()
			if !strings.Contains(d.raw, "third line") || d.Stream == p.Stream {
				t.Fatalf("missing current request %s", d.raw)
			}
			if mode == "ready" {
				if d.Previous != "warm" || strings.Contains(d.raw, "my prompt") {
					t.Fatal(d.raw)
				}
			} else {
				if d.Previous != "" {
					t.Fatalf("stale warm parent %s", d.raw)
				}
				if mode == "prompt" && !strings.Contains(d.raw, "updated prompt") {
					t.Fatal(d.raw)
				}
				if mode == "memory" && !strings.Contains(d.raw, "updated-memory") {
					t.Fatal(d.raw)
				}
				if mode == "expiry" && strings.Contains(d.raw, "past-memory") {
					t.Fatal(d.raw)
				}
			}
		})
	}
}

func TestCloseBeforeResponseCompletion(t *testing.T) {
	for _, mode := range []string{"paused", "next-speech", "control"} {
		t.Run(mode, func(t *testing.T) {
			r := newLaneRig(t)
			s := newFastTestSession(t, SessionConfig{SystemPrompt: "my prompt"})
			s.live = r.w
			s.client = r.s.client
			s.live.ready = closedChan()
			r.must(s.SendText(s.ctx, "press tab"))
			a := r.nextLook()
			r.say(a.Stream, createdAs("winner"), inProgressAs("winner"), outputTextDelta("key Tab\ndone\n"))
			e := fastWaitEvent(t, s, EventToolCall)
			r.must(s.SendToolResult(s.ctx, e.ID, e.Name, "pressed tab", false))
			done := fastWaitEvent(t, s, EventToolCall)
			accepted, err := s.CloseRequest(s.ctx, done.ID, done.Name, "ok")
			if !accepted || err != nil {
				t.Fatal(accepted, err)
			}
			switch mode {
			case "paused":
				s.SetPaused(true)
				s.SetPaused(false)
				s.mu.Lock()
				defer s.mu.Unlock()
				if s.turn.round != nil || !s.turn.finished {
					t.Fatalf("restarted consumed request after pause: round=%v, finished=%v, settled=%q", s.turn.round != nil, s.turn.finished, s.turn.settled)
				}
			case "next-speech":
				fastSpeakStart(t, s, "b")
				ev := fastWaitEvent(t, s, EventSpeechStart)
				if ev.Continues {
					t.Fatalf("new speech continued already finished typed request: %+v", ev)
				}
			case "control":
				r.say(a.Stream, completedWith("winner", textMessageItem("key Tab\ndone\n")))
				fastWaitEvent(t, s, EventTurnEnd)
				fastSpeakStart(t, s, "b")
				if ev := fastWaitEvent(t, s, EventSpeechStart); ev.Continues {
					t.Fatalf("stale request: %+v", ev)
				}
			}
		})
	}
}

func TestLatePrefillAfterResumedSpeech(t *testing.T) {
	// The old speech timeout is also in the group drained below.
	shorten(t, &finalTranscriptWait, 250*time.Millisecond)
	for _, mode := range []string{"provisional", "final"} {
		t.Run(mode, func(t *testing.T) {
			r, s, p := fastPrefillRig(t)
			r.must(s.SendFrame(s.ctx, []byte("before")))
			s.heardLive("a", "press tab")
			fastSpeakCommit(t, s, "a")
			fastWaitEvent(t, s, EventSpeechEnd)
			if mode == "final" {
				fastSpeakFinal(t, s, "a", "press tab")
			}
			r.must(s.FinalizeSpeech(s.ctx, "a", "", ""))
			first := r.nextLook()
			command := "key Tab"
			if mode == "provisional" {
				command += "\ndone"
			}
			r.say(first.Stream, completedWith("winner", textMessageItem(command)))
			e := fastWaitEvent(t, s, EventToolCall)
			if e.Name != "key" {
				t.Fatalf("wrong event %s", e.Name)
			}
			r.must(s.SendToolResult(s.ctx, e.ID, e.Name, "tab was pressed", true))
			if mode == "provisional" {
				e = fastWaitEvent(t, s, EventToolCall)
				r.must(s.SendToolResult(s.ctx, e.ID, e.Name, "done", true))
			}
			fastWaitEvent(t, s, EventTurnEnd)
			fastSpeakStart(t, s, "b")
			ev := fastWaitEvent(t, s, EventSpeechStart)
			if !ev.Continues {
				t.Fatal("did not resume")
			}
			s.mu.Lock()
			link, rev, round := s.turn.link.id, s.turn.revision, s.turn.round != nil
			s.mu.Unlock()
			if link != "winner" || rev != 0 || round {
				t.Fatalf("unexpected initial state link %q rev %d round %t", link, rev, round)
			}
			r.say(p.Stream, completedWith("warm"))
			s.workers.Wait()
			s.heardLive("b", "and copy this")
			r.must(s.RespondLive(s.ctx, LiveRequest{ID: "b", Revision: 1, Text: "press tab and copy this"}))
			d := r.nextLook()
			if d.Previous == "warm" || !strings.Contains(d.raw, "tab was pressed") {
				t.Fatalf("overwrote model parent %q after resumed speech: %s", link, d.raw)
			}
		})
	}
}

func TestPrefillUsesCurrentMemoryAfterHandshake(t *testing.T) {
	r := newLaneRig(t)
	s := newFastTestSession(t, SessionConfig{SystemPrompt: "rules"})
	s.live, s.client = r.w, r.s.client
	ready := make(chan struct{})
	s.live.ready = ready
	s.memory.add(pastRequest{at: time.Now(), text: "old words"})
	fastSpeakStart(t, s, "a")
	fastWaitEvent(t, s, EventSpeechStart)
	s.memory.mu.Lock()
	s.memory.entries[0].at = time.Now().Add(-31 * time.Minute)
	s.memory.mu.Unlock()
	close(ready)
	p := r.nextLook()
	if strings.Contains(p.raw, "old words") {
		t.Fatalf("stale prefix: %s", p.raw)
	}
	r.say(p.Stream, completedWith("warm"))
	s.workers.Wait()
}

func TestPrefillSkippedWithHistory(t *testing.T) {
	r := newLaneRig(t)
	s := newFastTestSession(t, SessionConfig{SystemPrompt: "rules"})
	s.live, s.client = r.w, r.s.client
	s.live.ready = closedChan()
	s.memory.add(pastRequest{at: time.Now(), text: "past-memory"})
	fastSpeakStart(t, s, "a")
	fastWaitEvent(t, s, EventSpeechStart)
	s.workers.Wait()
	// The first thing sent is the look itself, complete and marked.
	sendPrefillCaption(t, s, 1, "click the third line")
	d := r.nextLook()
	if d.Generate != nil || d.Previous != "" || !strings.Contains(d.raw, "third line") {
		t.Fatalf("want a full look: %s", d.raw)
	}
	wantMarks(t, d.raw, "rules", "past-memory")
}

func TestUnusedPrefillServesNextSpeech(t *testing.T) {
	for _, mode := range []string{"same", "prompt"} {
		t.Run(mode, func(t *testing.T) {
			r, s, p := fastPrefillRig(t)
			r.say(p.Stream, completedWith("warm"))
			s.workers.Wait()
			s.mu.Lock()
			s.turn.finished = true // a noise, nothing was asked
			s.mu.Unlock()
			if mode == "prompt" {
				r.must(s.UpdateContext(s.ctx, "updated prompt"))
			}
			fastSpeakStart(t, s, "b")
			fastWaitEvent(t, s, EventSpeechStart)
			if mode == "prompt" {
				if p := r.nextLook(); p.Generate == nil || p.Previous != "" || !strings.Contains(p.raw, "updated prompt") {
					t.Fatalf("want a new prefill: %s", p.raw)
				}
				return
			}
			s.workers.Wait()
			s.heardLive("b", "click the third line")
			r.must(s.RespondLive(s.ctx, LiveRequest{ID: "b", Revision: 1, Text: "click the third line"}))
			if d := r.nextLook(); d.Generate != nil || d.Previous != "warm" || strings.Contains(d.raw, "my prompt") {
				t.Fatalf("want a look on the unused prefill: %s", d.raw)
			}
		})
	}
}
