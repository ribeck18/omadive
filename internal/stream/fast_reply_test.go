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
	"sync/atomic"
	"testing"
	"time"
)

func TestFastLoopWhitespaceOutputTextYields(t *testing.T) {
	cases := []struct {
		name string
		item string
	}{
		{"spaces", textMessageItem("   ")},
		{"newlines", textMessageItem("\n\n")},
		{"mixed whitespace", textMessageItem(" \n\t")},
		{"crlf whitespace", textMessageItem("\r\n  \r\n")},
		{"whitespace refusal", refusalMessageItem(" \n\t")},
	}

	for _, tc := range cases {
		t.Run(tc.name+" keeps sibling alive", func(t *testing.T) {
			p := scriptLooks(t)
			first, second := p.overlap()

			r := newCallReader(first.sink)
			out, err := r.complete(responseData{
				ID:     "r_ws",
				Status: "completed",
				Output: []json.RawMessage{json.RawMessage(tc.item)},
			})
			if err != nil {
				t.Fatalf("callReader.complete failed: %v", err)
			}
			if len(out.calls) != 0 {
				t.Fatalf("expected zero parsed commands, got %+v", out.calls)
			}

			first.answer <- wireResult{out: out}
			m := receive(t, p.ended)
			if m.Outcome != "completed" || m.Dropped != "yield" {
				t.Fatalf("whitespace response decision = %+v, want completed/yield", m)
			}

			fastAssertNoEvent(t, p.openAISession, 20*time.Millisecond)
			select {
			case <-second.ctx.Done():
				t.Fatalf("whitespace response cancelled sibling look: %v", context.Cause(second.ctx))
			default:
			}

			p.mu.Lock()
			finished := p.turn.finished
			roundOpen := p.turn.round != nil
			historyLen := len(p.turn.history)
			linkID := p.turn.link.id
			p.mu.Unlock()
			if finished || !roundOpen || historyLen != 0 || linkID != "" {
				t.Fatalf("whitespace response mutated turn: finished=%t roundOpen=%t history=%d link=%q",
					finished, roundOpen, historyLen, linkID)
			}

			// Sibling remains live and can still win the round.
			r2 := newCallReader(second.sink)
			winOut, err := r2.complete(responseData{
				ID:     "r_win",
				Status: "completed",
				Output: []json.RawMessage{json.RawMessage(textMessageItem("done\n"))},
			})
			if err != nil {
				t.Fatalf("sibling complete failed: %v", err)
			}
			second.answer <- wireResult{out: winOut}
			ev := fastWaitEvent(t, p.openAISession, EventToolCall)
			if ev.Name != "done" || string(ev.Frame) != "frame 2" {
				t.Fatalf("unexpected winning sibling event: %+v", ev)
			}
			fastWaitEvent(t, p.openAISession, EventTurnEnd)
			if m2 := receive(t, p.ended); m2.Outcome != "completed" || m2.Dropped != "" {
				t.Fatalf("sibling decision = %+v, want completed without drop", m2)
			}
		})
	}

	t.Run("static watch stays open without spinning and wakes on new frame", func(t *testing.T) {
		shorten(t, &fastLookInterval, 10*time.Millisecond)
		decisions := make(chan DecisionTiming, 8)
		looks := make(chan []byte, 8)
		s := newFastTestSession(t, SessionConfig{
			OnDecision: func(m DecisionTiming) { decisions <- m },
		})
		s.inferFn = func(_ context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
			looks <- d.jpeg
			r := newCallReader(d.sink)
			if string(d.jpeg) == "static" {
				return r.complete(responseData{
					ID:     "r_ws",
					Status: "completed",
					Output: []json.RawMessage{json.RawMessage(textMessageItem(" \n\t"))},
				})
			}
			return r.complete(responseData{
				ID:     "r_done",
				Status: "completed",
				Output: []json.RawMessage{json.RawMessage(textMessageItem("done\n"))},
			})
		}

		if err := s.SendFrame(s.ctx, []byte("static")); err != nil {
			t.Fatal(err)
		}
		if err := s.SendText(s.ctx, "click once the green square appears"); err != nil {
			t.Fatal(err)
		}
		if got := string(receive(t, looks)); got != "static" {
			t.Fatalf("first look frame = %q, want static", got)
		}
		m := receive(t, decisions)
		if m.Outcome != "completed" || m.Dropped != "yield" {
			t.Fatalf("decision = %+v, want completed/yield", m)
		}
		fastAssertNoEvent(t, s, 25*time.Millisecond)

		s.mu.Lock()
		finished := s.turn.finished
		roundOpen := s.turn.round != nil
		s.mu.Unlock()
		if finished || !roundOpen {
			t.Fatalf("whitespace closed static watch: finished=%t roundOpen=%t", finished, roundOpen)
		}

		// Identical frames must not spin paid requests.
		for range 3 {
			if err := s.SendFrame(s.ctx, []byte("static")); err != nil {
				t.Fatal(err)
			}
			time.Sleep(15 * time.Millisecond)
		}
		select {
		case extra := <-looks:
			t.Fatalf("unexpected paid spin on unchanged frame: %q", extra)
		default:
		}

		// Distinct frame wakes the watch and completes.
		if err := s.SendFrame(s.ctx, []byte("green-square")); err != nil {
			t.Fatal(err)
		}
		if got := string(receive(t, looks)); got != "green-square" {
			t.Fatalf("second look frame = %q, want green-square", got)
		}
		ev := fastWaitEvent(t, s, EventToolCall)
		if ev.Name != "done" {
			t.Fatalf("expected done after wakeup, got %+v", ev)
		}
		fastWaitEvent(t, s, EventTurnEnd)
	})
}

