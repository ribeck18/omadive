// Package llm is a small, fast OpenRouter (OpenAI-compatible) chat client:
// streaming SSE, function tools, prompt-cache hints, and a connection that is
// kept warm with HTTP/2 pings so the first request of a task skips DNS, TCP
// and TLS setup.
package llm

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ---- wire types ----

type CacheControl struct {
	Type string `json:"type"`
}

var Ephemeral = &CacheControl{Type: "ephemeral"}

type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

type Part struct {
	Type         string        `json:"type"` // text | image_url
	Text         string        `json:"text,omitempty"`
	ImageURL     *ImageURL     `json:"image_url,omitempty"`
	CacheControl *CacheControl `json:"cache_control,omitempty"`
}

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

type Message struct {
	Role             string            `json:"role"`
	Content          any               `json:"content"` // string or []Part
	ToolCalls        []ToolCall        `json:"tool_calls,omitempty"`
	ToolCallID       string            `json:"tool_call_id,omitempty"`
	ReasoningDetails []json.RawMessage `json:"reasoning_details,omitempty"`
}

type FunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type Tool struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

type Reasoning struct {
	Effort  string `json:"effort,omitempty"`
	Enabled *bool  `json:"enabled,omitempty"`
	Exclude bool   `json:"exclude,omitempty"`
}

type Provider struct {
	Sort           string   `json:"sort,omitempty"`
	Order          []string `json:"order,omitempty"` // provider slugs to try first, e.g. ["anthropic"]
	AllowFallbacks *bool    `json:"allow_fallbacks,omitempty"`
}

type usageOpt struct {
	Include bool `json:"include"`
}

type Request struct {
	Model      string     `json:"model"`
	Messages   []Message  `json:"messages"`
	Tools      []Tool     `json:"tools,omitempty"`
	ToolChoice any        `json:"tool_choice,omitempty"`
	MaxTokens  int        `json:"max_tokens,omitempty"`
	Reasoning  *Reasoning `json:"reasoning,omitempty"`
	Provider   *Provider  `json:"provider,omitempty"`
	Stream     bool       `json:"stream"`
	Usage      *usageOpt  `json:"usage,omitempty"`
}

type Usage struct {
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	Cost             float64 `json:"cost"`
	PromptDetails    struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

// Result is the assembled response.
type Result struct {
	Content          string
	ToolCalls        []ToolCall
	ReasoningDetails []json.RawMessage
	FinishReason     string
	Usage            Usage
	Model            string
	Provider         string        // upstream provider OpenRouter routed to
	FirstToken       time.Duration // time to first streamed delta
	Total            time.Duration
}

// Handler receives streaming deltas. Any field may be nil.
type Handler struct {
	OnText     func(delta string)
	OnToolArgs func(index int, name, fragment string)
}

// APIError is a non-2xx response.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("openrouter: HTTP %d: %s", e.Status, truncate(e.Body, 400))
}

// ---- client ----

type Client struct {
	BaseURL string
	Key     string
	Referer string
	Title   string
	http    *http.Client

	mu       sync.Mutex
	lastWarm time.Time
	slugs    map[string]string // provider display name (lower case) -> slug
}

func New(baseURL, key string) *Client {
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        8,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     0, // never drop the warm connection for idleness
		TLSHandshakeTimeout: 5 * time.Second,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: 20 * time.Second, // ping an idle connection so it stays open
			PingTimeout:     10 * time.Second,
		},
	}
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Key:     key,
		Referer: "https://github.com/ribeck18/omadive",
		Title:   "Omadive",
		http:    &http.Client{Transport: tr},
	}
}

func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("HTTP-Referer", c.Referer)
	req.Header.Set("X-Title", c.Title)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// KeyInfo is OpenRouter's GET /key response (trimmed).
type KeyInfo struct {
	Label      string   `json:"label"`
	Usage      float64  `json:"usage"`
	Limit      *float64 `json:"limit"`
	IsFreeTier bool     `json:"is_free_tier"`
}

// Warm opens (or refreshes) the pooled connection with a tiny authenticated
// request, and validates the key at the same time.
func (c *Client) Warm(ctx context.Context) (*KeyInfo, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/key", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode/100 != 2 {
		return nil, &APIError{Status: resp.StatusCode, Body: string(b)}
	}
	var wrap struct {
		Data KeyInfo `json:"data"`
	}
	_ = json.Unmarshal(b, &wrap)
	c.mu.Lock()
	c.lastWarm = time.Now()
	c.mu.Unlock()
	return &wrap.Data, nil
}

// KeepWarm re-warms the connection periodically until ctx ends.
func (c *Client) KeepWarm(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.mu.Lock()
			recent := time.Since(c.lastWarm) < every/2
			c.mu.Unlock()
			if recent {
				continue
			}
			wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, _ = c.Warm(wctx)
			cancel()
		}
	}
}

// Touch records that the connection was just used (skips the next keepalive).
func (c *Client) touch() {
	c.mu.Lock()
	c.lastWarm = time.Now()
	c.mu.Unlock()
}

