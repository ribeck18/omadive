package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestStreamAssemblesToolCalls(t *testing.T) {
	var gotReq Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" {
			w.WriteHeader(401)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&gotReq)
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		send := func(s string) { fmt.Fprintf(w, "data: %s\n\n", s); fl.Flush() }
		fmt.Fprint(w, ": OPENROUTER PROCESSING\n\n")
		send(`{"model":"anthropic/claude-haiku-5.5","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"act","arguments":""}}]}}]}`)
		send(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"actions\":[{\"op\":"}}]}}]}`)
		send(`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"key\"}],\"done\":true}"}}]}}]}`)
		send(`{"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":8}}}`)
		send(`[DONE]`)
	}))
	defer srv.Close()

	c := New(srv.URL, "k")
	var frags []string
	res, err := c.Stream(context.Background(), Request{Model: "m", Messages: []Message{{Role: "user", Content: "hi"}}},
		Handler{OnToolArgs: func(i int, name, f string) { frags = append(frags, f) }})
	if err != nil {
		t.Fatal(err)
	}
	if !gotReq.Stream || gotReq.Usage == nil || !gotReq.Usage.Include {
		t.Fatalf("request flags not set: %+v", gotReq)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Function.Name != "act" || res.ToolCalls[0].ID != "call_1" {
		t.Fatalf("tool calls %+v", res.ToolCalls)
	}
	if res.ToolCalls[0].Function.Arguments != `{"actions":[{"op":"key"}],"done":true}` {
		t.Fatalf("args %q", res.ToolCalls[0].Function.Arguments)
	}
	if strings.Join(frags, "") != res.ToolCalls[0].Function.Arguments {
		t.Fatal("fragments don't add up")
	}
	if res.FinishReason != "tool_calls" || res.Usage.PromptDetails.CachedTokens != 8 || res.Model == "" {
		t.Fatalf("meta %+v", res)
	}
}

func TestAPIErrorAndReasoningRejection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":{"message":"thinking: disabled is not supported"}}`)
	}))
	defer srv.Close()
	_, err := New(srv.URL, "k").Stream(context.Background(), Request{Model: "m"}, Handler{})
	if err == nil || !IsReasoningRejection(err) {
		t.Fatalf("got %v", err)
	}
}
