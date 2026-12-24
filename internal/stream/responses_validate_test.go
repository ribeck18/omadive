package stream

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const validateKey = "sk-validate-secret"

// validationServer fakes the transcription socket and the Responses endpoint,
// and records everything sent to them.
type validationServer struct {
	*httptest.Server
	mu       sync.Mutex
	sockets  int
	setup    []map[string]any
	posts    []string
	status   int    // Responses status, 200 if zero
	response string // Responses body, a completed empty response if empty
	ack      string // transcription reply, session.updated if empty
}

func newValidationServer(t *testing.T) *validationServer {
	t.Helper()
	v := &validationServer{}
	v.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+validateKey {
			t.Error("missing authorization")
		}
		if r.URL.Path == "/v1/responses" {
			b, _ := io.ReadAll(r.Body)
			v.mu.Lock()
			v.posts = append(v.posts, string(b))
			status, body := v.status, v.response
			v.mu.Unlock()
			if status == 0 {
				status = http.StatusOK
			}
			if body == "" {
				body = `{"status":"completed","output":[]}`
			}
			w.WriteHeader(status)
			io.WriteString(w, body)
			return
		}
		if r.URL.Query().Get("intent") != "transcription" || r.URL.Query().Has("model") {
			t.Error("unexpected transcription connection")
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		var setup map[string]any
		if err := wsjson.Read(ctx, conn, &setup); err != nil {
			return
		}
		v.mu.Lock()
		v.sockets++
		v.setup = append(v.setup, setup)
		ack := v.ack
		v.mu.Unlock()
		if ack == "" {
			ack = `{"type":"session.updated"}`
		}
		conn.Write(ctx, websocket.MessageText, []byte(ack))
	}))
	t.Cleanup(v.Close)
	return v
}

func (v *validationServer) provider() OpenAI {
	return OpenAI{URL: "ws" + strings.TrimPrefix(v.URL, "http"), ResponsesURL: v.URL + "/v1/responses"}
}

func (v *validationServer) onlyPost(t *testing.T) (string, map[string]any) {
	t.Helper()
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.posts) != 1 {
		t.Fatalf("want exactly one Responses request, got %d", len(v.posts))
	}
	var req map[string]any
	if err := json.Unmarshal([]byte(v.posts[0]), &req); err != nil {
		t.Fatal(err)
	}
	return v.posts[0], req
}

