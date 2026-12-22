// Package stream connects the desktop and microphone to a direct, full-duplex
// model session. The daemon owns the lifetime of each session and any retries.
package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

type SessionConfig struct {
	APIKey            string
	Model             string
	SystemPrompt      string
	Tools             []ToolDecl
	VoiceReply        bool   // request spoken output instead of text
	Thinking          string // "minimal" (default) or "low"
	ResumeHandle      string // most recent resumable handle, if supported
	ManualPTT         bool   // explicitly bracket audio instead of using server VAD
	LiveTranscription bool   // deliver provisional speech while audio is still arriving
}

// ToolDecl describes a function whose arguments follow a JSON object schema.
type ToolDecl struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}

type EventKind int

const (
	EventToolCall EventKind = iota + 1
	EventToolCancel
	EventTranscript
	EventReply
	EventAudioOut
	EventGoAway
	EventError
	EventResume
	EventTurnEnd
	EventSpeechStart     // server VAD detected user speech, interrupt previous work
	EventSpeechEnd       // server VAD detected the end of a user turn
	EventLiveTranscript  // cumulative provisional text for the current utterance
	EventLiveUnavailable // partials unavailable, final audio remains intact
)

type Event struct {
	Kind         EventKind
	ID, Name     string          // tool call ID and function name
	Turn         uint64          // manual speech generation, 1-based per session, 0 when unreported
	Live         uint64          // live response revision, zero for ordinary responses
	Args         json.RawMessage // complete arguments for one call
	MoreInBatch  bool            // more tool calls follow in the same provider response
	IDs          []string        // cancelled calls, empty cancels all pending calls
	Text         string          // transcript or reply text delta
	Final        bool            // Text contains the complete transcript
	Audio        []byte          // 24 kHz mono signed PCM16 LE
	ResumeHandle string          // EventResume or EventGoAway
	Err          error           // EventError
}

type Provider interface {
	// Connect waits for the server to accept the configuration. The context
	// controls the entire session, including the initial handshake.
	Connect(ctx context.Context, cfg SessionConfig) (Session, error)
}

// Session supports concurrent audio, video and tool result senders. Call
// StartTurn and EndTurn around PCM input only when ManualPTT is enabled.
type Session interface {
	StartTurn(ctx context.Context) error
	SendAudio(ctx context.Context, pcm16k []byte) error
	EndTurn(ctx context.Context) error
	SendFrame(ctx context.Context, jpeg []byte) error
	SendText(ctx context.Context, text string) error
	SendToolResult(ctx context.Context, callID, name, result string, silent bool) error
	UpdateContext(ctx context.Context, systemPrompt string) error
	Events() <-chan Event
	Close() error
}

// Continuer is implemented by providers that need an explicit response
// request after a tool result and the new screen have both been sent.
type Continuer interface {
	Continue(ctx context.Context) error
}

// LiveRequest updates the current conversation during an utterance. ID is
// the server VAD item, or Turn identifies a manual push-to-talk request.
type LiveRequest struct {
	Revision, Turn  uint64
	ID, Text, Focus string
}

var (
	ErrLiveBusy  = errors.New("stream: previous response still draining")
	ErrLiveStale = errors.New("stream: speech already ended or superseded")
)

// LiveResponder runs the regular desktop tools against the evolving user
// request. Its calls and turn end carry the same revision as the request.
type LiveResponder interface {
	RespondLive(context.Context, LiveRequest) error
}

// SpeechFinalizer continues the same conversation with the full audio
// once all preceding tool outputs have been delivered.
type SpeechFinalizer interface {
	FinalizeSpeech(ctx context.Context, id, progress string) error
}

func NewProvider(name string) (Provider, error) {
	switch name {
	case "gemini":
		return Gemini{}, nil
	case "openai":
		return OpenAI{}, nil
	default:
		return nil, fmt.Errorf("unsupported streaming provider %q", name)
	}
}

// Validate checks both authentication and model setup without sending media.
func Validate(ctx context.Context, name string, cfg SessionConfig) error {
	p, err := NewProvider(name)
	if err != nil {
		return err
	}
	s, err := p.Connect(ctx, cfg)
	if err != nil {
		return redactKey(err, cfg.APIKey)
	}
	return s.Close()
}
