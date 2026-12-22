package stream

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// OpenAI connects to the GA Realtime WebSocket API.
type OpenAI struct {
	URL string // optional endpoint override for tests
}

func (p OpenAI) Connect(ctx context.Context, cfg SessionConfig) (Session, error) {
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if cfg.APIKey == "" {
		return nil, errors.New("missing OpenAI API key")
	}
	cfg.Model = strings.TrimSpace(cfg.Model)
	if cfg.Model == "" {
		cfg.Model = "gpt-realtime"
	}
	if p.URL == "" {
		p.URL = "wss://api.openai.com/v1/realtime"
	}
	u, err := url.Parse(p.URL)
	if err != nil {
		return nil, errors.New("invalid OpenAI endpoint")
	}
	q := u.Query()
	q.Set("model", cfg.Model)
	u.RawQuery = q.Encode()
	conn, err := dial(ctx, u.String(), http.Header{"Authorization": {"Bearer " + cfg.APIKey}})
	if err != nil {
		return nil, err
	}
	s := &openAISession{socket: conn, manual: cfg.ManualPTT, voice: cfg.VoiceReply, live: cfg.LiveTranscription}
	if s.live {
		q.Del("model")
		q.Set("intent", "transcription")
		u.RawQuery = q.Encode()
		s.speech.endpoint = u.String()
		if s.manual {
			// A PTT session is already recording during the primary handshake.
			// Overlap ASR setup with the primary configuration round trip.
			s.audioMu.Lock()
			s.speech.warm = true
			s.beginSpeech("", nil)
			s.audioMu.Unlock()
		}
	}
	setup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := s.configure(setup, cfg); err != nil {
		s.Close()
		s.closeSpeech()
		return nil, redactKey(err, cfg.APIKey)
	}
	if s.live {
		s.runWithCleanup(s.handle, s.closeSpeech)
	} else {
		s.run(s.handle)
	}
	return s, nil
}

type openAISession struct {
	*socket
	previewState
	voice bool

	// Reader only. IDs from either conversation stay retired for the
	// lifetime of this connection, including late untagged output deltas.
	playback openAIPlayback
	retired  map[string]bool

	frameMu sync.Mutex
	frame   uint64

	// Serialize PTT boundaries with the audio pump, independently of JPEGs.
	audioMu sync.Mutex
	manual  bool
	pcm     pcm24
	buffer  int // uncommitted PTT bytes at 24 kHz
	live    bool
	speech  openAISpeech

	// Only one response can write to the conversation at a time. Mark it
	// active at request time, before the server's response.created arrives.
	mu           sync.Mutex
	active       bool
	interrupted  bool
	queued       bool            // new input waiting for a cancelled response to finish
	pending      map[string]bool // non-nil until the last tool result is consumed
	responseID   string          // bound by response.created
	liveRevision uint64          // active response, zero for normal generations
	liveItem     string          // replaceable transcript, separate from permanent tool results
	liveSerial   uint64
}

func openAITurnDetection(manual, live bool) any {
	if manual {
		return nil
	}
	return map[string]any{
		"type": "server_vad", "create_response": !live,
		"interrupt_response": true, "silence_duration_ms": 300,
	}
}

func (s *openAISession) configure(ctx context.Context, cfg SessionConfig) error {
	type function struct {
		Type string `json:"type"`
		ToolDecl
	}
	tools := make([]function, len(cfg.Tools))
	for i, tool := range cfg.Tools {
		tools[i] = function{"function", tool}
	}
	format := map[string]any{"type": "audio/pcm", "rate": 24000}
	audio := map[string]any{
		"input": map[string]any{
			"format": format, "turn_detection": openAITurnDetection(cfg.ManualPTT, s.live),
			"transcription": map[string]string{"model": "gpt-transcribe"},
		},
	}
	modality := "text"
	if cfg.VoiceReply {
		modality = "audio" // includes a text transcript
		audio["output"] = map[string]any{"format": format}
	}
	session := map[string]any{
		"type": "realtime", "instructions": cfg.SystemPrompt, "tools": tools,
		"audio": audio, "output_modalities": []string{modality},
	}
	// Earlier Realtime models (including gpt-realtime-2025-08-28)
	// reject reasoning settings.
	version := strings.TrimPrefix(cfg.Model, "gpt-realtime-")
	if version == "2" || strings.HasPrefix(version, "2.") || strings.HasPrefix(version, "2-") {
		if cfg.Thinking == "" {
			cfg.Thinking = "minimal"
		}
		session["reasoning"] = map[string]string{"effort": cfg.Thinking}
	}
	return configureOpenAI(ctx, s.socket, session)
}

