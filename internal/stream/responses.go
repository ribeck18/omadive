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
	"math"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

const terraModel = "gpt-6.1-terra"

// flexCode unmarshals error codes that providers may emit as either a JSON
// string ("invalid_api_key") or a JSON number (402).
type flexCode string

func (c *flexCode) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*c = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*c = flexCode(s)
		return nil
	}
	var n json.Number
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&n); err == nil {
		*c = flexCode(n.String())
		return nil
	}
	return nil
}

type responsesClient struct {
	endpoint, key, model string
	fast                 bool

	// OpenRouter-only settings (all zero on OpenAI).
	openRouter    bool
	httpClient    *http.Client
	deepModel     string
	reasoning     string
	deepReasoning string
	providerSort  string
	providerOrder []string
	sessionBase   string
	onTouch       func()
}

func (c responsesClient) providerLabel() string {
	if c.openRouter {
		return "OpenRouter Responses"
	}
	return "OpenAI Responses"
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

// Maximum total wait SSE keepalive comments may grant OpenRouter before the
// first data event arrives. A silent socket still fails at responseIdle.
var openRouterKeepaliveMax = 60 * time.Second

var errResponseIdle = errors.New("OpenAI Responses stopped sending")
var errKeepaliveExhausted = errors.New("OpenRouter kept processing without replying")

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
	Instructions string            `json:"instructions,omitempty"`
	Input        []any             `json:"input"`
	Reasoning    map[string]string `json:"reasoning"`
	Tools        []responseTool    `json:"tools,omitempty"`
	ToolChoice   string            `json:"tool_choice,omitempty"`
	Include      []string          `json:"include,omitempty"`
	Store        bool              `json:"store"`

	PromptCacheOptions map[string]string `json:"prompt_cache_options,omitempty"`

	openRouter bool // unexported: tells addFastPrefix to omit Terra cache markers
}

func (c responsesClient) request(prompt, effort string, tools []ToolDecl) responseRequest {
	req := responseRequest{Model: c.model, Instructions: prompt, Reasoning: map[string]string{"effort": effort}, openRouter: c.openRouter}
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

	// The response went on after a terminal command or maxCommandBatch commands,
	// and that part was dropped. The server's copy still has it, so link must
	// not be continued.
	cut bool

	// The server began this response, but omitted its usage, or that was lost
	// with the connection or a malformed event. No report of it can follow.
	usageLost bool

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
	InputTokens        *int     `json:"input_tokens"`
	OutputTokens       *int     `json:"output_tokens"`
	TotalTokens        *int     `json:"total_tokens"`
	Cost               *float64 `json:"cost"`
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
	Model       string `json:"model"`
	Provider    string `json:"provider"`
	ServiceTier string `json:"service_tier"`
	Reasoning   *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
	Usage *responseUsage `json:"usage"`
	Error struct {
		Code flexCode `json:"code"`
		Type string   `json:"type"`
	}
	Output     []json.RawMessage
	Incomplete struct{ Reason string } `json:"incomplete_details"`
}

func (c responsesClient) do(ctx context.Context, body responseRequest) (responseOutput, error) {
	var out responseOutput
	var b []byte
	var err error
	var sessionID string
	if c.openRouter {
		sessionID = c.sessionIDFor(body.Model)
		b, err = c.marshalOpenRouterBody(body, false, sessionID)
	} else {
		b, err = json.Marshal(body)
	}
	if err != nil {
		return out, err
	}
	client := responsesHTTP
	if c.openRouter {
		client = c.openRouterHTTPClient()
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
	}
	resp, err := c.post(ctx, client, b, sessionID)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	data, err := c.decode(resp)
	if err != nil {
		out.timing = data.observedTimingFor(c.openRouter)
		if c.openRouter && out.timing.Model == "" {
			out.timing.Model = body.Model
		}
		return out, err
	}
	out, err = data.validatedFor(c.openRouter)
	if err == nil && c.openRouter {
		recordOpenRouterMeta(body.Model, resp.Header, &out.timing)
	}
	return out, err
}

