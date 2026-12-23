package stream

import (
	"context"
	"encoding/json"
	"errors"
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
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	body := s.client.request(req.Instructions, "low", []ToolDecl{req.Tool})
	body.Input = []any{userMessage(req.Text, imageURL(req.JPEG))}
	body.ToolChoice = "required"
	out, err := s.client.do(ctx, body)
	if err != nil {
		return nil, err
	}
	// A completed HTTP response can win the race with transport shutdown.
	// A cancelled verification must never confirm a queued click.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if len(out.calls) != 1 || out.calls[0].Name != req.Tool.Name {
		return nil, errors.New("unexpected preview response")
	}
	return out.calls[0].Args, nil
}