// Stream sends a streaming chat request and assembles the result while
// forwarding deltas to h.
func (c *Client) Stream(ctx context.Context, r Request, h Handler) (*Result, error) {
	r.Stream = true
	r.Usage = &usageOpt{Include: true}
	body, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	req, err := c.newRequest(ctx, http.MethodPost, "/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	c.touch()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		return nil, &APIError{Status: resp.StatusCode, Body: string(b)}
	}
	res, err := parseSSE(resp.Body, h, start)
	if res != nil {
		res.Total = time.Since(start)
	}
	return res, err
}

type sseChunk struct {
	Model    string `json:"model"`
	Provider string `json:"provider"`
	Choices  []struct {
		Delta struct {
			Content          string            `json:"content"`
			ToolCalls        []toolCallDelta   `json:"tool_calls"`
			ReasoningDetails []json.RawMessage `json:"reasoning_details"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage"`
	Error *struct {
		Code    any    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type toolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func parseSSE(body io.Reader, h Handler, start time.Time) (*Result, error) {
	res := &Result{}
	var content strings.Builder
	type acc struct {
		id, name string
		args     strings.Builder
	}
	var calls []*acc
	var reasoning reasoningAcc

	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 || line[0] == ':' { // blank or keepalive comment
			continue
		}
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		data := bytes.TrimSpace(line[5:])
		if bytes.Equal(data, []byte("[DONE]")) {
			break
		}
		var ch sseChunk
		if err := json.Unmarshal(data, &ch); err != nil {
			continue
		}
		if ch.Error != nil {
			return res, fmt.Errorf("openrouter stream error: %s", ch.Error.Message)
		}
		if ch.Model != "" {
			res.Model = ch.Model
		}
		if ch.Provider != "" {
			res.Provider = ch.Provider
		}
		if ch.Usage != nil {
			res.Usage = *ch.Usage
		}
		for _, choice := range ch.Choices {
			d := choice.Delta
			if res.FirstToken == 0 && (d.Content != "" || len(d.ToolCalls) > 0) {
				res.FirstToken = time.Since(start)
			}
			if d.Content != "" {
				content.WriteString(d.Content)
				if h.OnText != nil {
					h.OnText(d.Content)
				}
			}
			for _, tc := range d.ToolCalls {
				for len(calls) <= tc.Index {
					calls = append(calls, &acc{})
				}
				a := calls[tc.Index]
				if tc.ID != "" {
					a.id = tc.ID
				}
				if tc.Function.Name != "" {
					a.name += tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					a.args.WriteString(tc.Function.Arguments)
					if h.OnToolArgs != nil {
						h.OnToolArgs(tc.Index, a.name, tc.Function.Arguments)
					}
				}
			}
			for _, rd := range d.ReasoningDetails {
				reasoning.add(rd)
			}
			if choice.FinishReason != nil {
				res.FinishReason = *choice.FinishReason
			}
		}
	}
	if err := sc.Err(); err != nil {
		return res, err
	}
	res.Content = content.String()
	for i, a := range calls {
		id := a.id
		if id == "" {
			id = fmt.Sprintf("call_%d", i)
		}
		res.ToolCalls = append(res.ToolCalls, ToolCall{ID: id, Type: "function", Function: FunctionCall{Name: a.name, Arguments: a.args.String()}})
	}
	res.ReasoningDetails = reasoning.result()
	return res, nil
}

// reasoningAcc merges streamed reasoning_details fragments by index so they
// can be passed back on the assistant message (keeps thinking continuity for
// models that reason, e.g. the escalation model).
type reasoningAcc struct {
	items []map[string]any
}

func (r *reasoningAcc) add(raw json.RawMessage) {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	idx := len(r.items)
	if v, ok := m["index"].(float64); ok {
		idx = int(v)
	}
	for len(r.items) <= idx {
		r.items = append(r.items, nil)
	}
	cur := r.items[idx]
	if cur == nil {
		r.items[idx] = m
		return
	}
	for k, v := range m {
		switch k {
		case "text", "summary", "data":
			if s, ok := v.(string); ok {
				prev, _ := cur[k].(string)
				cur[k] = prev + s
			}
		default:
			if v != nil && v != "" {
				cur[k] = v
			}
		}
	}
}

func (r *reasoningAcc) result() []json.RawMessage {
	var out []json.RawMessage
	for _, m := range r.items {
		if m == nil {
			continue
		}
		b, err := json.Marshal(m)
		if err == nil {
			out = append(out, b)
		}
	}
	return out
}

// IsReasoningRejection reports whether err looks like the provider refusing
// the reasoning settings, so the caller can retry with different ones.
func IsReasoningRejection(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 400 {
		return false
	}
	b := strings.ToLower(ae.Body)
	return strings.Contains(b, "reasoning") || strings.Contains(b, "thinking") || strings.Contains(b, "effort")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// Text is a convenience text part.
func Text(s string) Part { return Part{Type: "text", Text: s} }

// JPEG is a data-URL image part.
func JPEG(b64 string) Part {
	return Part{Type: "image_url", ImageURL: &ImageURL{URL: "data:image/jpeg;base64," + b64}}
}