func (c responsesClient) post(ctx context.Context, client *http.Client, body []byte, sessionID string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("invalid Responses endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Content-Type", "application/json")
	if c.openRouter {
		req.Header.Set("HTTP-Referer", openRouterReferer)
		req.Header.Set("X-Title", openRouterTitle)
		if sessionID != "" {
			req.Header.Set("x-session-id", sessionID)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, redactKey(err, c.key)
	}
	if c.onTouch != nil {
		c.onTouch()
	}
	return resp, nil
}

// decode reads a complete response that was not streamed.
func (c responsesClient) decode(resp *http.Response) (responseData, error) {
	var data responseData
	// Never send error bodies (which can quote user input) to the daemon log.
	err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&data)
	if resp.StatusCode != http.StatusOK || data.Error.Code != "" || data.Error.Type != "" {
		httpErr := httpFailureFor(c.providerLabel(), resp.StatusCode, string(data.Error.Code), data.Error.Type, c.key)
		if !errors.Is(httpErr, errProviderRejected) {
			if after, ok := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()); ok {
				httpErr = retryAfterError{err: httpErr, after: after}
			}
		}
		return data, httpErr
	}
	if err != nil {
		return data, fmt.Errorf("%s: %w", c.providerLabel(), err)
	}
	return data, nil
}

// stream is do with calls handed to the sink as they are written. Once
// out.begun is set, the caller must not repeat the request.
func (c responsesClient) stream(ctx context.Context, body responseRequest, sink callSink) (out responseOutput, err error) {
	calls := newCallReaderFor(sink, c.openRouter)
	if calls.cmd != nil {
		// Plaintext command sessions never send JSON function declarations.
		body.Tools, body.ToolChoice = nil, ""
	}
	var b []byte
	var sessionID string
	if c.openRouter {
		sessionID = c.sessionIDFor(body.Model)
		b, err = c.marshalOpenRouterBody(body, true, sessionID)
	} else {
		b, err = json.Marshal(struct {
			responseRequest
			Stream bool `json:"stream"`
		}{body, true})
	}
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var hitKeepaliveCap atomic.Bool
	idle := time.AfterFunc(responseIdle, func() {
		if hitKeepaliveCap.Load() {
			cancel(errKeepaliveExhausted)
			return
		}
		cancel(errResponseIdle)
	})
	defer idle.Stop()
	defer func() {
		if err != nil {
			switch {
			case errors.Is(context.Cause(ctx), errKeepaliveExhausted):
				err = errKeepaliveExhausted
			case errors.Is(context.Cause(ctx), errResponseIdle):
				if c.openRouter {
					err = errors.New("OpenRouter Responses stopped sending")
				} else {
					err = errResponseIdle
				}
			}
		}
		if err != nil {
			calls.abort(err)
		}
		calls.report(&out)
		if c.openRouter && out.timing.Model == "" {
			out.timing.Model = body.Model
		}
	}()
	httpClient := streamHTTP
	if c.openRouter {
		httpClient = c.openRouterHTTPClient()
	}
	resp, err := c.post(ctx, httpClient, b, sessionID)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		data, err := c.decode(resp)
		if err != nil {
			out.timing = data.observedTimingFor(c.openRouter)
			return out, err
		}
		out, err = calls.completeFor(data, c.openRouter)
		if err == nil && c.openRouter {
			recordOpenRouterMeta(body.Model, resp.Header, &out.timing)
		}
		return out, err
	}
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(nil, 8<<20)
	var data []byte
	var responseID string
	var gotData bool
	keepaliveDeadline := time.Now().Add(openRouterKeepaliveMax)
	for lines.Scan() {
		if line := lines.Bytes(); len(line) != 0 {
			if field, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				data = append(append(data, field...), '\n')
			} else if c.openRouter && !gotData && bytes.HasPrefix(line, []byte(":")) {
				// OpenRouter sends ": OPENROUTER PROCESSING" comments while
				// reasoning or queued upstream. Extend the idle wait up to
				// openRouterKeepaliveMax before the first data event, while
				// keeping a silent socket capped at responseIdle.
				if rem := time.Until(keepaliveDeadline); rem <= 0 {
					hitKeepaliveCap.Store(true)
					cancel(errKeepaliveExhausted)
				} else if rem < responseIdle {
					hitKeepaliveCap.Store(true)
					idle.Reset(rem)
				} else {
					hitKeepaliveCap.Store(false)
					idle.Reset(responseIdle)
				}
			}
			continue
		}
		if len(data) == 0 {
			continue // a comment keeps the connection open, but is no progress
		}
		if bytes.Equal(bytes.TrimSpace(data), []byte("[DONE]")) {
			data = data[:0]
			continue
		}
		gotData = true
		hitKeepaliveCap.Store(false)
		idle.Reset(responseIdle)
		var e responseEvent
		err := json.Unmarshal(data, &e)
		data = data[:0]
		if err != nil {
			return out, fmt.Errorf("%s: malformed event", c.providerLabel())
		}
		if calls.cmd != nil && e.Response.ID != "" {
			if responseID != "" && responseID != e.Response.ID {
				return responseOutput{}, fmt.Errorf("%w: unexpected response ID", errInvalidOutput)
			}
			responseID = e.Response.ID
		}
		switch e.Type {
		case "response.completed":
			out, err = calls.completeFor(e.Response, c.openRouter)
			if err == nil && c.openRouter {
				recordOpenRouterMeta(body.Model, resp.Header, &out.timing)
			}
			return out, err
		case "response.done":
			if c.openRouter {
				out, err = calls.completeFor(e.Response, true)
				if err == nil {
					recordOpenRouterMeta(body.Model, resp.Header, &out.timing)
				}
				return out, err
			}
		case "response.incomplete":
			out.timing = e.Response.observedTimingFor(c.openRouter)
			return out, fmt.Errorf("%w: incomplete response", errInvalidOutput)
		case "response.failed", "error":
			out.timing = e.Response.observedTimingFor(c.openRouter)
			code := firstNonEmpty(string(e.Response.Error.Code), string(e.Error.Code), string(e.Code))
			return out, httpFailureFor(c.providerLabel(), http.StatusOK, code, firstNonEmpty(e.Response.Error.Type, e.Error.Type), c.key)
		}
		if err := calls.event(e); err != nil {
			return out, err
		}
	}
	if err := lines.Err(); err != nil {
		return out, redactKey(err, c.key)
	}
	return out, fmt.Errorf("%s: stream ended early", c.providerLabel())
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

