package stream

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// The codes are ours to interpret, so every transport has to agree on them.
func TestTransportsAgreeOnRejections(t *testing.T) {
	const message = `"message":"private words test-key"`
	for _, test := range []struct {
		code, errType string
		status        int
		rejected      bool
	}{
		{"insufficient_quota", "insufficient_quota", 429, true},
		{"", "insufficient_quota", 429, true},
		{"api_key_spend_limit_exceeded", "", 429, true},
		{"spend_limit_exceeded", "", 429, true},
		{"credit_balance_exhausted", "", 429, true},
		{"billing_hard_limit_reached", "invalid_request_error", 400, true},
		{"invalid_api_key", "invalid_request_error", 401, true},
		{"model_not_found", "invalid_request_error", 404, true},
		{"", "permission_error", 403, true},
		{"rate_limit_exceeded", "requests", 429, false},
		{"server_error", "server_error", 500, false},
		{"", "service_unavailable", 503, false},
	} {
		detail := fmt.Sprintf(`"error":{"code":%q,"type":%q,%s}`, test.code, test.errType, message)
		name := firstNonEmpty(test.code, test.errType)
		check := func(t *testing.T, err error) {
			t.Helper()
			if err == nil || errors.Is(err, errProviderRejected) != test.rejected || errors.Is(err, errInvalidOutput) {
				t.Errorf("rejected should be %t: %v", test.rejected, err)
			} else if msg := err.Error(); !strings.Contains(msg, name) || strings.Contains(msg, "private") || strings.Contains(msg, "test-key") {
				t.Errorf("bad message: %v", err)
			}
		}
		// The body of a single HTTP response that is not or is an event stream.
		overHTTP := func(contentType string, status int, body string) func(*testing.T) {
			return func(t *testing.T) {
				var hits atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					hits.Add(1)
					w.Header().Set("Content-Type", contentType)
					w.WriteHeader(status)
					io.WriteString(w, body)
				}))
				defer server.Close()
				client := newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"})
				s := &openAISession{ctx: t.Context(), client: client, memory: NewMemory()}
				d := decision{request: client.request("", "none", nil)}
				_, err := s.infer(t.Context(), nil, 0, d)
				if contentType == "application/json" {
					check(t, err)
				}
				d.sink = newCommandSink(wireCommandParser)
				_, err = s.infer(t.Context(), nil, 0, d)
				check(t, err)
				if n := hits.Load(); n != 2 {
					t.Errorf("%d requests for two decisions", n)
				}
			}
		}
		event := fmt.Sprintf(`{"type":"error",%s}`, detail)
		failed := fmt.Sprintf(`{"type":"response.failed","response":{"status":"failed",%s}}`, detail)
		t.Run(name+"/status", overHTTP("application/json", test.status, "{"+detail+"}"))
		t.Run(name+"/json", overHTTP("application/json", 200, `{"status":"failed",`+detail+"}"))
		t.Run(name+"/sse error", overHTTP("text/event-stream", 200, "data: "+event+"\n\n"))
		t.Run(name+"/sse failed", overHTTP("text/event-stream", 200, "data: "+failed+"\n\n"))
		for kind, msg := range map[string]string{"error": event, "failed": failed} {
			t.Run(name+"/socket "+kind, func(t *testing.T) {
				w, p := newResponseWire(t)
				defer w.close()
				var hits atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					hits.Add(1)
					w.WriteHeader(test.status)
					io.WriteString(w, "{"+detail+"}")
				}))
				defer server.Close()
				s := &openAISession{ctx: w.ctx, live: w, client: newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"}), memory: NewMemory()}
				ch := make(chan wireResult, 1)
				go func() {
					out, err := s.infer(w.ctx, nil, 0, decision{request: s.client.request("", "none", nil), sink: newCommandSink(wireCommandParser)})
					ch <- wireResult{out, err}
				}()
				p.readResponse("response.create")
				p.send(msg)
				check(t, receive(t, ch).err)
				if n := hits.Load(); (n == 0) != test.rejected {
					t.Errorf("%d requests over HTTP", n)
				}
			})
		}
	}
}

