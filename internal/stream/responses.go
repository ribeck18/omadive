package stream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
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

// A response that is still being written may take any amount of time. Only
// silence means that the connection is dead.
var responseIdle = 20 * time.Second

var errResponseIdle = errors.New("OpenAI Responses stopped sending")

// Limited by responseIdle instead of a total timeout.
var streamHTTP = &http.Client{CheckRedirect: responsesHTTP.CheckRedirect}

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

	// Calls handed to the sink before the response ended, in order. On an
	// error after that, nothing may be retried. A streamed type call still
	// open at the end is returned in open for the caller to finish.
	begun []Event
	open  *TextStream
	first time.Duration // until the first call or typed text
}

// callSink receives tool calls while the response is still being generated.
// Neither method blocks. A nil sink waits for the complete response.
type callSink interface {
	// call delivers a complete call as soon as another one follows it.
	// The last call of a response is only returned in responseOutput.
	call(Event)
	// typing opens a type call at its first text. A nil stream declines,
	// and the call is then returned with the complete response.
	typing(id string) *TextStream
}

// A socket can continue from completed output without replaying the entire
// desktop history. The stateless HTTP request is always self-contained.
type responseLink struct {
	id      string
	depth   int
	results []any
	words   string
	memory  uint64 // version of the earlier requests on this chain
	jpeg    []byte
	final   bool // the final wording has already been confirmed on this chain
}

