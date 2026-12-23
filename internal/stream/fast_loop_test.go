package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func testFastParser(line string) (Event, error) {
	line = strings.TrimSpace(line)
	if line == "" {
		return Event{}, nil
	}
	switch {
	case line == "wait":
		return Event{Kind: EventToolCall, Name: "yield", Args: json.RawMessage(`{}`)}, nil
	case line == "escalate":
		return Event{Kind: EventToolCall, Name: "escalate", Args: json.RawMessage(`{}`)}, nil
	case line == "done":
		return Event{Kind: EventToolCall, Name: "done", Args: json.RawMessage(`{}`)}, nil
	case strings.HasPrefix(line, "done "):
		b, _ := json.Marshal(map[string]string{"say": strings.TrimPrefix(line, "done ")})
		return Event{Kind: EventToolCall, Name: "done", Args: b}, nil
	case strings.HasPrefix(line, "key "):
		b, _ := json.Marshal(map[string]string{"combo": strings.TrimPrefix(line, "key ")})
		return Event{Kind: EventToolCall, Name: "key", Args: b}, nil
	case strings.HasPrefix(line, "type "):
		b, _ := json.Marshal(map[string]string{"text": strings.TrimPrefix(line, "type ")})
		return Event{Kind: EventToolCall, Name: "type", Args: b}, nil
	case strings.HasPrefix(line, "click "):
		b, _ := json.Marshal(map[string]string{"label": strings.TrimPrefix(line, "click ")})
		return Event{Kind: EventToolCall, Name: "click", Args: b}, nil
	case strings.HasPrefix(line, "launch "):
		b, _ := json.Marshal(map[string]string{"app": strings.TrimPrefix(line, "launch ")})
		return Event{Kind: EventToolCall, Name: "launch", Args: b}, nil
	default:
		return Event{}, fmt.Errorf("unknown test command %q", line)
	}
}

func newFastTestSession(t *testing.T, cfg SessionConfig) *openAISession {
	t.Helper()
	if cfg.APIKey == "" {
		cfg.APIKey = "test-key"
	}
	if cfg.ParseCommand == nil {
		cfg.ParseCommand = testFastParser
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	s := &openAISession{
		ctx:          ctx,
		cancel:       cancel,
		events:       make(chan Event, 64),
		client:       newResponsesClient("http://127.0.0.1:1/v1/responses", cfg),
		prompt:       cfg.SystemPrompt,
		tools:        cfg.Tools,
		memory:       cfg.Memory,
		parseCommand: cfg.ParseCommand,
		localCommand: cfg.LocalCommand,
		onDecision:   cfg.OnDecision,
		onHeard:      cfg.OnHeard,
	}
	s.fastMode.Store(cfg.OpenAIFastMode)
	if s.memory == nil {
		s.memory = NewMemory()
	}
	t.Cleanup(func() {
		s.Close()
		s.workers.Wait()
	})
	return s
}

func fastWaitEvent(t *testing.T, s *openAISession, want EventKind) Event {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case e, ok := <-s.Events():
			if !ok {
				t.Fatalf("event stream closed waiting for kind %d", want)
			}
			if e.Kind == want {
				return e
			}
		case <-deadline:
			t.Fatalf("timed out waiting for event kind %d", want)
		}
	}
}

func fastAssertNoEvent(t *testing.T, s *openAISession, wait time.Duration) {
	t.Helper()
	select {
	case e := <-s.Events():
		t.Fatalf("unexpected event %+v", e)
	case <-time.After(wait):
	}
}

func fastSpeakStart(t *testing.T, s *openAISession, id string) {
	t.Helper()
	s.audioMu.Lock()
	s.speech.standby = &openAILiveTurn{ctx: s.ctx, cancel: func() {}, pcm: make(chan []byte, 8)}
	s.audioMu.Unlock()
	if err := s.handle([]byte(fmt.Sprintf(`{"type":"input_audio_buffer.speech_started","item_id":%q}`, id))); err != nil {
		t.Fatal(err)
	}
}

func fastSpeakCommit(t *testing.T, s *openAISession, id string) {
	t.Helper()
	if err := s.handle([]byte(fmt.Sprintf(`{"type":"input_audio_buffer.committed","item_id":%q}`, id))); err != nil {
		t.Fatal(err)
	}
}

func fastSpeakFinal(t *testing.T, s *openAISession, id, text string) {
	t.Helper()
	if err := s.handle([]byte(fmt.Sprintf(`{"type":"conversation.item.input_audio_transcription.completed","item_id":%q,"transcript":%q}`, id, text))); err != nil {
		t.Fatal(err)
	}
}