func configureOpenAI(ctx context.Context, s *socket, session map[string]any) error {
	if err := s.send(ctx, map[string]any{"type": "session.update", "session": session}); err != nil {
		return err
	}
	// session.created only acknowledges the socket, not our configuration.
	for {
		b, err := s.read(ctx)
		if err != nil {
			return err
		}
		var e openAIEvent
		if err := json.Unmarshal(b, &e); err != nil {
			return err
		}
		switch e.Type {
		case "session.updated":
			return nil
		case "error":
			return e.Error
		}
	}
}

func (s *openAISession) UpdateContext(ctx context.Context, prompt string) error {
	return s.send(ctx, map[string]any{
		"type":    "session.update",
		"session": map[string]string{"type": "realtime", "instructions": prompt},
	})
}

func (s *openAISession) setManual(ctx context.Context, manual bool) error {
	if manual == s.manual {
		return nil
	}
	err := s.send(ctx, map[string]any{
		"type": "session.update",
		"session": map[string]any{
			"type":  "realtime",
			"audio": map[string]any{"input": map[string]any{"turn_detection": openAITurnDetection(manual, s.live)}},
		},
	})
	if err == nil {
		s.manual = manual
	}
	return err
}

func (s *openAISession) StartTurn(ctx context.Context) error {
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.interrupt(ctx); err != nil {
		return err
	}
	if err := s.setManual(ctx, true); err != nil {
		return err
	}
	s.pcm, s.buffer = pcm24{}, 0
	if s.live {
		s.speech.manualTurn++
		s.speech.history.Reset()
		if !s.speech.warm {
			s.speech.reset()
			s.beginSpeech("", nil)
		}
		s.speech.warm = false
		s.speechReady()
	}
	return s.send(ctx, map[string]string{"type": "input_audio_buffer.clear"})
}

func (s *openAISession) EndTurn(ctx context.Context) error {
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	if !s.manual {
		return nil
	}
	if s.live {
		s.speech.stop()
		if s.buffer == 0 {
			// No audio was appended, so there can be no commit event.
			// End the local turn without asking the model to infer a task.
			s.publishLive(Event{Kind: EventSpeechEnd})
		}
	}
	// A very short tap can end before Realtime has its minimum 100 ms.
	if s.buffer > 0 {
		if pad := 2400*2 - s.buffer; pad > 0 {
			if err := s.appendPCM(ctx, make([]byte, pad)); err != nil {
				return err
			}
		}
		if err := s.send(ctx, map[string]string{"type": "input_audio_buffer.commit"}); err != nil {
			return err
		}
		if s.live {
			// Wait for the item ID and executor handoff even for manual PTT.
			s.speech.manualCommits++
			s.speech.awaitingManual = true
		} else {
			s.mu.Lock()
			err := s.request(ctx)
			s.mu.Unlock()
			if err != nil {
				return err
			}
		}
	}
	// Hands-free follow-ups use server VAD until the next press.
	if s.live {
		s.speech.vadSince = s.speech.written
	}
	return s.setManual(ctx, false)
}

func (s *openAISession) SendAudio(ctx context.Context, pcm []byte) error {
	if len(pcm)%2 != 0 {
		return errors.New("incomplete PCM16 sample")
	}
	if len(pcm) == 0 {
		return nil
	}
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	data := s.pcm.resample(pcm)
	if s.manual {
		s.buffer += len(data)
	}
	return s.appendPCM(ctx, data)
}