type responseUsage struct {
	InputTokens        *int `json:"input_tokens"`
	OutputTokens       *int `json:"output_tokens"`
	TotalTokens        *int `json:"total_tokens"`
	InputTokensDetails *struct {
		CachedTokens     *int `json:"cached_tokens"`
		CacheWriteTokens *int `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails *struct {
		ReasoningTokens *int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

type responseData struct {
	ID, Status  string
	ServiceTier string `json:"service_tier"`
	Reasoning   *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
	Usage      *responseUsage `json:"usage"`
	Error      struct{ Code, Type string }
	Output     []json.RawMessage
	Incomplete struct{ Reason string } `json:"incomplete_details"`
}

func (c responsesClient) do(ctx context.Context, body responseRequest) (responseOutput, error) {
	var out responseOutput
	b, err := json.Marshal(body)
	if err != nil {
		return out, err
	}
	resp, err := c.post(ctx, responsesHTTP, b)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	data, err := c.decode(resp)
	if err != nil {
		return out, err
	}
	return data.validated()
}

func (c responsesClient) post(ctx context.Context, client *http.Client, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid Responses endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, redactKey(err, c.key)
	}
	return resp, nil
}

// decode reads a complete response that was not streamed.
func (c responsesClient) decode(resp *http.Response) (responseData, error) {
	var data responseData
	// Never send error bodies (which can quote user input) to the daemon log.
	err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&data)
	if resp.StatusCode != http.StatusOK || data.Error.Code != "" {
		code := data.Error.Code
		if code == "" {
			code = data.Error.Type
		}
		return data, redactKey(fmt.Errorf("OpenAI Responses HTTP %d %s", resp.StatusCode, code), c.key)
	}
	if err != nil {
		return data, fmt.Errorf("OpenAI Responses: %w", err)
	}
	return data, nil
}

// stream is do with calls handed to the sink as they are written. Once
// out.begun is set, the caller must not repeat the request.
func (c responsesClient) stream(ctx context.Context, body responseRequest, sink callSink) (out responseOutput, err error) {
	b, err := json.Marshal(struct {
		responseRequest
		Stream bool `json:"stream"`
	}{body, true})
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	idle := time.AfterFunc(responseIdle, func() { cancel(errResponseIdle) })
	defer idle.Stop()
	calls := newCallReader(sink)
	defer func() {
		calls.report(&out)
		if err != nil && errors.Is(context.Cause(ctx), errResponseIdle) {
			err = errResponseIdle
		}
	}()
	resp, err := c.post(ctx, streamHTTP, b)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		data, err := c.decode(resp)
		if err != nil {
			return out, err
		}
		return calls.complete(data)
	}
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(nil, 8<<20)
	var data []byte
	for lines.Scan() {
		if line := lines.Bytes(); len(line) != 0 {
			if field, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				data = append(append(data, field...), '\n')
			}
			continue
		}
		if len(data) == 0 {
			continue // a comment keeps the connection open, but is no progress
		}
		idle.Reset(responseIdle)
		var e responseEvent
		err := json.Unmarshal(data, &e)
		data = data[:0]
		if err != nil {
			return out, errors.New("OpenAI Responses: malformed event")
		}
		switch e.Type {
		case "response.completed":
			return calls.complete(e.Response)
		case "response.incomplete":
			return out, fmt.Errorf("%w: incomplete response", errInvalidOutput)
		case "response.failed", "error":
			code := e.Response.Error.Code
			if code == "" {
				code = e.Code
			}
			return out, redactKey(fmt.Errorf("OpenAI Responses failed %s", code), c.key)
		}
		if err := calls.event(e); err != nil {
			return out, err
		}
	}
	if err := lines.Err(); err != nil {
		return out, redactKey(err, c.key)
	}
	return out, errors.New("OpenAI Responses: stream ended early")
}

type responseItem struct {
	Type, Status, Name, Arguments string
	CallID                        string `json:"call_id"`
	Content                       []struct{ Type, Text, Refusal string }
}

var errBadCall = errors.New("invalid or incomplete Responses function call")

func (item responseItem) call() (Event, error) {
	if item.Status != "" && item.Status != "completed" || item.CallID == "" || item.Name == "" || !json.Valid([]byte(item.Arguments)) {
		return Event{}, errBadCall
	}
	return Event{Kind: EventToolCall, ID: item.CallID, Name: item.Name, Args: json.RawMessage(item.Arguments)}, nil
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
	// Only log known reasoning effort levels.
	var effort string
	if data.Reasoning != nil {
		effort = data.Reasoning.Effort
	}
	switch effort {
	case "none", "minimal", "low", "medium", "high", "xhigh":
		out.timing.Effort = effort
	default:
		out.timing.Effort = "unspecified"
	}
	if u := data.Usage; u != nil {
		out.timing.InputTokens = observedCount(u.InputTokens)
		out.timing.OutputTokens = observedCount(u.OutputTokens)
		out.timing.TotalTokens = observedCount(u.TotalTokens)
		if u.InputTokensDetails != nil {
			out.timing.CachedTokens = observedCount(u.InputTokensDetails.CachedTokens)
			out.timing.CacheWriteTokens = observedCount(u.InputTokensDetails.CacheWriteTokens)
		}
		if u.OutputTokensDetails != nil {
			out.timing.ReasoningTokens = observedCount(u.OutputTokensDetails.ReasoningTokens)
		}
	}
	// Validate the entire batch before any desktop action is exposed.
	seen := make(map[string]bool)
	for _, raw := range data.Output {
		var item responseItem
		if err := json.Unmarshal(raw, &item); err != nil {
			return out, err
		}
		switch item.Type {
		case "function_call":
			call, err := item.call()
			if err != nil {
				return out, err
			}
			if seen[call.ID] {
				return out, errBadCall
			}
			seen[call.ID] = true
			out.calls = append(out.calls, call)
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

func observedCount(n *int) *int {
	if n == nil || *n < 0 {
		return nil
	}
	v := *n
	return &v
}

// callReader turns the events of one response into calls for the sink. Both
// transports share it. Without a sink it only validates the final output.
type callReader struct {
	sink  callSink
	sent  time.Time
	hold  time.Time // a steer may still replace this response
	queue []*partialCall
	seen  map[string]bool
	begun []Event
	open  *TextStream
	first time.Duration
}

type partialCall struct {
	index   int
	call    Event // arguments are set once complete
	text    textField
	decoded string
	pending string // decoded, not yet appended
	stream  *TextStream
	plain   bool // the sink wants this type call in one piece
	end     TextEnd
}

func newCallReader(sink callSink) *callReader {
	return &callReader{sink: sink, sent: time.Now(), seen: make(map[string]bool)}
}

// restart reads the response that replaces this one after a steer.
func (r *callReader) restart() *callReader {
	next := newCallReader(r.sink)
	next.sent = r.sent
	return next
}

// report keeps what has already been handed over on every way out.
func (r *callReader) report(out *responseOutput) {
	out.begun, out.open, out.first = r.begun, r.open, r.first
}

// busy reports whether the model has started to write a call.
func (r *callReader) busy() bool { return len(r.queue) != 0 || len(r.begun) != 0 }

func (r *callReader) event(e responseEvent) error {
	if r.sink == nil {
		return nil
	}
	i := slices.IndexFunc(r.queue, func(c *partialCall) bool { return c.index == e.OutputIndex })
	switch e.Type {
	case "response.output_item.added", "response.output_item.done":
		var item responseItem
		if err := json.Unmarshal(e.Item, &item); err != nil {
			return fmt.Errorf("%w: %w", errInvalidOutput, err)
		}
		if item.Type != "function_call" {
			return nil
		}
		if i < 0 {
			if item.CallID == "" || item.Name == "" || r.seen[item.CallID] {
				return fmt.Errorf("%w: %w", errInvalidOutput, errBadCall)
			}
			r.seen[item.CallID] = true
			i = len(r.queue)
			r.queue = append(r.queue, &partialCall{index: e.OutputIndex, call: Event{Kind: EventToolCall, ID: item.CallID, Name: item.Name}})
		}
		if e.Type == "response.output_item.done" {
			call, err := item.call()
			if err == nil && (call.ID != r.queue[i].call.ID || call.Name != r.queue[i].call.Name) {
				err = errBadCall
			}
			if err == nil {
				err = r.queue[i].finish(call.Args)
			}
			if err != nil {
				return fmt.Errorf("%w: %w", errInvalidOutput, err)
			}
		}
	case "response.function_call_arguments.delta":
		if i < 0 || r.queue[i].call.Args != nil {
			return nil
		}
		if c := r.queue[i]; c.call.Name == "type" {
			c.add(c.text.feed(e.Delta))
		}
	default:
		// The arguments of a done event are repeated in the done item.
		return nil
	}
	r.advance()
	return nil
}

func (c *partialCall) add(text string) {
	c.decoded += text
	c.pending += text
}

// finish checks streamed text against the complete arguments.
func (c *partialCall) finish(args json.RawMessage) error {
	if c.call.Args != nil {
		return nil
	}
	if c.call.Name == "type" {
		var p struct {
			Text         string
			Submit, Last bool
		}
		err := json.Unmarshal(args, &p)
		rest, ok := strings.CutPrefix(p.Text, c.decoded)
		if err != nil || !ok {
			if c.stream != nil {
				return errors.New("streamed text does not match its call")
			}
			c.plain = true // the executor reports bad arguments
		}
		c.add(rest)
		c.end = TextEnd{Submit: p.Submit, Last: p.Last}
	}
	c.call.Args = args
	return nil
}

func (r *callReader) begin(e Event) {
	if r.first == 0 {
		r.first = time.Since(r.sent)
	}
	r.begun = append(r.begun, e)
}

// advance hands over everything that is ready, strictly in order.
func (r *callReader) advance() {
	if time.Now().Before(r.hold) {
		return
	}
	for len(r.queue) != 0 {
		c, more := r.queue[0], len(r.queue) > 1
		if c.call.Name == "type" && !c.plain && c.pending != "" {
			if c.stream == nil {
				if c.stream = r.sink.typing(c.call.ID); c.stream == nil {
					c.plain = true
				} else {
					r.open = c.stream
					r.begin(Event{Kind: EventToolCall, ID: c.call.ID, Name: c.call.Name, Typing: c.stream})
				}
			}
			if c.stream != nil {
				c.stream.Append(c.pending)
				c.pending = ""
			}
		}
		if c.call.Args == nil || !more {
			return
		}
		if c.stream != nil {
			c.end.More = true
			c.stream.Finish(c.end)
			r.open = nil
		} else {
			e := c.call
			e.MoreInBatch = true
			r.begin(e)
			r.sink.call(e)
		}
		r.queue = r.queue[1:]
	}
}

// complete validates the whole response and settles a type call that is
// still open. Calls not handed over yet are only in the returned output.
func (r *callReader) complete(data responseData) (responseOutput, error) {
	out, err := data.validated()
	if err != nil {
		return out, fmt.Errorf("%w: %w", errInvalidOutput, err)
	}
	for i, e := range r.begun {
		if i >= len(out.calls) || out.calls[i].ID != e.ID || out.calls[i].Name != e.Name {
			return out, fmt.Errorf("%w: streamed calls changed", errInvalidOutput)
		}
	}
	if r.open != nil {
		c := r.queue[0]
		if err := c.finish(out.calls[len(r.begun)-1].Args); err != nil {
			return out, fmt.Errorf("%w: %w", errInvalidOutput, err)
		}
		if c.pending != "" {
			c.stream.Append(c.pending)
			c.pending = ""
		}
		if len(out.calls) > len(r.begun) {
			c.end.More = true
			c.stream.Finish(c.end)
			r.open = nil
		}
	}
	if r.first == 0 && len(out.calls) != 0 {
		r.first = time.Since(r.sent)
	}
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
