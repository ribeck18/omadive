// Package stream connects the desktop and microphone to a direct, full-duplex
// model session. The daemon owns the lifetime of each session and any retries.
package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// SessionConfig configures a direct or OpenRouter streaming session.
type SessionConfig struct {
	APIKey            string
	Model             string
	BaseURL           string   // OpenRouter API base URL (default https://openrouter.ai/api/v1)
	STTProvider       string   // OpenRouter STT backend: "inworld" | "local" | "deepgram"
	DeepModel         string   // OpenRouter escalation model (defaults to Model)
	Reasoning         string   // OpenRouter normal reasoning effort: none|low|medium|high
	DeepReasoning     string   // OpenRouter escalation reasoning effort: none|low|medium|high
	ProviderSort      string   // OpenRouter provider sort: latency|throughput|price|""
	RoutingID         string   // daemon-scoped opaque ID used to derive per-model sticky session_id
	ProviderOrder     []string // OpenRouter explicit provider slugs to try first (overrides sort)
	SystemPrompt      string
	Tools             []ToolDecl
	VoiceReply        bool    // Gemini playback only
	Thinking          string  // Gemini only: "minimal" (default) or "low"
	ResumeHandle      string  // most recent resumable handle, if supported
	LiveTranscription bool    // deliver provisional speech while audio is still arriving
	OpenAIFastMode    bool    // opt in to higher-priced Responses processing
	Memory            *Memory // earlier requests, shared by successive OpenAI sessions
	ParseCommand      func(string) (Event, error)
	LocalCommand      func(string) (Event, bool)

	// Diagnostics. These may run on any goroutine and with session locks
	// held, so they must return promptly and never call the session.
	OnDecision func(DecisionTiming) // every decision that ended, including cancelled ones, and other usage
	OnHeard    func(Heard)          // every final transcript, even of an interrupted request

	// Billed duration of a transcription, or an estimate from audio boundaries
	// or bytes sent if none was reported. Negative means unavailable.
	OnSpeechUsage func(model string, duration time.Duration)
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
	EventLiveUnavailable // partials unavailable, final transcription remains active
	EventTextStart       // ordered boundary after retiring the previous request
)

type Event struct {
	Kind         EventKind
	Obsolete     <-chan struct{} // closed when a newer request supersedes queued events
	Invalidated  <-chan struct{} // closed when a decision's basis was invalidated
	ID, Name     string          // tool call ID and function name, or speech item ID
	Live         uint64          // live response revision, zero for ordinary responses
	LiveText     string          // wording used by an automatic steering continuation
	Args         json.RawMessage // complete arguments for one call
	rawLine      string          // validated original plaintext fast-loop command line, when safe to reuse
	MoreInBatch  bool            // more tool calls follow in the same provider response
	Typing       *TextStream     // type call whose text is still being written. Args are empty
	Continues    bool            // EventSpeechStart: the user resumed an unfinished request
	NeedsHandoff bool            // EventSpeechStart: resumed before the preceding speech item was finalized
	Words        string          // speech events: the whole request so far, across pauses
	Asked        string          // wording this call answers, for decisions outside live speech
	Stale        bool            // newer words arrived, so this call cannot end the request
	Prefix       bool            // LocalCommand: the words may still grow into a longer destination name
	Frame        []byte          // the image the model saw when it decided on this call, if known
	Source       FrameSource     // the executor's record of Frame, from a FrameSourceSender or LiveRequest
	IDs          []string        // cancelled calls, empty cancels all pending calls
	Text         string          // transcript or reply text delta
	Final        bool            // Text contains the complete transcript. EventTurnEnd: the request is over for good
	Audio        []byte          // 24 kHz mono signed PCM16 LE
	ResumeHandle string          // EventResume or EventGoAway
	Err          error           // EventError
	Decision     DecisionTiming  // completed OpenAI decisions, excludes transcript and screen data
}

type DecisionTiming struct {
	Transport   string
	ServiceTier string // actual tier reported by OpenAI
	Effort      string // actual reasoning effort reported by OpenAI
	Planning    string // whether a concurrent decision was used or discarded
	Elapsed     time.Duration
	Depth       int
	Steered     bool
	Dropped     string // why a decision made during speech was not used
	DrainCause  string // "cancelled" or "failed" on a look that ended before its usage arrived, and on its later "drained" report

	// Observed token usage reported by OpenAI or OpenRouter. Nil means omitted by the response.
	InputTokens      *int
	OutputTokens     *int
	CachedTokens     *int
	CacheWriteTokens *int
	ReasoningTokens  *int
	TotalTokens      *int
	Model            string   // actual model ID when reported/overridden (OpenRouter)
	Provider         string   // upstream provider when reported (OpenRouter)
	CostUSD          *float64 // actual request cost in USD when reported (OpenRouter)

	// Set for OnDecision only.
	Revision   uint64        // zero for final or typed work
	Words      string        // what the user had said when it was made
	Outcome    string        // "completed", "cancelled" or "failed". Only usage: "drained", "prefill" or "retry"
	Reason     string        // why it was cancelled or failed
	Calls      []string      // names of the tools it called
	First      time.Duration // until the first call or typed text, zero if none
	Relaunched bool          // true when OpenRouter explicit escalate immediately starts another look
}