func TestFastLoopRacingWinnerCancelsSiblingsAndIsolatesLosers(t *testing.T) {
	shorten(t, &fastLookInterval, 20*time.Millisecond)
	decisions := make(chan DecisionTiming, 16)
	s := newFastTestSession(t, SessionConfig{
		SystemPrompt: "fast prompt",
		OnDecision:   func(m DecisionTiming) { decisions <- m },
	})
	if !s.FastLoop() {
		t.Fatal("expected FastLoop() == true when ParseCommand is set")
	}

	type look struct {
		ctx context.Context
		d   decision
	}
	started := make(chan look, 12)
	var inflight, maxInflight atomic.Int32
	yieldThird := make(chan struct{})
	winSecond := make(chan struct{})
	loserTried := make(chan struct{})

	s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		if p := commandParserOf(d.sink); p == nil {
			t.Error("fast sink missing commandParser()")
		}
		cur := inflight.Add(1)
		for {
			prev := maxInflight.Load()
			if cur <= prev || maxInflight.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inflight.Add(-1)
		started <- look{ctx: ctx, d: d}

		switch string(d.jpeg) {
		case "frame-2":
			<-winSecond
			call := Event{Kind: EventToolCall, ID: "win-2", Name: "click", Args: json.RawMessage(`{"label":"Submit"}`)}
			d.sink.call(call)
			return responseOutput{
				calls:  []Event{call},
				begun:  []Event{call},
				link:   responseLink{id: "ws-win-2", depth: 1, words: d.words, jpeg: d.jpeg, final: true},
				timing: DecisionTiming{Transport: "http-fallback"},
			}, nil
		case "frame-3":
			select {
			case <-yieldThird:
				return responseOutput{calls: []Event{{Kind: EventToolCall, Name: "yield"}}}, nil
			case <-ctx.Done():
				return responseOutput{}, ctx.Err()
			}
		case "frame-1":
			<-ctx.Done()
			// Loser attempts to mutate/emit after cancellation; must be ignored.
			d.sink.call(Event{Kind: EventToolCall, ID: "loser-1", Name: "key", Args: json.RawMessage(`{"combo":"Escape"}`)})
			if ts := d.sink.typing("loser-type"); ts != nil {
				t.Error("loser typing() should have been declined")
			}
			close(loserTried)
			return responseOutput{
				calls: []Event{{Kind: EventToolCall, ID: "loser-1", Name: "key"}},
				link:  responseLink{id: "ws-loser-1"},
			}, ctx.Err()
		default:
			<-ctx.Done()
			return responseOutput{}, ctx.Err()
		}
	}

	if err := s.SendFrame(s.ctx, []byte("frame-1")); err != nil {
		t.Fatal(err)
	}
	if err := s.SendText(s.ctx, "click Submit"); err != nil {
		t.Fatal(err)
	}
	l1 := <-started
	if string(l1.d.jpeg) != "frame-1" {
		t.Fatalf("look 1 frame = %q, want frame-1", l1.d.jpeg)
	}

	// Fill the full concurrency bound (fastMaxConcurrency == 5) on distinct frames.
	looksByFrame := map[string]look{"frame-1": l1}
	for i := 2; i <= fastMaxConcurrency; i++ {
		time.Sleep(25 * time.Millisecond)
		name := fmt.Sprintf("frame-%d", i)
		_ = s.SendFrame(s.ctx, []byte(name))
		l := <-started
		if string(l.d.jpeg) != name {
			t.Fatalf("look %d frame = %q, want %s", i, l.d.jpeg, name)
		}
		looksByFrame[name] = l
	}

	// 6th distinct frame must NOT launch while all 5 slots are full; send a 7th
	// newer frame while still full so freeing one slot consumes the newest frame.
	time.Sleep(25 * time.Millisecond)
	_ = s.SendFrame(s.ctx, []byte("frame-6"))
	select {
	case extra := <-started:
		t.Fatalf("exceeded bounded concurrency %d: launched %q", fastMaxConcurrency, extra.d.jpeg)
	case <-time.After(40 * time.Millisecond):
	}
	_ = s.SendFrame(s.ctx, []byte("frame-7"))
	select {
	case extra := <-started:
		t.Fatalf("exceeded bounded concurrency %d on frame-7: launched %q", fastMaxConcurrency, extra.d.jpeg)
	case <-time.After(30 * time.Millisecond):
	}
	if got := maxInflight.Load(); got != fastMaxConcurrency {
		t.Fatalf("max concurrent looks = %d, want %d", got, fastMaxConcurrency)
	}

	// Free one slot (frame-3 yields) -> newest frame (frame-7) must be consumed!
	close(yieldThird)
	var l7 look
	select {
	case l7 = <-started:
	case <-time.After(time.Second):
		t.Fatal("freed slot did not launch look for newest waiting frame")
	}
	if string(l7.d.jpeg) != "frame-7" {
		t.Fatalf("freed slot consumed %q, want newest frame-7", l7.d.jpeg)
	}
	looksByFrame["frame-7"] = l7
	if got := maxInflight.Load(); got > fastMaxConcurrency {
		t.Fatalf("max concurrent looks exceeded bound: %d > %d", got, fastMaxConcurrency)
	}

	// Let candidate 2 win!
	close(winSecond)
	ev := fastWaitEvent(t, s, EventToolCall)
	if ev.ID != "win-2" || string(ev.Frame) != "frame-2" || ev.Asked != "click Submit" || ev.Live != 0 || ev.Invalidated == nil {
		t.Fatalf("unexpected winning call event: %+v", ev)
	}
	fastWaitEvent(t, s, EventTurnEnd)

	// All active siblings (1, 4, 5, 7) must be cancelled immediately.
	for _, name := range []string{"frame-1", "frame-4", "frame-5", "frame-7"} {
		select {
		case <-looksByFrame[name].ctx.Done():
		case <-time.After(time.Second):
			t.Fatalf("sibling %s was not cancelled", name)
		}
	}
	<-loserTried
	fastAssertNoEvent(t, s, 40*time.Millisecond)

	// Verify loser did not mutate turn state or link.
	s.mu.Lock()
	if string(s.turn.saw) != "frame-2" || s.turn.link.id != "ws-win-2" {
		t.Fatalf("loser mutated turn state: saw=%q link=%q", s.turn.saw, s.turn.link.id)
	}
	s.mu.Unlock()

	// All 6 looks (1 winner + 1 yield + 4 cancelled siblings) must emit OnDecision.
	outcomes := map[string]int{}
	for range 6 {
		select {
		case m := <-decisions:
			outcomes[m.Outcome]++
		case <-time.After(time.Second):
			t.Fatal("missing OnDecision diagnostic")
		}
	}
	if outcomes["completed"] != 2 || outcomes["cancelled"] != 4 {
		t.Fatalf("unexpected OnDecision outcomes: %+v", outcomes)
	}
}

func TestFastLoopStaticYieldNoPaidSpinAndNoAbandonAt5s(t *testing.T) {
	shorten(t, &fastLookInterval, 15*time.Millisecond)
	decisions := make(chan DecisionTiming, 8)
	s := newFastTestSession(t, SessionConfig{
		OnDecision: func(m DecisionTiming) { decisions <- m },
	})

	calls := make(chan []byte, 8)
	s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		calls <- d.jpeg
		if string(d.jpeg) == "static" {
			return responseOutput{
				calls:  []Event{{Kind: EventToolCall, Name: "yield"}},
				timing: DecisionTiming{Transport: "http"},
			}, nil
		}
		done := Event{Kind: EventToolCall, ID: "d1", Name: "done", Args: json.RawMessage(`{}`)}
		d.sink.call(done)
		return responseOutput{calls: []Event{done}, begun: []Event{done}, timing: DecisionTiming{Transport: "http"}}, nil
	}

	_ = s.SendFrame(s.ctx, []byte("static"))
	_ = s.SendText(s.ctx, "wait for page")
	if got := string(<-calls); got != "static" {
		t.Fatalf("got %q", got)
	}
	m := <-decisions
	if m.Outcome != "completed" || m.Dropped != "yield" {
		t.Fatalf("expected yield diagnostic, got %+v", m)
	}
	// Yield must not emit any EventToolCall or finish final turn.
	fastAssertNoEvent(t, s, 40*time.Millisecond)

	// Repeated identical frames must NOT cause paid spin on static screen.
	for range 3 {
		_ = s.SendFrame(s.ctx, []byte("static"))
		time.Sleep(25 * time.Millisecond)
	}
	select {
	case extra := <-calls:
		t.Fatalf("paid spin on static screen: %q", extra)
	default:
	}

	// Watching task must NOT be abandoned after 5s.
	s.mu.Lock()
	s.turn.worked = time.Now().Add(-time.Minute)
	cont := s.turnContinues(s.turn)
	finished := s.turn.finished
	s.mu.Unlock()
	if !cont || finished {
		t.Fatalf("watching task abandoned or finished prematurely: cont=%t finished=%t", cont, finished)
	}

	// Distinct screen wakes up immediately and completes.
	_ = s.SendFrame(s.ctx, []byte("loaded"))
	if got := string(<-calls); got != "loaded" {
		t.Fatalf("expected loaded frame, got %q", got)
	}
	ev := fastWaitEvent(t, s, EventToolCall)
	if ev.Name != "done" {
		t.Fatalf("expected done, got %+v", ev)
	}
}