func (s *openAISession) appendPCM(ctx context.Context, data []byte) error {
	if s.live {
		s.feedSpeech(data)
	}
	// encoding/json encodes []byte as base64 directly.
	return s.send(ctx, map[string]any{"type": "input_audio_buffer.append", "audio": data})
}

// pcm24 linearly interpolates 16 kHz PCM at a ratio of 3:2. Carry both
// phase and the last sample across packets, including odd sample counts.
type pcm24 struct {
	prev int32
	odd  bool
	init bool
}

func (p *pcm24) resample(src []byte) []byte {
	dst := make([]byte, 0, len(src)/2*3+1)
	for len(src) > 0 {
		v := int32(int16(binary.LittleEndian.Uint16(src)))
		src = src[2:]
		if !p.init {
			p.prev, p.init = v, true
		}
		if p.odd {
			dst = binary.LittleEndian.AppendUint16(dst, uint16((2*p.prev+v)/3))
			dst = binary.LittleEndian.AppendUint16(dst, uint16(v))
		} else {
			dst = binary.LittleEndian.AppendUint16(dst, uint16((p.prev+2*v)/3))
		}
		p.prev, p.odd = v, !p.odd
	}
	return dst
}

func (s *openAISession) item(ctx context.Context, item map[string]any) error {
	return s.send(ctx, map[string]any{"type": "conversation.item.create", "item": item})
}

func (s *openAISession) SendFrame(ctx context.Context, jpeg []byte) error {
	s.frameMu.Lock()
	defer s.frameMu.Unlock()
	frameID := func(n uint64) string { return "omadive_" + strconv.FormatUint(n, 10) }
	next := s.frame + 1
	if err := s.item(ctx, map[string]any{
		"type": "message", "role": "user", "id": frameID(next),
		"content": []map[string]string{{
			"type": "input_image", "image_url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpeg),
		}},
	}); err != nil {
		return err
	}
	s.frame = next
	// Client-assigned IDs let us evict old images without waiting for an
	// acknowledgement or accidentally removing a text or audio message.
	const keep = 2
	if s.frame > keep {
		return s.send(ctx, map[string]string{"type": "conversation.item.delete", "item_id": frameID(s.frame - keep)})
	}
	return nil
}

// interrupt and request run under mu. Do not start a replacement response
// until the server has sent response.done for the previous one.
func (s *openAISession) interrupt(ctx context.Context) error {
	s.pending, s.queued = nil, false
	if s.active && !s.interrupted {
		s.interrupted = true
		if err := s.send(ctx, map[string]string{"type": "response.cancel"}); err != nil {
			return err
		}
	}
	return s.clearLiveItem(ctx)
}

func (s *openAISession) request(ctx context.Context) error {
	if s.active {
		s.queued = true
		return nil
	}
	if err := s.send(ctx, map[string]string{"type": "response.create"}); err != nil {
		return err
	}
	s.active, s.queued, s.pending = true, false, nil
	return nil
}

