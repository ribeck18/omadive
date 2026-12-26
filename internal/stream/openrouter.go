package stream

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultOpenRouterBaseURL = "https://openrouter.ai/api/v1"
	defaultOpenRouterModel   = "deepseek/deepseek-v4.1-flash-1214"
	openRouterReferer        = "https://github.com/ribeck18/omadive"
	openRouterTitle          = "Omadive"

	openRouterEscalateLine = "escalate - retry once with the escalation model and reasoning settings"
)

var openRouterBasePrompt = strings.Replace(fastBasePrompt, openAIEscalatePromptLine, openRouterEscalateLine, 1)

// Tunable in tests.
var openRouterKeepWarmInterval = 50 * time.Second

// OpenRouter connects the shared fast loop, commandReader, and click Preview
// verifier to OpenRouter's stateless Responses HTTP/SSE API (/api/v1/responses)
// over a persistent pooled HTTP/2 transport. No OpenAI sockets are opened.
type OpenRouter struct {
	BaseURL    string       // optional override for tests; defaults to cfg.BaseURL or openrouter.ai
	HTTPClient *http.Client // optional pooled HTTP client override for tests
}

var (
	defaultOpenRouterPool = newOpenRouterPool()

	processRoutingOnce sync.Once
	processRoutingID   string
)

type openRouterPool struct {
	client   *http.Client
	lastUsed atomic.Int64 // UnixNano of the most recent HTTP request or warmup
}

func newOpenRouterPool() *openRouterPool {
	return &openRouterPool{client: newOpenRouterHTTPClient()}
}

func newOpenRouterHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     0, // keep warm connections open across idle intervals
		TLSHandshakeTimeout: 5 * time.Second,
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: 20 * time.Second,
			PingTimeout:     10 * time.Second,
		},
	}
	return &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (p *openRouterPool) touch() {
	p.lastUsed.Store(time.Now().UnixNano())
}

func (p *openRouterPool) recentlyUsed(within time.Duration) bool {
	if within <= 0 {
		return false
	}
	last := p.lastUsed.Load()
	return last > 0 && time.Since(time.Unix(0, last)) < within
}

func processOpenRouterRoutingID() string {
	processRoutingOnce.Do(func() {
		var b [16]byte
		if _, err := rand.Read(b[:]); err == nil {
			processRoutingID = hex.EncodeToString(b[:])
		} else {
			processRoutingID = fmt.Sprintf("proc-%d", time.Now().UnixNano())
		}
	})
	return processRoutingID
}

func openRouterBaseURL(override, cfgBase string) string {
	base := firstNonEmpty(override, cfgBase, defaultOpenRouterBaseURL)
	return strings.TrimRight(base, "/")
}

func openRouterResponsesEndpoint(baseURL string) string {
	base := strings.TrimRight(baseURL, "/")
	if strings.HasSuffix(base, "/responses") {
		return base
	}
	return base + "/responses"
}

func openRouterKeyEndpoint(baseURL string) string {
	base := strings.TrimRight(baseURL, "/")
	base = strings.TrimSuffix(base, "/responses")
	return base + "/key"
}

func isDefaultOpenRouterHost(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "openrouter.ai" || strings.HasSuffix(host, ".openrouter.ai")
}

func normalizeOpenRouterEffort(v, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		return strings.ToLower(strings.TrimSpace(v))
	default:
		return fallback
	}
}

// KeepOpenRouterWarm opens and periodically refreshes the shared HTTP/2 pool
// with lightweight GET /key requests until ctx ends, skipping refreshes while
// desktop requests have already kept the connection warm.
func KeepOpenRouterWarm(ctx context.Context, baseURL, key string) {
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	keepOpenRouterWarmWith(ctx, defaultOpenRouterPool.client, openRouterKeyEndpoint(openRouterBaseURL("", baseURL)), key, defaultOpenRouterPool.touch, defaultOpenRouterPool.recentlyUsed)
}

func keepOpenRouterWarmWith(ctx context.Context, httpClient *http.Client, keyURL, key string, onTouch func(), recentlyUsed func(time.Duration) bool) {
	interval := openRouterKeepWarmInterval
	if interval <= 0 {
		return
	}
	if !recentlyUsed(interval / 2) {
		_, _ = probeOpenRouterKey(ctx, httpClient, keyURL, key, onTouch)
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if recentlyUsed(interval / 2) {
				continue
			}
			_, _ = probeOpenRouterKey(ctx, httpClient, keyURL, key, onTouch)
		}
	}
}

func (p OpenRouter) httpPool() (*http.Client, func()) {
	if p.HTTPClient != nil {
		return p.HTTPClient, nil
	}
	return defaultOpenRouterPool.client, defaultOpenRouterPool.touch
}