func TestFastLoopPreservesGenuineReplyAndRefusal(t *testing.T) {
	t.Run("genuine assistant reply finishes watch and cancels sibling", func(t *testing.T) {
		p := scriptLooks(t)
		first, second := p.overlap()

		const replyText = "  The Save button is disabled.\n"
		first.answer <- wireResult{
			out: responseOutput{
				text: replyText,
				link: responseLink{id: "ws-reply", depth: 1, words: first.words, jpeg: first.jpeg, final: true},
			},
		}

		ev := fastWaitEvent(t, p.openAISession, EventReply)
		if ev.Text != replyText {
			t.Fatalf("EventReply text = %q, want %q", ev.Text, replyText)
		}
		fastWaitEvent(t, p.openAISession, EventTurnEnd)

		select {
		case <-second.ctx.Done():
			if !errors.Is(context.Cause(second.ctx), errSiblingWon) {
				t.Fatalf("sibling cancel cause = %v, want errSiblingWon", context.Cause(second.ctx))
			}
		case <-time.After(time.Second):
			t.Fatal("genuine reply did not cancel sibling look")
		}

		outcomes := map[string]DecisionTiming{}
		for range 2 {
			m := receive(t, p.ended)
			outcomes[m.Outcome] = m
		}
		if m, ok := outcomes["completed"]; !ok || m.Dropped != "" {
			t.Fatalf("reply winner decision = %+v, want completed without drop", m)
		}
		if m, ok := outcomes["cancelled"]; !ok || m.Reason != errSiblingWon.Error() {
			t.Fatalf("sibling decision = %+v, want cancelled (%v)", m, errSiblingWon)
		}

		p.mu.Lock()
		finished := p.turn.finished
		roundNil := p.turn.round == nil
		linkID := p.turn.link.id
		var historyItems []any
		for _, x := range p.turn.history {
			historyItems = append(historyItems, x.items...)
		}
		historyJSON, _ := json.Marshal(historyItems)
		p.mu.Unlock()
		if !finished || !roundNil || linkID != "ws-reply" {
			t.Fatalf("unexpected turn state after reply: finished=%t roundNil=%t link=%q", finished, roundNil, linkID)
		}
		if !strings.Contains(string(historyJSON), "The Save button is disabled.") {
			t.Fatalf("reply missing from turn history: %s", historyJSON)
		}
	})

	t.Run("refusal via callReader emits reply without running commands and cancels sibling", func(t *testing.T) {
		p := scriptLooks(t)
		first, second := p.overlap()

		const refusalText = "I cannot assist with that.\nclick 10 20\n"
		r := newCallReader(first.sink)
		var deltaEvt responseEvent
		if err := json.Unmarshal([]byte(refusalDelta(refusalText)), &deltaEvt); err != nil {
			t.Fatal(err)
		}
		if err := r.event(deltaEvt); err != nil {
			t.Fatalf("callReader refusal delta failed: %v", err)
		}
		out, err := r.complete(responseData{
			ID:     "r_ref",
			Status: "completed",
			Output: []json.RawMessage{json.RawMessage(refusalMessageItem(refusalText))},
		})
		if err != nil {
			t.Fatalf("callReader refusal complete failed: %v", err)
		}
		if len(out.calls) != 0 {
			t.Fatalf("refusal parsed commands: %+v", out.calls)
		}

		first.answer <- wireResult{out: out}

		ev := fastWaitEvent(t, p.openAISession, EventReply)
		if ev.Text != refusalText {
			t.Fatalf("EventReply text = %q, want %q", ev.Text, refusalText)
		}
		fastWaitEvent(t, p.openAISession, EventTurnEnd)
		fastAssertNoEvent(t, p.openAISession, 20*time.Millisecond)

		select {
		case <-second.ctx.Done():
			if !errors.Is(context.Cause(second.ctx), errSiblingWon) {
				t.Fatalf("sibling cancel cause = %v, want errSiblingWon", context.Cause(second.ctx))
			}
		case <-time.After(time.Second):
			t.Fatal("refusal did not cancel sibling look")
		}

		outcomes := map[string]DecisionTiming{}
		for range 2 {
			m := receive(t, p.ended)
			outcomes[m.Outcome] = m
		}
		if m, ok := outcomes["completed"]; !ok || m.Dropped != "" {
			t.Fatalf("refusal winner decision = %+v, want completed without drop", m)
		}
		if m, ok := outcomes["cancelled"]; !ok || m.Reason != errSiblingWon.Error() {
			t.Fatalf("sibling decision = %+v, want cancelled (%v)", m, errSiblingWon)
		}

		p.mu.Lock()
		finished := p.turn.finished
		roundNil := p.turn.round == nil
		p.mu.Unlock()
		if !finished || !roundNil {
			t.Fatalf("unexpected turn state after refusal: finished=%t roundNil=%t", finished, roundNil)
		}
	})
}