func (s *openAISession) SendText(ctx context.Context, text string) error {
	if s.live {
		s.audioMu.Lock()
		defer s.audioMu.Unlock()
		s.speech.reset()
		s.speech.history.Reset()
		s.speech.vadSince = s.speech.written
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.interrupt(ctx); err != nil {
		return err
	}
	if err := s.item(ctx, map[string]any{
		"type": "message", "role": "user",
		"content": []map[string]string{{"type": "input_text", "text": text}},
	}); err != nil {
		return err
	}
	return s.request(ctx)
}

func (s *openAISession) SendToolResult(ctx context.Context, id, _, result string, silent bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.pending[id] {
		return nil // already answered or superseded by new input
	}
	if err := s.item(ctx, map[string]any{
		"type": "function_call_output", "call_id": id, "output": result,
	}); err != nil {
		return err
	}
	delete(s.pending, id)
	if s.liveItem != "" && len(s.pending) == 0 {
		// A live batch is continued by RespondLive or FinalizeSpeech, with
		// the newest speech and screen. Never auto-start a spoken reply.
		s.pending = nil
		return nil
	}
	if !silent && len(s.pending) == 0 {
		return s.request(ctx)
	}
	return nil
}

// Continue requests one model turn for the entire tool batch, once the
// executor has supplied both the results and a fresh view of the screen.
func (s *openAISession) Continue(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil || len(s.pending) != 0 {
		return nil
	}
	return s.request(ctx)
}

// Realtime can send PCM faster than it plays. PipeWire's raw player has
// no playback cursor, so estimate the queued tail from sample counts and
// monotonic time. Never count a gap between packets as heard speech.
type openAIPlayback struct {
	item     string
	end      time.Time
	duration time.Duration
}

func (p *openAIPlayback) queue(item string, samples int, now time.Time) {
	if p.item != item {
		p.item, p.duration = item, 0
	}
	if now.After(p.end) {
		p.end = now
	}
	d := time.Duration(samples) * time.Second / 24000
	p.duration += d
	p.end = p.end.Add(d)
}

func (p *openAIPlayback) interrupt(now time.Time) (string, int64) {
	item, remaining := p.item, p.end.Sub(now)
	played := max(p.duration-remaining, 0)
	*p = openAIPlayback{}
	if remaining <= 0 {
		return "", 0
	}
	return item, played.Milliseconds()
}

type openAIError struct {
	Code, Message string
	EventID       string `json:"event_id"`
}

func (e openAIError) Error() string {
	return fmt.Sprintf("OpenAI Realtime %s: %s", e.Code, e.Message)
}

type openAIEvent struct {
	Type, Delta, Transcript string
	ItemID                  string `json:"item_id"`
	ResponseID              string `json:"response_id"`
	AudioStartMS            *int64 `json:"audio_start_ms"`
	Error                   openAIError
	Response                struct {
		ID, Status string
		Metadata   struct {
			Live  string `json:"omadive_live"`
			Check string `json:"omadive_check"`
		}
		Details struct {
			Error  openAIError
			Reason string
		} `json:"status_details"`
		Output []struct {
			Type, Status, Arguments, Name string
			CallID                        string `json:"call_id"`
		}
	}
}

func (s *openAISession) retireResponse(id string) {
	if id == "" {
		return
	}
	if s.retired == nil {
		s.retired = make(map[string]bool)
	}
	s.retired[id] = true
}

func (s *openAISession) handle(b []byte) error {
	var e openAIEvent
	if err := json.Unmarshal(b, &e); err != nil {
		return err
	}
	if s.retired[e.ResponseID] || s.retired[e.Response.ID] {
		return nil
	}
	if e.Type == "response.done" {
		s.retireResponse(e.Response.ID)
	}
	if s.handlePreview(&e) {
		return nil
	}
	switch e.Type {
	case "conversation.item.input_audio_transcription.failed":
		// Captions are independent of the audio already in the conversation.
		// This may even refer to an earlier, superseded instruction.
		return nil
	case "error":
		// A cancel can cross response.done on the wire.
		if e.Error.Code != "response_cancel_not_active" {
			return e.Error
		}
	case "input_audio_buffer.speech_started":
		if s.live && !s.beginVAD(e.ItemID, e.AudioStartMS) {
			return nil
		}
		s.mu.Lock()
		s.interrupted = s.active // server VAD cancels generation
		s.pending, s.queued = nil, false
		err := s.clearLiveItem(s.ctx)
		s.mu.Unlock()
		if err != nil {
			return err
		}
		item, played := s.playback.interrupt(time.Now())
		s.emit(Event{Kind: EventSpeechStart, ID: e.ItemID})
		if s.live {
			s.audioMu.Lock()
			if s.speech.vadID == e.ItemID {
				s.speechReady()
			}
			s.audioMu.Unlock()
		}
		if item != "" {
			return s.send(s.ctx, map[string]any{
				"type": "conversation.item.truncate", "item_id": item,
				"content_index": 0, "audio_end_ms": played,
			})
		}
	case "input_audio_buffer.committed":
		end := Event{Kind: EventSpeechEnd, ID: e.ItemID}
		if s.live {
			var accepted bool
			end.Turn, accepted = s.commitSpeech(e.ItemID)
			if !accepted {
				return nil
			}
		}
		// Both server VAD and manual PTT commit an item before generation.
		// Its transcript is asynchronous and may arrive after the tool calls.
		s.emit(end)
	case "conversation.item.input_audio_transcription.delta":
		s.emit(Event{Kind: EventTranscript, ID: e.ItemID, Text: e.Delta})
	case "conversation.item.input_audio_transcription.completed":
		s.emit(Event{Kind: EventTranscript, ID: e.ItemID, Text: e.Transcript, Final: true})
	case "response.created":
		s.mu.Lock()
		if s.matchesResponse(&e) {
			s.active, s.responseID = true, e.Response.ID
		} else if e.Response.Metadata.Live != "" {
			// A tagged stale generation's subsequent deltas carry only
			// its response ID, even when a normal reply is starting.
			s.retireResponse(e.Response.ID)
		}
		s.mu.Unlock()
	case "response.output_audio.delta", "response.output_audio_transcript.delta", "response.output_text.delta":
		s.mu.Lock()
		suppress := s.interrupted || s.liveRevision != 0 ||
			(s.live && !s.active) || (e.ResponseID != "" && s.responseID != "" && e.ResponseID != s.responseID)
		s.mu.Unlock()
		if suppress {
			return nil
		}
		if e.Type != "response.output_audio.delta" {
			s.emit(Event{Kind: EventReply, Text: e.Delta})
		} else if s.voice {
			pcm, err := base64.StdEncoding.DecodeString(e.Delta)
			if err != nil {
				return err
			}
			s.playback.queue(e.ItemID, len(pcm)/2, time.Now())
			s.emit(Event{Kind: EventAudioOut, ID: e.ItemID, Audio: pcm})
		}
	case "response.done":
		events, err := s.finish(&e)
		if err != nil {
			return err
		}
		for _, event := range events {
			if !s.emit(event) {
				return s.ctx.Err()
			}
		}
	}
	return nil
}

// Under mu. With live transcription, Realtime's automatic responses are
// disabled. A live response must identify the requested revision at least
// once. Once bound, the server's ID alone suffices for response.done.
func (s *openAISession) matchesResponse(e *openAIEvent) bool {
	r := &e.Response
	if (s.live && !s.active) || (s.responseID != "" && s.responseID != r.ID) {
		return false
	}
	if rev := r.Metadata.Live; rev != "" {
		return s.liveRevision != 0 && rev == strconv.FormatUint(s.liveRevision, 10)
	}
	return s.liveRevision == 0 || s.responseID != ""
}

// Even response.function_call_arguments.done and response.output_item.done
// are sent on cancellation. Only a completed response authorizes its tools.
// Register the full batch before exposing any call to the fast executor.
func (s *openAISession) finish(e *openAIEvent) ([]Event, error) {
	r := &e.Response
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.matchesResponse(e) {
		return nil, nil
	}
	live := s.liveRevision
	s.responseID, s.liveRevision, s.active = "", 0, false
	if s.interrupted || s.queued {
		s.interrupted = false
		if s.queued {
			return nil, s.request(s.ctx)
		}
		return nil, nil
	}
	events := make([]Event, 0, len(r.Output)+1)
	s.pending = nil
	switch r.Status {
	case "completed":
		for _, item := range r.Output {
			if item.Type != "function_call" || (item.Status != "" && item.Status != "completed") {
				continue
			}
			if item.CallID == "" || item.Name == "" || s.pending[item.CallID] {
				return nil, errors.New("invalid OpenAI tool call identity")
			}
			if s.pending == nil {
				s.pending = make(map[string]bool)
			}
			s.pending[item.CallID] = true
			events = append(events, Event{Kind: EventToolCall, ID: item.CallID, Name: item.Name, Args: json.RawMessage(item.Arguments), Live: live})
		}
		for i := range events {
			events[i].MoreInBatch = i+1 < len(events)
		}
	case "cancelled":
		events = append(events, Event{Kind: EventToolCancel, Live: live})
	case "failed":
		return nil, r.Details.Error
	default:
		return nil, fmt.Errorf("OpenAI response %s: %s", r.Status, r.Details.Reason)
	}
	return append(events, Event{Kind: EventTurnEnd, Live: live}), nil
}
