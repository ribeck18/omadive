package stream

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func assertTokenPtr(t *testing.T, name string, got *int, wantNil bool, want int) {
	t.Helper()
	if wantNil {
		if got != nil {
			t.Fatalf("%s = %d, want nil", name, *got)
		}
		return
	}
	if got == nil {
		t.Fatalf("%s = nil, want %d", name, want)
	}
	if *got != want {
		t.Fatalf("%s = %d, want %d", name, *got, want)
	}
}

func TestResponseDataUsageAndEffortParsing(t *testing.T) {
	t.Run("full usage and known effort", func(t *testing.T) {
		for _, effort := range []string{"none", "minimal", "low", "medium", "high", "xhigh"} {
			raw := fmt.Sprintf(`{
				"id":"r1","status":"completed","service_tier":"fast",
				"reasoning":{"effort":%q,"summary":null},
				"usage":{
					"input_tokens":1420,
					"input_tokens_details":{"cached_tokens":1024,"cache_write_tokens":396},
					"output_tokens":48,
					"output_tokens_details":{"reasoning_tokens":12},
					"total_tokens":1468
				},
				"output":[]
			}`, effort)
			var data responseData
			if err := json.Unmarshal([]byte(raw), &data); err != nil {
				t.Fatal(err)
			}
			out, err := data.validated()
			if err != nil {
				t.Fatal(err)
			}
			if out.timing.ServiceTier != "fast" || out.timing.Effort != effort {
				t.Fatalf("tier=%q effort=%q, want fast/%s", out.timing.ServiceTier, out.timing.Effort, effort)
			}
			assertTokenPtr(t, "in", out.timing.InputTokens, false, 1420)
			assertTokenPtr(t, "out", out.timing.OutputTokens, false, 48)
			assertTokenPtr(t, "cached", out.timing.CachedTokens, false, 1024)
			assertTokenPtr(t, "cache_write", out.timing.CacheWriteTokens, false, 396)
			assertTokenPtr(t, "reasoning", out.timing.ReasoningTokens, false, 12)
			assertTokenPtr(t, "total", out.timing.TotalTokens, false, 1468)
		}
	})

	t.Run("observed zeros are non-nil", func(t *testing.T) {
		raw := `{
			"id":"r2","status":"completed","service_tier":"default",
			"reasoning":{"effort":"none"},
			"usage":{
				"input_tokens":0,
				"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},
				"output_tokens":0,
				"output_tokens_details":{"reasoning_tokens":0},
				"total_tokens":0
			},
			"output":[]
		}`
		var data responseData
		if err := json.Unmarshal([]byte(raw), &data); err != nil {
			t.Fatal(err)
		}
		out, err := data.validated()
		if err != nil {
			t.Fatal(err)
		}
		assertTokenPtr(t, "in", out.timing.InputTokens, false, 0)
		assertTokenPtr(t, "out", out.timing.OutputTokens, false, 0)
		assertTokenPtr(t, "cached", out.timing.CachedTokens, false, 0)
		assertTokenPtr(t, "cache_write", out.timing.CacheWriteTokens, false, 0)
		assertTokenPtr(t, "reasoning", out.timing.ReasoningTokens, false, 0)
		assertTokenPtr(t, "total", out.timing.TotalTokens, false, 0)
	})

	t.Run("missing and null usage fields stay nil", func(t *testing.T) {
		for _, raw := range []string{
			`{"id":"r3","status":"completed","output":[]}`,
			`{"id":"r3","status":"completed","reasoning":null,"usage":null,"output":[]}`,
			`{"id":"r3","status":"completed","reasoning":{"effort":null},"usage":{},"output":[]}`,
		} {
			var data responseData
			if err := json.Unmarshal([]byte(raw), &data); err != nil {
				t.Fatal(err)
			}
			out, err := data.validated()
			if err != nil {
				t.Fatal(err)
			}
			if out.timing.ServiceTier != "unspecified" || out.timing.Effort != "unspecified" {
				t.Fatalf("tier=%q effort=%q, want unspecified", out.timing.ServiceTier, out.timing.Effort)
			}
			assertTokenPtr(t, "in", out.timing.InputTokens, true, 0)
			assertTokenPtr(t, "out", out.timing.OutputTokens, true, 0)
			assertTokenPtr(t, "cached", out.timing.CachedTokens, true, 0)
			assertTokenPtr(t, "cache_write", out.timing.CacheWriteTokens, true, 0)
			assertTokenPtr(t, "reasoning", out.timing.ReasoningTokens, true, 0)
			assertTokenPtr(t, "total", out.timing.TotalTokens, true, 0)
		}
	})

	t.Run("partial usage does not synthesize omitted fields", func(t *testing.T) {
		raw := `{
			"id":"r4","status":"completed","service_tier":"priority",
			"reasoning":{"effort":"low"},
			"usage":{
				"input_tokens":500,
				"input_tokens_details":null,
				"output_tokens":25,
				"output_tokens_details":{}
			},
			"output":[]
		}`
		var data responseData
		if err := json.Unmarshal([]byte(raw), &data); err != nil {
			t.Fatal(err)
		}
		out, err := data.validated()
		if err != nil {
			t.Fatal(err)
		}
		if out.timing.ServiceTier != "priority" || out.timing.Effort != "low" {
			t.Fatalf("tier=%q effort=%q", out.timing.ServiceTier, out.timing.Effort)
		}
		assertTokenPtr(t, "in", out.timing.InputTokens, false, 500)
		assertTokenPtr(t, "out", out.timing.OutputTokens, false, 25)
		assertTokenPtr(t, "cached", out.timing.CachedTokens, true, 0)
		assertTokenPtr(t, "cache_write", out.timing.CacheWriteTokens, true, 0)
		assertTokenPtr(t, "reasoning", out.timing.ReasoningTokens, true, 0)
		assertTokenPtr(t, "total", out.timing.TotalTokens, true, 0)
	})

	t.Run("unknown effort tier and negative counts are sanitized", func(t *testing.T) {
		raw := `{
			"id":"r5","status":"completed",
			"service_tier":"fast\nstream openai stopped reason=user",
			"reasoning":{"effort":"extreme foo=bar"},
			"usage":{
				"input_tokens":-5,
				"input_tokens_details":{"cached_tokens":-1,"cache_write_tokens":-4},
				"output_tokens":10,
				"output_tokens_details":{"reasoning_tokens":-3},
				"total_tokens":-2
			},
			"output":[]
		}`
		var data responseData
		if err := json.Unmarshal([]byte(raw), &data); err != nil {
			t.Fatal(err)
		}
		out, err := data.validated()
		if err != nil {
			t.Fatal(err)
		}
		if out.timing.ServiceTier != "unspecified" || out.timing.Effort != "unspecified" {
			t.Fatalf("tier=%q effort=%q, want unspecified", out.timing.ServiceTier, out.timing.Effort)
		}
		assertTokenPtr(t, "in", out.timing.InputTokens, true, 0)
		assertTokenPtr(t, "out", out.timing.OutputTokens, false, 10)
		assertTokenPtr(t, "cached", out.timing.CachedTokens, true, 0)
		assertTokenPtr(t, "cache_write", out.timing.CacheWriteTokens, true, 0)
		assertTokenPtr(t, "reasoning", out.timing.ReasoningTokens, true, 0)
		assertTokenPtr(t, "total", out.timing.TotalTokens, true, 0)
	})
}

