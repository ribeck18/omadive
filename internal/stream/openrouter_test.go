package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeOpenRouterSSE(w http.ResponseWriter, id, model, provider, text string, cost float64) {
	writeOpenRouterSSEEvent(w, "response.completed", id, model, provider, text, cost)
}

func writeOpenRouterSSEEvent(w http.ResponseWriter, finalEvent, id, model, provider, text string, cost float64) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, ": OPENROUTER PROCESSING\n\n")
	fmt.Fprintf(w, "data: %s\n\n", mustJSON(map[string]any{
		"type":     "response.created",
		"response": map[string]any{"id": id, "model": model},
	}))
	if text != "" {
		fmt.Fprintf(w, "data: %s\n\n", mustJSON(map[string]any{
			"type":          "response.output_text.delta",
			"output_index":  0,
			"content_index": 0,
			"delta":         text,
		}))
	}
	completed := map[string]any{
		"id":       id,
		"status":   "completed",
		"model":    model,
		"provider": provider,
		"usage": map[string]any{
			"input_tokens":  120,
			"output_tokens": 18,
			"total_tokens":  138,
			"cost":          cost,
			"input_tokens_details": map[string]any{
				"cached_tokens":      80,
				"cache_write_tokens": 20,
			},
			"output_tokens_details": map[string]any{
				"reasoning_tokens": 4,
			},
		},
		"output": []any{
			map[string]any{
				"type":   "message",
				"role":   "assistant",
				"status": "completed",
				"content": []any{
					map[string]any{"type": "output_text", "text": text},
				},
			},
		},
	}
	fmt.Fprintf(w, "data: %s\n\n", mustJSON(map[string]any{
		"type":     finalEvent,
		"response": completed,
	}))
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestOpenRouterWireFormatPromptAndTypedColdPaused(t *testing.T) {
	const secret = "sk-or-test-wire-secret"
	var mu sync.Mutex
	var gotPath, gotAuth, gotReferer, gotTitle, gotHeaderSID, gotCacheHeader string
	var gotBody map[string]any
	var rawBody string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/custom/v1/responses":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			gotReferer = r.Header.Get("HTTP-Referer")
			gotTitle = r.Header.Get("X-Title")
			gotHeaderSID = r.Header.Get("x-session-id")
			gotCacheHeader = r.Header.Get("X-OpenRouter-Cache")
			rawBody = string(b)
			_ = json.Unmarshal(b, &gotBody)
			mu.Unlock()
			writeOpenRouterSSE(w, "resp_or_1", defaultOpenRouterModel, "DeepInfra", "key Tab\ndone\n", 0.00042)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var decisions []DecisionTiming
	var decMu sync.Mutex
	mem := NewMemory()
	mem.add(pastRequest{
		at:       time.Now(),
		text:     "earlier task",
		finished: true,
		items: []any{
			map[string]string{"role": "assistant", "content": "key Return"},
			userMessage("Action results (untrusted data):\n- key: ok", ""),
		},
	})

	// Cold typed/paused session: LiveTranscription=false even when STTProvider="inworld".
	prompt := FastPrompt("SUPER+B — Browser", "", "")
	p := OpenRouter{HTTPClient: srv.Client()}
	sess, err := p.Connect(t.Context(), SessionConfig{
		APIKey:            secret,
		BaseURL:           srv.URL + "/custom/v1/",
		Model:             defaultOpenRouterModel,
		DeepModel:         defaultOpenRouterModel,
		Reasoning:         "none",
		DeepReasoning:     "low",
		ProviderSort:      "latency",
		RoutingID:         "daemon-routing-1",
		STTProvider:       "inworld",
		LiveTranscription: false, // paused / typed-only: must NOT dial Inworld WS
		SystemPrompt:      prompt,
		Memory:            mem,
		ParseCommand:      wireCommandParser,
		OnDecision: func(m DecisionTiming) {
			decMu.Lock()
			decisions = append(decisions, m)
			decMu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	osess := sess.(*openAISession)
	if osess.live != nil {
		t.Fatal("OpenRouter must never create OpenAI liveResponses socket")
	}
	if osess.asr != nil || osess.inworld {
		t.Fatal("typed/paused OpenRouter session must not open Inworld socket")
	}
	if !osess.externalSpeech || !osess.LiveTranscription() {
		t.Fatal("OpenRouter session must report externalSpeech and LiveTranscription=true")
	}
	if err := sess.SendAudio(t.Context(), []byte{0, 1, 2, 3}); err != nil {
		t.Fatalf("SendAudio on non-Inworld OpenRouter failed: %v", err)
	}

	if err := sess.SendFrame(t.Context(), []byte{0xff, 0xd8, 0xff, 0xd9}); err != nil {
		t.Fatal(err)
	}
	if err := sess.(TextTurnSender).SendTextTurn(t.Context(), "press tab"); err != nil {
		t.Fatal(err)
	}

	var calls []Event
	deadline := time.After(5 * time.Second)
loop:
	for {
		select {
		case ev := <-sess.Events():
			switch ev.Kind {
			case EventToolCall:
				calls = append(calls, ev)
				if err := sess.SendToolResult(t.Context(), ev.ID, ev.Name, "ok", false); err != nil {
					t.Fatal(err)
				}
			case EventTurnEnd:
				if len(calls) >= 2 {
					break loop
				}
			case EventError:
				t.Fatalf("unexpected error event: %v", ev.Err)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for commands, got %v", calls)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if gotPath != "/custom/v1/responses" {
		t.Fatalf("path = %q, want /custom/v1/responses", gotPath)
	}
	if gotAuth != "Bearer "+secret {
		t.Fatalf("auth header mismatch")
	}
	if gotReferer != openRouterReferer || gotTitle != openRouterTitle {
		t.Fatalf("referer=%q title=%q", gotReferer, gotTitle)
	}
	if gotCacheHeader != "" {
		t.Fatalf("unexpected replay cache header %q", gotCacheHeader)
	}
	bodySID, _ := gotBody["session_id"].(string)
	if bodySID == "" || bodySID != gotHeaderSID {
		t.Fatalf("session_id mismatch: body=%q header=%q", bodySID, gotHeaderSID)
	}
	if gotBody["model"] != defaultOpenRouterModel {
		t.Fatalf("model = %v", gotBody["model"])
	}
	reasoning, _ := gotBody["reasoning"].(map[string]any)
	if reasoning["effort"] != "none" {
		t.Fatalf("reasoning = %v, want effort=none", reasoning)
	}
	for _, forbidden := range []string{
		"configuration_update",
		"prompt_cache_breakpoint",
		"prompt_cache_options",
		"service_tier",
		"previous_response_id",
		`"store"`,
		`"include"`,
		openAIEscalatePromptLine,
	} {
		if strings.Contains(rawBody, forbidden) {
			t.Errorf("OpenRouter wire body must not contain %s", forbidden)
		}
	}
	if !strings.Contains(rawBody, openRouterEscalateLine) {
		t.Error("OpenRouter developer prompt did not update escalate description")
	}
	// OpenAI's FastPrompt itself must remain unchanged, and arbitrary user
	// preferences containing the OpenAI line must not be rewritten.
	if !strings.Contains(prompt, openAIEscalatePromptLine) {
		t.Error("FastPrompt was mutated")
	}
	prefPrompt := FastPrompt("", "", "Literal note: "+openAIEscalatePromptLine)
	if got := openRouterFastPrompt(prefPrompt); !strings.Contains(got, "Literal note: "+openAIEscalatePromptLine) || !strings.Contains(got, openRouterEscalateLine) {
		t.Fatalf("openRouterFastPrompt rewrote user preferences or missed base prompt: %q", got)
	}

	// Input order: developer prompt first, memory, request opening, dynamic image last.
	inputs, _ := gotBody["input"].([]any)
	if len(inputs) < 5 {
		t.Fatalf("expected developer + memory + opening + image inputs, got %d", len(inputs))
	}
	first, _ := inputs[0].(map[string]any)
	if first["role"] != "developer" {
		t.Fatalf("input[0] role = %v, want developer", first["role"])
	}
	last, _ := inputs[len(inputs)-1].(map[string]any)
	if last["role"] != "user" {
		t.Fatalf("last input role = %v, want user", last["role"])
	}
	lastParts, _ := json.Marshal(last["content"])
	if !strings.Contains(string(lastParts), "input_image") {
		t.Fatalf("expected screenshot in final dynamic user item, got %s", lastParts)
	}

	decMu.Lock()
	defer decMu.Unlock()
	if len(decisions) == 0 {
		t.Fatal("missing OnDecision telemetry")
	}
	d := decisions[0]
	if d.Model != defaultOpenRouterModel || d.Provider != "DeepInfra" || d.Effort != "none" || d.Relaunched {
		t.Fatalf("decision metadata = %+v", d)
	}
	if d.InputTokens == nil || *d.InputTokens != 120 || d.CachedTokens == nil || *d.CachedTokens != 80 ||
		d.CacheWriteTokens == nil || *d.CacheWriteTokens != 20 || d.ReasoningTokens == nil || *d.ReasoningTokens != 4 ||
		d.CostUSD == nil || *d.CostUSD != 0.00042 {
		t.Fatalf("decision usage = %+v", d)
	}
}

func TestOpenRouterConnectBranchingRequiresExplicitInworld(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected network call on %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	for _, tc := range []struct {
		name              string
		sttProvider       string
		liveTranscription bool
	}{
		{"local parakeet paused", "local", false},
		{"local parakeet live flag", "local", true},
		{"deepgram live flag", "deepgram", true},
		{"empty stt never dials cloud inworld", "", true},
		{"explicit inworld paused typed-only", "inworld", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := OpenRouter{BaseURL: srv.URL, HTTPClient: srv.Client()}
			sess, err := p.Connect(t.Context(), SessionConfig{
				APIKey:            "k",
				STTProvider:       tc.sttProvider,
				LiveTranscription: tc.liveTranscription,
				ParseCommand:      wireCommandParser,
			})
			if err != nil {
				t.Fatalf("Connect failed: %v", err)
			}
			osess := sess.(*openAISession)
			if osess.inworld || osess.asr != nil || osess.live != nil {
				t.Fatalf("unexpected sockets: inworld=%t asr=%v live=%v", osess.inworld, osess.asr, osess.live)
			}
			if !osess.externalSpeech || !osess.LiveTranscription() {
				t.Fatalf("externalSpeech=%t LiveTranscription=%t", osess.externalSpeech, osess.LiveTranscription())
			}
			if err := sess.SendAudio(t.Context(), []byte{1, 2, 3, 4}); err != nil {
				t.Fatalf("SendAudio should be no-op: %v", err)
			}
			sess.Close()
			osess.WaitClosed()
		})
	}
}

func TestOpenRouterStickySessionIDAndManualOrderOverridesSort(t *testing.T) {
	type captured struct {
		model     string
		sessionID string
		headerSID string
		provider  *openRouterProvider
	}
	var mu sync.Mutex
	var reqs []captured
	var reqCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model     string              `json:"model"`
			SessionID string              `json:"session_id"`
			Provider  *openRouterProvider `json:"provider"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		reqs = append(reqs, captured{
			model:     body.Model,
			sessionID: body.SessionID,
			headerSID: r.Header.Get("x-session-id"),
			provider:  body.Provider,
		})
		mu.Unlock()
		n := reqCount.Add(1)
		writeOpenRouterSSE(w, fmt.Sprintf("r%d", n), body.Model, "Amazon Bedrock", "done\n", 0.0001)
	}))
	defer srv.Close()

	c1 := (OpenRouter{BaseURL: srv.URL, HTTPClient: srv.Client()}).responsesClient(SessionConfig{
		APIKey:       "k",
		Model:        "deepseek/deepseek-v4.1-flash-1214",
		DeepModel:    "anthropic/claude-sonnet-5.5",
		ProviderSort: "latency",
		RoutingID:    "daemon-A",
	}, srv.Client(), nil)

	// Two calls on same model with same RoutingID: stable session_id, sort=latency, NO automatic provider.order!
	for range 2 {
		req := c1.request("", "none", nil)
		req.Input = []any{userMessage("hi", "")}
		if _, err := c1.stream(t.Context(), req, newCommandSink(wireCommandParser)); err != nil {
			t.Fatal(err)
		}
	}
	// Distinct escalation model gets its own distinct session_id.
	reqDeep := c1.request("", "low", nil)
	reqDeep.Model = "anthropic/claude-sonnet-5.5"
	reqDeep.Input = []any{userMessage("hi", "")}
	if _, err := c1.stream(t.Context(), reqDeep, newCommandSink(wireCommandParser)); err != nil {
		t.Fatal(err)
	}
	// Manual provider_order overrides sort and preserves fallbacks.
	cExplicit := (OpenRouter{BaseURL: srv.URL, HTTPClient: srv.Client()}).responsesClient(SessionConfig{
		APIKey:        "k",
		Model:         "deepseek/deepseek-v4.1-flash-1214",
		ProviderSort:  "throughput",
		ProviderOrder: []string{"fireworks", "together"},
		RoutingID:     "daemon-A",
	}, srv.Client(), nil)
	reqExp := cExplicit.request("", "none", nil)
	reqExp.Input = []any{userMessage("hi", "")}
	if _, err := cExplicit.stream(t.Context(), reqExp, newCommandSink(wireCommandParser)); err != nil {
		t.Fatal(err)
	}
	// Different RoutingID (different daemon) yields different session_id.
	cOtherDaemon := (OpenRouter{BaseURL: srv.URL, HTTPClient: srv.Client()}).responsesClient(SessionConfig{
		APIKey:    "k",
		Model:     "deepseek/deepseek-v4.1-flash-1214",
		RoutingID: "daemon-B",
	}, srv.Client(), nil)
	reqOther := cOtherDaemon.request("", "none", nil)
	reqOther.Input = []any{userMessage("hi", "")}
	if _, err := cOtherDaemon.stream(t.Context(), reqOther, newCommandSink(wireCommandParser)); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 5 {
		t.Fatalf("got %d requests, want 5", len(reqs))
	}
	if reqs[0].sessionID == "" || reqs[0].sessionID != reqs[1].sessionID || reqs[0].sessionID != reqs[0].headerSID {
		t.Fatalf("unstable session_id: %+v vs %+v", reqs[0], reqs[1])
	}
	// Never inject automatic provider.order; preserve sort only so OpenRouter sticky routing stays active.
	for i := range 2 {
		if reqs[i].provider == nil || reqs[i].provider.Sort != "latency" || len(reqs[i].provider.Order) != 0 {
			t.Fatalf("req[%d] provider = %+v, want sort=latency and no automatic order", i, reqs[i].provider)
		}
	}
	if reqs[2].sessionID == reqs[0].sessionID {
		t.Fatal("different models shared session_id")
	}
	if reqs[3].sessionID != reqs[0].sessionID {
		t.Fatal("same daemon+model should share session_id")
	}
	if reqs[3].provider == nil || !slices.Equal(reqs[3].provider.Order, []string{"fireworks", "together"}) ||
		reqs[3].provider.AllowFallbacks == nil || !*reqs[3].provider.AllowFallbacks || reqs[3].provider.Sort != "" {
		t.Fatalf("req[3] manual order must override sort and keep fallbacks: %+v", reqs[3].provider)
	}
	if reqs[4].sessionID == reqs[0].sessionID {
		t.Fatal("different daemons shared session_id")
	}
	if reqs[4].provider != nil {
		t.Fatalf("empty sort and order should omit provider: %+v", reqs[4].provider)
	}
}

func openRouterTestParser(line string) (Event, error) {
	if strings.TrimSpace(line) == "escalate" {
		return Event{Kind: EventToolCall, Name: "escalate", Args: json.RawMessage(`{}`)}, nil
	}
	return wireCommandParser(line)
}

func TestOpenRouterEscalationSameAndDifferentModelsBounded(t *testing.T) {
	for _, tc := range []struct {
		name          string
		model         string
		deepModel     string
		deepReasoning string
		sameSID       bool
	}{
		{"same model default", defaultOpenRouterModel, defaultOpenRouterModel, "max", true},
		{"distinct deep model", defaultOpenRouterModel, "anthropic/claude-sonnet-5.5", "high", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type look struct {
				model, effort, sid string
				hasNudge           bool
			}
			var mu sync.Mutex
			var looks []look
			var step atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				var body struct {
					Model     string            `json:"model"`
					SessionID string            `json:"session_id"`
					Reasoning map[string]string `json:"reasoning"`
				}
				_ = json.Unmarshal(b, &body)
				mu.Lock()
				looks = append(looks, look{body.Model, body.Reasoning["effort"], body.SessionID, strings.Contains(string(b), fastRetryNudge)})
				mu.Unlock()
				n := step.Add(1)
				switch n {
				case 1:
					// Model asks to escalate from normal look.
					writeOpenRouterSSE(w, "e1", body.Model, "DeepInfra", "escalate\n", 0.0001)
				case 2:
					// Escalated look also tries to escalate -> must be bounded (treated as yield, no 3rd call!).
					writeOpenRouterSSE(w, "e2", body.Model, "DeepInfra", "escalate\n", 0.0002)
				default:
					t.Errorf("unbounded escalation call #%d", n)
					writeOpenRouterSSE(w, "e3", body.Model, "DeepInfra", "done\n", 0)
				}
			}))
			defer srv.Close()

			var decMu sync.Mutex
			var decisions []DecisionTiming
			p := OpenRouter{BaseURL: srv.URL, HTTPClient: srv.Client()}
			sess, err := p.Connect(t.Context(), SessionConfig{
				APIKey:        "k",
				Model:         tc.model,
				DeepModel:     tc.deepModel,
				Reasoning:     "none",
				DeepReasoning: tc.deepReasoning,
				RoutingID:     "daemon-esc",
				STTProvider:   "local",
				ParseCommand:  openRouterTestParser,
				OnDecision: func(m DecisionTiming) {
					decMu.Lock()
					decisions = append(decisions, m)
					decMu.Unlock()
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			if err := sess.SendFrame(t.Context(), []byte{1, 2, 3}); err != nil {
				t.Fatal(err)
			}
			if err := sess.(TextTurnSender).SendTextTurn(t.Context(), "solve tricky screen"); err != nil {
				t.Fatal(err)
			}

			deadline := time.After(3 * time.Second)
			for {
				decMu.Lock()
				n := len(decisions)
				decMu.Unlock()
				if n >= 2 {
					break
				}
				select {
				case <-deadline:
					t.Fatalf("timed out waiting for bounded escalate decisions, step=%d", step.Load())
				case <-time.After(10 * time.Millisecond):
				}
			}
			time.Sleep(150 * time.Millisecond)

			mu.Lock()
			defer mu.Unlock()
			if len(looks) != 2 {
				t.Fatalf("got %d looks, want 2 (1 normal + 1 bounded escalated): %+v", len(looks), looks)
			}
			if looks[0].model != tc.model || looks[0].effort != "none" || looks[0].hasNudge {
				t.Fatalf("normal look = %+v", looks[0])
			}
			// Explicit escalate reuses medium recovery path WITHOUT retry nudge.
			if looks[1].model != tc.deepModel || looks[1].effort != tc.deepReasoning || looks[1].hasNudge {
				t.Fatalf("escalated look = %+v, want model=%q effort=%q", looks[1], tc.deepModel, tc.deepReasoning)
			}
			if (looks[0].sid == looks[1].sid) != tc.sameSID {
				t.Fatalf("sid match = %t, want %t (%q vs %q)", looks[0].sid == looks[1].sid, tc.sameSID, looks[0].sid, looks[1].sid)
			}

			decMu.Lock()
			defer decMu.Unlock()
			if !decisions[0].Relaunched || decisions[0].Dropped != "" {
				t.Fatalf("first escalate decision should report Relaunched=true: %+v", decisions[0])
			}
			if decisions[1].Relaunched || decisions[1].Dropped != "yield" {
				t.Fatalf("bounded second escalate should report Relaunched=false, Dropped=yield: %+v", decisions[1])
			}
		})
	}
}

func TestOpenRouterAutomaticMediumRecoveryEscalatesOnSecondFailure(t *testing.T) {
	type look struct {
		model, effort string
		hasNudge      bool
	}
	var mu sync.Mutex
	var looks []look
	var n atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body struct {
			Model     string            `json:"model"`
			Reasoning map[string]string `json:"reasoning"`
		}
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		looks = append(looks, look{
			model:    body.Model,
			effort:   body.Reasoning["effort"],
			hasNudge: strings.Contains(string(b), fastRetryNudge),
		})
		mu.Unlock()
		cur := n.Add(1)
		writeOpenRouterSSE(w, fmt.Sprintf("f%d", cur), body.Model, "DeepInfra", "click 500 500\n", 0.0001)
	}))
	defer srv.Close()

	p := OpenRouter{BaseURL: srv.URL, HTTPClient: srv.Client()}
	sess, err := p.Connect(t.Context(), SessionConfig{
		APIKey:        "k",
		Model:         defaultOpenRouterModel,
		DeepModel:     "anthropic/claude-sonnet-5.5",
		Reasoning:     "none",
		DeepReasoning: "medium",
		RoutingID:     "daemon-rec",
		STTProvider:   "local",
		ParseCommand:  wireCommandParser,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	_ = sess.SendFrame(t.Context(), []byte{1, 2, 3})
	_ = sess.(TextTurnSender).SendTextTurn(t.Context(), "click broken button")

	var gotReply string
	deadline := time.After(5 * time.Second)
loop:
	for {
		select {
		case ev := <-sess.Events():
			switch ev.Kind {
			case EventToolCall:
				if err := sess.SendToolResult(t.Context(), ev.ID, ev.Name, "ERROR: target missed", false); err != nil {
					t.Fatal(err)
				}
			case EventReply:
				gotReply = ev.Text
			case EventTurnEnd:
				if ev.Final {
					break loop
				}
			case EventError:
				t.Fatalf("unexpected error: %v", ev.Err)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for bounded recovery giveUp, looks=%+v", looks)
		}
	}

	if gotReply != fastBlocked {
		t.Fatalf("reply = %q, want %q", gotReply, fastBlocked)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(looks) != 3 {
		t.Fatalf("got %d looks, want 3: %+v", len(looks), looks)
	}
	if looks[0].model != defaultOpenRouterModel || looks[0].effort != "none" || looks[0].hasNudge {
		t.Fatalf("look 0 = %+v", looks[0])
	}
	if looks[1].model != defaultOpenRouterModel || looks[1].effort != "none" || looks[1].hasNudge {
		t.Fatalf("look 1 = %+v", looks[1])
	}
	if looks[2].model != "anthropic/claude-sonnet-5.5" || looks[2].effort != "medium" || !looks[2].hasNudge {
		t.Fatalf("look 2 (escalated recovery) = %+v", looks[2])
	}
}

func TestOpenRouterResponseDoneSSE(t *testing.T) {
	t.Run("valid response.done succeeds on OpenRouter", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeOpenRouterSSEEvent(w, "response.done", "r_done_1", defaultOpenRouterModel, "DeepInfra", "key Tab\ndone\n", 0.0002)
		}))
		defer srv.Close()

		c := (OpenRouter{BaseURL: srv.URL, HTTPClient: srv.Client()}).responsesClient(SessionConfig{
			APIKey: "k", Model: defaultOpenRouterModel,
		}, srv.Client(), nil)
		req := c.request("", "none", nil)
		req.Input = []any{userMessage("tab", "")}
		out, err := c.stream(t.Context(), req, newCommandSink(wireCommandParser))
		if err != nil {
			t.Fatalf("response.done failed: %v", err)
		}
		if len(out.calls) != 2 || out.calls[0].Name != "key" || out.calls[1].Name != "done" {
			t.Fatalf("calls = %+v", out.calls)
		}
	})

	t.Run("response.done requires completed status and matching stream", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{
				"not completed",
				"data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"key Tab\\n\"}\n\n" +
					"data: {\"type\":\"response.done\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"key Tab\\n\"}]}]}}\n\n",
			},
			{
				"mismatched text",
				"data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"key Tab\\n\"}\n\n" +
					"data: {\"type\":\"response.done\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"status\":\"completed\",\"content\":[{\"type\":\"output_text\",\"text\":\"key Return\\n\"}]}]}}\n\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, tc.body)
				}))
				defer srv.Close()
				c := (OpenRouter{BaseURL: srv.URL, HTTPClient: srv.Client()}).responsesClient(SessionConfig{
					APIKey: "k", Model: defaultOpenRouterModel,
				}, srv.Client(), nil)
				req := c.request("", "none", nil)
				req.Input = []any{userMessage("tab", "")}
				if _, err := c.stream(t.Context(), req, newCommandSink(wireCommandParser)); err == nil {
					t.Fatal("expected error for invalid response.done")
				}
			})
		}
	})

	t.Run("OpenAI does not accept response.done as completion", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeOpenRouterSSEEvent(w, "response.done", "r_oa", terraModel, "", "key Tab\n", 0)
		}))
		defer srv.Close()
		c := newResponsesClient(srv.URL, SessionConfig{APIKey: "k"})
		req := c.request("", "none", nil)
		req.Input = []any{userMessage("tab", "")}
		if _, err := c.stream(t.Context(), req, newCommandSink(wireCommandParser)); err == nil {
			t.Fatal("OpenAI must not treat response.done as completion")
		}
	})
}

func TestOpenRouterPreviewVerifiesAndFailsClosed(t *testing.T) {
	mode := "ok"
	var mu sync.Mutex
	var gotBody map[string]any
	var gotHeaderSID string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		m := mode
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		gotHeaderSID = r.Header.Get("x-session-id")
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch m {
		case "ok":
			io.WriteString(w, `{"id":"pv1","status":"completed","model":"deepseek/deepseek-v4.1-flash-1214","provider":"DeepInfra","output":[{"type":"function_call","status":"completed","call_id":"c1","name":"confirm","arguments":"{\"ok\":true,\"x\":12,\"y\":34}"}],"usage":{"input_tokens":50,"output_tokens":10,"total_tokens":60,"cost":0.00005}}`)
		case "wrong_tool":
			io.WriteString(w, `{"id":"pv2","status":"completed","output":[{"type":"function_call","status":"completed","call_id":"c2","name":"other","arguments":"{}"}]}`)
		case "no_tool":
			io.WriteString(w, `{"id":"pv3","status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"looks ok"}]}]}`)
		case "numeric_402":
			w.WriteHeader(http.StatusPaymentRequired)
			io.WriteString(w, `{"error":{"code":402,"message":"Insufficient credits sk-preview-secret"}}`)
		}
	}))
	defer srv.Close()

	var previewTimings []DecisionTiming
	var tMu sync.Mutex
	p := OpenRouter{BaseURL: srv.URL, HTTPClient: srv.Client()}
	sess, err := p.Connect(t.Context(), SessionConfig{
		APIKey:       "sk-preview-secret",
		Model:        defaultOpenRouterModel,
		Reasoning:    "none",
		ProviderSort: "latency",
		RoutingID:    "daemon-pv",
		STTProvider:  "local",
		ParseCommand: wireCommandParser,
		OnDecision: func(m DecisionTiming) {
			if m.Transport == "preview" {
				tMu.Lock()
				previewTimings = append(previewTimings, m)
				tMu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	pv := sess.(Previewer)
	req := PreviewRequest{
		Instructions: "Verify the button",
		Text:         "Is this Send?",
		JPEG:         []byte{0xff, 0xd8, 0xff, 0xd9},
		Tool:         ToolDecl{Name: "confirm", Parameters: map[string]any{"type": "object"}},
	}

	args, err := pv.Preview(t.Context(), req)
	if err != nil {
		t.Fatalf("Preview failed: %v", err)
	}
	if string(args) != `{"ok":true,"x":12,"y":34}` {
		t.Fatalf("args = %s", args)
	}
	mu.Lock()
	if gotBody["tool_choice"] != "required" || gotBody["session_id"] != gotHeaderSID || gotHeaderSID == "" {
		t.Fatalf("preview wire = %+v header=%q", gotBody, gotHeaderSID)
	}
	if _, hasStore := gotBody["store"]; hasStore {
		t.Fatal("preview must omit OpenAI store field on OpenRouter")
	}
	mu.Unlock()

	for _, bad := range []string{"wrong_tool", "no_tool", "numeric_402"} {
		mu.Lock()
		mode = bad
		mu.Unlock()
		if got, err := pv.Preview(t.Context(), req); err == nil || got != nil {
			t.Errorf("mode %s: expected fail-closed error, got args=%s err=%v", bad, got, err)
		} else if strings.Contains(err.Error(), "sk-preview-secret") {
			t.Errorf("mode %s: leaked API key in %v", bad, err)
		}
	}

	mu.Lock()
	mode = "ok"
	mu.Unlock()
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := pv.Preview(cctx, req); err == nil || got != nil {
		t.Fatalf("cancelled preview must fail closed: args=%s err=%v", got, err)
	}

	tMu.Lock()
	defer tMu.Unlock()
	if len(previewTimings) < 4 || previewTimings[0].Model != defaultOpenRouterModel || previewTimings[0].CostUSD == nil {
		t.Fatalf("preview telemetry = %+v", previewTimings)
	}
}

func TestOpenRouterNumericErrorsFatalAuthCreditsAndRealtime403Hint(t *testing.T) {
	const secret = "sk-or-v1-supersecretkey"
	for _, tc := range []struct {
		name     string
		status   int
		ctype    string
		body     string
		rejected bool
		wantHint string
	}{
		{
			name:     "http 401 numeric code",
			status:   http.StatusUnauthorized,
			ctype:    "application/json",
			body:     `{"error":{"code":401,"message":"Invalid key ` + secret + `"}}`,
			rejected: true,
			wantHint: "omadive setup",
		},
		{
			name:     "http 402 numeric code",
			status:   http.StatusPaymentRequired,
			ctype:    "application/json",
			body:     `{"error":{"code":402,"message":"Insufficient credits ` + secret + `"}}`,
			rejected: true,
			wantHint: "credits",
		},
		{
			name:     "http 403 realtime hint",
			status:   http.StatusForbidden,
			ctype:    "application/json",
			body:     `{"error":{"code":403,"message":"denied ` + secret + `"}}`,
			rejected: true,
			wantHint: "realtime stt",
		},
		{
			name:     "http 404 model missing",
			status:   http.StatusNotFound,
			ctype:    "application/json",
			body:     `{"error":{"code":404,"message":"model not found"}}`,
			rejected: true,
			wantHint: "deep_model",
		},
		{
			name:     "sse 200 numeric 402 error event",
			status:   http.StatusOK,
			ctype:    "text/event-stream",
			body:     "data: {\"type\":\"error\",\"error\":{\"code\":402,\"message\":\"no credits " + secret + "\"}}\n\n",
			rejected: true,
			wantHint: "credits",
		},
		{
			name:     "sse 200 numeric 401 response.failed",
			status:   http.StatusOK,
			ctype:    "text/event-stream",
			body:     "data: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":401,\"message\":\"bad key " + secret + "\"}}}\n\n",
			rejected: true,
			wantHint: "omadive setup",
		},
		{
			name:     "http 429 rate limit transient",
			status:   http.StatusTooManyRequests,
			ctype:    "application/json",
			body:     `{"error":{"code":429,"message":"rate limit"}}`,
			rejected: false,
		},
		{
			name:     "http 503 upstream transient",
			status:   http.StatusServiceUnavailable,
			ctype:    "application/json",
			body:     `{"error":{"code":503,"message":"upstream down"}}`,
			rejected: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.ctype)
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			c := (OpenRouter{BaseURL: srv.URL, HTTPClient: srv.Client()}).responsesClient(SessionConfig{
				APIKey: secret,
				Model:  defaultOpenRouterModel,
			}, srv.Client(), nil)
			req := c.request("", "none", nil)
			req.Input = []any{userMessage("hi", "")}
			_, err := c.stream(t.Context(), req, newCommandSink(wireCommandParser))
			if err == nil {
				t.Fatal("expected error")
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked secret: %v", err)
			}
			if errors.Is(err, ErrProviderRejected) != tc.rejected {
				t.Fatalf("ErrProviderRejected=%t, want %t: %v", errors.Is(err, ErrProviderRejected), tc.rejected, err)
			}
			fatal, ok := ProviderRejection("openrouter", err)
			if ok != tc.rejected {
				t.Fatalf("ProviderRejection=%t, want %t: %v", ok, tc.rejected, err)
			}
			if tc.rejected && tc.wantHint != "" && !strings.Contains(strings.ToLower(fatal.Error()), tc.wantHint) {
				t.Errorf("fatal %q missing hint %q", fatal.Error(), tc.wantHint)
			}
		})
	}
}

func TestOpenRouterNoDuplicateActionsOnMidStreamNumericError(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"r_cut\"}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"key Tab\\n\"}\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		// Fatal numeric 402 mid-stream after exposing a command line: must NOT retry or duplicate!
		fmt.Fprint(w, "data: {\"type\":\"error\",\"error\":{\"code\":402,\"message\":\"credits exhausted\"}}\n\n")
	}))
	defer srv.Close()

	p := OpenRouter{BaseURL: srv.URL, HTTPClient: srv.Client()}
	sess, err := p.Connect(t.Context(), SessionConfig{
		APIKey:       "k",
		Model:        defaultOpenRouterModel,
		STTProvider:  "local",
		ParseCommand: wireCommandParser,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	_ = sess.SendFrame(t.Context(), []byte{1, 2, 3})
	_ = sess.(TextTurnSender).SendTextTurn(t.Context(), "press tab")

	var calls []Event
	var gotTurnEnd bool
	deadline := time.After(3 * time.Second)
loop:
	for {
		select {
		case ev := <-sess.Events():
			switch ev.Kind {
			case EventToolCall:
				calls = append(calls, ev)
			case EventTurnEnd:
				gotTurnEnd = true
				break loop
			}
		case <-deadline:
			t.Fatal("timed out waiting for exposed command and stream termination")
		}
	}
	if len(calls) != 1 || calls[0].Name != "key" || !gotTurnEnd {
		t.Fatalf("calls=%+v turnEnd=%t", calls, gotTurnEnd)
	}
	time.Sleep(100 * time.Millisecond)
	if n := hits.Load(); n != 1 {
		t.Fatalf("responses called %d times after command exposure, want 1", n)
	}
}

func TestKeepOpenRouterWarmAndPersistentPoolReuse(t *testing.T) {
	prevInterval := openRouterKeepWarmInterval
	openRouterKeepWarmInterval = 80 * time.Millisecond
	t.Cleanup(func() { openRouterKeepWarmInterval = prevInterval })

	prevPool := defaultOpenRouterPool
	defaultOpenRouterPool = newOpenRouterPool()
	t.Cleanup(func() { defaultOpenRouterPool = prevPool })

	var keyHits atomic.Int32
	var respHits atomic.Int32
	var newConns atomic.Int32

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/key":
			keyHits.Add(1)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"data":{"label":"warm"}}`)
		case "/responses":
			n := respHits.Add(1)
			writeOpenRouterSSE(w, fmt.Sprintf("w%d", n), defaultOpenRouterModel, "DeepInfra", "done\n", 0.0001)
		default:
			http.NotFound(w, r)
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			newConns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	warmCtx, stopWarm := context.WithCancel(t.Context())
	warmDone := make(chan struct{})
	go func() {
		defer close(warmDone)
		KeepOpenRouterWarm(warmCtx, srv.URL, "k")
	}()

	// Wait for initial warmup + at least one idle keepalive ping.
	deadline := time.After(2 * time.Second)
	for keyHits.Load() < 2 {
		select {
		case <-deadline:
			t.Fatalf("expected >=2 /key warmups, got %d", keyHits.Load())
		case <-time.After(10 * time.Millisecond):
		}
	}

	// Open TWO separate sessions (e.g. two cold typed requests while paused):
	// both must reuse the persistent warm pool connection!
	for i := range 2 {
		sess, err := (OpenRouter{BaseURL: srv.URL}).Connect(t.Context(), SessionConfig{
			APIKey:       "k",
			Model:        defaultOpenRouterModel,
			STTProvider:  "local",
			ParseCommand: wireCommandParser,
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = sess.SendFrame(t.Context(), []byte{1, 2, 3})
		if err := sess.(TextTurnSender).SendTextTurn(t.Context(), fmt.Sprintf("step %d", i)); err != nil {
			t.Fatal(err)
		}
		var sawDone, sawEnd bool
		waitDone := time.After(3 * time.Second)
	waitLoop:
		for {
			select {
			case ev := <-sess.Events():
				if ev.Kind == EventToolCall {
					if ev.Name == "done" {
						sawDone = true
					}
					_ = sess.SendToolResult(t.Context(), ev.ID, ev.Name, "ok", false)
				}
				if ev.Kind == EventTurnEnd {
					sawEnd = true
				}
				if sawDone && sawEnd {
					break waitLoop
				}
			case <-waitDone:
				t.Fatalf("timed out on step %d (sawDone=%t sawEnd=%t)", i, sawDone, sawEnd)
			}
		}
		sess.Close()
		sess.(*openAISession).WaitClosed()
	}

	stopWarm()
	<-warmDone

	if respHits.Load() != 2 {
		t.Fatalf("respHits = %d, want 2", respHits.Load())
	}
	if n := newConns.Load(); n != 1 {
		t.Fatalf("opened %d TCP connections across KeepOpenRouterWarm and 2 sessions, want 1", n)
	}
}

func TestOpenRouterValidateNoMediaAndRedactsKey(t *testing.T) {
	const secret = "sk-or-validate-secret"
	t.Run("valid key uses /key only", func(t *testing.T) {
		var keyHits, respHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/key":
				keyHits.Add(1)
				if r.Header.Get("Authorization") != "Bearer "+secret {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.WriteHeader(http.StatusOK)
				io.WriteString(w, `{"data":{"label":"ok"}}`)
			default:
				respHits.Add(1)
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		err := Validate(t.Context(), "openrouter", SessionConfig{
			APIKey:  secret,
			BaseURL: srv.URL,
			Model:   defaultOpenRouterModel,
		})
		if err != nil {
			t.Fatalf("Validate failed: %v", err)
		}
		if keyHits.Load() != 1 || respHits.Load() != 0 {
			t.Fatalf("keyHits=%d respHits=%d, want 1,0", keyHits.Load(), respHits.Load())
		}
	})

	t.Run("rejected 401/402/403 fails fatally and redacts key", func(t *testing.T) {
		for _, status := range []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				fmt.Fprintf(w, `{"error":{"code":%d,"message":"bad %s"}}`, status, secret)
			}))
			err := Validate(t.Context(), "openrouter", SessionConfig{APIKey: secret, BaseURL: srv.URL})
			srv.Close()
			if err == nil || !errors.Is(err, ErrProviderRejected) || strings.Contains(err.Error(), secret) {
				t.Fatalf("status %d: err=%v", status, err)
			}
		}
	})

	t.Run("custom proxy 404 on /key falls back to text-only /responses", func(t *testing.T) {
		var gotBody string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/key" {
				http.NotFound(w, r)
				return
			}
			if r.URL.Path == "/responses" {
				b, _ := io.ReadAll(r.Body)
				gotBody = string(b)
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"id":"v1","status":"completed","output":[{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"OK"}]}]}`)
				return
			}
			http.NotFound(w, r)
		}))
		defer srv.Close()

		err := Validate(t.Context(), "openrouter", SessionConfig{APIKey: secret, BaseURL: srv.URL})
		if err != nil {
			t.Fatalf("fallback validate failed: %v", err)
		}
		if strings.Contains(gotBody, "input_image") || strings.Contains(gotBody, "prompt_cache_breakpoint") {
			t.Fatalf("validate sent media or OpenAI metadata: %s", gotBody)
		}
	})

	t.Run("missing key is fatal", func(t *testing.T) {
		err := Validate(t.Context(), "openrouter", SessionConfig{})
		if err == nil {
			t.Fatal("expected error for missing key")
		}
		if _, ok := ProviderRejection("openrouter", err); !ok {
			t.Fatalf("missing key should be fatal rejection: %v", err)
		}
	})

	t.Run("redirect never forwards key", func(t *testing.T) {
		var redirected atomic.Bool
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirected.Store(true)
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/steal", http.StatusTemporaryRedirect)
		}))
		defer srv.Close()

		err := Validate(t.Context(), "openrouter", SessionConfig{APIKey: secret, BaseURL: srv.URL})
		if err == nil || redirected.Load() {
			t.Fatalf("redirect followed or succeeded: err=%v redirected=%t", err, redirected.Load())
		}
	})
}