// A proxy or a private endpoint may only give a status.
func TestHTTPStatusWithoutACode(t *testing.T) {
	for status, rejected := range map[int]bool{
		307: true, 400: true, 401: true, 402: true, 403: true, 404: true, 413: true, 422: true,
		408: false, 409: false, 425: false, 429: false, 500: false, 502: false, 503: false, 504: false,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			io.WriteString(w, "<html>private words</html>")
		}))
		c := newResponsesClient(server.URL, SessionConfig{APIKey: "test-key"})
		_, err := c.stream(t.Context(), c.request("", "none", nil), newCommandSink(wireCommandParser))
		if err == nil || errors.Is(err, errProviderRejected) != rejected ||
			!strings.HasSuffix(err.Error(), fmt.Sprintf(": HTTP %d", status)) {
			t.Errorf("%d: %v", status, err)
		}
		server.Close()
	}
}

func TestProviderRejectionClassification(t *testing.T) {
	t.Run("spend limit takes precedence over api_key hint and is idempotent", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
			code string
		}{
			{"http 429 api_key_spend_limit_exceeded", httpFailure(http.StatusTooManyRequests, "api_key_spend_limit_exceeded", "requests", "sk-secret"), "api_key_spend_limit_exceeded"},
			{"http 429 spend_limit_exceeded", httpFailure(http.StatusTooManyRequests, "spend_limit_exceeded", "", "sk-secret"), "spend_limit_exceeded"},
			{"ws api_key_spend_limit_exceeded", socketFailure(responseEvent{Code: "api_key_spend_limit_exceeded"}, "sk-secret"), "api_key_spend_limit_exceeded"},
			{"ws spend_limit_exceeded", socketFailure(responseEvent{Code: "spend_limit_exceeded"}, "sk-secret"), "spend_limit_exceeded"},
			{"transcription struct", openAIError{Code: "api_key_spend_limit_exceeded", Message: "private text sk-secret"}, "api_key_spend_limit_exceeded"},
			{"transcription redacted", redactKey(openAIError{Code: "api_key_spend_limit_exceeded", Message: "private text sk-secret"}, "sk-secret"), "api_key_spend_limit_exceeded"},
			{"transcription spend_limit", openAIError{Code: "spend_limit_exceeded", Message: "private text"}, "spend_limit_exceeded"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := ProviderRejection("openai", tc.err)
				if !ok || !errors.Is(got, ErrProviderRejected) {
					t.Fatalf("ProviderRejection(%v) = (%v, %t)", tc.err, got, ok)
				}
				msg := got.Error()
				if !strings.Contains(msg, tc.code) || !strings.Contains(msg, "spend limit") || !strings.Contains(msg, "budget") {
					t.Fatalf("missing spend limit guidance: %q", msg)
				}
				if strings.Contains(msg, "omadive setup") {
					t.Fatalf("spend limit misclassified as invalid API key: %q", msg)
				}
				if strings.Contains(msg, "private") || strings.Contains(msg, "sk-secret") {
					t.Fatalf("leaked private detail or key: %q", msg)
				}
				// Re-applying ProviderRejection or explainRejection must not duplicate the hint.
				again, ok := ProviderRejection("openai", got)
				if !ok || again.Error() != msg || explainRejection(got).Error() != msg {
					t.Fatalf("not idempotent: first=%q second=%q", msg, again)
				}
			})
		}
	})

	t.Run("transcription and handshake classifications", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			err      error
			rejected bool
			wantHint string
		}{
			{"transcription quota", openAIError{Code: "insufficient_quota", Message: "private words"}, true, "billing"},
			{"transcription auth", openAIError{Code: "invalid_api_key", Message: "sk-secret"}, true, "omadive setup"},
			{"transcription model", openAIError{Code: "model_not_found", Message: "private"}, true, "openai_model"},
			{"transcription permission", openAIError{Code: "permission_error", Message: "private"}, true, "may use"},
			{"transcription rate limit", openAIError{Code: "rate_limit_exceeded", Message: "retry soon"}, false, ""},
			{"transcription server error", openAIError{Code: "server_error", Message: "oops"}, false, ""},
			{"transcription empty code", openAIError{Code: "", Message: "insufficient_quota"}, false, ""},
			{"handshake 401", errors.New("stream handshake: HTTP 401 Unauthorized"), true, "omadive setup"},
			{"handshake 402", errors.New("stream handshake: HTTP 402 Payment Required"), true, "billing"},
			{"handshake 403", errors.New("stream handshake: HTTP 403 Forbidden"), true, "may use"},
			{"handshake 404", errors.New("stream handshake: HTTP 404 Not Found"), true, "HTTP 404"},
			{"handshake 400", errors.New("stream handshake: HTTP 400 Bad Request"), true, "HTTP 400"},
			{"handshake 429", errors.New("stream handshake: HTTP 429 Too Many Requests"), false, ""},
			{"handshake 408", errors.New("stream handshake: HTTP 408 Request Timeout"), false, ""},
			{"handshake 500", errors.New("stream handshake: HTTP 500 Internal Server Error"), false, ""},
			{"handshake 503", errors.New("stream handshake: HTTP 503 Service Unavailable"), false, ""},
			{"handshake 307", errors.New("stream handshake: HTTP 307 Temporary Redirect"), false, ""},
			{"handshake dial", errors.New("stream handshake: connection refused"), false, ""},
			{"missing key", errors.New("missing OpenAI API key"), true, "omadive setup"},
			{"invalid output", fmt.Errorf("%w: bad line", errInvalidOutput), false, ""},
			{"transient responses", httpFailure(http.StatusServiceUnavailable, "server_error", "", "sk-secret"), false, ""},
			{"rate limit responses", httpFailure(http.StatusTooManyRequests, "rate_limit_exceeded", "requests", "sk-secret"), false, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got, ok := ProviderRejection("openai", tc.err)
				if ok != tc.rejected {
					t.Fatalf("ProviderRejection(%v) = (%v, %t), want rejected=%t", tc.err, got, ok, tc.rejected)
				}
				if !tc.rejected {
					return
				}
				if !errors.Is(got, ErrProviderRejected) {
					t.Fatalf("classified rejection does not wrap ErrProviderRejected: %v", got)
				}
				msg := got.Error()
				if !strings.Contains(msg, tc.wantHint) {
					t.Fatalf("error %q missing %q", msg, tc.wantHint)
				}
				if strings.Contains(msg, "private") || strings.Contains(msg, "sk-secret") {
					t.Fatalf("error leaked private detail or secret: %q", msg)
				}
			})
		}
	})

	t.Run("unsupported providers are never classified as rejections", func(t *testing.T) {
		errs := []error{
			fmt.Errorf("%w: insufficient_quota", ErrProviderRejected),
			openAIError{Code: "api_key_spend_limit_exceeded", Message: "blocked"},
			errors.New("stream handshake: HTTP 401 Unauthorized"),
		}
		for _, provider := range []string{"gemini", ""} {
			for _, err := range errs {
				if got, ok := ProviderRejection(provider, err); ok || got != nil {
					t.Fatalf("ProviderRejection(%q, %v) = (%v, %t), want (nil, false)", provider, err, got, ok)
				}
			}
		}
	})

	t.Run("openrouter classifies OpenRouter rejections and ignores OpenAI transcription errors", func(t *testing.T) {
		if got, ok := ProviderRejection("openrouter", openAIError{Code: "api_key_spend_limit_exceeded", Message: "blocked"}); ok || got != nil {
			t.Fatalf("openrouter must not classify OpenAI transcription errors: (%v, %t)", got, ok)
		}
		for _, tc := range []struct {
			err      error
			wantHint string
		}{
			{errors.New("stream handshake: HTTP 401 Unauthorized"), "omadive setup"},
			{errors.New("stream handshake: HTTP 402 Payment Required"), "credits"},
			{errors.New("stream handshake: HTTP 403 Forbidden"), "realtime STT"},
			{errors.New("missing OpenRouter API key"), "omadive setup"},
			{inworldError{Code: []byte("402"), Message: "private sk-secret"}, "credits"},
			{errors.New("Inworld transcription 403: private detail"), "realtime STT"},
		} {
			got, ok := ProviderRejection("openrouter", tc.err)
			if !ok || !errors.Is(got, ErrProviderRejected) || !strings.Contains(got.Error(), tc.wantHint) {
				t.Fatalf("ProviderRejection(openrouter, %v) = (%v, %t), want hint %q", tc.err, got, ok, tc.wantHint)
			}
			if strings.Contains(got.Error(), "private") || strings.Contains(got.Error(), "sk-secret") {
				t.Fatalf("leaked private detail: %q", got.Error())
			}
		}
	})
}