func TestFastLoopEarlyACKAndCancelRemainderOnFailure(t *testing.T) {
	t.Run("early ACK before response ends advances only after response ends", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		releaseFirst := make(chan struct{})
		looks := make(chan decision, 4)
		var n atomic.Int32

		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			looks <- d
			if n.Add(1) == 1 {
				call := Event{Kind: EventToolCall, ID: "sh1", Name: "shell", Args: json.RawMessage(`{"command":"pwd"}`)}
				d.sink.call(call)
				<-releaseFirst
				return responseOutput{calls: []Event{call}, begun: []Event{call}, timing: DecisionTiming{Transport: "http"}}, nil
			}
			done := Event{Kind: EventToolCall, ID: "d2", Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(done)
			return responseOutput{calls: []Event{done}, begun: []Event{done}, timing: DecisionTiming{Transport: "http"}}, nil
		}

		_ = s.SendText(s.ctx, "check directory")
		<-looks
		ev := fastWaitEvent(t, s, EventToolCall)
		// Executor acks immediately BEFORE model response finishes; Continue is a no-op.
		if err := s.SendToolResult(s.ctx, ev.ID, ev.Name, "/home/user", true); err != nil {
			t.Fatal(err)
		}
		if err := s.Continue(s.ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case d := <-looks:
			t.Fatalf("advanced before response ended: %+v", d)
		case <-time.After(40 * time.Millisecond):
		}

		// Now response finishes -> must emit EventTurnEnd and advance automatically.
		close(releaseFirst)
		fastWaitEvent(t, s, EventTurnEnd)
		select {
		case d := <-looks:
			if !strings.Contains(fmt.Sprint(d.request.Input), "/home/user") {
				t.Fatalf("next look missing early-ACK result: %v", d.request.Input)
			}
		case <-time.After(time.Second):
			t.Fatal("did not advance after response ended")
		}
	})

	t.Run("failed step cancels stream remainder and waits for dropped lines", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		streamCancelled := make(chan error, 1)
		looks := make(chan decision, 4)
		var n atomic.Int32

		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			looks <- d
			if n.Add(1) == 1 {
				c1 := Event{Kind: EventToolCall, ID: "c1", Name: "click", Args: json.RawMessage(`{"label":"Compose"}`)}
				d.sink.call(c1)
				ts := d.sink.typing("c2")
				ts.Append("hello")
				<-ctx.Done()
				streamCancelled <- context.Cause(ctx)
				return responseOutput{begun: []Event{c1, {Kind: EventToolCall, ID: "c2", Name: "type", Typing: ts}}}, ctx.Err()
			}
			done := Event{Kind: EventToolCall, ID: "d2", Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(done)
			return responseOutput{calls: []Event{done}, begun: []Event{done}}, nil
		}

		_ = s.SendFrame(s.ctx, []byte("f1"))
		_ = s.SendText(s.ctx, "compose hello")
		<-looks
		ev1 := fastWaitEvent(t, s, EventToolCall)
		ev2 := fastWaitEvent(t, s, EventToolCall)
		if ev1.ID != "c1" || ev2.ID != "c2" || ev2.Typing == nil {
			t.Fatalf("unexpected calls: %+v %+v", ev1, ev2)
		}

		// Step 1 fails while stream is still open!
		_ = s.SendToolResult(s.ctx, "c1", "click", "ERROR: label not found", true)
		select {
		case cause := <-streamCancelled:
			if !errors.Is(cause, errStepFailed) {
				t.Fatalf("expected errStepFailed, got %v", cause)
			}
		case <-time.After(time.Second):
			t.Fatal("failed step did not cancel stream remainder")
		}
		// Open type stream must finish with error so executor unblocks and acks c2.
		txt, end := nextText(t, ev2.Typing)
		if txt != "hello" || end != nil {
			t.Fatalf("got %q %+v", txt, end)
		}
		_, end = nextText(t, ev2.Typing)
		if end == nil || !errors.Is(end.Err, errStepFailed) {
			t.Fatalf("expected type stream ended with errStepFailed, got %+v", end)
		}
		fastWaitEvent(t, s, EventTurnEnd)

		// Must NOT advance until executor acknowledges dropped line c2.
		select {
		case d := <-looks:
			t.Fatalf("advanced before dropped line acked: %+v", d)
		case <-time.After(40 * time.Millisecond):
		}

		_ = s.SendToolResult(s.ctx, "c2", "type", "ERROR: skipped after earlier failure", true)
		select {
		case d := <-looks:
			raw, _ := json.Marshal(d.request)
			if !strings.Contains(string(raw), `"reasoning":{"effort":"none"}`) {
				t.Fatalf("top-level reasoning must stay none: %s", raw)
			}
			if !strings.Contains(string(raw), `"type":"configuration_update"`) || !strings.Contains(string(raw), `"effort":"low"`) {
				t.Fatalf("expected low effort configuration_update on failure recovery: %s", raw)
			}
		case <-time.After(time.Second):
			t.Fatal("did not advance after dropped line acked")
		}
	})
}

