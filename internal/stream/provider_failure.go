package stream

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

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
	case has("quota", "credit", "billing", "http 402"):
		return fmt.Errorf("%w (check the OpenAI account's credits and billing limits)", err)
	case has("model"):
		return fmt.Errorf("%w (check openai_model in config.toml)", err)
	case has("api_key", "auth", "http 401"):
		return fmt.Errorf("%w (check the OpenAI API key or run `omadive setup`)", err)
	case has("permission", "access", "account", "organization", "http 403"):
		return fmt.Errorf("%w (check what the OpenAI account and API key may use)", err)
	}
	return err
}
