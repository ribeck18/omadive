package stream

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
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

// ProviderRejection reports whether err is a permanent OpenAI rejection across
// Responses, transcription, or connection handshakes, and returns a secret-free
// actionable error wrapping ErrProviderRejected. Non-OpenAI providers and
// transient errors return (nil, false).
func ProviderRejection(provider string, err error) (error, bool) {
	if err == nil || provider != "openai" {
		return nil, false
	}
	if errors.Is(err, errProviderRejected) {
		return explainRejection(err), true
	}
	if code, ok := openAITranscriptionRejectionCode(err); ok {
		return explainRejection(providerRejectionError{
			prefix: "OpenAI transcription rejected",
			detail: code,
		}), true
	}
	if status, ok := handshakeRejectionStatus(err); ok {
		return explainRejection(providerRejectionError{
			prefix: "OpenAI connection rejected",
			detail: fmt.Sprintf("HTTP %d", status),
		}), true
	}
	if err.Error() == "missing OpenAI API key" {
		return explainRejection(providerRejectionError{
			prefix: "OpenAI connection rejected",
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
	detail := firstNonEmpty(code, errType)
	if status != http.StatusOK {
		detail = strings.TrimSpace(fmt.Sprintf("HTTP %d %s", status, detail))
	}
	// Redacting flattens an error, so it has to come before wrapping.
	safe := redactKey(errors.New(detail), key)
	if isRejection(status) || isDefinitiveProviderError(code, errType) {
		return fmt.Errorf("%w: %w", errProviderRejected, safe)
	}
	return fmt.Errorf("OpenAI Responses failed: %w", safe)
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
