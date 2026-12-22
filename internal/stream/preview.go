package stream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

type previewState struct {
	seq  atomic.Uint64
	mu   sync.Mutex
	wait map[string]chan previewResult
	// Only the socket reader touches ids. Keep filtering late responses
	// after the caller has stopped waiting, including after a new utterance.
	ids map[string]string
}

type previewResult struct {
	name string
	args json.RawMessage
	err  error
}

const previewPrefix = "omadive_check_"

func (s *openAISession) Preview(ctx context.Context, req PreviewRequest) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := &s.previewState
	id := previewPrefix + strconv.FormatUint(p.seq.Add(1), 10)
	ch := make(chan previewResult, 1)
	p.mu.Lock()
	if p.wait == nil {
		p.wait = make(map[string]chan previewResult)
	}
	p.wait[id] = ch
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.wait, id)
		p.mu.Unlock()
	}()

	content := []map[string]string{{"type": "input_text", "text": req.Text}}
	if len(req.JPEG) != 0 {
		content = append(content, map[string]string{
			"type": "input_image", "image_url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(req.JPEG),
		})
	}
	// A cancelled write closes coder/websocket. Bind the write to the
	// socket's lifetime so interrupting a preview cannot lose final audio.
	err := s.send(s.ctx, map[string]any{
		"type": "response.create", "event_id": id,
		"response": map[string]any{
			"conversation": "none", "output_modalities": []string{"text"},
			"metadata":     map[string]string{"omadive_check": id},
			"instructions": req.Instructions, "max_output_tokens": 96,
			"input": []any{map[string]any{"type": "message", "role": "user", "content": content}},
			"tools": []any{map[string]any{
				"type": "function", "name": req.Tool.Name,
				"description": req.Tool.Description, "parameters": req.Tool.Parameters,
			}},
		},
	})
	if err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	case result := <-ch:
		if result.err != nil {
			return nil, result.err
		}
		if result.name != req.Tool.Name || !json.Valid(result.args) {
			return nil, errors.New("no verified preview result")
		}
		return result.args, nil
	}
}

// Realtime interleaves default and out-of-band response events. Match the
// server's response ID after response.created. Only completed responses
// with exactly one matching call may supply a provisional answer.
func (s *openAISession) handlePreview(b []byte) bool {
	p := &s.previewState
	if p.seq.Load() == 0 || (len(p.ids) == 0 && !bytes.Contains(b, []byte(previewPrefix))) {
		return false
	}
	var e struct {
		Type       string
		ResponseID string `json:"response_id"`
		Error      struct {
			EventID string `json:"event_id"`
			Code    string
		}
		Response struct {
			ID, Status string
			Metadata   struct {
				Check string `json:"omadive_check"`
			}
			Output []struct{ Type, Status, Name, Arguments string }
		}
	}
	if json.Unmarshal(b, &e) != nil {
		return false
	}
	r := e.Response
	id := r.Metadata.Check
	var result previewResult
	switch e.Type {
	case "error":
		id = e.Error.EventID
		if !strings.HasPrefix(id, previewPrefix) {
			return false
		}
		result.err = errors.New("OpenAI preview rejected: " + e.Error.Code)
	case "response.created":
		if !strings.HasPrefix(id, previewPrefix) || r.ID == "" {
			return false
		}
		if p.ids == nil {
			p.ids = make(map[string]string)
		}
		p.ids[r.ID] = id
		return true
	case "response.done":
		if known := p.ids[r.ID]; known != "" {
			id = known
			delete(p.ids, r.ID)
		}
		if !strings.HasPrefix(id, previewPrefix) {
			return false
		}
		if r.Status == "completed" && len(r.Output) == 1 {
			out := r.Output[0]
			if out.Type == "function_call" && (out.Status == "completed" || out.Status == "") {
				result.name, result.args = out.Name, json.RawMessage(out.Arguments)
			}
		}
	default:
		return p.ids[e.ResponseID] != ""
	}
	p.mu.Lock()
	if ch := p.wait[id]; ch != nil {
		delete(p.wait, id)
		ch <- result
	}
	p.mu.Unlock()
	return true
}
