package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"
)

// Decision models (OpenRouter /decisions, e.g. typesafe/jev-1.16) answer
// questions about an input with probabilities instead of text.

// Question is one decision to make about the state.
type Question struct {
	Type         string            `json:"type"` // noul (yes/no probability) | choice | score
	Instructions string            `json:"instructions,omitempty"`
	Criteria     map[string]string `json:"criteria,omitempty"` // noul: {"true": ..., "false": ...}; choice: option -> description
}

// DecisionRequest is the /decisions request body.
type DecisionRequest struct {
	Model     string              `json:"model"`
	State     any                 `json:"state"`
	Questions map[string]Question `json:"questions"`
}

// Answer is one answer. Type is "refusal" when the model declined.
type Answer struct {
	Type          string             `json:"type"`
	Noul          *float64           `json:"noul,omitempty"`
	Choice        string             `json:"choice,omitempty"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	Confidence    *float64           `json:"confidence,omitempty"`
}

// DecisionResult is the /decisions response.
type DecisionResult struct {
	Model   string            `json:"model"`
	Answers map[string]Answer `json:"answers"`
	Usage   struct {
		InputTokens int     `json:"input_tokens"`
		Cost        float64 `json:"cost"`
	} `json:"usage"`
	Elapsed time.Duration `json:"-"`
}

// Decide calls the decisions endpoint.
func (c *Client) Decide(ctx context.Context, r DecisionRequest) (*DecisionResult, error) {
	body, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	t0 := time.Now()
	req, err := c.newRequest(ctx, http.MethodPost, "/decisions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return nil, &APIError{Status: resp.StatusCode, Body: string(b)}
	}
	var out DecisionResult
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	out.Elapsed = time.Since(t0)
	return &out, nil
}

// Prob returns a noul answer's probability, or false when it is missing or refused.
func (r *DecisionResult) Prob(id string) (float64, bool) {
	if r == nil {
		return 0, false
	}
	a, ok := r.Answers[id]
	if !ok || a.Type == "refusal" || a.Noul == nil {
		return 0, false
	}
	return *a.Noul, true
}