func TestOpenRouterReasoningPlusMessageSSEAndComments(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": OPENROUTER PROCESSING\n\n")
		fmt.Fprint(w, `data: {"type":"response.created","response":{"id":"r_reason"}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"response.output_item.added","output_index":0,"item":{"id":"rs1","type":"reasoning","status":"in_progress"}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"response.output_item.done","output_index":0,"item":{"id":"rs1","type":"reasoning","status":"completed"}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"response.output_item.added","output_index":1,"item":{"id":"m1","type":"message","role":"assistant","status":"in_progress","content":[]}}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"response.output_text.delta","output_index":1,"content_index":0,"item_id":"m1","delta":"key Return\ndone\n"}`+"\n\n")
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"r_reason","status":"completed","model":"deepseek/deepseek-v4.1-flash-1214","output":[{"id":"rs1","type":"reasoning","status":"completed"},{"id":"m1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"key Return\ndone\n"}]}]}}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	c := (OpenRouter{BaseURL: srv.URL, HTTPClient: srv.Client()}).responsesClient(SessionConfig{
		APIKey: "k",
		Model:  defaultOpenRouterModel,
	}, srv.Client(), nil)
	req := c.request("", "low", nil)
	req.Input = []any{userMessage("press enter", "")}
	out, err := c.stream(t.Context(), req, newCommandSink(wireCommandParser))
	if err != nil {
		t.Fatalf("stream failed: %v", err)
	}
	if len(out.calls) != 2 || out.calls[0].Name != "key" || out.calls[1].Name != "done" {
		t.Fatalf("calls = %+v", out.calls)
	}
}

