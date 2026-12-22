package stream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const terraModel = "gpt-6.1-terra"

type responsesClient struct {
	endpoint, key, model string
	fast                 bool
}

func newResponsesClient(endpoint string, cfg SessionConfig) responsesClient {
	if endpoint == "" {
		endpoint = "https://api.openai.com/v1/responses"
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" || strings.HasPrefix(model, "gpt-realtime") {
		model = terraModel
	}
	return responsesClient{endpoint: endpoint, key: cfg.APIKey, model: model, fast: cfg.OpenAIFastMode}
}

// The same authenticated HTTP transport can serve independent preview and
// desktop requests. A redirect must never forward their contents or API key.
var responsesHTTP = &http.Client{
	Timeout:       45 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type responseTool struct {
	Type string `json:"type"`
	// Responses defaults to strict schemas, but desktop tools have optional fields.
	Strict bool `json:"strict"`
	ToolDecl
}

type responseRequest struct {
	Model        string            `json:"model"`
	ServiceTier  string            `json:"service_tier,omitempty"`
	Instructions string            `json:"instructions"`
	Input        []any             `json:"input"`
	Reasoning    map[string]string `json:"reasoning"`
	Tools        []responseTool    `json:"tools,omitempty"`
	ToolChoice   string            `json:"tool_choice,omitempty"`
	Include      []string          `json:"include,omitempty"`
	Store        bool              `json:"store"`
}

func (c responsesClient) request(prompt, effort string, tools []ToolDecl) responseRequest {
	req := responseRequest{Model: c.model, Instructions: prompt, Reasoning: map[string]string{"effort": effort}}
	if c.fast {
		req.ServiceTier = "fast"
	}
	for _, tool := range tools {
		req.Tools = append(req.Tools, responseTool{Type: "function", ToolDecl: tool})
	}
	return req
}

func imageURL(jpeg []byte) string {
	if len(jpeg) == 0 {
		return ""
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpeg)
}

func userMessage(text, frame string) any {
	parts := []map[string]string{}
	if text != "" {
		parts = append(parts, map[string]string{"type": "input_text", "text": text})
	}
	if frame != "" {
		parts = append(parts, map[string]string{"type": "input_image", "image_url": frame, "detail": "high"})
	}
	return map[string]any{"role": "user", "content": parts}
}

type responseOutput struct {
	items   []json.RawMessage
	calls   []Event
	text    string
	link    responseLink
	timing  DecisionTiming
	applied string // newer wording actually used by an automatic continuation
}

// A socket can continue from completed output without replaying the entire
// desktop history. The stateless HTTP request is always self-contained.
type responseLink struct {
	id      string
	depth   int
	results []any
	words   string
	jpeg    []byte
	final   bool // the final wording has already been confirmed on this chain
}

type responseData struct {
	ID, Status  string
	ServiceTier string `json:"service_tier"`
	Error       struct{ Code, Type string }
	Output      []json.RawMessage
	Incomplete  struct{ Reason string } `json:"incomplete_details"`
}

func (c responsesClient) do(ctx context.Context, body responseRequest) (responseOutput, error) {
	var out responseOutput
	b, err := json.Marshal(body)
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(b))
	if err != nil {
		return out, errors.New("invalid Responses endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := responsesHTTP.Do(req)
	if err != nil {
		return out, redactKey(err, c.key)
	}
	defer resp.Body.Close()
	var data responseData
	// Never send error bodies (which can quote user input) to the daemon log.
	err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&data)
	if resp.StatusCode != http.StatusOK || data.Error.Code != "" {
		code := data.Error.Code
		if code == "" {
			code = data.Error.Type
		}
		return out, redactKey(fmt.Errorf("OpenAI Responses HTTP %d %s", resp.StatusCode, code), c.key)
	}
	if err != nil {
		return out, fmt.Errorf("OpenAI Responses: %w", err)
	}
	return data.validated()
}

func (data responseData) validated() (responseOutput, error) {
	var out responseOutput
	if data.Status != "completed" || data.Error.Code != "" {
		return out, fmt.Errorf("OpenAI Responses: response %q was not completed", data.Status)
	}
	// Only log known tier names. A Fast request can run at Standard rates.
	switch data.ServiceTier {
	case "default", "fast", "priority", "scale", "flex", "auto":
		out.timing.ServiceTier = data.ServiceTier
	default:
		out.timing.ServiceTier = "unspecified"
	}
	// Validate the entire batch before any desktop action is exposed.
	seen := make(map[string]bool)
	for _, raw := range data.Output {
		var item struct {
			Type, Status, Name, Arguments string
			CallID                        string `json:"call_id"`
			Content                       []struct{ Type, Text, Refusal string }
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return out, err
		}
		switch item.Type {
		case "function_call":
			if item.Status != "" && item.Status != "completed" || item.CallID == "" || seen[item.CallID] || item.Name == "" || !json.Valid([]byte(item.Arguments)) {
				return out, errors.New("invalid or incomplete Responses function call")
			}
			seen[item.CallID] = true
			out.calls = append(out.calls, Event{Kind: EventToolCall, ID: item.CallID, Name: item.Name, Args: json.RawMessage(item.Arguments)})
		case "message":
			for _, part := range item.Content {
				switch part.Type {
				case "output_text":
					out.text += part.Text
				case "refusal":
					out.text += part.Refusal
				}
			}
		case "reasoning": // Echo encrypted reasoning with its tool calls on stateless requests.
		default:
			return out, errors.New("unexpected Responses output item")
		}
	}
	out.items = data.Output
	return out, nil
}

// Validation uses synthetic text only. No screen, microphone audio or desktop
// preferences are needed to check that the selected model accepts our tools.
func (c responsesClient) validate(ctx context.Context, tools []ToolDecl) error {
	req := c.request("Reply only OK.", "low", tools)
	req.ToolChoice = "none"
	req.Input = []any{userMessage("Connection check.", "")}
	_, err := c.do(ctx, req)
	return err
}
