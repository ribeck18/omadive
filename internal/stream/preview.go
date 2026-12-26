package stream

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Previewer asks a single question without adding the input or answer to
// the conversation. An answer is data for the caller to validate locally.
// It never authorizes a tool, a follow-up, playback or a conversation turn.
type Previewer interface {
	Preview(ctx context.Context, req PreviewRequest) (json.RawMessage, error)
}

type PreviewRequest struct {
	Instructions string
	Text         string
	JPEG         []byte
	Tool         ToolDecl
}

// A verification call has a separate request body with no conversation,
// desktop actions or tool continuation. Its output never enters Events.
func (s *openAISession) Preview(ctx context.Context, req PreviewRequest) (json.RawMessage, error) {
	if len(req.JPEG) > 160<<10 || len(req.Text) > 4096 {
		return nil, errors.New("preview exceeds input limit")
	}
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	client := s.requestClient()
	effort := "low"
	if client.openRouter {
		effort = normalizeOpenRouterEffort(client.reasoning, fastEffortNone)
	}
	body := client.request(req.Instructions, effort, []ToolDecl{req.Tool})
	body.Input = []any{userMessage(req.Text, imageURL(req.JPEG))}
	body.ToolChoice = "required"
	start := time.Now()
	out, err := client.do(pctx, body)
	elapsed := time.Since(start)
	// A completed HTTP response can win the race with transport shutdown.
	// A cancelled verification must never confirm a queued click.
	if err == nil {
		if cerr := pctx.Err(); cerr != nil {
			err = cerr
		} else if serr := s.ctx.Err(); serr != nil {
			err = serr
		} else if len(out.calls) != 1 || out.calls[0].Name != req.Tool.Name {
			err = errors.New("unexpected preview response")
		}
	}
	s.reportPreviewDecision(pctx, elapsed, effort, body.Model, out, err)
	if err != nil {
		return nil, err
	}
	return out.calls[0].Args, nil
}

// reportPreviewDecision records safe billable telemetry for close-up checks
// only in fast-loop mode, leaving legacy session OnDecision counts untouched.
func (s *openAISession) reportPreviewDecision(ctx context.Context, elapsed time.Duration, requestedEffort, requestedModel string, out responseOutput, err error) {
	if !s.FastLoop() || s.onDecision == nil {
		return
	}
	m := out.timing
	m.Transport = "preview"
	m.Planning = "none"
	m.Elapsed = elapsed
	m.Words = ""
	if m.Effort == "" || m.Effort == "unspecified" {
		m.Effort = requestedEffort
	}
	if m.ServiceTier == "" {
		m.ServiceTier = "unspecified"
	}
	if s.client.openRouter && m.Model == "" {
		m.Model = requestedModel
	}
	for _, call := range out.calls {
		m.Calls = append(m.Calls, call.Name)
	}
	switch {
	case ctx.Err() != nil || s.ctx.Err() != nil:
		m.Outcome, m.Reason = "cancelled", "session ended"
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
			m.Reason = redactKey(cause, s.client.key).Error()
		} else if cause := context.Cause(s.ctx); cause != nil && !errors.Is(cause, context.Canceled) {
			m.Reason = redactKey(cause, s.client.key).Error()
		}
	case err != nil:
		m.Outcome, m.Reason = "failed", redactKey(err, s.client.key).Error()
	default:
		m.Outcome = "completed"
	}
	s.onDecision(m)
}
