package stream

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrProviderRejected reports that the provider permanently rejected a request
// (such as exhausted quota, a spend limit, invalid credentials, or an invalid
// model), so automatic retries or reconnects will not succeed.
var ErrProviderRejected = errProviderRejected

type providerRejectionError struct {
	prefix string
	detail string
}

func (e providerRejectionError) Error() string {
	if e.detail == "" {
		return e.prefix
	}
	return e.prefix + ": " + e.detail
}

func (e providerRejectionError) Is(target error) bool {
	return target == errProviderRejected
}

type explainedRejection struct {
	err  error
	hint string
}

func (e explainedRejection) Error() string {
	return fmt.Sprintf("%s (%s)", e.err, e.hint)
}

func (e explainedRejection) Unwrap() error {
	return e.err
}

type retryAfterError struct {
	err   error
	after time.Duration
}

func (e retryAfterError) Error() string { return e.err.Error() }
func (e retryAfterError) Unwrap() error { return e.err }

func parseRetryAfter(h string, now time.Time) (time.Duration, bool) {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(h); err == nil {
		if secs <= 0 {
			return 0, true
		}
		return time.Duration(secs) * time.Second, true
	}
	if at, err := http.ParseTime(h); err == nil {
		d := at.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

func retryAfterOf(err error) (time.Duration, bool) {
	var ra retryAfterError
	if errors.As(err, &ra) {
		return ra.after, true
	}
	return 0, false
}

// ProviderRejection reports whether err is a permanent provider rejection across
// Responses, transcription, or connection handshakes, and returns a secret-free
// actionable error wrapping ErrProviderRejected. Unsupported providers and
// transient errors return (nil, false).
func ProviderRejection(provider string, err error) (error, bool) {
	if err == nil || (provider != "openai" && provider != "openrouter") {
		return nil, false
	}
	if errors.Is(err, errProviderRejected) {
		return explainRejectionFor(provider, err), true
	}
	if provider == "openai" {
		if code, ok := openAITranscriptionRejectionCode(err); ok {
			return explainRejectionFor(provider, providerRejectionError{
				prefix: "OpenAI transcription rejected",
				detail: code,
			}), true
		}
	}
	if provider == "openrouter" {
		if code, ok := inworldTranscriptionRejectionCode(err); ok {
			return explainRejectionFor(provider, providerRejectionError{
				prefix: "Inworld transcription rejected",
				detail: code,
			}), true
		}
	}
	if status, ok := handshakeRejectionStatus(err); ok {
		prefix := "OpenAI connection rejected"
		if provider == "openrouter" {
			prefix = "OpenRouter connection rejected"
		}
		return explainRejectionFor(provider, providerRejectionError{
			prefix: prefix,
			detail: fmt.Sprintf("HTTP %d", status),
		}), true
	}
	if provider == "openai" && err.Error() == "missing OpenAI API key" {
		return explainRejectionFor(provider, providerRejectionError{
			prefix: "OpenAI connection rejected",
			detail: "missing_api_key",
		}), true
	}
	if provider == "openrouter" && err.Error() == "missing OpenRouter API key" {
		return explainRejectionFor(provider, providerRejectionError{
			prefix: "OpenRouter connection rejected",
			detail: "missing_api_key",
		}), true
	}
	return nil, false
}

func openAITranscriptionRejectionCode(err error) (string, bool) {
	var oe openAIError
	if errors.As(err, &oe) {
		code := strings.TrimSpace(oe.Code)
		if isDefinitiveProviderError(code, "") {
			return code, true
		}
		return "", false
	}
	// redactKey flattens openAIError if the provider message echoed the key.
	rest, ok := strings.CutPrefix(err.Error(), "OpenAI transcription ")
	if !ok {
		return "", false
	}
	code, _, ok := strings.Cut(rest, ":")
	if !ok {
		return "", false
	}
	code = strings.TrimSpace(code)
	if code == "" || strings.ContainsAny(code, " \t\r\n") {
		return "", false
	}
	if isDefinitiveProviderError(code, "") {
		return code, true
	}
	return "", false
}

func inworldTranscriptionRejectionCode(err error) (string, bool) {
	var ie inworldError
	if errors.As(err, &ie) {
		code := strings.Trim(strings.TrimSpace(string(ie.Code)), `"`)
		if isDefinitiveOpenRouterError(code, "") {
			return code, true
		}
		return "", false
	}
	// redactKey flattens inworldError if the provider message echoed the key.
	rest, ok := strings.CutPrefix(err.Error(), "Inworld transcription ")
	if !ok {
		return "", false
	}
	code, _, _ := strings.Cut(rest, ":")
	code = strings.TrimSpace(code)
	if code == "" || strings.ContainsAny(code, " \t\r\n") {
		return "", false
	}
	if isDefinitiveOpenRouterError(code, "") {
		return code, true
	}
	return "", false
}

func handshakeRejectionStatus(err error) (int, bool) {
	rest, ok := strings.CutPrefix(err.Error(), "stream handshake: HTTP ")
	if !ok {
		return 0, false
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return 0, false
	}
	status, convErr := strconv.Atoi(fields[0])
	if convErr != nil || status < http.StatusBadRequest || !isRejection(status) {
		return 0, false
	}
	return status, true
}

// httpFailure is the HTTP counterpart of a failure event on the socket and
// wraps errProviderRejected for the same codes. The status decides if the
// provider or a proxy gave no code we know. Error messages can quote user
// input, so callers only pass the code and type.
func httpFailure(status int, code, errType, key string) error {
	return httpFailureFor("OpenAI Responses", status, code, errType, key)
}

func isDefinitiveOpenRouterError(code, errType string) bool {
	if isDefinitiveProviderError(code, errType) {
		return true
	}
	for _, s := range []string{strings.ToLower(strings.TrimSpace(code)), strings.ToLower(strings.TrimSpace(errType))} {
		if s == "" {
			continue
		}
		if n, err := strconv.Atoi(s); err == nil && isRejection(n) {
			return true
		}
		switch s {
		case "insufficient_credits", "unauthenticated", "permission_denied", "not_found":
			return true
		}
	}
	return false
}

func httpFailureFor(label string, status int, code, errType, key string) error {
	detail := firstNonEmpty(code, errType)
	if status != http.StatusOK {
		detail = strings.TrimSpace(fmt.Sprintf("HTTP %d %s", status, detail))
	}
	// Redacting flattens an error, so it has to come before wrapping.
	safe := redactKey(errors.New(detail), key)
	openRouter := label != "OpenAI Responses"
	definitive := isDefinitiveProviderError(code, errType)
	if openRouter {
		definitive = isDefinitiveOpenRouterError(code, errType)
	}
	if isRejection(status) || definitive {
		if !openRouter {
			return fmt.Errorf("%w: %w", errProviderRejected, safe)
		}
		return providerRejectionError{prefix: label + " rejected request", detail: safe.Error()}
	}
	return fmt.Errorf("%s failed: %w", label, safe)
}

// isRejection reports whether a status blames the request or the account.
// Every HTTP request is complete in itself, so the next one fares no better.
func isRejection(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooEarly, http.StatusTooManyRequests:
		return false
	}
	return status >= 300 && status < 500
}

// explainRejection adds what the user can do about an errProviderRejected.
func explainRejection(err error) error {
	return explainRejectionFor("openai", err)
}

func explainRejectionFor(provider string, err error) error {
	var already explainedRejection
	if errors.As(err, &already) {
		return err
	}
	detail := strings.ToLower(err.Error())
	has := func(parts ...string) bool {
		for _, part := range parts {
			if strings.Contains(detail, part) {
				return true
			}
		}
		return false
	}
	if provider == "openrouter" {
		switch {
		case has("spend_limit"):
			return explainedRejection{err: err, hint: "check the OpenRouter API key's spend limit settings"}
		case has("quota", "credit", "billing", "http 402", " 402", ": 402"):
			return explainedRejection{err: err, hint: "check your OpenRouter account credits and billing limits"}
		case has("model", "http 404", "not_found"):
			return explainedRejection{err: err, hint: "check model and deep_model in config.toml"}
		case has("api_key", "auth", "unauthenticated", "http 401", " 401", ": 401"):
			return explainedRejection{err: err, hint: "check the OpenRouter API key or run `omadive setup`"}
		case has("permission", "access", "account", "organization", "http 403", " 403", ": 403"):
			return explainedRejection{err: err, hint: "check your OpenRouter account, API key permissions, and realtime STT access"}
		}
		return err
	}
	switch {
	case has("spend_limit"):
		return explainedRejection{err: err, hint: "check the OpenAI API key's budget and spend limit settings"}
	case has("quota", "credit", "billing", "http 402"):
		return explainedRejection{err: err, hint: "check the OpenAI account's credits and billing limits"}
	case has("model"):
		return explainedRejection{err: err, hint: "check openai_model in config.toml"}
	case has("api_key", "auth", "http 401"):
		return explainedRejection{err: err, hint: "check the OpenAI API key or run `omadive setup`"}
	case has("permission", "access", "account", "organization", "http 403"):
		return explainedRejection{err: err, hint: "check what the OpenAI account and API key may use"}
	}
	return err
}