func TestFastLoopHTTPWhitespaceYieldAndRefusal(t *testing.T) {
	t.Run("sse whitespace output_text yields then new frame completes", func(t *testing.T) {
		shorten(t, &fastLookInterval, time.Millisecond)
		var reqNum atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			send := func(ev string) {
				fmt.Fprintf(w, "data: %s\n\n", ev)
				flusher.Flush()
			}
			if reqNum.Add(1) == 1 {
				send(`{"type":"response.created","response":{"id":"r_ws"}}`)
				send(outputTextDelta(" \n"))
				send(outputTextDelta("\t"))
				send(completedWith("r_ws", textMessageItem(" \n\t")))
				return
			}
			send(`{"type":"response.created","response":{"id":"r_done"}}`)
			send(outputTextDelta("done\n"))
			send(completedWith("r_done", textMessageItem("done\n")))
		}))
		t.Cleanup(server.Close)

		decisions := make(chan DecisionTiming, 8)
		s := newFastTestSession(t, SessionConfig{
			OnDecision: func(m DecisionTiming) { decisions <- m },
		})
		s.client = newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"})

		if err := s.SendFrame(s.ctx, []byte("frame-1")); err != nil {
			t.Fatal(err)
		}
		if err := s.SendText(s.ctx, "click once ready"); err != nil {
			t.Fatal(err)
		}
		m := receive(t, decisions)
		if m.Outcome != "completed" || m.Dropped != "yield" {
			t.Fatalf("SSE whitespace decision = %+v, want completed/yield", m)
		}
		fastAssertNoEvent(t, s, 20*time.Millisecond)

		s.mu.Lock()
		finished := s.turn.finished
		roundOpen := s.turn.round != nil
		s.mu.Unlock()
		if finished || !roundOpen {
			t.Fatalf("SSE whitespace ended watch: finished=%t roundOpen=%t", finished, roundOpen)
		}

		if err := s.SendFrame(s.ctx, []byte("frame-2")); err != nil {
			t.Fatal(err)
		}
		ev := fastWaitEvent(t, s, EventToolCall)
		if ev.Name != "done" || string(ev.Frame) != "frame-2" {
			t.Fatalf("unexpected wakeup event: %+v", ev)
		}
		fastWaitEvent(t, s, EventTurnEnd)
	})

	t.Run("sse refusal ends watch and cancels sibling", func(t *testing.T) {
		shorten(t, &fastLookInterval, time.Millisecond)
		var reqNum atomic.Int32
		firstArrived := make(chan struct{})
		secondArrived := make(chan struct{})
		secondCancelled := make(chan struct{}, 1)
		stop := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if reqNum.Add(1) == 1 {
				close(firstArrived)
				select {
				case <-secondArrived:
				case <-stop:
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				flusher := w.(http.Flusher)
				send := func(ev string) {
					fmt.Fprintf(w, "data: %s\n\n", ev)
					flusher.Flush()
				}
				send(`{"type":"response.created","response":{"id":"r_ref"}}`)
				send(refusalDelta("I cannot help with that."))
				send(completedWith("r_ref", refusalMessageItem("I cannot help with that.")))
				return
			}
			close(secondArrived)
			select {
			case <-r.Context().Done():
				secondCancelled <- struct{}{}
			case <-stop:
			}
		}))
		t.Cleanup(server.Close)
		t.Cleanup(func() { close(stop) })

		decisions := make(chan DecisionTiming, 8)
		s := newFastTestSession(t, SessionConfig{
			OnDecision: func(m DecisionTiming) { decisions <- m },
		})
		s.client = newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"})

		if err := s.SendFrame(s.ctx, []byte("frame-1")); err != nil {
			t.Fatal(err)
		}
		if err := s.SendText(s.ctx, "do something unsafe"); err != nil {
			t.Fatal(err)
		}
		receive(t, firstArrived)
		if err := s.SendFrame(s.ctx, []byte("frame-2")); err != nil {
			t.Fatal(err)
		}

		ev := fastWaitEvent(t, s, EventReply)
		if ev.Text != "I cannot help with that." {
			t.Fatalf("EventReply text = %q, want refusal", ev.Text)
		}
		fastWaitEvent(t, s, EventTurnEnd)
		receive(t, secondCancelled)

		s.mu.Lock()
		finished := s.turn.finished
		roundNil := s.turn.round == nil
		s.mu.Unlock()
		if !finished || !roundNil {
			t.Fatalf("SSE refusal did not finish watch: finished=%t roundNil=%t", finished, roundNil)
		}
	})
}