func (p OpenRouter) responsesClient(cfg SessionConfig, httpClient *http.Client, onTouch func()) responsesClient {
	baseURL := openRouterBaseURL(p.BaseURL, cfg.BaseURL)
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = defaultOpenRouterModel
	}
	deepModel := strings.TrimSpace(cfg.DeepModel)
	if deepModel == "" {
		deepModel = model
	}
	var order []string
	for _, s := range cfg.ProviderOrder {
		if s = strings.TrimSpace(s); s != "" {
			order = append(order, s)
		}
	}
	return responsesClient{
		endpoint:      openRouterResponsesEndpoint(baseURL),
		key:           cfg.APIKey,
		model:         model,
		openRouter:    true,
		httpClient:    httpClient,
		deepModel:     deepModel,
		reasoning:     normalizeOpenRouterEffort(cfg.Reasoning, fastEffortNone),
		deepReasoning: normalizeOpenRouterEffort(cfg.DeepReasoning, fastEffortLow),
		providerSort:  strings.TrimSpace(cfg.ProviderSort),
		providerOrder: order,
		sessionBase:   strings.TrimSpace(cfg.RoutingID),
		onTouch:       onTouch,
	}
}

// Connect starts an OpenRouter session backed by the shared openAISession fast
// loop and stateless HTTP/SSE Responses transport. It dials Inworld STT ONLY
// when LiveTranscription is true and STTProvider is explicitly "inworld".
func (p OpenRouter) Connect(ctx context.Context, cfg SessionConfig) (Session, error) {
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if cfg.APIKey == "" {
		return nil, errors.New("missing OpenRouter API key")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	baseURL := openRouterBaseURL(p.BaseURL, cfg.BaseURL)
	httpClient, onTouch := p.httpPool()
	client := p.responsesClient(cfg, httpClient, onTouch)

	var asr *socket
	if cfg.LiveTranscription && strings.EqualFold(strings.TrimSpace(cfg.STTProvider), "inworld") {
		var err error
		if asr, err = dialInworld(ctx, baseURL, cfg.APIKey); err != nil {
			return nil, redactKey(err, cfg.APIKey)
		}
	}

	lifetime, cancel := context.WithCancel(ctx)
	s := &openAISession{
		ctx:            lifetime,
		cancel:         cancel,
		events:         make(chan Event, 32),
		asr:            asr,
		inworld:        asr != nil,
		externalSpeech: true,
		client:         client,
		prompt:         cfg.SystemPrompt,
		tools:          cfg.Tools,
		memory:         cfg.Memory,
		parseCommand:   cfg.ParseCommand,
		localCommand:   cfg.LocalCommand,
		onDecision:     cfg.OnDecision,
		onHeard:        cfg.OnHeard,
	}
	if asr != nil && s.FastLoop() {
		apiKey := cfg.APIKey
		s.dialASR = func(dctx context.Context) (*socket, error) {
			sock, err := dialInworld(dctx, baseURL, apiKey)
			if err != nil {
				return nil, redactKey(err, apiKey)
			}
			return sock, nil
		}
	}
	if s.memory == nil {
		s.memory = NewMemory()
	}
	go s.run()
	return s, nil
}

// Validate verifies the OpenRouter API key without sending any desktop media,
// shortcuts, history, or microphone audio. Uses GET /key (free); falls back to
// a synthetic text-only /responses check only when a custom base_url returns 404.
func (p OpenRouter) Validate(ctx context.Context, cfg SessionConfig) error {
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if cfg.APIKey == "" {
		return errors.New("missing OpenRouter API key")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	baseURL := openRouterBaseURL(p.BaseURL, cfg.BaseURL)
	httpClient, onTouch := p.httpPool()
	status, err := probeOpenRouterKey(ctx, httpClient, openRouterKeyEndpoint(baseURL), cfg.APIKey, onTouch)
	if err == nil {
		return nil
	}
	if status == http.StatusNotFound && !isDefaultOpenRouterHost(baseURL) {
		client := p.responsesClient(cfg, httpClient, onTouch)
		return redactKey(client.validateFast(ctx), cfg.APIKey)
	}
	return redactKey(err, cfg.APIKey)
}

func probeOpenRouterKey(ctx context.Context, httpClient *http.Client, keyURL, key string, onTouch func()) (int, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, keyURL, nil)
	if err != nil {
		return 0, errors.New("invalid OpenRouter endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("HTTP-Referer", openRouterReferer)
	req.Header.Set("X-Title", openRouterTitle)
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, redactKey(err, key)
	}
	defer resp.Body.Close()
	if onTouch != nil {
		onTouch()
	}
	if resp.StatusCode/100 == 2 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return resp.StatusCode, nil
	}
	var data struct {
		Error struct {
			Code flexCode `json:"code"`
			Type string   `json:"type"`
		} `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&data)
	return resp.StatusCode, httpFailureFor("OpenRouter", resp.StatusCode, string(data.Error.Code), data.Error.Type, key)
}

// ---- OpenRouter wire helpers ----

type openRouterProvider struct {
	Sort           string   `json:"sort,omitempty"`
	Order          []string `json:"order,omitempty"`
	AllowFallbacks *bool    `json:"allow_fallbacks,omitempty"`
}

type openRouterResponseRequest struct {
	Model        string              `json:"model"`
	Instructions string              `json:"instructions,omitempty"`
	Input        []any               `json:"input"`
	Reasoning    map[string]string   `json:"reasoning,omitempty"`
	Tools        []responseTool      `json:"tools,omitempty"`
	ToolChoice   string              `json:"tool_choice,omitempty"`
	Provider     *openRouterProvider `json:"provider,omitempty"`
	SessionID    string              `json:"session_id,omitempty"`
	Stream       bool                `json:"stream,omitempty"`
}

// openRouterFastPrompt rewrites only the built-in base prompt prefix so user
// preferences, keybindings, and custom prompts are never modified.
func openRouterFastPrompt(prompt string) string {
	if rest, ok := strings.CutPrefix(prompt, fastBasePrompt); ok {
		return openRouterBasePrompt + rest
	}
	return prompt
}

// Under s.mu. Caches the rewritten OpenRouter prompt per promptVer so normal
// requests avoid repeated string rewriting.
func (s *openAISession) openRouterPromptLocked() string {
	if !s.orPromptReady || s.orPromptVer != s.promptVer {
		s.orPrompt = openRouterFastPrompt(s.prompt)
		s.orPromptVer = s.promptVer
		s.orPromptReady = true
	}
	return s.orPrompt
}

// openRouterDeveloperMessage creates the stable first Input item. Anthropic
// models on OpenRouter need a per-block prompt_cache_breakpoint on the stable
// developer prefix (converted by OpenRouter Responses to cache_control) without
// prompt_cache_options; other OpenRouter models omit the breakpoint.
func openRouterDeveloperMessage(model, prompt string) any {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "anthropic/") {
		return fastDeveloperMessage(prompt)
	}
	return map[string]any{
		"role": "developer",
		"content": []map[string]any{{
			"type": "input_text",
			"text": prompt,
		}},
	}
}

func (c responsesClient) openRouterHTTPClient() *http.Client {
	if c.httpClient != nil {
		return c.httpClient
	}
	return defaultOpenRouterPool.client
}

// openRouterTarget maps fast-loop effort (none, low, medium) onto OpenRouter's
// normal/escalation model and request-level reasoning effort.
func (c responsesClient) openRouterTarget(effort string) (model, wireEffort string) {
	switch effort {
	case fastEffortMedium:
		return firstNonEmpty(c.deepModel, c.model), normalizeOpenRouterEffort(c.deepReasoning, fastEffortLow)
	case fastEffortNone:
		return c.model, fastEffortNone
	default:
		return c.model, normalizeOpenRouterEffort(c.reasoning, fastEffortNone)
	}
}

// sessionIDFor derives an opaque OpenRouter sticky-routing session ID per
// (daemon RoutingID, model). OpenRouter sticks to the first serving provider
// from the first successful response when provider.order is not set.
func (c responsesClient) sessionIDFor(model string) string {
	base := c.sessionBase
	if base == "" {
		base = processOpenRouterRoutingID()
	}
	sum := sha256.Sum256([]byte(base + "\x00" + model))
	return "omadive-" + hex.EncodeToString(sum[:16])
}

// providerPrefs sets provider.order ONLY when manually configured (overriding
// sort and preserving fallbacks). Otherwise it passes only provider.sort so
// OpenRouter's session_id sticky routing stays active.
func (c responsesClient) providerPrefs() *openRouterProvider {
	if len(c.providerOrder) > 0 {
		allow := true
		return &openRouterProvider{
			Order:          slices.Clone(c.providerOrder),
			AllowFallbacks: &allow,
		}
	}
	if c.providerSort != "" {
		return &openRouterProvider{Sort: c.providerSort}
	}
	return nil
}

func (c responsesClient) marshalOpenRouterBody(body responseRequest, streaming bool, sessionID string) ([]byte, error) {
	wire := openRouterResponseRequest{
		Model:        body.Model,
		Instructions: body.Instructions,
		Input:        body.Input,
		Reasoning:    body.Reasoning,
		Tools:        body.Tools,
		ToolChoice:   body.ToolChoice,
		Provider:     c.providerPrefs(),
		SessionID:    sessionID,
		Stream:       streaming,
	}
	return json.Marshal(wire)
}

func recordOpenRouterMeta(requestedModel string, headers http.Header, timing *DecisionTiming) {
	if timing == nil {
		return
	}
	if timing.Model == "" {
		timing.Model = requestedModel
	}
	if timing.Provider == "" && headers != nil {
		timing.Provider = strings.TrimSpace(headers.Get("x-openrouter-provider"))
	}
}