// observedTiming reads billing metadata independently of command validation.
// An incomplete or rejected response may still carry billable usage.
func (data responseData) observedTiming() (m DecisionTiming) {
	return data.observedTimingFor(false)
}

func (data responseData) observedTimingFor(openRouter bool) (m DecisionTiming) {
	// Only log known tier names. A Fast request can run at Standard rates.
	switch data.ServiceTier {
	case "default", "fast", "priority", "scale", "flex", "auto":
		m.ServiceTier = data.ServiceTier
	default:
		m.ServiceTier = "unspecified"
	}
	// Only log known reasoning effort levels.
	var effort string
	if data.Reasoning != nil {
		effort = data.Reasoning.Effort
	}
	switch effort {
	case "none", "minimal", "low", "medium", "high", "xhigh":
		m.Effort = effort
	case "max":
		if openRouter {
			m.Effort = effort
		} else {
			m.Effort = "unspecified"
		}
	default:
		m.Effort = "unspecified"
	}
	if u := data.Usage; u != nil {
		m.InputTokens = observedCount(u.InputTokens)
		m.OutputTokens = observedCount(u.OutputTokens)
		m.TotalTokens = observedCount(u.TotalTokens)
		if u.InputTokensDetails != nil {
			m.CachedTokens = observedCount(u.InputTokensDetails.CachedTokens)
			m.CacheWriteTokens = observedCount(u.InputTokensDetails.CacheWriteTokens)
		}
		if u.OutputTokensDetails != nil {
			m.ReasoningTokens = observedCount(u.OutputTokensDetails.ReasoningTokens)
		}
		if openRouter && u.Cost != nil && !math.IsNaN(*u.Cost) && !math.IsInf(*u.Cost, 0) && *u.Cost >= 0 {
			cost := *u.Cost
			m.CostUSD = &cost
		}
	}
	if openRouter {
		m.Model = strings.TrimSpace(data.Model)
		m.Provider = strings.TrimSpace(data.Provider)
	}
	return m
}

func (data responseData) validated() (responseOutput, error) {
	return data.validatedFor(false)
}

