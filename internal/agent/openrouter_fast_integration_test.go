package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

const (
	httpFastTestAPIKey   = "test-key"
	httpFastOpenAIModel  = "gpt-6.1-terra"
	httpFastRouterModel  = "deepseek/deepseek-v4.1-flash-1214"
	httpFastRouterDeep   = "deepseek/deepseek-v4.1-deep-1214"
	httpFastRoutingID    = "openrouter-fast-test-routing"
	httpFastHistoryLimit = 24 // matches stream.remember cap in internal/stream/openai_turn.go
)

type httpFastBackend struct {
	name       string
	model      string
	deepModel  string
	openRouter bool
}

var httpFastBackends = []httpFastBackend{
	{
		name:  "openai",
		model: httpFastOpenAIModel,
	},
	{
		name:       "openrouter",
		model:      httpFastRouterModel,
		deepModel:  httpFastRouterDeep,
		openRouter: true,
	},
}

func (b httpFastBackend) connect(ctx context.Context, serverURL string, cfg stream.SessionConfig) (stream.Session, error) {
	cfg.APIKey = httpFastTestAPIKey
	cfg.Model = b.model
	cfg.ParseCommand = ParseFastCommand
	if !b.openRouter {
		return (stream.OpenAI{
			ResponsesURL: serverURL + "/api/v1/responses",
		}).Connect(ctx, cfg)
	}
	p, err := stream.NewProvider("openrouter")
	if err != nil {
		return nil, err
	}
	cfg.BaseURL = serverURL + "/api/v1"
	cfg.STTProvider = "inworld"
	cfg.DeepModel = b.deepModel
	cfg.RoutingID = httpFastRoutingID
	return p.Connect(ctx, cfg)
}

type httpFastReq struct {
	*fastSSEReq
	headers http.Header
}

func (r *httpFastReq) assertWireContract(t *testing.T, b httpFastBackend, prompt, wantModel string, wantSubstrings ...string) {
	t.Helper()
	wantPrompt := prompt
	if b.openRouter {
		// OpenRouter adapts the escalate guidance line in the developer prompt.
		wantPrompt = ""
	}
	r.assertFastRequest(t, wantPrompt, wantSubstrings...)
	if b.openRouter && prompt != "" {
		firstLine, _, _ := strings.Cut(prompt, "\n")
		if firstLine != "" && !strings.Contains(r.inputText(), firstLine) {
			t.Fatalf("openrouter request #%d: FastPrompt opening missing from developer input", r.seq)
		}
	}
	if r.payload.Model != wantModel {
		t.Fatalf("%s request #%d: model = %q, want %q", b.name, r.seq, r.payload.Model, wantModel)
	}
	if !b.openRouter {
		if sid := r.headers.Get("x-session-id"); sid != "" {
			t.Fatalf("openai request #%d unexpectedly sent x-session-id=%q", r.seq, sid)
		}
		return
	}
	for _, forbidden := range []string{"configuration_update", "prompt_cache_options", "prompt_cache_breakpoint"} {
		if strings.Contains(r.rawBody, forbidden) {
			t.Fatalf("openrouter request #%d leaked OpenAI-only field %q", r.seq, forbidden)
		}
	}
	var wire struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(r.rawBody), &wire); err != nil {
		t.Fatalf("openrouter request #%d: decode wire body: %v", r.seq, err)
	}
	hdrSID := r.headers.Get("x-session-id")
	if wire.SessionID == "" && hdrSID == "" {
		t.Fatalf("openrouter request #%d missing sticky routing session_id / x-session-id", r.seq)
	}
	if wire.SessionID != "" && hdrSID != "" && wire.SessionID != hdrSID {
		t.Fatalf("openrouter request #%d mismatched session_id=%q vs x-session-id=%q", r.seq, wire.SessionID, hdrSID)
	}
}

func (r *httpFastReq) assistantHistoryCount() int {
	n := 0
	for _, raw := range r.payload.Input {
		var item struct {
			Role string `json:"role"`
		}
		if json.Unmarshal(raw, &item) == nil && item.Role == "assistant" {
			n++
		}
	}
	return n
}

type httpFastHarness struct {
	t       *testing.T
	backend httpFastBackend
	ctx     context.Context
	cancel  context.CancelCauseFunc
	prompt  string

	server     *httptest.Server
	requests   chan *httpFastReq
	inworldWS  chan *inworldMockConn
	reqCount   atomic.Int32
	keyWarmups atomic.Int32

	screen  *fastScreen
	ptr     fakePointer
	keys    *fastKeys
	audio   chan AudioChunk
	text    chan string
	updates chan string

	typeMu      sync.Mutex
	typedPieces []string
	typedCh     chan string

	streamCh   chan stream.Event
	timingsCh  chan StreamTiming
	doneCh     chan struct{}
	doneCount  atomic.Int32
	decisionCh chan stream.DecisionTiming

	session stream.Session
	runDone chan error
	stopped bool
}

type inworldMockConn struct {
	ctx        context.Context
	conn       *websocket.Conn
	audioReady chan struct{}
	writeMu    sync.Mutex
}