func TestValidateOpenAIUsesFastShapeWithSyntheticText(t *testing.T) {
	for _, tier := range []bool{false, true} {
		v := newValidationServer(t)
		// Anything that could belong to the user is ignored.
		err := v.provider().Validate(t.Context(), SessionConfig{
			APIKey: " " + validateKey + "\n", Model: "gpt-test", OpenAIFastMode: tier,
			SystemPrompt: "PRIVATE DESKTOP CONTEXT", Memory: NewMemory(), LiveTranscription: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, req := v.onlyPost(t)
		if v.sockets != 1 || len(v.setup) != 1 {
			t.Fatalf("transcription sockets = %d", v.sockets)
		}
		if req["model"] != "gpt-test" || req["store"] != false || req["reasoning"].(map[string]any)["effort"] != "none" {
			t.Fatalf("wrong request shape: %s", raw)
		}
		if _, ok := req["tools"]; ok {
			t.Fatalf("fast validation declared tools: %s", raw)
		}
		if _, ok := req["tool_choice"]; ok {
			t.Fatalf("fast validation set tool_choice: %s", raw)
		}
		if _, ok := req["instructions"]; ok {
			t.Fatalf("fast validation duplicated the developer prompt: %s", raw)
		}
		if got, _ := req["service_tier"].(string); (got == "fast") != tier {
			t.Fatalf("service_tier = %q with fast mode %v", got, tier)
		}
		input := req["input"].([]any)
		if len(input) != 2 || input[0].(map[string]any)["role"] != "developer" || input[1].(map[string]any)["role"] != "user" {
			t.Fatalf("wrong input items: %s", raw)
		}
		for _, bad := range []string{"PRIVATE", "input_image", "image_url", "function", validateKey} {
			if strings.Contains(raw, bad) {
				t.Fatalf("request contains %q: %s", bad, raw)
			}
		}
		for _, want := range []string{fastValidationDeveloperPrompt, fastValidationUserPrompt} {
			if !strings.Contains(raw, want) {
				t.Fatalf("request lacks %q: %s", want, raw)
			}
		}
		if setup, _ := json.Marshal(v.setup[0]); strings.Contains(string(setup), "PRIVATE") {
			t.Fatal("transcription setup carried the prompt")
		}
	}
}

func TestValidateOpenAIUsesProductionCacheMode(t *testing.T) {
	const input = `[{"role":"developer","content":[{"type":"input_text","text":"Reply only OK.","prompt_cache_breakpoint":{"mode":"explicit"}}]},` +
		`{"role":"user","content":[{"type":"input_text","text":"Connection check."}]}]`
	for model, options := range map[string]string{
		terraModel: `{"mode":"explicit"}`,
		"gpt-test": "", // the options are left out entirely
	} {
		t.Run(model, func(t *testing.T) {
			v := newValidationServer(t)
			memory := NewMemory()
			memory.add(pastRequest{text: "PRIVATE EARLIER REQUEST", at: time.Now(), finished: true})
			if err := v.provider().Validate(t.Context(), SessionConfig{APIKey: validateKey, Model: model, Memory: memory}); err != nil {
				t.Fatal(err)
			}
			raw, req := v.onlyPost(t)
			var want any
			if err := json.Unmarshal([]byte(input), &want); err != nil {
				t.Fatal(err)
			}
			if req["model"] != model || !reflect.DeepEqual(req["input"], want) {
				t.Fatalf("wrong model or input: %s", raw)
			}
			got, present := req["prompt_cache_options"]
			if options == "" {
				if present {
					t.Fatalf("non-Terra request set cache options: %s", raw)
				}
				return
			}
			var wantOptions any
			if err := json.Unmarshal([]byte(options), &wantOptions); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, wantOptions) {
				t.Fatalf("prompt_cache_options = %v: %s", got, raw)
			}
		})
	}
}

func TestValidateOpenAIKeepsLegacyToolSchemaCheck(t *testing.T) {
	v := newValidationServer(t)
	tools := []ToolDecl{{Name: "click", Description: "Click.", Parameters: map[string]any{"type": "object"}}}
	err := v.provider().Validate(t.Context(), SessionConfig{APIKey: validateKey, Tools: tools, SystemPrompt: "p"})
	if err != nil {
		t.Fatal(err)
	}
	raw, req := v.onlyPost(t)
	if req["tool_choice"] != "none" || req["store"] != false || len(req["tools"].([]any)) != 1 || req["reasoning"].(map[string]any)["effort"] != "low" {
		t.Fatalf("legacy request changed: %s", raw)
	}
	// ParseCommand selects the fast plain-command shape even with tools.
	v = newValidationServer(t)
	cfg := SessionConfig{APIKey: validateKey, Tools: tools, ParseCommand: func(string) (Event, error) { return Event{}, nil }}
	if err := v.provider().Validate(t.Context(), cfg); err != nil {
		t.Fatal(err)
	}
	if raw, req := v.onlyPost(t); req["tools"] != nil || req["reasoning"].(map[string]any)["effort"] != "none" {
		t.Fatalf("fast request declared tools: %s", raw)
	}
}

func TestValidateOpenAIFailures(t *testing.T) {
	t.Run("missing key sends nothing", func(t *testing.T) {
		v := newValidationServer(t)
		if err := v.provider().Validate(t.Context(), SessionConfig{APIKey: "  "}); err == nil {
			t.Fatal("accepted an empty key")
		}
		if v.sockets != 0 || len(v.posts) != 0 {
			t.Fatal("contacted OpenAI without a key")
		}
	})
	t.Run("cancelled context sends nothing", func(t *testing.T) {
		v := newValidationServer(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := v.provider().Validate(ctx, SessionConfig{APIKey: validateKey}); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		if v.sockets != 0 || len(v.posts) != 0 {
			t.Fatal("contacted OpenAI after cancellation")
		}
	})
	t.Run("transcription failure is not billable", func(t *testing.T) {
		v := newValidationServer(t)
		v.ack = `{"type":"error","error":{"code":"invalid_api_key","message":"bad ` + validateKey + `"}}`
		err := v.provider().Validate(t.Context(), SessionConfig{APIKey: validateKey})
		if err == nil || strings.Contains(err.Error(), validateKey) || !strings.Contains(err.Error(), "invalid_api_key") {
			t.Fatalf("err = %v", err)
		}
		if len(v.posts) != 0 {
			t.Fatal("sent a billable request after transcription failed")
		}
	})
	t.Run("handshake rejection", func(t *testing.T) {
		rejecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "nope "+validateKey, http.StatusUnauthorized)
		}))
		defer rejecting.Close()
		p := OpenAI{URL: "ws" + strings.TrimPrefix(rejecting.URL, "http"), ResponsesURL: rejecting.URL + "/v1/responses"}
		err := p.Validate(t.Context(), SessionConfig{APIKey: validateKey})
		if err == nil || strings.Contains(err.Error(), validateKey) || !strings.Contains(err.Error(), "401") {
			t.Fatalf("err = %v", err)
		}
	})
	for name, tc := range map[string]struct {
		status   int
		body     string
		contains string
	}{
		"model rejected":      {http.StatusNotFound, `{"error":{"code":"model_not_found","message":"no model"}}`, "model_not_found"},
		"quota exceeded":      {http.StatusTooManyRequests, `{"error":{"code":"insufficient_quota","type":"insufficient_quota"}}`, "insufficient_quota"},
		"key echoed in error": {http.StatusUnauthorized, `{"error":{"code":"` + validateKey + `"}}`, "[redacted]"},
		"not completed":       {http.StatusOK, `{"status":"incomplete","output":[]}`, "not completed"},
		"malformed":           {http.StatusOK, `{"status":`, "OpenAI Responses"},
	} {
		t.Run(name, func(t *testing.T) {
			v := newValidationServer(t)
			v.status, v.response = tc.status, tc.body
			err := v.provider().Validate(t.Context(), SessionConfig{APIKey: validateKey})
			if err == nil || strings.Contains(err.Error(), validateKey) || !strings.Contains(err.Error(), tc.contains) {
				t.Fatalf("err = %v", err)
			}
			v.onlyPost(t) // failures are never retried
		})
	}
}

func TestValidateRoutesOpenAIToProviderValidation(t *testing.T) {
	if err := Validate(t.Context(), "openai", SessionConfig{}); err == nil || !strings.Contains(err.Error(), "missing OpenAI API key") {
		t.Fatalf("err = %v", err)
	}
}