func TestResponseUsageAcrossTransportsAndSession(t *testing.T) {
	const responseJSON = `{"id":"r1","status":"completed","service_tier":"fast","reasoning":{"effort":"none"},"usage":{"input_tokens":320,"input_tokens_details":{"cached_tokens":256,"cache_write_tokens":64},"output_tokens":14,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":334},"output":[]}`
	checkTiming := func(t *testing.T, m DecisionTiming) {
		t.Helper()
		if m.ServiceTier != "fast" || m.Effort != "none" {
			t.Fatalf("tier=%q effort=%q, want fast/none", m.ServiceTier, m.Effort)
		}
		assertTokenPtr(t, "in", m.InputTokens, false, 320)
		assertTokenPtr(t, "out", m.OutputTokens, false, 14)
		assertTokenPtr(t, "cached", m.CachedTokens, false, 256)
		assertTokenPtr(t, "cache_write", m.CacheWriteTokens, false, 64)
		assertTokenPtr(t, "reasoning", m.ReasoningTokens, false, 0)
		assertTokenPtr(t, "total", m.TotalTokens, false, 334)
	}

	t.Run("http do", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, responseJSON)
		}))
		defer server.Close()
		c := newResponsesClient(server.URL, SessionConfig{APIKey: "test-key", OpenAIFastMode: true})
		out, err := c.do(t.Context(), c.request("rules", "none", nil))
		if err != nil {
			t.Fatal(err)
		}
		checkTiming(t, out.timing)
	})

	t.Run("http stream", func(t *testing.T) {
		c := sseServer(t, func(send func(string), _ *http.Request) {
			send(`{"type":"response.completed","response":` + responseJSON + `}`)
		})
		out, err := c.stream(t.Context(), c.request("rules", "none", nil), newRecordingSink())
		if err != nil {
			t.Fatal(err)
		}
		checkTiming(t, out.timing)
	})

	t.Run("websocket liveResponses", func(t *testing.T) {
		w, peer := newResponseWire(t)
		defer w.close()
		ch := wireDecision(t, w, decision{request: newResponsesClient("", SessionConfig{}).request("rules", "none", nil)})
		peer.readResponse("response.create")
		peer.send(`{"type":"response.completed","response":` + responseJSON + `}`)
		res := receive(t, ch)
		if res.err != nil {
			t.Fatal(res.err)
		}
		checkTiming(t, res.out.timing)
	})

	t.Run("openAISession OnDecision and EventTurnEnd", func(t *testing.T) {
		decisions := make(chan DecisionTiming, 4)
		p := newOpenAIPeer(t, SessionConfig{OpenAIFastMode: true, OnDecision: func(m DecisionTiming) { decisions <- m }})
		p.must(p.SendText(p.ctx, "ping"))
		p.next().respond <- responseJSON
		end := p.event(EventTurnEnd)
		checkTiming(t, end.Decision)
		checkTiming(t, receive(t, decisions))
	})
}