func TestFastLoopPrePressWaitAndOneLowRecoveryAndNonVisual(t *testing.T) {
	t.Run("no pre-press continuation on unchanged screen then one low recovery with elapsed ms", func(t *testing.T) {
		shorten(t, &fastRecoveryDelay, 60*time.Millisecond)
		shorten(t, &fastLookInterval, 20*time.Millisecond)
		decisions := make(chan DecisionTiming, 8)
		s := newFastTestSession(t, SessionConfig{
			SystemPrompt: "rules",
			OnDecision:   func(m DecisionTiming) { decisions <- m },
		})

		looks := make(chan decision, 8)
		var n atomic.Int32
		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			looks <- d
			if n.Add(1) == 1 {
				c1 := Event{Kind: EventToolCall, ID: "c1", Name: "click", Args: json.RawMessage(`{"label":"Settings"}`)}
				d.sink.call(c1)
				return responseOutput{
					calls: []Event{c1}, begun: []Event{c1},
					link: responseLink{id: "ws-1", depth: 1, words: d.words, jpeg: d.jpeg, final: true},
				}, nil
			}
			return responseOutput{calls: []Event{{Kind: EventToolCall, Name: "yield"}}}, nil
		}

		_ = s.SendFrame(s.ctx, []byte("pre-press"))
		_ = s.SendText(s.ctx, "open settings")
		<-looks
		ev := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)
		<-decisions

		// Action succeeds while screen is STILL "pre-press".
		_ = s.SendToolResult(s.ctx, ev.ID, ev.Name, "ok", true)
		// Must NOT immediately fire a pre-press continuation on unchanged image!
		select {
		case d := <-looks:
			t.Fatalf("redundant pre-press continuation fired immediately: %+v", d)
		case <-time.After(25 * time.Millisecond):
		}

		// After fastRecoveryDelay, ONE low recovery timed look fires with elapsed ms on BOTH full and linked delta!
		var rec decision
		select {
		case rec = <-looks:
		case <-time.After(time.Second):
			t.Fatal("missing one low recovery timed look")
		}
		fullJSON, _ := json.Marshal(rec.request)
		deltaJSON, _ := json.Marshal(rec.delta)
		if !strings.Contains(string(fullJSON), "Elapsed since last action:") || !strings.Contains(string(deltaJSON), "Elapsed since last action:") {
			t.Fatalf("missing elapsed ms on full or linked call:\nfull=%s\ndelta=%s", fullJSON, deltaJSON)
		}
		if !strings.Contains(string(fullJSON), `"type":"configuration_update"`) || !strings.Contains(string(deltaJSON), `"type":"configuration_update"`) {
			t.Fatalf("missing configuration_update(low) on full or linked recovery:\nfull=%s\ndelta=%s", fullJSON, deltaJSON)
		}
		if m := <-decisions; m.Effort != "low" {
			t.Fatalf("expected effective effort low in OnDecision, got %+v", m)
		}

		// Recovery look yielded: must NOT fire a second timed look on unchanged screen.
		select {
		case extra := <-looks:
			t.Fatalf("fired more than one timed recovery look: %+v", extra)
		case <-time.After(140 * time.Millisecond):
		}
	})

	t.Run("distinct frame cancels recovery timer and runs at none", func(t *testing.T) {
		shorten(t, &fastRecoveryDelay, 200*time.Millisecond)
		decisions := make(chan DecisionTiming, 8)
		s := newFastTestSession(t, SessionConfig{OnDecision: func(m DecisionTiming) { decisions <- m }})
		looks := make(chan decision, 4)
		var n atomic.Int32
		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			looks <- d
			if n.Add(1) == 1 {
				c := Event{Kind: EventToolCall, ID: "c1", Name: "click", Args: json.RawMessage(`{"label":"Next"}`)}
				d.sink.call(c)
				return responseOutput{calls: []Event{c}, begun: []Event{c}}, nil
			}
			done := Event{Kind: EventToolCall, ID: "d2", Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(done)
			return responseOutput{calls: []Event{done}, begun: []Event{done}}, nil
		}

		_ = s.SendFrame(s.ctx, []byte("before"))
		_ = s.SendText(s.ctx, "click Next")
		<-looks
		ev := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)
		<-decisions
		_ = s.SendToolResult(s.ctx, ev.ID, ev.Name, "ok", true)

		// Post-action frame arrives promptly -> immediate look at effort "none"!
		_ = s.SendFrame(s.ctx, []byte("after"))
		select {
		case d := <-looks:
			raw, _ := json.Marshal(d.request)
			if strings.Contains(string(raw), `"configuration_update"`) {
				t.Fatalf("unexpected escalation when screen changed: %s", raw)
			}
		case <-time.After(80 * time.Millisecond):
			t.Fatal("did not continue immediately on changed post-action frame")
		}
		if m := <-decisions; m.Effort != "none" {
			t.Fatalf("expected effort none after visual change, got %+v", m)
		}
	})

	t.Run("non-visual inspections continue immediately at none without 500ms timeout", func(t *testing.T) {
		shorten(t, &fastRecoveryDelay, 300*time.Millisecond)
		for _, tc := range []struct {
			name string
			args string
		}{
			{"monitors", `{}`},
			{"clipboard", `{"text":"copied"}`},
			{"draw", `{"shape":"box","x1":10,"y1":10,"x2":50,"y2":50}`},
			{"browser", `{"op":"elements"}`},
			{"omarchy", `{"command":"theme list"}`},
			{"shell", `{"command":"echo hi"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				decisions := make(chan DecisionTiming, 4)
				s := newFastTestSession(t, SessionConfig{OnDecision: func(m DecisionTiming) { decisions <- m }})
				looks := make(chan decision, 4)
				var n atomic.Int32
				s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
					looks <- d
					if n.Add(1) == 1 {
						c := Event{Kind: EventToolCall, ID: "c1", Name: tc.name, Args: json.RawMessage(tc.args)}
						d.sink.call(c)
						return responseOutput{calls: []Event{c}, begun: []Event{c}}, nil
					}
					done := Event{Kind: EventToolCall, ID: "d2", Name: "done", Args: json.RawMessage(`{}`)}
					d.sink.call(done)
					return responseOutput{calls: []Event{done}, begun: []Event{done}}, nil
				}
				_ = s.SendFrame(s.ctx, []byte("same"))
				_ = s.SendText(s.ctx, "inspect")
				<-looks
				ev := fastWaitEvent(t, s, EventToolCall)
				fastWaitEvent(t, s, EventTurnEnd)
				<-decisions
				_ = s.SendToolResult(s.ctx, ev.ID, ev.Name, "output", true)
				select {
				case <-looks:
				case <-time.After(100 * time.Millisecond):
					t.Fatalf("%s stalled waiting for visual change", tc.name)
				}
				if m := <-decisions; m.Effort != "none" {
					t.Fatalf("%s escalated to %q on unchanged screen", tc.name, m.Effort)
				}
			})
		}
	})
}

func TestFastLoopNoEffectScrollThenDoneRetriesAtLow(t *testing.T) {
	decisions := make(chan DecisionTiming, 8)
	s := newFastTestSession(t, SessionConfig{OnDecision: func(m DecisionTiming) { decisions <- m }})
	looks := make(chan decision, 4)
	var n atomic.Int32
	s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		looks <- d
		if n.Add(1) == 1 {
			c1 := Event{Kind: EventToolCall, ID: "s1", Name: "scroll", Args: json.RawMessage(`{"dx":0,"dy":5}`)}
			c2 := Event{Kind: EventToolCall, ID: "d1", Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(c1)
			d.sink.call(c2)
			return responseOutput{calls: []Event{c1, c2}, begun: []Event{c1, c2}}, nil
		}
		k := Event{Kind: EventToolCall, ID: "k2", Name: "key", Args: json.RawMessage(`{"combo":"Page_Down"}`)}
		d.sink.call(k)
		return responseOutput{calls: []Event{k}, begun: []Event{k}}, nil
	}
	_ = s.SendFrame(s.ctx, []byte("table"))
	_ = s.SendText(s.ctx, "scroll down to next table")
	<-looks
	e1 := fastWaitEvent(t, s, EventToolCall)
	e2 := fastWaitEvent(t, s, EventToolCall)
	fastWaitEvent(t, s, EventTurnEnd)
	<-decisions

	_ = s.SendToolResult(s.ctx, e1.ID, e1.Name, "Scrolled, but nothing on screen moved. Try Page_Down.", true)
	_ = s.SendToolResult(s.ctx, e2.ID, e2.Name, "ok", true)
	select {
	case d := <-looks:
		raw, _ := json.Marshal(d.request)
		if !strings.Contains(string(raw), `"effort":"low"`) {
			t.Fatalf("expected low effort recovery after scroll no-effect + done: %s", raw)
		}
	case <-time.After(time.Second):
		t.Fatal("scroll no-effect followed by done finished instead of retrying at low")
	}
	if m := <-decisions; m.Effort != "low" {
		t.Fatalf("expected OnDecision effort=low, got %+v", m)
	}
}

func TestFastLoopAdaptiveReasoningPrefixCacheAndLiveReload(t *testing.T) {
	decisions := make(chan DecisionTiming, 16)
	mem := NewMemory()
	s := newFastTestSession(t, SessionConfig{
		SystemPrompt:   "stable shortcuts and rules",
		Tools:          DesktopTools("openai", true),
		OpenAIFastMode: false,
		Memory:         mem,
		OnDecision:     func(m DecisionTiming) { decisions <- m },
	})

	looks := make(chan decision, 16)
	var step atomic.Int32
	s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		looks <- d
		switch step.Add(1) {
		case 1:
			// Initial effort "none" -> model returns escalate (never executed).
			return responseOutput{calls: []Event{{Kind: EventToolCall, Name: "escalate"}}}, nil
		case 2:
			// Escalated look at effective effort "low" -> runs shell command (succeeds).
			c := Event{Kind: EventToolCall, ID: "sh1", Name: "shell", Args: json.RawMessage(`{"command":"ls"}`)}
			d.sink.call(c)
			return responseOutput{
				calls: []Event{c}, begun: []Event{c},
				link: responseLink{id: "ws-2", depth: 1, words: d.words, jpeg: d.jpeg, final: true},
			}, nil
		case 3:
			// After success -> effective effort returns to "none", linked to ws-2!
			// Fails on execution to trigger none -> low again.
			c := Event{Kind: EventToolCall, ID: "cl2", Name: "click", Args: json.RawMessage(`{"label":"Missing"}`)}
			d.sink.call(c)
			return responseOutput{
				calls: []Event{c}, begun: []Event{c},
				link: responseLink{id: "ws-3", depth: 2, words: d.words, jpeg: d.jpeg, final: true},
			}, nil
		default:
			done := Event{Kind: EventToolCall, ID: "done3", Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(done)
			return responseOutput{calls: []Event{done}, begun: []Event{done}}, nil
		}
	}

	_ = s.SendFrame(s.ctx, []byte("desktop"))
	_ = s.SendText(s.ctx, "inspect and fix")

	// Step 1: initial none, developer prefix with explicit cache breakpoint, no top-level instructions, no JSON tools.
	d1 := <-looks
	raw1, _ := json.Marshal(d1.request)
	if d1.request.Instructions != "" || len(d1.request.Tools) != 0 || d1.request.Reasoning["effort"] != "none" || d1.request.ServiceTier != "" {
		t.Fatalf("bad step 1 top-level request: %s", raw1)
	}
	if !strings.Contains(string(raw1), `"role":"developer"`) || !strings.Contains(string(raw1), `"prompt_cache_breakpoint":{"mode":"explicit"}`) {
		t.Fatalf("missing developer cache breakpoint: %s", raw1)
	}
	if strings.Contains(string(raw1), `"configuration_update"`) {
		t.Fatalf("unexpected configuration_update on initial none: %s", raw1)
	}
	if m := <-decisions; m.Effort != "none" {
		t.Fatalf("step 1 decision effort = %q", m.Effort)
	}

	// Step 2: triggered immediately by escalate -> top-level still "none", configuration_update(low) in Input!
	d2 := <-looks
	raw2, _ := json.Marshal(d2.request)
	if d2.request.Reasoning["effort"] != "none" {
		t.Fatalf("step 2 top-level effort changed: %s", raw2)
	}
	if !strings.Contains(string(raw2), `"type":"configuration_update"`) || !strings.Contains(string(raw2), `"effort":"low"`) {
		t.Fatalf("step 2 missing configuration_update(low): %s", raw2)
	}
	ev2 := fastWaitEvent(t, s, EventToolCall)
	if ev2.Name != "shell" {
		t.Fatalf("expected shell (escalate never executed), got %+v", ev2)
	}
	fastWaitEvent(t, s, EventTurnEnd)
	if m := <-decisions; m.Effort != "low" {
		t.Fatalf("step 2 decision effort = %q", m.Effort)
	}

	// Live reload fast tier atomically before step 3!
	s.SetFastMode(true)
	_ = s.SendToolResult(s.ctx, ev2.ID, ev2.Name, "file.txt", true)

	// Step 3: after success -> switches back to "none" with configuration_update(none) on BOTH full Input AND linked delta!
	d3 := <-looks
	raw3, _ := json.Marshal(d3.request)
	delta3, _ := json.Marshal(d3.delta)
	if d3.request.ServiceTier != "fast" || d3.request.Reasoning["effort"] != "none" {
		t.Fatalf("step 3 bad tier/top-level effort: %s", raw3)
	}
	if d3.parent.id != "ws-2" {
		t.Fatalf("step 3 lost WS link: %+v", d3.parent)
	}
	if strings.Contains(string(raw3), "function_call_output") || strings.Contains(string(delta3), "function_call_output") {
		t.Fatalf("plaintext history used function_call_output:\nfull=%s\ndelta=%s", raw3, delta3)
	}
	if !strings.Contains(string(delta3), `"type":"configuration_update"`) || !strings.Contains(string(delta3), `"effort":"none"`) {
		t.Fatalf("step 3 linked delta missing configuration_update(none): %s", delta3)
	}
	if !strings.Contains(string(raw3), `"effort":"low"`) || !strings.Contains(string(raw3), `"effort":"none"`) {
		t.Fatalf("step 3 full input should preserve none->low->none prefix: %s", raw3)
	}
	ev3 := fastWaitEvent(t, s, EventToolCall)
	fastWaitEvent(t, s, EventTurnEnd)
	if m := <-decisions; m.Effort != "none" {
		t.Fatalf("step 3 decision effort = %q", m.Effort)
	}

	// UpdateContext changes prompt -> invalidates WS link, rebuilds full input with new developer prompt and low effort on failure!
	if err := s.UpdateContext(s.ctx, "updated bindings"); err != nil {
		t.Fatal(err)
	}
	_ = s.SendToolResult(s.ctx, ev3.ID, ev3.Name, "ERROR: Missing not found", true)
	d4 := <-looks
	raw4, _ := json.Marshal(d4.request)
	if d4.parent.id != "" {
		t.Fatalf("UpdateContext did not invalidate WS link: %+v", d4.parent)
	}
	if !strings.Contains(string(raw4), "updated bindings") || !strings.Contains(string(raw4), `"effort":"low"`) {
		t.Fatalf("step 4 rebuild missing updated prompt or low effort: %s", raw4)
	}
	ev4 := fastWaitEvent(t, s, EventToolCall)
	if ev4.Name != "done" {
		t.Fatalf("expected done, got %+v", ev4)
	}
	fastWaitEvent(t, s, EventTurnEnd)
	<-decisions

	// Concurrent SetFastMode live reload while decisions run must be race-free.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(v bool) {
			defer wg.Done()
			s.SetFastMode(v)
		}(i%2 == 0)
	}
	wg.Wait()

	// Interrupt before acking ev4 -> archive must use brief normal messages (no function_call_output, no configuration_update).
	s.Close()
	items, _ := mem.items()
	archivedJSON, _ := json.Marshal(items)
	if strings.Contains(string(archivedJSON), "function_call_output") || strings.Contains(string(archivedJSON), "configuration_update") {
		t.Fatalf("bad plaintext archive: %s", archivedJSON)
	}
	if !strings.Contains(string(archivedJSON), "Interrupted by the user") || !strings.Contains(string(archivedJSON), "file.txt") {
		t.Fatalf("archive missing history or interruption note: %s", archivedJSON)
	}
}

func TestFastLoopMalformedResponseBoundedLowRecovery(t *testing.T) {
	t.Run("recovers once at low when no action exposed", func(t *testing.T) {
		decisions := make(chan DecisionTiming, 8)
		s := newFastTestSession(t, SessionConfig{OnDecision: func(m DecisionTiming) { decisions <- m }})
		looks := make(chan decision, 4)
		var n atomic.Int32
		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			looks <- d
			if n.Add(1) == 1 {
				return responseOutput{}, fmt.Errorf("%w: bad first line", errInvalidOutput)
			}
			done := Event{Kind: EventToolCall, ID: "ok", Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(done)
			return responseOutput{calls: []Event{done}, begun: []Event{done}}, nil
		}
		_ = s.SendFrame(s.ctx, []byte("f1"))
		_ = s.SendText(s.ctx, "finish")
		<-looks
		m1 := <-decisions
		if m1.Outcome != "failed" || m1.Effort != "none" {
			t.Fatalf("unexpected first diagnostic: %+v", m1)
		}
		d2 := <-looks
		raw2, _ := json.Marshal(d2.request)
		if !strings.Contains(string(raw2), `"type":"configuration_update"`) || !strings.Contains(string(raw2), `"effort":"low"`) {
			t.Fatalf("malformed recovery did not switch to low: %s", raw2)
		}
		ev := fastWaitEvent(t, s, EventToolCall)
		if ev.Name != "done" {
			t.Fatalf("expected recovered done, got %+v", ev)
		}
	})

	t.Run("stops after bounded recovery and never retries exposed action", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		var attempts atomic.Int32
		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, _ decision) (responseOutput, error) {
			attempts.Add(1)
			return responseOutput{}, fmt.Errorf("%w: still malformed", errInvalidOutput)
		}
		_ = s.SendText(s.ctx, "broken")
		ev := fastWaitEvent(t, s, EventError)
		if ev.Err == nil || !errors.Is(ev.Err, errInvalidOutput) {
			t.Fatalf("expected errInvalidOutput error, got %+v", ev)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("expected 1 initial + 1 bounded recovery attempt = 2, got %d", got)
		}

		// Exposed first line followed by malformed second line must NEVER retry the first line.
		s2 := newFastTestSession(t, SessionConfig{})
		var exposedCalls atomic.Int32
		s2.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			if exposedCalls.Add(1) == 1 {
				c := Event{Kind: EventToolCall, ID: "ex1", Name: "key", Args: json.RawMessage(`{"combo":"Tab"}`)}
				d.sink.call(c)
				return responseOutput{begun: []Event{c}}, fmt.Errorf("%w: bad second line", errInvalidOutput)
			}
			return responseOutput{}, nil
		}
		_ = s2.SendText(s2.ctx, "tab once")
		ev1 := fastWaitEvent(t, s2, EventToolCall)
		fastWaitEvent(t, s2, EventTurnEnd)
		time.Sleep(30 * time.Millisecond)
		if got := exposedCalls.Load(); got != 1 || ev1.ID != "ex1" {
			t.Fatalf("retried exposed action: calls=%d ev=%+v", got, ev1)
		}
	})
}

func TestFastLoopPauseResumeAndPostACKPreservation(t *testing.T) {
	s := newFastTestSession(t, SessionConfig{SystemPrompt: "rules"})
	looks := make(chan decision, 8)
	cancelled := make(chan error, 2)
	var step atomic.Int32

	s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		looks <- d
		switch step.Add(1) {
		case 1:
			c1 := Event{Kind: EventToolCall, ID: "act1", Name: "key", Args: json.RawMessage(`{"combo":"Return"}`)}
			c2 := Event{Kind: EventToolCall, ID: "act2", Name: "key", Args: json.RawMessage(`{"combo":"Tab"}`)}
			d.sink.call(c1)
			d.sink.call(c2)
			<-ctx.Done()
			cancelled <- context.Cause(ctx)
			return responseOutput{begun: []Event{c1, c2}}, ctx.Err()
		default:
			done := Event{Kind: EventToolCall, ID: "d2", Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(done)
			return responseOutput{calls: []Event{done}, begun: []Event{done}}, nil
		}
	}

	_ = s.SendFrame(s.ctx, []byte("f1"))
	_ = s.SendText(s.ctx, "press return then tab")
	<-looks
	e1 := fastWaitEvent(t, s, EventToolCall)
	e2 := fastWaitEvent(t, s, EventToolCall)
	// Acknowledge e1 early while stream is open and e2 is still queued.
	_ = s.SendToolResult(s.ctx, e1.ID, e1.Name, "Pressed Return", true)

	// Synchronous pause cancels looks, closes Invalidated, preserves task.
	s.SetPaused(true)
	select {
	case <-e2.Invalidated:
	default:
		t.Fatal("SetPaused(true) did not close Event.Invalidated")
	}
	select {
	case cause := <-cancelled:
		if !errors.Is(cause, errPaused) {
			t.Fatalf("expected errPaused, got %v", cause)
		}
	case <-time.After(time.Second):
		t.Fatal("SetPaused(true) did not cancel active look")
	}

	// Paused task must NOT be abandoned after 5s.
	s.mu.Lock()
	s.turn.worked = time.Now().Add(-time.Minute)
	cont := s.turnContinues(s.turn)
	s.mu.Unlock()
	if !cont {
		t.Fatal("paused task was abandoned after 5s")
	}

	// Already-delivered e2 is acknowledged while paused; must NOT launch while paused.
	_ = s.SendToolResult(s.ctx, e2.ID, e2.Name, "ERROR: paused", true)
	_ = s.SendFrame(s.ctx, []byte("fresh"))
	select {
	case d := <-looks:
		t.Fatalf("launched look while paused: %+v", d)
	case <-time.After(40 * time.Millisecond):
	}

	// Unpausing after fresh SendFrame resumes the SAME request with both e1 and e2 preserved!
	s.SetPaused(false)
	select {
	case d := <-looks:
		if string(d.jpeg) != "fresh" || d.words != "press return then tab" {
			t.Fatalf("resumed with wrong frame/words: jpeg=%q words=%q", d.jpeg, d.words)
		}
		raw, _ := json.Marshal(d.request.Input)
		if !strings.Contains(string(raw), "Pressed Return") || !strings.Contains(string(raw), "ERROR: paused") {
			t.Fatalf("lost already-delivered work across pause: %s", raw)
		}
	case <-time.After(time.Second):
		t.Fatal("SetPaused(false) did not resume request")
	}
}

func TestFastLoopProvisionalSpeechJaneToJakeAndLocalCommand(t *testing.T) {
	t.Run("live yield pending releases on speech commit and provisional Jane->Jake aborts type + invalidates Return", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{SystemPrompt: "rules"})
		looks := make(chan decision, 8)
		var step atomic.Int32
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			looks <- d
			switch step.Add(1) {
			case 1:
				// Live step 1 succeeds so we have already-executed progress to preserve.
				c := Event{Kind: EventToolCall, ID: "nav1", Name: "click", Args: json.RawMessage(`{"label":"Inbox"}`)}
				d.sink.call(c)
				return responseOutput{calls: []Event{c}, begun: []Event{c}}, nil
			case 2:
				// Live rev 2 yields while user is still speaking.
				return responseOutput{calls: []Event{{Kind: EventToolCall, Name: "yield"}}}, nil
			case 3:
				// Provisional finish before final transcript: opens type stream + queues Return!
				ts := d.sink.typing("t-jane")
				ts.Append("hi Jane")
				ret := Event{Kind: EventToolCall, ID: "ret-jane", Name: "key", Args: json.RawMessage(`{"combo":"Return"}`)}
				d.sink.call(ret)
				<-ctx.Done()
				return responseOutput{begun: []Event{{Kind: EventToolCall, ID: "t-jane", Name: "type", Typing: ts}, ret}}, ctx.Err()
			default:
				done := Event{Kind: EventToolCall, ID: "d-jake", Name: "done", Args: json.RawMessage(`{}`)}
				d.sink.call(done)
				return responseOutput{calls: []Event{done}, begun: []Event{done}}, nil
			}
		}

		_ = s.SendFrame(s.ctx, []byte("mail"))
		fastSpeakStart(t, s, "u1")
		fastWaitEvent(t, s, EventSpeechStart)
		s.heardLive("u1", "open inbox")
		if err := s.RespondLive(s.ctx, LiveRequest{ID: "u1", Revision: 1, Text: "open inbox", JPEG: []byte("mail")}); err != nil {
			t.Fatal(err)
		}
		<-looks
		nav := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)
		_ = s.SendToolResult(s.ctx, nav.ID, nav.Name, "Opened Inbox", true)

		// Live rev 2 yields (live yield pending).
		s.heardLive("u1", "open inbox and type hi Jane")
		if err := s.RespondLive(s.ctx, LiveRequest{ID: "u1", Revision: 2, Text: "open inbox and type hi Jane", JPEG: []byte("mail")}); err != nil {
			t.Fatal(err)
		}
		<-looks
		time.Sleep(25 * time.Millisecond) // let yield complete and stay pending

		// User stops talking while live yield pending -> MUST immediately release EventTurnEnd{Live: 2}!
		fastSpeakCommit(t, s, "u1")
		fastWaitEvent(t, s, EventSpeechEnd)
		if end := fastWaitEvent(t, s, EventTurnEnd); end.Live != 2 {
			t.Fatalf("expected live revision 2 released on commit, got %+v", end)
		}

		// FinalizeSpeech runs BEFORE final transcript -> starts provisional finish on "open inbox and type hi Jane"!
		if err := s.FinalizeSpeech(s.ctx, "u1", "", ""); err != nil {
			t.Fatal(err)
		}
		provLook := <-looks
		if !strings.Contains(provLook.words, "Jane") {
			t.Fatalf("expected provisional look for Jane, got %q", provLook.words)
		}
		evType := fastWaitEvent(t, s, EventToolCall)
		evRet := fastWaitEvent(t, s, EventToolCall)
		if evType.ID != "t-jane" || evType.Typing == nil || evRet.ID != "ret-jane" {
			t.Fatalf("unexpected provisional calls: %+v %+v", evType, evRet)
		}

		// Final transcript changes Jane -> Jake (one-letter edit!)!
		fastSpeakFinal(t, s, "u1", "open inbox and type hi Jake")
		fastWaitEvent(t, s, EventTranscript)

		// Queued Return MUST be invalidated and open type stream MUST abort with errRetracted!
		select {
		case <-evRet.Invalidated:
		default:
			t.Fatal("Jane->Jake did not close Event.Invalidated on queued Return")
		}
		txt, _ := nextText(t, evType.Typing)
		if txt != "hi Jane" {
			t.Fatalf("got %q", txt)
		}
		_, end := nextText(t, evType.Typing)
		if end == nil || !errors.Is(end.Err, errRetracted) {
			t.Fatalf("Jane->Jake did not abort open type stream with errRetracted: %+v", end)
		}

		// Executor acknowledges invalidated type and Return -> redecides with Jake AND preserves Opened Inbox!
		_ = s.SendToolResult(s.ctx, "t-jane", "type", "ERROR: wording changed", true)
		_ = s.SendToolResult(s.ctx, "ret-jane", "key", "ERROR: invalidated", true)
		jakeLook := <-looks
		if !strings.Contains(jakeLook.words, "Jake") {
			t.Fatalf("expected redecision for Jake, got %q", jakeLook.words)
		}
		raw, _ := json.Marshal(jakeLook.request.Input)
		if !strings.Contains(string(raw), "Opened Inbox") {
			t.Fatalf("lost already-executed progress on Jane->Jake correction: %s", raw)
		}
	})

	t.Run("matching final transcript does not cancel or repeat", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		var count atomic.Int32
		looks := make(chan decision, 4)
		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			count.Add(1)
			looks <- d
			done := Event{Kind: EventToolCall, ID: "d1", Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(done)
			return responseOutput{calls: []Event{done}, begun: []Event{done}}, nil
		}
		fastSpeakStart(t, s, "u1")
		fastWaitEvent(t, s, EventSpeechStart)
		s.heardLive("u1", "scroll down")
		fastSpeakCommit(t, s, "u1")
		fastWaitEvent(t, s, EventSpeechEnd)
		_ = s.FinalizeSpeech(s.ctx, "u1", "", "")
		<-looks
		ev := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)
		_ = s.SendToolResult(s.ctx, ev.ID, ev.Name, "ok", true)

		fastSpeakFinal(t, s, "u1", "Scroll down.")
		fastWaitEvent(t, s, EventTranscript)
		end := fastWaitEvent(t, s, EventTurnEnd)
		if end.Decision.Transport != "skipped" || count.Load() != 1 {
			t.Fatalf("matching final repeated or failed to finish: count=%d end=%+v", count.Load(), end)
		}
	})

	t.Run("no usable partial falls back to final transcript", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		looks := make(chan decision, 4)
		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			looks <- d
			done := Event{Kind: EventToolCall, ID: "d1", Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(done)
			return responseOutput{calls: []Event{done}, begun: []Event{done}}, nil
		}
		fastSpeakStart(t, s, "u1")
		fastWaitEvent(t, s, EventSpeechStart)
		// Empty live caption -> commit + FinalizeSpeech must wait for final transcript.
		fastSpeakCommit(t, s, "u1")
		fastWaitEvent(t, s, EventSpeechEnd)
		_ = s.FinalizeSpeech(s.ctx, "u1", "", "")
		select {
		case d := <-looks:
			t.Fatalf("launched look without usable partial: %+v", d)
		case <-time.After(40 * time.Millisecond):
		}
		fastSpeakFinal(t, s, "u1", "Open terminal")
		fastWaitEvent(t, s, EventTranscript)
		select {
		case d := <-looks:
			if d.words != "Open terminal" {
				t.Fatalf("wrong final fallback words: %q", d.words)
			}
		case <-time.After(time.Second):
			t.Fatal("did not fall back to final transcript")
		}
	})

	t.Run("LocalCommand runs before paid requests preserves correction and avoids repeat", func(t *testing.T) {
		local := func(words string) (Event, bool) {
			w := strings.ToLower(strings.TrimRight(strings.TrimSpace(words), ".!?"))
			switch w {
			case "open chrome":
				return Event{Kind: EventToolCall, Name: "launch", Args: json.RawMessage(`{"app":"Chrome"}`)}, true
			case "open firefox":
				return Event{Kind: EventToolCall, Name: "launch", Args: json.RawMessage(`{"app":"Firefox"}`)}, true
			}
			return Event{}, false
		}
		var paid atomic.Int32
		s := newFastTestSession(t, SessionConfig{LocalCommand: local})
		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, _ decision) (responseOutput, error) {
			paid.Add(1)
			return responseOutput{}, nil
		}

		// 1. Provisional speech commit "open chrome" -> LocalCommand, matching final -> 0 paid calls, 0 repeats!
		fastSpeakStart(t, s, "u1")
		fastWaitEvent(t, s, EventSpeechStart)
		s.heardLive("u1", "open chrome")
		fastSpeakCommit(t, s, "u1")
		fastWaitEvent(t, s, EventSpeechEnd)
		_ = s.FinalizeSpeech(s.ctx, "u1", "", "")
		ev := fastWaitEvent(t, s, EventToolCall)
		if ev.Name != "launch" || !strings.Contains(string(ev.Args), "Chrome") {
			t.Fatalf("expected local Chrome launch, got %+v", ev)
		}
		fastWaitEvent(t, s, EventTurnEnd)
		_ = s.SendToolResult(s.ctx, ev.ID, ev.Name, "ok", true)
		fastSpeakFinal(t, s, "u1", "Open Chrome.")
		fastWaitEvent(t, s, EventTranscript)
		fastWaitEvent(t, s, EventTurnEnd)
		if paid.Load() != 0 {
			t.Fatalf("unexpected paid requests: %d", paid.Load())
		}

		// 2. Provisional "open chrome" corrected to "Open Firefox." -> invalidates Chrome and runs local Firefox!
		fastSpeakStart(t, s, "u2")
		fastWaitEvent(t, s, EventSpeechStart)
		s.heardLive("u2", "open chrome")
		fastSpeakCommit(t, s, "u2")
		fastWaitEvent(t, s, EventSpeechEnd)
		_ = s.FinalizeSpeech(s.ctx, "u2", "", "")
		evChrome := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)
		fastSpeakFinal(t, s, "u2", "Open Firefox.")
		fastWaitEvent(t, s, EventTranscript)
		select {
		case <-evChrome.Invalidated:
		default:
			t.Fatal("correction did not invalidate queued local Chrome launch")
		}
		_ = s.SendToolResult(s.ctx, evChrome.ID, evChrome.Name, "ERROR: invalidated", true)
		evFF := fastWaitEvent(t, s, EventToolCall)
		if evFF.Name != "launch" || !strings.Contains(string(evFF.Args), "Firefox") {
			t.Fatalf("expected corrected local Firefox launch, got %+v", evFF)
		}
		fastWaitEvent(t, s, EventTurnEnd)
		_ = s.SendToolResult(s.ctx, evFF.ID, evFF.Name, "ok", true)
		fastWaitEvent(t, s, EventTurnEnd)
		if paid.Load() != 0 {
			t.Fatalf("unexpected paid requests after local correction: %d", paid.Load())
		}
	})
}

func TestFastLoopWarmWSTypedAndStatelessSSEOverlap(t *testing.T) {
	shorten(t, &fastLookInterval, 20*time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	wsReq := make(chan string, 4)
	wsHold := make(chan struct{})
	httpReq := make(chan string, 4)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			for {
				_, b, err := c.Read(r.Context())
				if err != nil {
					return
				}
				wsReq <- string(b)
				select {
				case <-wsHold:
					return
				case <-r.Context().Done():
					return
				}
			}
		}
		b, _ := io.ReadAll(r.Body)
		httpReq <- string(b)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		flusher := w.(http.Flusher)
		send := func(s string) {
			fmt.Fprintf(w, "data: %s\n\n", s)
			flusher.Flush()
		}
		send(`{"type":"response.output_text.delta","delta":"key Tab\n"}`)
		send(`{"type":"response.completed","response":{"id":"http-1","status":"completed","service_tier":"default","reasoning":{"effort":"none"},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"key Tab\n"}]}]}}`)
	}))
	defer server.Close()
	defer close(wsHold)

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/responses"
	sess, err := (OpenAI{ResponsesURL: wsURL}).Connect(ctx, SessionConfig{
		APIKey:            "test-key",
		SystemPrompt:      "typed fast prompt",
		Tools:             DesktopTools("openai", true),
		LiveTranscription: false, // typed session!
		ParseCommand:      testFastParser,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	s := sess.(*openAISession)
	if !s.FastLoop() {
		t.Fatal("expected FastLoop() == true")
	}
	if s.live == nil {
		t.Fatal("typed fast-loop session did not warm WebSocket connection")
	}
	<-s.live.ready

	if err := s.SendFrame(ctx, []byte("screen-1")); err != nil {
		t.Fatal(err)
	}
	if err := s.SendText(ctx, "press tab"); err != nil {
		t.Fatal(err)
	}

	// First look grabs the warm WS connection!
	var wsBody string
	select {
	case wsBody = <-wsReq:
	case <-ctx.Done():
		t.Fatal("timed out waiting for warm WS request on typed session")
	}
	if !strings.Contains(wsBody, `"role":"developer"`) || !strings.Contains(wsBody, `"prompt_cache_breakpoint":{"mode":"explicit"}`) ||
		strings.Contains(wsBody, `"instructions":`) || strings.Contains(wsBody, `"tools":`) || !strings.Contains(wsBody, `"effort":"none"`) {
		t.Fatalf("unexpected WS fast request: %s", wsBody)
	}

	// While WS is busy, distinct screen triggers look 2 overlapping via stateless SSE!
	time.Sleep(25 * time.Millisecond)
	if err := s.SendFrame(ctx, []byte("screen-2")); err != nil {
		t.Fatal(err)
	}
	var sseBody string
	select {
	case sseBody = <-httpReq:
	case <-ctx.Done():
		t.Fatal("timed out waiting for stateless SSE overlap")
	}
	if !strings.Contains(sseBody, `"stream":true`) || !strings.Contains(sseBody, imageURL([]byte("screen-2"))) {
		t.Fatalf("unexpected SSE overlap request: %s", sseBody)
	}

	// SSE winner delivers key Tab on screen-2!
	ev := fastWaitEvent(t, s, EventToolCall)
	if ev.Name != "key" || string(ev.Frame) != "screen-2" || !strings.Contains(string(ev.Args), "Tab") {
		t.Fatalf("unexpected SSE winner event: %+v", ev)
	}
	end := fastWaitEvent(t, s, EventTurnEnd)
	if end.Decision.Transport != "http-fallback" {
		t.Fatalf("expected http-fallback transport, got %+v", end.Decision)
	}
}

func TestFastLoopGenuineFollowUpAndEarlierSegmentCorrection(t *testing.T) {
	t.Run("genuine follow-up speech extends same task and preserves progress", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		looks := make(chan decision, 8)
		var step atomic.Int32
		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			looks <- d
			if step.Add(1) == 1 {
				c := Event{Kind: EventToolCall, ID: "c1", Name: "shell", Args: json.RawMessage(`{"command":"open-inbox"}`)}
				d.sink.call(c)
				return responseOutput{calls: []Event{c}, begun: []Event{c}}, nil
			}
			done := Event{Kind: EventToolCall, ID: "d2", Name: "done", Args: json.RawMessage(`{}`)}
			d.sink.call(done)
			return responseOutput{calls: []Event{done}, begun: []Event{done}}, nil
		}

		fastSpeakStart(t, s, "u1")
		fastWaitEvent(t, s, EventSpeechStart)
		s.heardLive("u1", "open inbox")
		fastSpeakCommit(t, s, "u1")
		fastWaitEvent(t, s, EventSpeechEnd)
		_ = s.FinalizeSpeech(s.ctx, "u1", "", "")
		<-looks
		ev1 := fastWaitEvent(t, s, EventToolCall)
		fastWaitEvent(t, s, EventTurnEnd)

		// Final transcript genuinely extends "open inbox" -> must NOT invalidate ev1!
		fastSpeakFinal(t, s, "u1", "Open inbox and reply to Jake.")
		fastWaitEvent(t, s, EventTranscript)
		select {
		case <-ev1.Invalidated:
			t.Fatal("genuine follow-up addition invalidated in-progress earlier action")
		default:
		}
		_ = s.SendToolResult(s.ctx, ev1.ID, ev1.Name, "Inbox ready", true)
		d2 := <-looks
		if d2.words != "Open inbox and reply to Jake." {
			t.Fatalf("expected extended words, got %q", d2.words)
		}
		raw, _ := json.Marshal(d2.request.Input)
		if !strings.Contains(string(raw), "Inbox ready") {
			t.Fatalf("lost progress on genuine extension: %s", raw)
		}
	})

	t.Run("late earlier-segment final Jane->Jake during second utterance cancels and invalidates stale batch", func(t *testing.T) {
		s := newFastTestSession(t, SessionConfig{})
		looks := make(chan decision, 8)
		s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			looks <- d
			ts := d.sink.typing("t-v1")
			ts.Append("hi Jane")
			ret := Event{Kind: EventToolCall, ID: "ret-v1", Name: "key", Args: json.RawMessage(`{"combo":"Return"}`)}
			d.sink.call(ret)
			<-ctx.Done()
			return responseOutput{begun: []Event{{Kind: EventToolCall, ID: "t-v1", Name: "type", Typing: ts}, ret}}, ctx.Err()
		}

		fastSpeakStart(t, s, "v1")
		fastWaitEvent(t, s, EventSpeechStart)
		s.heardLive("v1", "send to Jane")
		fastSpeakCommit(t, s, "v1")
		fastWaitEvent(t, s, EventSpeechEnd)
		_ = s.FinalizeSpeech(s.ctx, "v1", "", "")
		<-looks
		evType := fastWaitEvent(t, s, EventToolCall)
		evRet := fastWaitEvent(t, s, EventToolCall)

		// User starts v2 before v1 final transcript arrives.
		fastSpeakStart(t, s, "v2")
		if sp := fastWaitEvent(t, s, EventSpeechStart); !sp.Continues {
			t.Fatalf("expected v2 to continue same turn: %+v", sp)
		}
		s.heardLive("v2", "and show me")
		// Late v1 final changes Jane -> Jake!
		fastSpeakFinal(t, s, "v1", "send to Jake")
		fastWaitEvent(t, s, EventTranscript)
		select {
		case <-evRet.Invalidated:
		default:
			t.Fatal("late v1 Jane->Jake correction did not invalidate queued Return")
		}
		txt, _ := nextText(t, evType.Typing)
		if txt != "hi Jane" {
			t.Fatalf("got %q", txt)
		}
		if _, end := nextText(t, evType.Typing); end == nil || !errors.Is(end.Err, errRetracted) {
			t.Fatalf("late v1 Jane->Jake did not abort open type stream: %+v", end)
		}
	})
}
