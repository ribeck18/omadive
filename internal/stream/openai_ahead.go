package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// A plan has no access to the event queue or the desktop. It is a proposal
// for the next decision, contingent on the current batch actually succeeding.
type preparedStep struct {
	input     LiveRequest
	pending   []Event
	cancel    context.CancelFunc
	result    chan responseOutput
	started   bool // under session.mu until detached for consumption
	discarded bool
}

func (t *desktopTurn) discardPlan() {
	// A replay, correction or failure rules out a second prediction for
	// this batch, even if more tools are still reporting their results.
	t.actions = nil
	if t.ahead != nil {
		t.ahead.cancel()
		t.ahead.discarded = true
	}
}

// UpdateLive is advisory. While the model is generating, send it new input.
// During execution run at most one independent inference on the changed
// instruction or desktop. Neither operation stalls the microphone.
func (s *openAISession) UpdateLive(ctx context.Context, req LiveRequest) {
	if s.FastLoop() {
		s.updateLiveFast(ctx, req)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	if ctx.Err() != nil || s.ctx.Err() != nil || t == nil || t.id == "" || req.ID != t.id ||
		t.committed || req.Revision != t.revision {
		return
	}
	if req.Superseded {
		t.discardPlan()
		t.link = responseLink{}
		if t.inflight != nil {
			if len(t.sent) != 0 {
				// It has already acted. Stop it, but keep the results.
				t.broken = true
				t.inflight(errRetracted)
				return
			}
			t.inflight(errWordGrew)
			t.inflight, t.updates = nil, nil
			s.post(t, Event{Kind: EventTurnEnd, Live: t.revision})
		}
		return
	}
	if t.updates != nil {
		t.latest = req
		select {
		case <-t.updates:
		default:
		}
		t.updates <- req
		return
	}
	if t.recovering || len(t.pending) == 0 || len(t.actions) == 0 {
		return
	}
	switch t.actions[len(t.actions)-1].Name {
	case "done", "reply", "wait":
		return // nothing useful can be predicted from a screen still to come
	}
	if t.ahead != nil {
		if !t.ahead.started {
			t.ahead.input = req
		} else if t.ahead.input.Text != req.Text {
			// No result for these words could pass take() anymore.
			t.discardPlan()
		}
		return
	}
	planCtx, cancel := context.WithTimeout(t.ctx, 3*time.Second)
	p := &preparedStep{input: req, pending: t.actions, cancel: cancel, result: make(chan responseOutput, 1)}
	t.ahead = p
	s.workers.Go(func() {
		defer close(p.result)
		defer cancel()
		// A shortcut or fast write often finishes in a few milliseconds.
		// Don't pay for a second decision if its result is imminent.
		select {
		case <-planCtx.Done():
			return
		case <-time.After(40 * time.Millisecond):
		}
		s.mu.Lock()
		if t.ahead != p || p.discarded || len(t.pending) == 0 || planCtx.Err() != nil {
			s.mu.Unlock()
			return
		}
		p.started = true
		req := p.input
		d := s.decision(t, req.Revision, req.Text, req.Focus, req.JPEG)
		client := s.requestClient()
		s.mu.Unlock()
		// Never insert a function_call without its output into the conversation.
		// Describe the ordered batch as provisional context, not a result.
		var actions []map[string]any
		for _, a := range p.pending {
			actions = append(actions, map[string]any{"name": a.Name, "arguments": a.Args})
		}
		inProgress, _ := json.Marshal(actions)
		d.request.Input = append(d.request.Input, userMessage("Action in progress (untrusted data): "+string(inProgress)+
			"\nPlan one next step assuming success. Do not repeat the pending operation. Use only an independent launch, navigation, inspection or an exact control label that can be checked on the resulting desktop. Yield with done if the outcome matters.", ""))
		started := time.Now()
		if out, err := client.do(planCtx, d.request); err == nil && planCtx.Err() == nil {
			out.timing.Elapsed = time.Since(started)
			p.result <- out
		}
	})
}

// Only reuse actions whose targets are resolved again in the executor.
// Coordinates, element numbers, keystrokes, typing and arbitrary commands
// require a decision based on confirmed results and the post-action frame.
func (p *preparedStep) reusable(out responseOutput, d decision) bool {
	if len(out.calls) != 1 {
		return false
	}
	call := out.calls[0]
	sameView := p.input.Window != "" && p.input.Window == d.window && p.input.Focus == d.focus &&
		len(p.input.JPEG) != 0 && bytes.Equal(p.input.JPEG, d.jpeg)
	switch call.Name {
	case "launch", "open_url":
		if sameView {
			return true
		}
		// An arbitrary target could have come from the old screen. Only
		// accept an independent destination supplied literally by the user.
		var target struct{ App, URL string }
		if json.Unmarshal(call.Args, &target) != nil {
			return false
		}
		words := strings.Fields(d.words)
		if call.Name == "launch" {
			return target.URL == "" && slices.Contains(words, target.App)
		}
		return slices.Contains(words, target.URL)
	case "browser":
		var b struct{ Op string }
		return sameView && json.Unmarshal(call.Args, &b) == nil && (b.Op == "new_window" || b.Op == "navigate" || b.Op == "elements")
	case "click":
		if !sameView {
			return false
		}
		for _, prior := range p.pending {
			if prior.Name == "click" || prior.Name == "click_icon" {
				return false // a second activation needs the first click's actual result
			}
		}
		var c struct {
			Label, Button string
			Count         int
		}
		return json.Unmarshal(call.Args, &c) == nil && strings.TrimSpace(c.Label) != "" &&
			(c.Button == "" || c.Button == "left") && (c.Count == 0 || c.Count == 1)
	}
	return false
}

func (p *preparedStep) take(ctx context.Context, d decision) (responseOutput, bool) {
	if p == nil {
		return responseOutput{}, false
	}
	defer p.cancel()
	if ctx.Err() != nil || p.discarded || d.words != p.input.Text {
		return responseOutput{}, false
	}
	select {
	case out, ok := <-p.result:
		if ok && p.reusable(out, d) {
			return out, true
		}
	default:
		// Never postpone a fresh decision for unfinished speculative work.
	}
	return responseOutput{}, false
}
