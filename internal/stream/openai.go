package stream

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// OpenAI sends audio only to transcription sessions. Desktop inference is
// independent of the microphone and works without a WebSocket for typed tasks.
type OpenAI struct {
	URL          string // transcription endpoint override for tests
	ResponsesURL string // ws(s) enables live Responses, http(s) uses POST only
}

func (p OpenAI) Connect(ctx context.Context, cfg SessionConfig) (Session, error) {
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if cfg.APIKey == "" {
		return nil, errors.New("missing OpenAI API key")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	client := p.responsesClient(cfg)
	var asr *socket
	var endpoint string
	if cfg.LiveTranscription {
		var err error
		if asr, endpoint, err = p.dialTranscription(ctx, cfg.APIKey); err != nil {
			return nil, err
		}
	}
	lifetime, cancel := context.WithCancel(ctx)
	s := &openAISession{
		ctx: lifetime, cancel: cancel, events: make(chan Event, 32),
		asr: asr, speech: openAISpeech{endpoint: endpoint},
		asrUsage: speechUsage{report: cfg.OnSpeechUsage},
		client:   client, prompt: cfg.SystemPrompt, tools: cfg.Tools, memory: cfg.Memory,
		parseCommand: cfg.ParseCommand, localCommand: cfg.LocalCommand,
		onDecision: cfg.OnDecision, onHeard: cfg.OnHeard,
	}
	if asr != nil {
		if s.FastLoop() {
			s.warmTranscriber()
		}
		setup, done := context.WithTimeout(ctx, 10*time.Second)
		defer done()
		if err := configureOpenAI(setup, asr, transcriptionConfig(false)); err != nil {
			asr.Close()
			cancel()
			s.closeSpeech()
			return nil, redactKey(err, cfg.APIKey)
		}
	}
	s.fastMode.Store(cfg.OpenAIFastMode)
	if s.memory == nil {
		s.memory = NewMemory()
	}
	if (asr != nil || s.FastLoop()) && (p.ResponsesURL == "" || strings.HasPrefix(p.ResponsesURL, "ws")) {
		ready := make(chan struct{})
		s.live = &liveResponses{ctx: lifetime, key: cfg.APIKey, url: strings.Replace(client.endpoint, "http", "ws", 1), ready: ready}
		if s.FastLoop() {
			s.live.lanes = newFastLanes(s.laneUsage)
		}
		s.workers.Go(func() {
			defer close(ready)
			s.live.warm()
		})
	}
	go s.run()
	return s, nil
}

// responsesClient is the Responses client for cfg. A ws(s) ResponsesURL still
// POSTs over http(s); the live socket is derived from the client endpoint.
func (p OpenAI) responsesClient(cfg SessionConfig) responsesClient {
	endpoint := p.ResponsesURL
	if strings.HasPrefix(endpoint, "ws") {
		endpoint = "http" + strings.TrimPrefix(endpoint, "ws")
	}
	return newResponsesClient(endpoint, cfg)
}

// dialTranscription opens the transcription socket and returns its endpoint.
func (p OpenAI) dialTranscription(ctx context.Context, key string) (*socket, string, error) {
	if p.URL == "" {
		p.URL = "wss://api.openai.com/v1/realtime"
	}
	u, err := url.Parse(p.URL)
	if err != nil {
		return nil, "", errors.New("invalid OpenAI transcription endpoint")
	}
	q := u.Query()
	q.Set("intent", "transcription")
	u.RawQuery = q.Encode()
	asr, err := dial(ctx, u.String(), http.Header{"Authorization": {"Bearer " + key}})
	if err != nil {
		return nil, "", err
	}
	return asr, u.String(), nil
}

type openAISession struct {
	ctx          context.Context
	cancel       context.CancelFunc
	events       chan Event
	queue        eventQueue // everything sent on events goes through here
	asr          *socket
	asrUsage     speechUsage
	client       responsesClient
	live         *liveResponses
	tools        []ToolDecl
	parseCommand func(string) (Event, error)
	localCommand func(string) (Event, bool)
	fastMode     atomic.Bool
	inferFn      func(context.Context, *desktopTurn, uint64, decision) (responseOutput, error)

	// Audio never waits on HTTP. If both locks are needed, take audioMu first.
	audioMu        sync.Mutex
	pcm            pcm24
	speech         openAISpeech
	routerSpeech   routerSpeech
	inworld        bool // true only when s.asr is a live Inworld STT socket
	externalSpeech bool // true for OpenRouter sessions (including local Parakeet)

	mu            sync.Mutex
	workers       sync.WaitGroup
	prompt        string
	promptVer     uint64
	orPrompt      string
	orPromptVer   uint64
	orPromptReady bool
	frame         picture
	memory        *Memory
	turn          *desktopTurn
	paused        bool
	localSeq      uint64

	onDecision func(DecisionTiming)
	onHeard    func(Heard)
}

func (s *openAISession) FastLoop() bool { return s.parseCommand != nil }

func (s *openAISession) SetFastMode(fast bool) { s.fastMode.Store(fast) }

func (s *openAISession) SetPaused(paused bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setPausedLocked(paused)
}

// requestClient returns a value copy of the immutable Responses client with
// the live-reloaded fast tier applied per decision snapshot.
func (s *openAISession) requestClient() responsesClient {
	c := s.client
	c.fast = s.fastMode.Load()
	return c
}

func (s *openAISession) Events() <-chan Event { return s.events }

// WaitClosed is for the owner after Close and after the executor has left.
// run closes events only once all usage callbacks have returned.
func (s *openAISession) WaitClosed() {
	for range s.events {
	}
}

func (s *openAISession) Close() error {
	s.cancel()
	// The next session may start as soon as this returns.
	s.mu.Lock()
	if s.turn != nil {
		s.turn.closeFastRound(nil)
	}
	s.archive(s.turn)
	s.mu.Unlock()
	if s.asr != nil {
		return s.asr.Close()
	}
	return nil
}

func (s *openAISession) pipe() eventPipe { return eventPipe{s.ctx, s.cancel, s.events} }

// emit never waits for the executor, so it is safe under any session lock.
func (s *openAISession) emit(e Event) {
	e.Err = redactKey(e.Err, s.client.key)
	s.queue.push(s.pipe(), e)
}

func (s *openAISession) run() {
	defer s.queue.close(s.pipe())
	if s.asr != nil {
		for s.ctx.Err() == nil {
			b, err := s.asr.read(s.ctx)
			if err == nil {
				if s.inworld {
					err = s.handleInworld(b)
				} else {
					s.asrUsage.observe(b)
					err = s.handle(b)
				}
			}
			if err != nil {
				// Ends the session, but not before the executor has the error.
				s.queue.finish(s.pipe(), Event{Kind: EventError, Err: redactKey(err, s.client.key)})
				break
			}
		}
		if !s.inworld {
			s.asrUsage.finish()
		}
	}
	<-s.ctx.Done()
	s.Close()
	s.closeSpeech()
	// Requests are started under mu only while the session is alive.
	s.mu.Lock()
	if s.turn != nil {
		s.turn.closeFastRound(nil)
		s.turn.cancel(nil)
	}
	s.mu.Unlock()
	s.workers.Wait()
	if s.live != nil {
		s.live.close()
	}
}

type openAIError struct{ Code, Message string }

func (e openAIError) Error() string {
	return fmt.Sprintf("OpenAI transcription %s: %s", e.Code, e.Message)
}

type openAIEvent struct {
	Type, Delta, Transcript string
	ItemID                  string `json:"item_id"`
	AudioStartMS            *int64 `json:"audio_start_ms"`
	Error                   openAIError
}

// Live transcription has no server VAD. The committed transcription socket
// supplies boundaries and an independent final transcript, even after loss
// of a provisional connection.
func transcriptionConfig(live bool) map[string]any {
	transcription := map[string]any{
		"model":     finalTranscriber,
		"languages": []string{"en"},
		"prompt":    "Spoken instructions and dictation to Omadive on the Omarchy Linux desktop.",
		"keywords":  []string{"Omadive", "Omarchy", "Hyprland"},
	}
	var vad any = map[string]any{"type": "server_vad", "silence_duration_ms": 300}
	if live {
		transcription["model"] = liveTranscriber
		transcription["delay"] = "minimal"
		vad = nil
	}
	input := map[string]any{
		"format":         map[string]any{"type": "audio/pcm", "rate": 24000},
		"transcription":  transcription,
		"turn_detection": vad,
	}
	return map[string]any{"type": "transcription", "audio": map[string]any{"input": input}}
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

func (s *openAISession) LiveTranscription() bool { return s.asr != nil || s.externalSpeech }

func (s *openAISession) SendAudio(ctx context.Context, pcm []byte) error {
	if len(pcm)%2 != 0 {
		return errors.New("incomplete PCM16 sample")
	}
	if len(pcm) == 0 || s.asr == nil {
		return nil
	}
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	if s.inworld {
		return sendInworld(ctx, s.asr, pcm)
	}
	data := s.pcm.resample(pcm)
	s.feedSpeech(data)
	if err := s.asr.send(ctx, map[string]any{"type": "input_audio_buffer.append", "audio": data}); err != nil {
		return err
	}
	s.asrUsage.sent.Add(int64(len(data)))
	return nil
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