// HasUsage distinguishes zero tokens from missing provider data.
func (m DecisionTiming) HasUsage() bool {
	return m.InputTokens != nil || m.OutputTokens != nil || m.CachedTokens != nil ||
		m.CacheWriteTokens != nil || m.TotalTokens != nil || m.ReasoningTokens != nil
}

// Heard is one final transcript.
type Heard struct {
	ID, Text  string
	Continues bool // it extended a request that was still unfinished
	Typed     bool // entered in the command bar
}

type Provider interface {
	// Connect prepares the session and waits for any media handshake. A
	// text-only HTTP session sends its first request on SendText. The
	// context controls the lifetime of the whole session.
	Connect(ctx context.Context, cfg SessionConfig) (Session, error)
}

// Session supports concurrent audio, video and tool result senders.
type Session interface {
	SendAudio(ctx context.Context, pcm16k []byte) error
	SendFrame(ctx context.Context, jpeg []byte) error
	SendText(ctx context.Context, text string) error
	SendToolResult(ctx context.Context, callID, name, result string, silent bool) error
	UpdateContext(ctx context.Context, systemPrompt string) error
	Events() <-chan Event
	Close() error
}

// FrameSource is the executor's own record of a frame, such as the display it
// was captured from. A session keeps it with the image and hands it back with
// every call decided from that image. Two displays can show equal pixels, so
// the image alone doesn't say where its coordinates are. Sources never leave
// this process and must not become part of a provider request.
type FrameSource interface {
	SameDisplay(FrameSource) bool
}

// FrameSourceSender is implemented by sessions that set Event.Source. The
// executor refuses coordinates from such a session when the source is missing.
type FrameSourceSender interface {
	SendFrameFrom(ctx context.Context, jpeg []byte, source FrameSource) error
}

// ToolUpdater can change the offered tools without reconnecting.
type ToolUpdater interface {
	UpdateTools(ctx context.Context, tools []ToolDecl) error
}

// Continuer is implemented by providers that need an explicit response
// request after a tool result and the new screen have both been sent.
type Continuer interface {
	Continue(ctx context.Context) error
}

// TextTurnSender places EventTextStart before the first output of a typed
// request. The executor can interrupt immediately, then drain old events
// without granting them the new request's permission to act.
type TextTurnSender interface {
	SendTextTurn(ctx context.Context, text string) error
}

// LiveRequest updates the current conversation during an utterance. ID is
// the server VAD item for this utterance.
type LiveRequest struct {
	Revision        uint64
	ID, Text, Focus string
	Window          string // local identity for prepared actions, never sent to the provider
	JPEG            []byte // immutable image paired with this revision
	Superseded      bool   // the prior wording was corrected or withdrawn
	Source          FrameSource
}

// LiveUpdater receives coalesced speech and desktop changes even during
// inference and tool execution. Updates cannot authorize a second batch.
type LiveUpdater interface {
	UpdateLive(context.Context, LiveRequest)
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

// SpeechFinalizer continues the same task with the final instruction
// once all preceding tool outputs have been delivered. A nonempty done is the
// wording for which a live action already completed the whole request. If the
// final words match, no further decision is needed.
type SpeechFinalizer interface {
	FinalizeSpeech(ctx context.Context, id, progress, done string) error
}

// RequestCloser is implemented by sessions that can hear the user go on before
// the executor has seen that event. CloseRequest delivers the result of a call
// that would end the request, and reports whether it does. If not, the session
// continues with the newer words, and the request stays open.
type RequestCloser interface {
	CloseRequest(ctx context.Context, callID, name, result string) (closed bool, err error)
}

func NewProvider(name string) (Provider, error) {
	switch name {
	case "gemini":
		return Gemini{}, nil
	case "openai":
		return OpenAI{}, nil
	case "openrouter":
		return OpenRouter{}, nil
	default:
		return nil, fmt.Errorf("unsupported streaming provider %q", name)
	}
}

// Validate checks provider access without sending media.
// OpenAI checks transcription and Responses model setup via OpenAI.Validate.
// OpenRouter checks API key authentication via OpenRouter.Validate (GET /key),
// not Inworld realtime or model access.
func Validate(ctx context.Context, name string, cfg SessionConfig) error {
	p, err := NewProvider(name)
	if err != nil {
		return err
	}
	if o, ok := p.(OpenAI); ok {
		return o.Validate(ctx, cfg)
	}
	if r, ok := p.(OpenRouter); ok {
		return r.Validate(ctx, cfg)
	}
	s, err := p.Connect(ctx, cfg)
	if err != nil {
		return redactKey(err, cfg.APIKey)
	}
	defer s.Close()
	return nil
}