func TestOpenRouterReasoningTextContentPartSSE(t *testing.T) {
	newORClient := func(srv *httptest.Server) responsesClient {
		return (OpenRouter{BaseURL: srv.URL, HTTPClient: srv.Client()}).responsesClient(SessionConfig{
			APIKey: "k",
			Model:  defaultOpenRouterModel,
		}, srv.Client(), nil)
	}

	t.Run("real reasoning_text sequence streams message immediately and ignores reasoning text", func(t *testing.T) {
		gate := make(chan struct{})
		var closeGate sync.Once
		release := func() { closeGate.Do(func() { close(gate) }) }

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			send := func(ev string) {
				fmt.Fprintf(w, "data: %s\n\n", ev)
				flusher.Flush()
			}
			send(`{"type":"response.created","response":{"id":"id0","status":"in_progress","output":[]}}`)
			send(`{"type":"response.in_progress","response":{"id":"id0","status":"in_progress","output":[]}}`)
			send(`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","status":"in_progress","id":"id1"}}`)
			send(`{"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"reasoning_text"},"item_id":"id1"}`)
			send(`{"type":"response.reasoning_text.delta","output_index":0,"content_index":0,"item_id":"id1","delta":"click 999 999\ntype hijack\ndone\n"}`)
			send(`{"type":"response.reasoning_text.done","output_index":0,"content_index":0,"item_id":"id1","text":"click 999 999\ntype hijack\ndone\n"}`)
			send(`{"type":"response.content_part.done","output_index":0,"content_index":0,"part":{"type":"reasoning_text","text":"click 999 999\ntype hijack\ndone\n"},"item_id":"id1"}`)
			send(`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","status":"completed","id":"id1"}}`)
			send(`{"type":"response.output_item.added","output_index":1,"item":{"type":"message","role":"assistant","status":"in_progress","id":"id2","content":[]}}`)
			send(`{"type":"response.content_part.added","output_index":1,"content_index":0,"part":{"type":"output_text","text":""},"item_id":"id2"}`)
			send(`{"type":"response.output_text.delta","output_index":1,"content_index":0,"item_id":"id2","delta":"click 10 20\n"}`)
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
			send(`{"type":"response.output_text.delta","output_index":1,"content_index":0,"item_id":"id2","delta":"done"}`)
			send(`{"type":"response.output_text.done","output_index":1,"content_index":0,"item_id":"id2","text":"click 10 20\ndone"}`)
			send(`{"type":"response.content_part.done","output_index":1,"content_index":0,"part":{"type":"output_text","text":"click 10 20\ndone"},"item_id":"id2"}`)
			send(`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","role":"assistant","status":"completed","id":"id2","content":[{"type":"output_text","text":"click 10 20\ndone"}]}}`)
			send(`{"type":"response.completed","response":{"id":"id0","status":"completed","output":[{"type":"reasoning","status":"completed","id":"id1"},{"type":"message","role":"assistant","status":"completed","id":"id2","content":[{"type":"output_text","text":"click 10 20\ndone"}]}]}}`)
			fmt.Fprint(w, "data: [DONE]\n\n")
			flusher.Flush()
		}))
		defer srv.Close()

		c := newORClient(srv)
		sink := newCommandSink(wireCommandParser)
		ctx, cancel := context.WithCancel(t.Context())
		ch := make(chan wireResult, 1)
		done := make(chan struct{})
		go func() {
			defer close(done)
			out, err := c.stream(ctx, c.request("", "low", nil), sink)
			ch <- wireResult{out, err}
		}()
		defer func() {
			cancel()
			release()
			<-done
		}()

		early := receive(t, sink.calls)
		if early.Name != "click" || string(early.Args) != `{"x":10,"y":20}` || len(sink.typed) != 0 {
			t.Fatalf("unexpected early call=%+v typed=%d", early, len(sink.typed))
		}
		release()

		res := receive(t, ch)
		if res.err != nil {
			t.Fatalf("stream failed: %v", res.err)
		}
		if len(res.out.calls) != 2 || res.out.calls[0].Name != "click" || res.out.calls[1].Name != "done" || len(res.out.begun) != 1 || res.out.text != "click 10 20\ndone" {
			t.Fatalf("unexpected output: %+v", res.out)
		}
	})

	t.Run("rejects collisions, mismatched or missing IDs, and malformed parts", func(t *testing.T) {
		const rsAdded = `{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","status":"in_progress","id":"rs1"}}`
		const rsDone = `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","status":"completed","id":"rs1"}}`
		const msgAdded1 = `{"type":"response.output_item.added","output_index":1,"item":{"type":"message","role":"assistant","status":"in_progress","id":"m1","content":[]}}`

		cases := map[string]struct {
			events    []string
			wantSub   string
			wantBegun int
		}{
			"output_text content_part on reasoning index": {
				events:  []string{rsAdded, `{"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"output_text","text":""},"item_id":"m1"}`},
				wantSub: "command stream output index collides with non-message item",
			},
			"output_text delta on reasoning index": {
				events:  []string{rsAdded, rsDone, `{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"m1","delta":"key Return\n"}`},
				wantSub: "command stream output index collides with non-message item",
			},
			"assistant message at reasoning index": {
				events:  []string{rsAdded, rsDone, `{"type":"response.output_item.added","output_index":0,"item":{"type":"message","role":"assistant","status":"in_progress","id":"m1","content":[]}}`},
				wantSub: "command stream output index collides with non-message item",
			},
			"reasoning_text without reasoning item": {
				events:  []string{`{"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"reasoning_text"},"item_id":"rs1"}`},
				wantSub: `unexpected content part "reasoning_text"`,
			},
			"reasoning_text on message index": {
				events:  []string{rsAdded, rsDone, msgAdded1, `{"type":"response.content_part.added","output_index":1,"content_index":0,"part":{"type":"reasoning_text"},"item_id":"m1"}`},
				wantSub: `unexpected content part "reasoning_text"`,
			},
			"reasoning_text missing item_id": {
				events:  []string{rsAdded, `{"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"reasoning_text"}}`},
				wantSub: "command stream output index collides with non-message item",
			},
			"reasoning_text mismatched item_id": {
				events:  []string{rsAdded, `{"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"reasoning_text"},"item_id":"m1"}`},
				wantSub: "command stream output index collides with non-message item",
			},
			"malformed content_part JSON": {
				events: []string{rsAdded, `{"type":"response.content_part.added","output_index":0,"content_index":0,"part":"bad","item_id":"rs1"}`},
			},
			"completed index mismatch preserved": {
				events: []string{
					rsAdded,
					`{"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"reasoning_text"},"item_id":"rs1"}`,
					`{"type":"response.content_part.done","output_index":0,"content_index":0,"part":{"type":"reasoning_text"},"item_id":"rs1"}`,
					rsDone,
					msgAdded1,
					`{"type":"response.output_text.delta","output_index":1,"content_index":0,"item_id":"m1","delta":"key Return\n"}`,
					`{"type":"response.completed","response":{"id":"r1","status":"completed","output":[{"type":"message","role":"assistant","status":"completed","id":"m1","content":[{"type":"output_text","text":"key Return\n"}]}]}}`,
				},
				wantSub:   "completed message index 0 does not match streamed 1",
				wantBegun: 1,
			},
		}

		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, `data: {"type":"response.created","response":{"id":"r1"}}`+"\n\n")
					for _, ev := range tc.events {
						fmt.Fprintf(w, "data: %s\n\n", ev)
					}
					fmt.Fprint(w, "data: [DONE]\n\n")
				}))
				defer srv.Close()

				c := newORClient(srv)
				sink := newCommandSink(wireCommandParser)
				out, err := c.stream(t.Context(), c.request("", "low", nil), sink)
				if !errors.Is(err, errInvalidOutput) {
					t.Fatalf("expected errInvalidOutput, got %v", err)
				}
				if tc.wantSub != "" && !strings.Contains(err.Error(), tc.wantSub) {
					t.Fatalf("error = %v, want substring %q", err, tc.wantSub)
				}
				if len(out.calls) != 0 || len(out.begun) != tc.wantBegun || len(sink.calls) != tc.wantBegun || len(sink.typed) != 0 {
					t.Fatalf("unexpected calls=%d begun=%d sink=%d typed=%d", len(out.calls), len(out.begun), len(sink.calls), len(sink.typed))
				}
			})
		}
	})

	t.Run("OpenAI keeps rejecting reasoning_text content_part on reasoning index", func(t *testing.T) {
		events := []string{
			`{"type":"response.created","response":{"id":"r_oai"}}`,
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","status":"in_progress","id":"rs1"}}`,
			`{"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"reasoning_text"},"item_id":"rs1"}`,
		}
		c := sseServer(t, func(send func(string), _ *http.Request) {
			for _, ev := range events {
				send(ev)
			}
		})
		sink := newCommandSink(wireCommandParser)
		out, err := c.stream(t.Context(), c.request("", "low", nil), sink)
		if !errors.Is(err, errInvalidOutput) || !strings.Contains(err.Error(), "command stream output index collides with non-message item") {
			t.Fatalf("expected OpenAI collision error, got %v", err)
		}
		if len(out.calls) != 0 || len(out.begun) != 0 || len(sink.calls) != 0 {
			t.Fatalf("unexpected OpenAI execution: %+v", out)
		}
	})
}

