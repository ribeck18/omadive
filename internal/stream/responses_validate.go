package stream

import (
	"context"
	"errors"
	"strings"
	"time"
)

const (
	fastValidationDeveloperPrompt = "Reply only OK."
	fastValidationUserPrompt      = "Connection check."
)

// Validate checks OpenAI transcription and Responses access with one synthetic,
// text-only request. No media, desktop state, shortcuts, credentials or history
// are sent, and no live Responses socket is opened.
//
// The request has the production fast-loop shape: a developer message, effort
// "none", no tools, store=false, the model's prompt cache options and the
// configured service tier. Callers that set Tools without ParseCommand
// keep the legacy JSON tool-schema check.
func (p OpenAI) Validate(ctx context.Context, cfg SessionConfig) error {
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if cfg.APIKey == "" {
		return errors.New("missing OpenAI API key")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	asr, _, err := p.dialTranscription(ctx, cfg.APIKey)
	if err != nil {
		return redactKey(err, cfg.APIKey)
	}
	setup, done := context.WithTimeout(ctx, 10*time.Second)
	err = configureOpenAI(setup, asr, transcriptionConfig(false))
	done()
	_ = asr.Close()
	if err != nil {
		return redactKey(err, cfg.APIKey)
	}

	client := p.responsesClient(cfg)
	if cfg.ParseCommand == nil && len(cfg.Tools) > 0 {
		return redactKey(client.validate(ctx, cfg.Tools), cfg.APIKey)
	}
	return redactKey(client.validateFast(ctx), cfg.APIKey)
}

// validateFast sends the production fast-loop request shape with synthetic text.
func (c responsesClient) validateFast(ctx context.Context) error {
	req := c.request("", fastEffortNone, nil)
	req.addFastPrefix(fastValidationDeveloperPrompt, NewMemory()) // never the user's history
	req.Input = append(req.Input, userMessage(fastValidationUserPrompt, ""))
	_, err := c.do(ctx, req)
	return err
}
