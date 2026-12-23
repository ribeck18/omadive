package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

// The diagnostic log holds the user's words. Free text is always quoted, so
// it cannot break a line or pass for another field.

// Why the owner ended a run. They count as a plain cancellation everywhere
// except in the log.
var (
	errStopped  = fmt.Errorf("stopped by the user: %w", context.Canceled)
	errTyped    = fmt.Errorf("replaced by a typed request: %w", context.Canceled)
	errListen   = fmt.Errorf("listening restarted: %w", context.Canceled)
	errShutdown = fmt.Errorf("shutting down: %w", context.Canceled)
	errIdle     = fmt.Errorf("no activity: %w", context.Canceled)
)

func stopReason(err error) string {
	switch {
	case err == nil:
		return "finished"
	case errors.Is(err, agent.ErrVoiceStop):
		return "spoken-stop"
	case errors.Is(err, agent.ErrUserMoved):
		return "mouse"
	case errors.Is(err, errStopped):
		return "user"
	case errors.Is(err, errTyped):
		return "typed"
	case errors.Is(err, errListen):
		return "restarted"
	case errors.Is(err, errShutdown):
		return "shutdown"
	case errors.Is(err, errIdle):
		return "idle"
	case errors.Is(err, errAudioStalled):
		return "audio-stalled"
	case errors.Is(err, screen.ErrCaptureStopped):
		return "capture"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	return "connection"
}

func heardLine(provider string, h stream.Heard) string {
	return fmt.Sprintf("stream %s heard id=%s continues=%t typed=%t text=%q", provider, h.ID, h.Continues, h.Typed, h.Text)
}

func decisionLine(provider string, m stream.DecisionTiming) string {
	reason := m.Reason
	if reason == "" {
		reason = m.Dropped
	}
	return fmt.Sprintf("stream %s decision revision=%d outcome=%s reason=%q transport=%s elapsed=%s first=%s depth=%d steered=%t tier=%s planning=%s calls=%q words=%q",
		provider, m.Revision, m.Outcome, reason, m.Transport, m.Elapsed.Round(time.Millisecond), m.First.Round(time.Millisecond),
		m.Depth, m.Steered, m.ServiceTier, m.Planning, strings.Join(m.Calls, ","), lastWords(m.Words))
}

// The heard lines have the whole request. The end of it is enough to tell
// which words a decision had seen.
func lastWords(s string) string {
	const limit = 200
	if r := []rune(s); len(r) > limit {
		return "…" + string(r[len(r)-limit:])
	}
	return s
}

func waitFields(w *agent.WaitTiming) string {
	if w == nil {
		return ""
	}
	return fmt.Sprintf(" wait=%s max=%s waited=%s ended=%s", w.Mode, w.Max, w.Took.Round(time.Millisecond), w.Ended)
}

func logHeard(provider string) func(stream.Heard) {
	return func(h stream.Heard) { log.Print(heardLine(provider, h)) }
}

func logDecision(provider string) func(stream.DecisionTiming) {
	return func(m stream.DecisionTiming) { log.Print(decisionLine(provider, m)) }
}

// A connection that ends by itself reports io.EOF or a transport error.
func logStopped(provider string, err error) {
	log.Printf("stream %s stopped reason=%s", provider, stopReason(err))
}