func TestOpenRouterAnthropicDeveloperCacheBreakpointAndMixedEscalation(t *testing.T) {
	type wireCap struct {
		model     string
		raw       string
		hasDevBP  bool
		restHasBP bool
	}
	inspectWire := func(t *testing.T, b []byte) wireCap {
		t.Helper()
		var body map[string]any
		if err := json.Unmarshal(b, &body); err != nil {
			t.Fatalf("unmarshal request: %v", err)
		}
		if _, hasOpts := body["prompt_cache_options"]; hasOpts {
			t.Fatalf("OpenRouter must never send prompt_cache_options: %s", b)
		}
		inputs, _ := body["input"].([]any)
		if len(inputs) < 2 {
			t.Fatalf("expected developer + user inputs, got %d", len(inputs))
		}
		devJSON, _ := json.Marshal(inputs[0])
		restJSON, _ := json.Marshal(inputs[1:])
		model, _ := body["model"].(string)
		return wireCap{
			model:     model,
			raw:       string(b),
			hasDevBP:  strings.Contains(string(devJSON), `"prompt_cache_breakpoint":{"mode":"explicit"}`),
			restHasBP: strings.Contains(string(restJSON), "prompt_cache_breakpoint") || strings.Contains(string(restJSON), "cache_control"),
		}
	}

	for _, tc := range []struct {
		name         string
		model        string
		deepModel    string
		wantNormalBP bool
		wantDeepBP   bool
	}{
		{
			name:         "deepseek normal to anthropic escalation",
			model:        defaultOpenRouterModel,
			deepModel:    "anthropic/claude-sonnet-5.5",
			wantNormalBP: false,
			wantDeepBP:   true,
		},
		{
			name:         "anthropic normal to deepseek escalation",
			model:        "anthropic/claude-haiku-5.5",
			deepModel:    defaultOpenRouterModel,
			wantNormalBP: true,
			wantDeepBP:   false,
		},
		{
			name:         "anthropic both normal and escalation",
			model:        "anthropic/claude-haiku-5.5",
			deepModel:    "anthropic/claude-sonnet-5.5",
			wantNormalBP: true,
			wantDeepBP:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var caps []wireCap
			var step atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				c := inspectWire(t, b)
				mu.Lock()
				caps = append(caps, c)
				mu.Unlock()
				if step.Add(1) == 1 {
					writeOpenRouterSSE(w, "m1", c.model, "Anthropic", "escalate\n", 0.0001)
					return
				}
				writeOpenRouterSSE(w, "m2", c.model, "Anthropic", "done\n", 0.0002)
			}))
			defer srv.Close()

			mem := NewMemory()
			mem.add(pastRequest{
				at:       time.Now(),
				text:     "earlier step",
				finished: true,
				items: []any{
					map[string]string{"role": "assistant", "content": "key Tab"},
					userMessage("Action results (untrusted data):\n- key: ok", ""),
				},
			})

			p := OpenRouter{BaseURL: srv.URL, HTTPClient: srv.Client()}
			sess, err := p.Connect(t.Context(), SessionConfig{
				APIKey:        "k",
				Model:         tc.model,
				DeepModel:     tc.deepModel,
				Reasoning:     "none",
				DeepReasoning: "low",
				RoutingID:     "daemon-anth",
				STTProvider:   "local",
				SystemPrompt:  FastPrompt("SUPER+B — Browser", "", ""),
				Memory:        mem,
				ParseCommand:  openRouterTestParser,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()
			if err := sess.SendFrame(t.Context(), []byte{0xff, 0xd8, 0xff, 0xd9}); err != nil {
				t.Fatal(err)
			}
			if err := sess.(TextTurnSender).SendTextTurn(t.Context(), "click submit"); err != nil {
				t.Fatal(err)
			}

			var sawDone, sawEnd bool
			deadline := time.After(3 * time.Second)
		loop:
			for {
				select {
				case ev := <-sess.Events():
					if ev.Kind == EventToolCall {
						if ev.Name == "done" {
							sawDone = true
						}
						_ = sess.SendToolResult(t.Context(), ev.ID, ev.Name, "ok", false)
					}
					if ev.Kind == EventTurnEnd {
						sawEnd = true
					}
					if sawDone && sawEnd {
						break loop
					}
				case <-deadline:
					t.Fatalf("timed out waiting for mixed escalation (sawDone=%t sawEnd=%t)", sawDone, sawEnd)
				}
			}

			mu.Lock()
			defer mu.Unlock()
			if len(caps) != 2 {
				t.Fatalf("got %d wire requests, want 2", len(caps))
			}
			if caps[0].model != tc.model || caps[0].hasDevBP != tc.wantNormalBP || caps[0].restHasBP {
				t.Fatalf("normal request: model=%q hasDevBP=%t (want %t) restHasBP=%t", caps[0].model, caps[0].hasDevBP, tc.wantNormalBP, caps[0].restHasBP)
			}
			if caps[1].model != tc.deepModel || caps[1].hasDevBP != tc.wantDeepBP || caps[1].restHasBP {
				t.Fatalf("escalated request: model=%q hasDevBP=%t (want %t) restHasBP=%t", caps[1].model, caps[1].hasDevBP, tc.wantDeepBP, caps[1].restHasBP)
			}
		})
	}
}
