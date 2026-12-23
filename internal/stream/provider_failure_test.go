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
