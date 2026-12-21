package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const geminiEndpoint = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"

// FrameRate applies the provider's live video limit at the sampler, before
// JPEG encoding. Gemini accepts at most one realtimeInput.video per second.
// https://aistudio.google.com/docs/live-api/capabilities#send-video
func FrameRate(provider string, maxFPS float64) float64 {
	if provider == "gemini" && (maxFPS <= 0 || maxFPS > 1) {
		return 1
	}
	return maxFPS
}

// Gemini connects to the Gemini Live BidiGenerateContent WebSocket.
type Gemini struct {
	URL string // endpoint override for tests
}

type geminiSession struct {
	*socket
	manual, voice, silentTools, schedule bool
	handle                               string // owned by the read loop
}

func (g Gemini) Connect(ctx context.Context, cfg SessionConfig) (Session, error) {
	key := strings.TrimSpace(cfg.APIKey)
	if key == "" {
		return nil, errors.New("gemini: missing API key")
	}
	thinking := strings.ToUpper(strings.TrimSpace(cfg.Thinking))
	if thinking == "" {
		thinking = "MINIMAL"
	}
	if thinking != "MINIMAL" && thinking != "LOW" {
		return nil, errors.New("gemini: thinking must be minimal or low")
	}
	if g.URL == "" {
		g.URL = geminiEndpoint
	}
	endpoint, err := url.Parse(g.URL)
	if err != nil {
		return nil, errors.New("gemini: invalid WebSocket endpoint")
	}
	query := endpoint.Query()
	query.Set("key", key)
	endpoint.RawQuery = query.Encode()
	conn, err := dial(ctx, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	s := &geminiSession{
		socket: conn, manual: cfg.ManualPTT, voice: cfg.VoiceReply,
		schedule: thinking == "MINIMAL", handle: cfg.ResumeHandle,
	}
	setupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := s.setup(setupCtx, cfg, thinking); err != nil {
		s.Close()
		return nil, fmt.Errorf("gemini setup: %w", redactKey(err, key))
	}
	s.run(s.receive)
	return s, nil
}

func (s *geminiSession) setup(ctx context.Context, cfg SessionConfig, thinking string) error {
	model := strings.TrimPrefix(strings.TrimSpace(cfg.Model), "models/")
	if model == "" {
		model = "gemini-4-live"
	}
	resume := map[string]string{}
	if s.handle != "" {
		resume["handle"] = s.handle
	}
	input := map[string]any{"turnCoverage": "TURN_INCLUDES_AUDIO_ACTIVITY_AND_ALL_VIDEO"}
	if s.manual {
		input["automaticActivityDetection"] = map[string]bool{"disabled": true}
	}
	setup := map[string]any{
		"model": "models/" + model,
		// Gemini 4 Live rejects TEXT-only setup. Always request transcripts,
		// but only deliver PCM to the application if voice was enabled.
		"generationConfig": map[string]any{
			"responseModalities": []string{"AUDIO"},
			"thinkingConfig":     map[string]string{"thinkingLevel": thinking},
		},
		"inputAudioTranscription":  struct{}{},
		"outputAudioTranscription": struct{}{},
		"realtimeInputConfig":      input,
		"proactivity":              map[string]bool{"proactiveVideo": true},
		"sessionResumption":        resume,
		"contextWindowCompression": map[string]any{"slidingWindow": struct{}{}},
	}
	if len(cfg.Tools) > 0 {
		declarations := make([]map[string]any, 0, len(cfg.Tools))
		for _, tool := range cfg.Tools {
			if tool.Name == "reply" && !s.voice {
				s.silentTools = true
			}
			fn := map[string]any{"name": tool.Name, "description": tool.Description, "behavior": "NON_BLOCKING"}
			if tool.Parameters != nil {
				fn["parametersJsonSchema"] = tool.Parameters
			}
			declarations = append(declarations, fn)
		}
		setup["tools"] = []map[string]any{{"functionDeclarations": declarations}}
	}
	if cfg.SystemPrompt != "" || s.silentTools {
		setup["systemInstruction"] = s.instruction(cfg.SystemPrompt)
	}
	if err := s.send(ctx, map[string]any{"setup": setup}); err != nil {
		return err
	}
	data, err := s.read(ctx)
	if err != nil {
		return err
	}
	var ack struct {
		SetupComplete *struct{}
		Error         *geminiError
	}
	if err := json.Unmarshal(data, &ack); err != nil {
		return err
	}
	if ack.Error != nil {
		return ack.Error
	}
	if ack.SetupComplete == nil {
		return errors.New("expected setupComplete")
	}
	return nil
}

func (s *geminiSession) instruction(prompt string) map[string]any {
	if s.silentTools {
		prompt += "\nStay silent. Use the reply tool for messages to the user."
	}
	return map[string]any{"parts": []map[string]string{{"text": prompt}}}
}

func (s *geminiSession) UpdateContext(ctx context.Context, systemPrompt string) error {
	return s.send(ctx, map[string]any{"contextUpdate": map[string]any{
		"systemInstruction": s.instruction(systemPrompt),
	}})
}

func (s *geminiSession) StartTurn(ctx context.Context) error {
	if !s.manual {
		return nil
	}
	return s.send(ctx, map[string]any{"realtimeInput": map[string]any{"activityStart": struct{}{}}})
}

func (s *geminiSession) EndTurn(ctx context.Context) error {
	if !s.manual {
		return s.send(ctx, map[string]any{"realtimeInput": map[string]bool{"audioStreamEnd": true}})
	}
	return s.send(ctx, map[string]any{"realtimeInput": map[string]any{"activityEnd": struct{}{}}})
}

func (s *geminiSession) SendText(ctx context.Context, text string) error {
	if s.manual {
		// Text doesn't cause automatic turn detection when VAD is off.
		return s.send(ctx, map[string]any{"clientContent": map[string]any{
			"turns":        []map[string]any{{"role": "user", "parts": []map[string]string{{"text": text}}}},
			"turnComplete": true,
		}})
	}
	return s.send(ctx, map[string]any{"realtimeInput": map[string]string{"text": text}})
}

type geminiBlob struct {
	MIME string `json:"mimeType"`
	Data []byte `json:"data"`
}

type geminiInput struct {
	Audio *geminiBlob `json:"audio,omitempty"`
	Video *geminiBlob `json:"video,omitempty"`
}

type geminiMedia struct {
	Input geminiInput `json:"realtimeInput"`
}

func (s *geminiSession) SendAudio(ctx context.Context, pcm []byte) error {
	if len(pcm)%2 != 0 {
		return errors.New("gemini: incomplete PCM16 sample")
	}
	if len(pcm) == 0 {
		return nil
	}
	return s.send(ctx, geminiMedia{geminiInput{Audio: &geminiBlob{"audio/pcm;rate=16000", pcm}}})
}

func (s *geminiSession) SendFrame(ctx context.Context, jpeg []byte) error {
	return s.send(ctx, geminiMedia{geminiInput{Video: &geminiBlob{"image/jpeg", jpeg}}})
}

func (s *geminiSession) SendToolResult(ctx context.Context, id, name, result string, silent bool) error {
	fn := map[string]any{"id": id, "name": name, "response": map[string]string{"result": result}}
	// Only the default (minimal) mode supports function response scheduling.
	if s.schedule {
		fn["scheduling"] = "WHEN_IDLE"
		if silent {
			fn["scheduling"] = "SILENT"
		}
	}
	return s.send(ctx, map[string]any{"toolResponse": map[string]any{"functionResponses": []any{fn}}})
}

type geminiError struct {
	Code    int
	Message string
}

func (e *geminiError) Error() string {
	return fmt.Sprintf("gemini: code %d: %s", e.Code, e.Message)
}

type geminiMessage struct {
	Error    *geminiError
	ToolCall struct {
		FunctionCalls []struct {
			ID, Name string
			Args     json.RawMessage
		}
	}
	ToolCallCancellation    *struct{ IDs []string }
	SessionResumptionUpdate *struct {
		NewHandle string
		Resumable bool
	}
	GoAway        *struct{}
	VoiceActivity struct{ Type string }
	ServerContent struct {
		Interrupted, TurnComplete               bool
		InteractionStatus                       string
		InputTranscription, OutputTranscription struct{ Text string }
		ModelTurn                               struct {
			Parts []struct {
				Thought    bool
				Text       string
				InlineData *geminiBlob
			}
		}
	}
}

func (s *geminiSession) receive(data []byte) error {
	var m geminiMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return fmt.Errorf("gemini message: %w", err)
	}
	if m.Error != nil {
		return m.Error
	}
	if u := m.SessionResumptionUpdate; u != nil {
		// Old handles can replay an action if the current state isn't resumable.
		s.handle = ""
		if u.Resumable {
			s.handle = u.NewHandle
		}
		s.emit(Event{Kind: EventResume, ResumeHandle: s.handle})
	}
	if m.GoAway != nil {
		s.emit(Event{Kind: EventGoAway, ResumeHandle: s.handle})
		return nil
	}
	switch m.VoiceActivity.Type {
	case "ACTIVITY_START":
		s.emit(Event{Kind: EventSpeechStart})
	case "ACTIVITY_END":
		s.emit(Event{Kind: EventSpeechEnd})
	}
	content := m.ServerContent
	if content.Interrupted {
		s.emit(Event{Kind: EventToolCancel})
	} else if c := m.ToolCallCancellation; c != nil {
		s.emit(Event{Kind: EventToolCancel, IDs: c.IDs})
	}
	if text := content.InputTranscription.Text; text != "" {
		s.emit(Event{Kind: EventTranscript, Text: text})
	}
	for i, call := range m.ToolCall.FunctionCalls {
		if call.ID == "" || call.Name == "" {
			return errors.New("gemini: tool call missing ID or name")
		}
		if len(call.Args) == 0 {
			call.Args = json.RawMessage("{}")
		}
		if !s.emit(Event{Kind: EventToolCall, ID: call.ID, Name: call.Name, Args: call.Args, MoreInBatch: i+1 < len(m.ToolCall.FunctionCalls)}) {
			return s.ctx.Err()
		}
	}
	if text := content.OutputTranscription.Text; text != "" {
		s.emit(Event{Kind: EventReply, Text: text})
	}
	for _, part := range content.ModelTurn.Parts {
		if part.Thought {
			continue
		}
		if part.Text != "" {
			s.emit(Event{Kind: EventReply, Text: part.Text})
		}
		if audio := part.InlineData; s.voice && audio != nil && strings.HasPrefix(audio.MIME, "audio/pcm") && len(audio.Data) > 0 {
			s.emit(Event{Kind: EventAudioOut, Audio: audio.Data})
		}
	}
	if content.TurnComplete && content.InteractionStatus != "IN_PROGRESS" {
		s.emit(Event{Kind: EventTurnEnd})
	}
	return nil
}