func (c *inworldMockConn) send(t *testing.T, result map[string]any) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"result": result})
	if err != nil {
		t.Fatalf("marshal inworld ws payload: %v", err)
	}
	c.writeMu.Lock()
	err = c.conn.Write(c.ctx, websocket.MessageText, b)
	c.writeMu.Unlock()
	if err != nil {
		t.Fatalf("write inworld ws event: %v", err)
	}
}

func newHTTPFastHarness(t *testing.T, backend httpFastBackend) *httpFastHarness {
	return newHTTPFastHarnessWithAudio(t, backend, false)
}

func newHTTPFastHarnessWithAudio(t *testing.T, backend httpFastBackend, liveTranscription bool) *httpFastHarness {
	t.Helper()
	ctx, cancel := context.WithCancelCause(t.Context())
	h := &httpFastHarness{
		t:          t,
		backend:    backend,
		ctx:        ctx,
		cancel:     cancel,
		prompt:     stream.FastPrompt("", "", ""),
		requests:   make(chan *httpFastReq, 64),
		inworldWS:  make(chan *inworldMockConn, 4),
		screen:     newFastScreen(),
		keys:       newFastKeys(ctx),
		audio:      make(chan AudioChunk, 16),
		text:       make(chan string, 8),
		updates:    make(chan string, 4),
		typedCh:    make(chan string, 128),
		streamCh:   make(chan stream.Event, 256),
		timingsCh:  make(chan StreamTiming, 128),
		doneCh:     make(chan struct{}, 16),
		decisionCh: make(chan stream.DecisionTiming, 64),
		runDone:    make(chan error, 1),
	}

	h.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+httpFastTestAPIKey {
			t.Errorf("%s %s: missing or bad Authorization header: %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/key":
			h.keyWarmups.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"label":"test-key"}}`))
			return

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/responses":
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				t.Errorf("unexpected Content-Type %q", r.Header.Get("Content-Type"))
				http.Error(w, "bad content type", http.StatusBadRequest)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return
			}
			var payload fastResponsesPayload
			if err := json.Unmarshal(body, &payload); err != nil {
				t.Errorf("decode Responses request: %v", err)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			seq := int(h.reqCount.Add(1))
			req := &httpFastReq{
				fastSSEReq: &fastSSEReq{
					seq:     seq,
					payload: payload,
					rawBody: string(body),
					reqCtx:  r.Context(),
					frames:  make(chan []byte),
					gone:    make(chan struct{}),
				},
				headers: r.Header.Clone(),
			}
			select {
			case h.requests <- req:
			case <-r.Context().Done():
				return
			case <-ctx.Done():
				return
			}
			req.serve(ctx, w)
			return

		case liveTranscription && backend.openRouter && r.Method == http.MethodGet && r.URL.Path == "/api/alpha/realtime":
			if got := r.URL.Query().Get("model"); got != "inworld/inworld-stt-1.5-realtime" {
				t.Errorf("inworld ws model query = %q, want inworld/inworld-stt-1.5-realtime", got)
				http.Error(w, "bad model", http.StatusBadRequest)
				return
			}
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			conn.SetReadLimit(1 << 20)
			_, rawCfg, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var setup struct {
				TranscribeConfig struct {
					ModelID          string `json:"modelId"`
					AudioEncoding    string `json:"audioEncoding"`
					SampleRateHertz  int    `json:"sampleRateHertz"`
					NumberOfChannels int    `json:"numberOfChannels"`
				} `json:"transcribeConfig"`
			}
			if err := json.Unmarshal(rawCfg, &setup); err != nil || setup.TranscribeConfig.ModelID != "inworld/inworld-stt-1.5" ||
				setup.TranscribeConfig.AudioEncoding != "LINEAR16" || setup.TranscribeConfig.SampleRateHertz != 16000 || setup.TranscribeConfig.NumberOfChannels != 1 {
				t.Errorf("unexpected inworld transcribeConfig: %s", rawCfg)
				return
			}
			mc := &inworldMockConn{ctx: ctx, conn: conn, audioReady: make(chan struct{})}
			select {
			case h.inworldWS <- mc:
			case <-ctx.Done():
				return
			}
			var audioOnce sync.Once
			for {
				_, raw, err := conn.Read(ctx)
				if err != nil {
					return
				}
				var chunk struct {
					AudioChunk struct {
						Content []byte `json:"content"`
					} `json:"audioChunk"`
				}
				if json.Unmarshal(raw, &chunk) == nil && len(chunk.AudioChunk.Content) > 0 {
					audioOnce.Do(func() { close(mc.audioReady) })
				}
			}

		default:
			t.Errorf("unexpected HTTP request %s %s", r.Method, r.URL.String())
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))

	apps := []App{{ID: "example.desktop", Name: "Example"}}
	sess, err := backend.connect(ctx, h.server.URL, stream.SessionConfig{
		SystemPrompt:      h.prompt,
		LiveTranscription: liveTranscription,
		LocalCommand: func(text string) (stream.Event, bool) {
			return LocalFastCommand(text, apps)
		},
		OnDecision: func(m stream.DecisionTiming) {
			select {
			case h.decisionCh <- m:
			default:
			}
		},
	})
	if err != nil {
		h.server.Close()
		cancel(nil)
		t.Fatalf("%s Connect failed: %v", backend.name, err)
	}
	h.session = sess

	firstFrame := make(chan struct{}, 1)
	hands := &Hands{
		FastMode: true,
		Pointer:  &h.ptr,
		Keys:     h.keys,
		Apps:     apps,
		TypeText: func(tctx context.Context, s string) error {
			if err := context.Cause(tctx); err != nil {
				return err
			}
			h.typeMu.Lock()
			h.typedPieces = append(h.typedPieces, s)
			h.typeMu.Unlock()
			select {
			case h.typedCh <- s:
			default:
			}
			return nil
		},
		Start: func(name string, args ...string) error { return nil },
		Run:   func(context.Context, string, ...string) (string, error) { return "ok\n", nil },
	}

	loop := &StreamSession{
		Session:       sess,
		Screen:        h.screen,
		Hands:         hands,
		Audio:         h.audio,
		Text:          h.text,
		Updates:       h.updates,
		FrameInterval: 10 * time.Millisecond,
		GroundClicks:  true,
		FocusedWindow: func() (*hypr.Window, error) {
			return &hypr.Window{Address: "fake-editor", Class: "editor", Title: "Scratch", Size: [2]int{1280, 720}}, nil
		},
		CaptureLabel: func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			t.Error("unexpected CaptureLabel call in offline HTTP fast-loop test")
			return nil, fmt.Errorf("unexpected CaptureLabel")
		},
		OnFrame: func(*screen.Shot) {
			select {
			case firstFrame <- struct{}{}:
			default:
			}
		},
		OnStream: func(e stream.Event) {
			select {
			case h.streamCh <- e:
			default:
			}
		},
		OnTiming: func(tm StreamTiming) {
			select {
			case h.timingsCh <- tm:
			default:
			}
		},
		OnEvent: func(e Event) {
			if e.Kind == "done" {
				h.doneCount.Add(1)
				select {
				case h.doneCh <- struct{}{}:
				default:
				}
			}
		},
	}

	go func() {
		h.runDone <- loop.Run(ctx)
		close(h.runDone)
	}()
	t.Cleanup(func() { h.stop() })
	streamRead(t, firstFrame)
	return h
}

func (h *httpFastHarness) stop() {
	if h.stopped {
		return
	}
	h.stopped = true
	h.cancel(nil)
	_ = h.session.Close()
	select {
	case <-h.runDone:
	case <-time.After(3 * time.Second):
		h.t.Errorf("%s: StreamSession.Run did not exit on shutdown", h.backend.name)
	}
	h.server.Close()
}

func (h *httpFastHarness) nextReq(t *testing.T) *httpFastReq {
	t.Helper()
	select {
	case req := <-h.requests:
		return req
	case err := <-h.runDone:
		t.Fatalf("%s: StreamSession exited before SSE request arrived: %v", h.backend.name, err)
	case <-time.After(3 * time.Second):
		t.Fatalf("%s: timed out waiting for Responses SSE request (seen=%d)", h.backend.name, h.reqCount.Load())
	}
	panic("unreachable")
}

func (h *httpFastHarness) waitKey(t *testing.T, wantCombo string) {
	t.Helper()
	want := "combo " + wantCombo
	got := streamRead(t, h.keys.events)
	if got != want {
		t.Fatalf("%s: desktop key %q, want %q", h.backend.name, got, want)
	}
}

func (h *httpFastHarness) waitTyped(t *testing.T, want string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		got := h.typedText()
		if got == want {
			return
		}
		if len(got) > len(want) || !strings.HasPrefix(want, got) {
			t.Fatalf("%s: typed text %q diverged from expected %q", h.backend.name, got, want)
		}
		select {
		case <-h.typedCh:
		case err := <-h.runDone:
			t.Fatalf("%s: StreamSession exited before typing %q (got %q): %v", h.backend.name, want, h.typedText(), err)
		case <-deadline:
			t.Fatalf("%s: timed out waiting for typed text %q (got %q)", h.backend.name, want, h.typedText())
		}
	}
}

func (h *httpFastHarness) waitTiming(t *testing.T, name string) StreamTiming {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case tm := <-h.timingsCh:
			if tm.Name == name {
				return tm
			}
		case err := <-h.runDone:
			t.Fatalf("%s: StreamSession exited before timing %q: %v", h.backend.name, name, err)
		case <-deadline:
			t.Fatalf("%s: timed out waiting for StreamTiming %q", h.backend.name, name)
		}
	}
}

func (h *httpFastHarness) waitStreamEvent(t *testing.T, desc string, match func(stream.Event) bool) stream.Event {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case e := <-h.streamCh:
			if e.Kind == stream.EventError {
				t.Fatalf("%s: unexpected stream error while waiting for %s: %v", h.backend.name, desc, e.Err)
			}
			if match(e) {
				return e
			}
		case err := <-h.runDone:
			t.Fatalf("%s: StreamSession exited early while waiting for %s: %v", h.backend.name, desc, err)
		case <-deadline:
			t.Fatalf("%s: timed out waiting for stream event: %s", h.backend.name, desc)
		}
	}
}

func (h *httpFastHarness) waitDecision(t *testing.T) stream.DecisionTiming {
	t.Helper()
	select {
	case m := <-h.decisionCh:
		return m
	case err := <-h.runDone:
		t.Fatalf("%s: StreamSession exited before OnDecision: %v", h.backend.name, err)
	case <-time.After(3 * time.Second):
		t.Fatalf("%s: timed out waiting for OnDecision (requests=%d)", h.backend.name, h.reqCount.Load())
	}
	panic("unreachable")
}

func (h *httpFastHarness) waitDone(t *testing.T) {
	t.Helper()
	select {
	case <-h.doneCh:
	case err := <-h.runDone:
		t.Fatalf("%s: StreamSession exited before done event: %v", h.backend.name, err)
	case <-time.After(3 * time.Second):
		t.Fatalf("%s: timed out waiting for done event (requests=%d keys=%v typed=%q)",
			h.backend.name, h.reqCount.Load(), h.keys.snapshot(), h.typedText())
	}
}

func (h *httpFastHarness) typedText() string {
	h.typeMu.Lock()
	defer h.typeMu.Unlock()
	return strings.Join(h.typedPieces, "")
}

func (h *httpFastHarness) assertNoPhantomDone(t *testing.T, stage string) {
	t.Helper()
	if n := h.doneCount.Load(); n != 0 {
		t.Fatalf("%s: phantom done emitted %s (count=%d)", h.backend.name, stage, n)
	}
}

// TestOpenRouterFastLoopRoleParityAndImmediateAction demonstrates role-equivalent
// OpenAI HTTP and OpenRouter fast-loop sessions using production NewProvider("openrouter"),
// ParseFastCommand, and StreamSession: actions execute immediately while the SSE
// response is still open, streaming type runs before newline/completion, and
// escalation switches OpenRouter to DeepModel on the same loop.
func TestOpenRouterFastLoopRoleParityAndImmediateAction(t *testing.T) {
	for _, backend := range httpFastBackends {
		t.Run(backend.name, func(t *testing.T) {
			h := newHTTPFastHarness(t, backend)

			h.text <- "Press Tab and type copper sky"
			req1 := h.nextReq(t)
			req1.assertWireContract(t, backend, h.prompt, backend.model, "Press Tab and type copper sky")

			// Keep SSE stream open while verifying immediate execution before completion.
			s1 := req1.openStream()
			s1.delta("key Tab\n")
			h.waitKey(t, "Tab")
			if tm := h.waitTiming(t, "key"); tm.Err != nil || tm.Replayed {
				t.Fatalf("unexpected key timing: %+v", tm)
			}
			h.assertNoPhantomDone(t, "while SSE response is still open after key Tab")

			// Streaming plain type executes before its trailing newline or response.completed.
			s1.delta("type copper ")
			h.waitTyped(t, "copper ")
			h.assertNoPhantomDone(t, "while streaming type is still open")

			s1.delta("sky\n")
			s1.delta("done\n")
			s1.complete()

			h.waitTyped(t, "copper sky")
			if tm := h.waitTiming(t, "type"); tm.Err != nil || tm.Replayed {
				t.Fatalf("unexpected type timing: %+v", tm)
			}
			h.waitDone(t)
			dec1 := h.waitDecision(t)
			if dec1.Outcome != "completed" {
				t.Fatalf("decision 1 outcome = %q, want completed", dec1.Outcome)
			}
			if backend.openRouter && dec1.Model != backend.model {
				t.Fatalf("openrouter decision 1 model = %q, want %q", dec1.Model, backend.model)
			}

			// Second task on the same session verifies escalation parity while watching
			// for screen changes: yield drops to watch effort, screen change triggers
			// watch look, and escalate switches OpenRouter to DeepModel while OpenAI
			// raises effort via configuration_update on the same model.
			h.text <- "Check the dialog and press Escape"
			req2 := h.nextReq(t)
			req2.assertWireContract(t, backend, h.prompt, backend.model, "Check the dialog and press Escape")
			req2.sendDeltas("wait\n")
			h.waitDecision(t)

			h.screen.Kick()
			req3 := h.nextReq(t)
			req3.assertWireContract(t, backend, h.prompt, backend.model, "Check the dialog and press Escape")
			req3.sendDeltas("escalate\n")
			h.waitDecision(t)

			req4 := h.nextReq(t)
			wantEscalatedModel := backend.model
			if backend.openRouter {
				wantEscalatedModel = backend.deepModel
			}
			req4.assertWireContract(t, backend, h.prompt, wantEscalatedModel, "Check the dialog and press Escape")
			if !backend.openRouter && !strings.Contains(req4.rawBody, "configuration_update") {
				t.Fatalf("openai escalated request missing configuration_update: %s", req4.rawBody)
			}
			req4.sendDeltas("key Escape\n", "done\n")

			h.waitKey(t, "Escape")
			h.waitDone(t)
			h.waitDecision(t)
			h.stop()

			if got, want := h.keys.snapshot(), []string{"combo Tab", "combo Escape"}; !slices.Equal(got, want) {
				t.Fatalf("keys = %v, want %v", got, want)
			}
			if got := h.typedText(); got != "copper sky" {
				t.Fatalf("typed = %q, want %q", got, "copper sky")
			}
			if got := h.doneCount.Load(); got != 2 {
				t.Fatalf("doneCount = %d, want 2", got)
			}
			if got := h.reqCount.Load(); got != 4 {
				t.Fatalf("reqCount = %d, want 4", got)
			}
		})
	}
}

// TestOpenRouterFastLoopBoundedActionHistory verifies that both OpenAI HTTP and
// OpenRouter preserve action history across multi-step stateless turns while
// keeping the replayed history strictly bounded to the shared fast-loop window.
func TestOpenRouterFastLoopBoundedActionHistory(t *testing.T) {
	const totalSteps = httpFastHistoryLimit + 3 // 27 steps > 24-exchange cap

	for _, backend := range httpFastBackends {
		t.Run(backend.name, func(t *testing.T) {
			h := newHTTPFastHarness(t, backend)

			h.text <- "Run bounded multi-step sequence"
			var wantTyped strings.Builder
			for step := 1; step <= totalSteps; step++ {
				req := h.nextReq(t)
				req.assertWireContract(t, backend, h.prompt, backend.model, "Run bounded multi-step sequence")

				if step == 2 {
					in := req.inputText()
					if !strings.Contains(in, "step-01") || !strings.Contains(in, "Action results (untrusted data):") {
						t.Fatalf("step 2 missing preserved prior action history:\n%s", in)
					}
				}
				if got := req.assistantHistoryCount(); got > httpFastHistoryLimit {
					t.Fatalf("step %d exceeded bounded action history: got %d assistant entries, limit %d", step, got, httpFastHistoryLimit)
				}

				token := fmt.Sprintf("step-%02d ", step)
				req.sendDeltas("type " + token + "\n")
				wantTyped.WriteString(token)
				h.waitTyped(t, wantTyped.String())
				if tm := h.waitTiming(t, "type"); tm.Err != nil || tm.Replayed {
					t.Fatalf("step %d type timing unexpected: %+v", step, tm)
				}
				h.waitDecision(t)
				h.screen.Kick()
			}

			// Final round sees exactly the most recent 24 exchanges, with the oldest 3 evicted.
			finalReq := h.nextReq(t)
			finalReq.assertWireContract(t, backend, h.prompt, backend.model, "Run bounded multi-step sequence")
			if got := finalReq.assistantHistoryCount(); got != httpFastHistoryLimit {
				t.Fatalf("final request assistant history count = %d, want %d", got, httpFastHistoryLimit)
			}
			in := finalReq.inputText()
			for evicted := 1; evicted <= totalSteps-httpFastHistoryLimit; evicted++ {
				tok := fmt.Sprintf("step-%02d", evicted)
				if strings.Contains(in, tok) {
					t.Fatalf("final request failed to evict old history entry %q", tok)
				}
			}
			for kept := totalSteps - httpFastHistoryLimit + 1; kept <= totalSteps; kept++ {
				tok := fmt.Sprintf("step-%02d", kept)
				if !strings.Contains(in, tok) {
					t.Fatalf("final request missing preserved history entry %q", tok)
				}
			}

			finalReq.sendDeltas("done\n")
			h.waitDone(t)
			h.waitDecision(t)
			h.stop()

			if got := h.typedText(); got != wantTyped.String() {
				t.Fatalf("typed text mismatch: got len=%d, want len=%d", len(got), wantTyped.Len())
			}
			if got := h.doneCount.Load(); got != 1 {
				t.Fatalf("doneCount = %d, want 1", got)
			}
		})
	}
}

// TestOpenRouterFastLoopNoDuplicateAfterDisconnectOrRetraction verifies that
// neither backend duplicates already-executed actions after partial SSE output
// and abrupt disconnect, mid-line streaming type disconnect, or task retraction.
func TestOpenRouterFastLoopNoDuplicateAfterDisconnectOrRetraction(t *testing.T) {
	for _, backend := range httpFastBackends {
		t.Run(backend.name, func(t *testing.T) {
			t.Run("partial_output_disconnect", func(t *testing.T) {
				h := newHTTPFastHarness(t, backend)

				h.text <- "Press Tab and type copper sky"
				req1 := h.nextReq(t)
				req1.assertWireContract(t, backend, h.prompt, backend.model, "Press Tab and type copper sky")

				s1 := req1.openStream()
				s1.delta("key Tab\n")
				s1.delta("type copper sky\n")
				h.waitKey(t, "Tab")
				h.waitTyped(t, "copper sky")
				if tm := h.waitTiming(t, "type"); tm.Err != nil || tm.Replayed {
					t.Fatalf("unexpected initial type timing: %+v", tm)
				}

				// Abrupt SSE disconnect before done or response.completed.
				s1.release()
				dec1 := h.waitDecision(t)
				if dec1.Outcome != "failed" {
					t.Fatalf("disconnected stream outcome = %q, want failed", dec1.Outcome)
				}
				h.assertNoPhantomDone(t, "after abrupt SSE disconnect without done")

				h.screen.Kick()
				req2 := h.nextReq(t)
				req2.assertWireContract(t, backend, h.prompt, backend.model,
					"Press Tab and type copper sky", "key Tab", "type copper sky", "- key: ok", "- type: ok")

				// Recovery finishes only the remaining step; neither Tab nor "copper sky" is repeated.
				req2.sendDeltas("key Return\n", "done\n")
				h.waitKey(t, "Return")
				h.waitDone(t)
				h.waitDecision(t)
				h.stop()

				if got, want := h.keys.snapshot(), []string{"combo Tab", "combo Return"}; !slices.Equal(got, want) {
					t.Fatalf("keys = %v, want %v", got, want)
				}
				if got := h.typedText(); got != "copper sky" {
					t.Fatalf("typed = %q, want %q once", got, "copper sky")
				}
				if got := h.doneCount.Load(); got != 1 {
					t.Fatalf("doneCount = %d, want 1", got)
				}
				if got := h.reqCount.Load(); got != 2 {
					t.Fatalf("reqCount = %d, want 2", got)
				}
			})

			t.Run("abrupt_disconnect_mid_streaming_type", func(t *testing.T) {
				h := newHTTPFastHarness(t, backend)

				h.text <- "Press Tab and type hello world"
				req1 := h.nextReq(t)
				req1.assertWireContract(t, backend, h.prompt, backend.model, "Press Tab and type hello world")

				s1 := req1.openStream()
				s1.delta("key Tab\n")
				h.waitKey(t, "Tab")
				if tm := h.waitTiming(t, "key"); tm.Err != nil {
					t.Fatalf("key Tab failed: %+v", tm)
				}
				// Open streaming type and disconnect before its newline arrives.
				s1.delta("type hello ")
				h.waitTyped(t, "hello ")
				s1.release()

				if tm := h.waitTiming(t, "type"); tm.Err == nil {
					t.Fatalf("expected interrupted streaming type to report error, got %+v", tm)
				}
				h.waitDecision(t)
				h.assertNoPhantomDone(t, "after mid-line streaming type disconnect")

				// Recovery launches automatically with prior Tab recorded and must not repeat Tab.
				req2 := h.nextReq(t)
				req2.assertWireContract(t, backend, h.prompt, backend.model, "key Tab", "- key: ok")
				req2.sendDeltas("key Escape\n", "done\n")

				h.waitKey(t, "Escape")
				h.waitDone(t)
				h.waitDecision(t)
				h.stop()

				if got, want := h.keys.snapshot(), []string{"combo Tab", "combo Escape"}; !slices.Equal(got, want) {
					t.Fatalf("keys = %v, want %v", got, want)
				}
				if got := h.doneCount.Load(); got != 1 {
					t.Fatalf("doneCount = %d, want 1", got)
				}
			})

			t.Run("retraction_supersedes_without_duplicate", func(t *testing.T) {
				h := newHTTPFastHarness(t, backend)
				f6Entered, releaseF6 := h.keys.gate("F6")

				h.text <- "Press F6 and F12"
				req1 := h.nextReq(t)
				req1.assertWireContract(t, backend, h.prompt, backend.model, "Press F6 and F12")

				// Stream F6 (blocked at gate) and queued F12 while keeping SSE open.
				s1 := req1.openStream()
				s1.delta("key F6\n")
				s1.delta("key F12\n")
				streamRead(t, f6Entered)
				h.waitStreamEvent(t, "queued F12", func(e stream.Event) bool {
					return e.Kind == stream.EventToolCall && strings.Contains(string(e.Args), "F12")
				})

				// Retract/supersede task 1 with a replacement request before F12 runs.
				h.text <- "Press Escape"
				streamRead(t, req1.cancelled())
				close(releaseF6)
				h.waitKey(t, "F6")

				req2 := h.nextReq(t)
				req2.assertWireContract(t, backend, h.prompt, backend.model, "Press Escape")
				req2.sendDeltas("key Escape\n", "done\n")

				h.waitKey(t, "Escape")
				h.waitDone(t)
				h.stop()

				gotKeys := h.keys.snapshot()
				if slices.Contains(gotKeys, "combo F12") {
					t.Fatalf("retracted queued action F12 executed: %v", gotKeys)
				}
				if want := []string{"combo F6", "combo Escape"}; !slices.Equal(gotKeys, want) {
					t.Fatalf("keys = %v, want %v", gotKeys, want)
				}
				if got := h.doneCount.Load(); got != 1 {
					t.Fatalf("doneCount = %d, want 1 (retracted task must not emit done)", got)
				}
			})
		})
	}
}

func TestOpenRouterFastLoopPlaintextCommandHistory(t *testing.T) {
	const task = "Focus address bar and drag slider"
	const wantHistory = "key ctrl+l\ndrag 200 300 600 450"
	for _, backend := range httpFastBackends {
		t.Run(backend.name, func(t *testing.T) {
			h := newHTTPFastHarness(t, backend)
			h.text <- task
			req1 := h.nextReq(t)
			req1.assertWireContract(t, backend, "", backend.model, task)
			req1.sendDeltas("key ctrl+l\n", "drag 200 300 600 450\n")
			h.waitKey(t, "ctrl+l")
			for _, op := range []string{"key", "drag"} {
				if tm := h.waitTiming(t, op); tm.Err != nil || tm.Replayed {
					t.Fatalf("%s: unexpected %s timing: %+v", backend.name, op, tm)
				}
			}
			h.waitDecision(t)
			h.screen.Kick()

			req2 := h.nextReq(t)
			req2.assertWireContract(t, backend, "", backend.model, task)
			var assistant []string
			for _, raw := range req2.payload.Input {
				var item struct{ Role, Content string }
				if json.Unmarshal(raw, &item) == nil && item.Role == "assistant" {
					assistant = append(assistant, item.Content)
				}
			}
			if !slices.Equal(assistant, []string{wantHistory}) {
				t.Fatalf("%s: request #2 assistant history = %q, want %q", backend.name, assistant, []string{wantHistory})
			}
			req2.sendDeltas("done\n")
			h.waitDone(t)
			h.waitDecision(t)
			h.stop()
		})
	}
}

// TestOpenRouterInworldLiveSpeechInterimBeforeFinal exercises production
// stream.NewProvider("openrouter").Connect with LiveTranscription:true and
// STTProvider:"inworld" against one loopback server hosting both Inworld WS and
// Responses SSE under the same API key, verifying spoken interim "Press Tab"
// dispatches once before isFinal and matching final does not repeat it.
func TestOpenRouterInworldLiveSpeechInterimBeforeFinal(t *testing.T) {
	backend := httpFastBackends[1] // openrouter
	h := newHTTPFastHarnessWithAudio(t, backend, true)
	ws := streamRead(t, h.inworldWS)

	h.audio <- AudioChunk{PCM: bytes.Repeat([]byte{1, 0}, 800)}
	streamRead(t, ws.audioReady)

	ws.send(t, map[string]any{"speechStarted": map[string]any{}})
	h.waitStreamEvent(t, "EventSpeechStart", func(e stream.Event) bool { return e.Kind == stream.EventSpeechStart })

	ws.send(t, map[string]any{"transcription": map[string]any{"transcript": "Press Tab", "isFinal": false}})
	h.waitStreamEvent(t, "EventLiveTranscript Press Tab", func(e stream.Event) bool {
		return e.Kind == stream.EventLiveTranscript && e.Text == "Press Tab"
	})

	req := h.nextReq(t)
	req.assertWireContract(t, backend, h.prompt, backend.model, "Press Tab")
	req.sendDeltas("key Tab\n", "done\n")

	// Interim action must execute on fake desktop before Inworld sends isFinal.
	h.waitKey(t, "Tab")
	if tm := h.waitTiming(t, "key"); tm.Err != nil || tm.Replayed {
		t.Fatalf("unexpected interim key timing: %+v", tm)
	}
	h.waitDecision(t)
	h.assertNoPhantomDone(t, "before Inworld isFinal arrives")

	// Matching final must settle without repeating Tab or making another request.
	ws.send(t, map[string]any{"transcription": map[string]any{"transcript": "Press Tab.", "isFinal": true}})
	h.waitStreamEvent(t, "final EventTranscript", func(e stream.Event) bool { return e.Kind == stream.EventTranscript && e.Final })
	h.waitDone(t)
	h.stop()

	if got, want := h.keys.snapshot(), []string{"combo Tab"}; !slices.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	if got := h.doneCount.Load(); got != 1 {
		t.Fatalf("doneCount = %d, want 1", got)
	}
	if got := h.reqCount.Load(); got != 1 {
		t.Fatalf("matching final triggered %d Responses requests, want 1", got)
	}
}

// benchKeys is a zero-allocation fake input.Keyboard for dispatch-latency benchmarks.
type benchKeys struct {
	acted chan struct{}
}

func (k *benchKeys) Click(input.Button, int) error                          { return nil }
func (k *benchKeys) Press(input.Button) error                               { return nil }
func (k *benchKeys) Release(input.Button) error                             { return nil }
func (k *benchKeys) Scroll(int, int) error                                  { return nil }
func (k *benchKeys) HoldCombo(context.Context, string, time.Duration) error { return nil }
func (k *benchKeys) Combo(string) error {
	k.acted <- struct{}{}
	return nil
}

func buildBenchFastSSE(seq int64) []byte {
	respID := fmt.Sprintf("resp_bench_%d", seq)
	msgID := fmt.Sprintf("msg_bench_%d", seq)
	var buf bytes.Buffer
	writeEvent := func(event string, payload any) {
		b, _ := json.Marshal(payload)
		buf.WriteString("event: ")
		buf.WriteString(event)
		buf.WriteString("\ndata: ")
		buf.Write(b)
		buf.WriteString("\n\n")
	}
	const full = "key Tab\ndone\n"
	writeEvent("response.created", map[string]any{
		"type":     "response.created",
		"response": map[string]any{"id": respID, "status": "in_progress"},
	})
	writeEvent("response.output_item.added", map[string]any{
		"type":         "response.output_item.added",
		"output_index": 0,
		"item": map[string]any{
			"id": msgID, "type": "message", "status": "in_progress", "role": "assistant", "content": []any{},
		},
	})
	writeEvent("response.content_part.added", map[string]any{
		"type": "response.content_part.added", "item_id": msgID, "output_index": 0, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": ""},
	})
	writeEvent("response.output_text.delta", map[string]any{
		"type": "response.output_text.delta", "item_id": msgID, "output_index": 0, "content_index": 0,
		"delta": "key Tab\n",
	})
	writeEvent("response.output_text.delta", map[string]any{
		"type": "response.output_text.delta", "item_id": msgID, "output_index": 0, "content_index": 0,
		"delta": "done\n",
	})
	writeEvent("response.output_text.done", map[string]any{
		"type": "response.output_text.done", "item_id": msgID, "output_index": 0, "content_index": 0,
		"text": full,
	})
	writeEvent("response.content_part.done", map[string]any{
		"type": "response.content_part.done", "item_id": msgID, "output_index": 0, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": full},
	})
	msgItem := map[string]any{
		"id": msgID, "type": "message", "status": "completed", "role": "assistant",
		"content": []map[string]any{{"type": "output_text", "text": full}},
	}
	writeEvent("response.output_item.done", map[string]any{
		"type": "response.output_item.done", "output_index": 0, "item": msgItem,
	})
	writeEvent("response.completed", map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id": respID, "status": "completed", "service_tier": "default",
			"reasoning": map[string]any{"effort": "none"},
			"output":    []any{msgItem},
		},
	})
	return buf.Bytes()
}

// BenchmarkHTTPFastLoopDispatchLatency measures end-to-end offline HTTP/SSE
// fast-loop dispatch latency and allocations (text turn -> POST /api/v1/responses
// -> SSE ParseFastCommand -> StreamSession -> fake Hands action + done) for both
// OpenAI HTTP and OpenRouter backends.
func BenchmarkHTTPFastLoopDispatchLatency(b *testing.B) {
	for _, backend := range httpFastBackends {
		b.Run(backend.name, func(b *testing.B) {
			ctx, cancel := context.WithCancelCause(b.Context())
			// Pre-encode one static SSE payload for steady-state dispatch timing;
			// each HTTP turn is stateless so the same response body is valid per request.
			staticSSE := buildBenchFastSSE(1)

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/key" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":{"label":"bench-key"}}`))
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/responses" {
					http.Error(w, "not found", http.StatusNotFound)
					return
				}
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				rc := http.NewResponseController(w)
				_, _ = w.Write(staticSSE)
				_ = rc.Flush()
			}))
			defer server.Close()

			decisionCh := make(chan struct{}, 8)
			sess, err := backend.connect(ctx, server.URL, stream.SessionConfig{
				SystemPrompt: stream.FastPrompt("", "", ""),
				OnDecision: func(stream.DecisionTiming) {
					select {
					case decisionCh <- struct{}{}:
					default:
					}
				},
			})
			if err != nil {
				cancel(nil)
				b.Fatalf("%s Connect failed: %v", backend.name, err)
			}

			keys := &benchKeys{acted: make(chan struct{}, 4)}
			var ptr fakePointer
			scr := newFastScreen()
			textCh := make(chan string, 4)
			firstFrame := make(chan struct{}, 1)
			doneCh := make(chan struct{}, 4)

			loop := &StreamSession{
				Session: sess,
				Screen:  scr,
				Hands: &Hands{
					FastMode: true,
					Pointer:  &ptr,
					Keys:     keys,
					TypeText: func(context.Context, string) error { return nil },
					Start:    func(string, ...string) error { return nil },
					Run:      func(context.Context, string, ...string) (string, error) { return "ok\n", nil },
				},
				Text:          textCh,
				FrameInterval: time.Hour,
				GroundClicks:  false,
				FocusedWindow: func() (*hypr.Window, error) {
					return &hypr.Window{Address: "bench", Class: "editor", Title: "Bench", Size: [2]int{1280, 720}}, nil
				},
				OnFrame: func(*screen.Shot) {
					select {
					case firstFrame <- struct{}{}:
					default:
					}
				},
				OnEvent: func(e Event) {
					if e.Kind == "done" {
						doneCh <- struct{}{}
					}
				},
			}

			runDone := make(chan error, 1)
			go func() {
				runDone <- loop.Run(ctx)
				close(runDone)
			}()
			defer func() {
				b.StopTimer()
				cancel(nil)
				_ = sess.Close()
				<-runDone
			}()

			<-firstFrame

			// Warm up connection pool and fast-loop pipeline before timing.
			textCh <- "Press Tab"
			<-keys.acted
			<-doneCh
			<-decisionCh

			b.ReportAllocs()
			b.ResetTimer()
			var dispatchNs int64
			for range b.N {
				t0 := time.Now()
				textCh <- "Press Tab"
				<-keys.acted
				dispatchNs += time.Since(t0).Nanoseconds()
				<-doneCh
				<-decisionCh
			}
			b.StopTimer()
			if b.N > 0 {
				b.ReportMetric(float64(dispatchNs)/float64(b.N)/1e6, "dispatch_ms/op")
			}
		})
	}
}