func (data responseData) validatedFor(openRouter bool) (responseOutput, error) {
	out := responseOutput{timing: data.observedTimingFor(openRouter)}
	label := "OpenAI Responses"
	if openRouter {
		label = "OpenRouter Responses"
	}
	if data.Status != "completed" || data.Error.Code != "" {
		return out, fmt.Errorf("%s: response %q was not completed", label, data.Status)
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

type commandParserSink interface {
	commandParser() func(string) (Event, error)
}

func commandParserOf(sink callSink) func(string) (Event, error) {
	if p, ok := sink.(commandParserSink); ok {
		return p.commandParser()
	}
	return nil
}

type commandItem struct {
	ID      string        `json:"id"`
	Type    string        `json:"type"`
	Role    string        `json:"role"`
	Status  string        `json:"status"`
	Phase   string        `json:"phase"`
	Content []commandPart `json:"content"`
}

type commandPart struct {
	Type    string `json:"type"`
	Text    string `json:"text"`
	Refusal string `json:"refusal"`
}

// callReader turns the events of one response into calls for the sink. Both
// transports share it. Without a sink it only validates the final output.
type callReader struct {
	sink        callSink
	cmd         *commandReader
	openRouter  bool
	sent        time.Time
	hold        time.Time // a steer may still replace this response
	sawText     bool
	sawRefusal  bool
	msgBound    bool
	msgIndex    int
	msgID       string
	msgDone     bool
	msgPhase    string
	partBound   bool
	partIndex   int
	partDone    bool
	hasDoneText bool
	doneText    string
	nonMsgIdx   map[int]string
	streamed    strings.Builder
	heldText    strings.Builder
	aborted     bool
	queue       []*partialCall
	seen        map[string]bool
	begun       []Event
	open        *TextStream
	first       time.Duration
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
	return newCallReaderFor(sink, false)
}

func newCallReaderFor(sink callSink, openRouter bool) *callReader {
	r := &callReader{sink: sink, openRouter: openRouter, sent: time.Now(), seen: make(map[string]bool)}
	if parse := commandParserOf(sink); parse != nil {
		r.cmd = newCommandReader(parse, sink)
		r.nonMsgIdx = make(map[int]string)
	}
	return r
}

// restart reads the response that replaces this one after a steer.
func (r *callReader) restart() *callReader {
	next := newCallReaderFor(r.sink, r.openRouter)
	next.sent = r.sent
	return next
}

// abort notifies a plaintext command reader that the stream ended in error.
func (r *callReader) abort(err error) {
	if r.cmd != nil && !r.aborted {
		r.aborted = true
		r.cmd.abort(err)
	}
}

// report keeps what has already been handed over on every way out.
func (r *callReader) report(out *responseOutput) {
	if r.cmd != nil {
		out.begun = r.cmd.begun()
		out.open = nil
		out.first = r.cmd.first()
		return
	}
	out.begun, out.open, out.first = r.begun, r.open, r.first
}

// hasBegun reports whether any call has already been exposed to the sink.
func (r *callReader) hasBegun() bool {
	if r.cmd != nil {
		return len(r.cmd.begun()) != 0
	}
	return len(r.begun) != 0
}

// busy reports whether the model has started to write a call.
func (r *callReader) busy() bool {
	if r.cmd != nil {
		return r.sawText || len(r.cmd.begun()) != 0
	}
	return len(r.queue) != 0 || len(r.begun) != 0
}

func (r *callReader) failCmd(err error) error {
	if !errors.Is(err, errInvalidOutput) {
		err = fmt.Errorf("%w: %w", errInvalidOutput, err)
	}
	r.abort(err)
	return err
}

func (r *callReader) flushHeld() error {
	if r.cmd == nil || r.heldText.Len() == 0 {
		return nil
	}
	held := r.heldText.String()
	r.heldText.Reset()
	r.streamed.WriteString(held)
	if err := r.cmd.feed(held); err != nil {
		return r.failCmd(err)
	}
	return nil
}

// afterMessage reports an event that follows the finished command message.
// A second message often restates the first (phase commentary, then
// final_answer) and nothing on the wire tells that from a continuation, so
// running its lines could repeat a click. Only the event type, indexes and
// known phases are reported, never IDs or text from the provider.
func (r *callReader) afterMessage(e responseEvent, item commandItem) error {
	phase := func(p string) string {
		switch p {
		case "commentary", "final_answer":
			return p
		case "":
			return "unset"
		}
		return "unknown"
	}
	return fmt.Errorf("command stream event after message completed: %s output=%d phase=%s, completed output=%d phase=%s, same_id=%t",
		e.Type, e.OutputIndex, phase(item.Phase), r.msgIndex, phase(r.msgPhase), item.ID != "" && item.ID == r.msgID)
}

func (r *callReader) bindCommandMessage(e responseEvent, item commandItem) error {
	outputIndex, itemID := e.OutputIndex, item.ID
	if outputIndex < 0 {
		return r.failCmd(errors.New("negative output index in command stream"))
	}
	if _, ok := r.nonMsgIdx[outputIndex]; ok {
		return r.failCmd(errors.New("command stream output index collides with non-message item"))
	}
	if r.msgDone {
		return r.failCmd(r.afterMessage(e, item))
	}
	if r.msgBound {
		if outputIndex != r.msgIndex {
			return r.failCmd(errors.New("interleaved output items in command stream"))
		}
		if r.msgID != "" && itemID != "" && itemID != r.msgID {
			return r.failCmd(errors.New("mismatched item ID in command stream"))
		}
		if r.msgID == "" && itemID != "" {
			r.msgID = itemID
		}
		return nil
	}
	r.msgBound = true
	r.msgIndex = outputIndex
	r.msgID = itemID
	return nil
}

func (r *callReader) bindCommandPart(contentIndex int, allowDone bool) error {
	if contentIndex < 0 {
		return r.failCmd(errors.New("negative content index in command stream"))
	}
	if r.sawRefusal {
		return r.failCmd(errors.New("refusal interleaved with command text"))
	}
	if r.partDone && !allowDone {
		return r.failCmd(errors.New("command text after content part completed"))
	}
	if r.partBound {
		if contentIndex != r.partIndex {
			return r.failCmd(errors.New("interleaved content parts in command stream"))
		}
		return nil
	}
	if contentIndex != 0 {
		return r.failCmd(errors.New("unexpected content index in command stream"))
	}
	r.partBound = true
	r.partIndex = contentIndex
	return nil
}

func (r *callReader) validateMessageParts(parts []commandPart, done bool) (text string, hasText, hasRefusal bool, textIdx int, err error) {
	var textCount, refusalCount int
	for i, part := range parts {
		switch part.Type {
		case "output_text":
			textCount++
			if textCount > 1 {
				return "", false, false, 0, errors.New("multiple output_text parts in command response")
			}
			textIdx = i
			text = part.Text
		case "refusal":
			refusalCount++
		default:
			return "", false, false, 0, fmt.Errorf("unexpected content part %q in command response", part.Type)
		}
	}
	hasText = textCount > 0
	hasRefusal = refusalCount > 0
	if hasRefusal || r.sawRefusal {
		if hasText || r.sawText || r.partBound {
			return "", false, false, 0, errors.New("refusal interleaved with command text")
		}
		if done && !hasRefusal {
			return "", false, false, 0, errors.New("missing streamed refusal in completed message")
		}
		return "", false, hasRefusal, 0, nil
	}
	if !hasText {
		if done && (r.sawText || r.partBound) {
			return "", false, false, 0, errors.New("missing streamed output_text in completed message")
		}
		return "", false, false, 0, nil
	}
	if r.partBound && textIdx != r.partIndex {
		return "", false, false, 0, errors.New("content index does not match streamed command part")
	}
	seen := r.streamed.String() + r.heldText.String()
	if seen != "" && !strings.HasPrefix(text, seen) {
		return "", false, false, 0, errors.New("streamed text changed")
	}
	if done && r.hasDoneText && text != r.doneText {
		return "", false, false, 0, errors.New("completed text does not match done event")
	}
	return text, true, false, textIdx, nil
}

func (r *callReader) commandEvent(e responseEvent) error {
	switch e.Type {
	case "response.output_text.delta":
		if err := r.bindCommandMessage(e, commandItem{ID: e.ItemID}); err != nil {
			return err
		}
		if err := r.bindCommandPart(e.ContentIndex, false); err != nil {
			return err
		}
		if e.Delta == "" {
			return nil
		}
		r.sawText = true
		if time.Now().Before(r.hold) {
			r.heldText.WriteString(e.Delta)
			return nil
		}
		if err := r.flushHeld(); err != nil {
			return err
		}
		r.streamed.WriteString(e.Delta)
		if err := r.cmd.feed(e.Delta); err != nil {
			return r.failCmd(err)
		}
	case "response.output_text.done":
		if err := r.bindCommandMessage(e, commandItem{ID: e.ItemID}); err != nil {
			return err
		}
		if err := r.bindCommandPart(e.ContentIndex, true); err != nil {
			return err
		}
		seen := r.streamed.String() + r.heldText.String()
		if seen != "" && !strings.HasPrefix(e.Text, seen) {
			return r.failCmd(errors.New("output_text.done does not match streamed text"))
		}
		if r.hasDoneText && e.Text != r.doneText {
			return r.failCmd(errors.New("output_text.done changed text"))
		}
		r.partDone = true
		r.hasDoneText = true
		r.doneText = e.Text
	case "response.content_part.added", "response.content_part.done":
		var part commandPart
		if err := json.Unmarshal(e.Part, &part); err != nil {
			return r.failCmd(err)
		}
		if r.openRouter && part.Type == "reasoning_text" {
			if rsID, ok := r.nonMsgIdx[e.OutputIndex]; ok && rsID != "" && e.ItemID == rsID {
				if e.ContentIndex < 0 {
					return r.failCmd(errors.New("negative content index in command stream"))
				}
				return nil
			}
		}
		if err := r.bindCommandMessage(e, commandItem{ID: e.ItemID}); err != nil {
			return err
		}
		isDone := e.Type == "response.content_part.done"
		switch part.Type {
		case "output_text":
			if err := r.bindCommandPart(e.ContentIndex, isDone); err != nil {
				return err
			}
			if isDone {
				seen := r.streamed.String() + r.heldText.String()
				if seen != "" && !strings.HasPrefix(part.Text, seen) {
					return r.failCmd(errors.New("content_part.done does not match streamed text"))
				}
				if r.hasDoneText && part.Text != r.doneText {
					return r.failCmd(errors.New("content_part.done does not match output_text.done"))
				}
				r.partDone = true
				r.hasDoneText = true
				r.doneText = part.Text
			}
		case "refusal":
			if e.ContentIndex < 0 {
				return r.failCmd(errors.New("negative content index in command stream"))
			}
			if r.sawText || r.partBound {
				return r.failCmd(errors.New("refusal interleaved with command text"))
			}
			r.sawRefusal = true
		default:
			return r.failCmd(fmt.Errorf("unexpected content part %q in command stream", part.Type))
		}
	case "response.refusal.delta", "response.refusal.done":
		if err := r.bindCommandMessage(e, commandItem{ID: e.ItemID}); err != nil {
			return err
		}
		if e.ContentIndex < 0 {
			return r.failCmd(errors.New("negative content index in command stream"))
		}
		if r.sawText || r.partBound {
			return r.failCmd(errors.New("refusal interleaved with command text"))
		}
		r.sawRefusal = true
	case "response.output_item.added", "response.output_item.done":
		if e.OutputIndex < 0 {
			return r.failCmd(errors.New("negative output index in command stream"))
		}
		var item commandItem
		if err := json.Unmarshal(e.Item, &item); err != nil {
			return r.failCmd(err)
		}
		isDone := e.Type == "response.output_item.done"
		switch item.Type {
		case "reasoning":
			if r.msgBound && e.OutputIndex == r.msgIndex {
				return r.failCmd(errors.New("reasoning item collides with command message index"))
			}
			if isDone {
				if item.Status != "" && item.Status != "completed" {
					return r.failCmd(fmt.Errorf("incomplete reasoning item %q", item.Status))
				}
			} else if item.Status != "" && item.Status != "in_progress" && item.Status != "completed" {
				return r.failCmd(fmt.Errorf("invalid reasoning item status %q", item.Status))
			}
			if prev, ok := r.nonMsgIdx[e.OutputIndex]; !ok || (prev == "" && item.ID != "") {
				r.nonMsgIdx[e.OutputIndex] = item.ID
			}
		case "message":
			if item.Role != "" && item.Role != "assistant" {
				return r.failCmd(fmt.Errorf("unexpected message role %q in command stream", item.Role))
			}
			if isDone {
				if item.Status != "" && item.Status != "completed" {
					return r.failCmd(fmt.Errorf("incomplete message item %q", item.Status))
				}
			} else if item.Status != "" && item.Status != "in_progress" && item.Status != "completed" {
				return r.failCmd(fmt.Errorf("invalid message item status %q", item.Status))
			}
			if err := r.bindCommandMessage(e, item); err != nil {
				return err
			}
			text, hasText, hasRefusal, textIdx, err := r.validateMessageParts(item.Content, isDone)
			if err != nil {
				return r.failCmd(err)
			}
			if hasRefusal {
				r.sawRefusal = true
			}
			if hasText {
				if !r.partBound {
					r.partBound = true
					r.partIndex = textIdx
				}
				if isDone {
					r.partDone = true
					r.hasDoneText = true
					r.doneText = text
				}
			}
			if isDone {
				r.msgDone, r.msgPhase = true, item.Phase
			}
		default:
			return r.failCmd(fmt.Errorf("unexpected output item %q in command stream", item.Type))
		}
	case "response.function_call_arguments.delta", "response.function_call_arguments.done":
		return r.failCmd(errors.New("unexpected function call in command stream"))
	}
	return nil
}

func (r *callReader) extractCommandText(items []json.RawMessage) (string, error) {
	var msgCount int
	var boundIdx int
	var boundItem commandItem
	for idx, raw := range items {
		var item commandItem
		if err := json.Unmarshal(raw, &item); err != nil {
			return "", err
		}
		switch item.Type {
		case "reasoning":
			if item.Status != "" && item.Status != "completed" {
				return "", fmt.Errorf("incomplete reasoning item %q", item.Status)
			}
			if r.msgBound && idx == r.msgIndex {
				return "", errors.New("output index collision with reasoning item")
			}
		case "message":
			if item.Role != "" && item.Role != "assistant" {
				return "", fmt.Errorf("unexpected message role %q", item.Role)
			}
			if item.Status != "" && item.Status != "completed" {
				return "", fmt.Errorf("incomplete message item %q", item.Status)
			}
			msgCount++
			if msgCount > 1 {
				return "", errors.New("multiple message items in command response")
			}
			boundIdx, boundItem = idx, item
		default:
			return "", fmt.Errorf("unexpected output item %q in command response", item.Type)
		}
	}
	if msgCount == 0 {
		if r.msgBound || r.sawText || r.sawRefusal {
			return "", errors.New("missing streamed message in completed response")
		}
		return "", nil
	}
	if r.msgBound {
		if boundIdx != r.msgIndex {
			return "", fmt.Errorf("completed message index %d does not match streamed %d", boundIdx, r.msgIndex)
		}
		if r.msgID != "" && boundItem.ID != "" && boundItem.ID != r.msgID {
			return "", errors.New("completed message ID does not match streamed item")
		}
	}
	text, hasText, _, _, err := r.validateMessageParts(boundItem.Content, true)
	if err != nil {
		return "", err
	}
	if !hasText {
		return "", nil
	}
	return text, nil
}

func (r *callReader) event(e responseEvent) error {
	if r.sink == nil {
		return nil
	}
	if r.cmd != nil {
		return r.commandEvent(e)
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
	return r.completeFor(data, false)
}

func (r *callReader) completeFor(data responseData, openRouter bool) (responseOutput, error) {
	out, err := data.validatedFor(openRouter)
	if err != nil {
		err = fmt.Errorf("%w: %w", errInvalidOutput, err)
		r.abort(err)
		r.report(&out)
		return out, err
	}
	if r.cmd != nil {
		fail := func(err error) (responseOutput, error) {
			out.calls = nil
			err = r.failCmd(err)
			r.report(&out)
			return out, err
		}
		if len(out.calls) != 0 {
			return fail(errors.New("unexpected function call in command stream"))
		}
		text, err := r.extractCommandText(data.Output)
		if err != nil {
			return fail(err)
		}
		calls, err := r.cmd.complete(text)
		if err != nil {
			return fail(err)
		}
		out.calls, out.cut = calls, r.cmd.wasCut()
		return out, nil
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
