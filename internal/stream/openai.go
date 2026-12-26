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
			apiKey := cfg.APIKey
			s.dialASR = func(dctx context.Context) (*socket, error) {
				sock, _, err := p.dialTranscription(dctx, apiKey)
				if err != nil {
					return nil, err
				}
				setup, done := context.WithTimeout(dctx, 10*time.Second)
				defer done()
				if err := configureOpenAI(setup, sock, transcriptionConfig(false)); err != nil {
					sock.Close()
					return nil, redactKey(err, apiKey)
				}
				return sock, nil
			}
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
	asr          *socket    // protected by audioMu once run() starts
	asrDropErr   error      // write error recorded by SendAudio when it nils asr (protected by audioMu)
	dialASR      func(context.Context) (*socket, error)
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
	s.audioMu.Lock()
	asr := s.asr
	s.asr = nil
	s.audioMu.Unlock()
	if asr != nil {
		return asr.Close()
	}
	return nil
}

var (
	asrReconnectBackoff = 250 * time.Millisecond
	asrReconnectGrace   = 5 * time.Second
)

const asrReconnectMaxBackoff = 5 * time.Second

func (s *openAISession) pipe() eventPipe { return eventPipe{s.ctx, s.cancel, s.events} }

// emit never waits for the executor, so it is safe under any session lock.
func (s *openAISession) emit(e Event) {
	e.Err = redactKey(e.Err, s.client.key)
	s.queue.push(s.pipe(), e)
}

func (s *openAISession) run() {
	defer s.queue.close(s.pipe())
	s.audioMu.Lock()
	hasASR := s.asr != nil || s.dialASR != nil
	s.audioMu.Unlock()
	if hasASR {
		s.runASR()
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

func (s *openAISession) runASR() {
	provider := "openai"
	if s.client.openRouter {
		provider = "openrouter"
	}
	defer func() {
		if !s.inworld {
			s.audioMu.Lock()
			s.asrUsage.finish()
			s.audioMu.Unlock()
		}
	}()
	for s.ctx.Err() == nil {
		s.audioMu.Lock()
		asr := s.asr
		dropErr := s.asrDropErr
		s.asrDropErr = nil
		s.audioMu.Unlock()
		if asr != nil {
			b, err := asr.read(s.ctx)
			if err == nil {
				if s.inworld {
					err = s.handleInworld(b)
				} else {
					s.asrUsage.observe(b)
					err = s.handle(b)
				}
			}
			if err == nil {
				continue
			}
			_ = asr.Close()
			s.audioMu.Lock()
			if s.asr == asr {
				s.asr = nil
			}
			s.asrDropErr = nil
			s.audioMu.Unlock()
			dropErr = err
		}
		if s.ctx.Err() != nil {
			return
		}
		if dropErr == nil {
			dropErr = errors.New("speech connection closed")
		}
		if _, rejected := ProviderRejection(provider, dropErr); rejected || s.dialASR == nil {
			// Ends the session, but not before the executor has the error.
			s.queue.finish(s.pipe(), Event{Kind: EventError, Err: redactKey(dropErr, s.client.key)})
			return
		}
		s.resetDroppedASR()
		if !s.reconnectASR(provider, dropErr) {
			return
		}
	}
}

const fastSpeechCutOff = "I missed the end of that because the speech connection dropped. Try saying it again."

// Under s.mu. Discards an uncommitted utterance cut off by a speech socket
// drop instead of executing it as final, preserving any earlier running task.
func (s *openAISession) dropCutSpeechLocked(t *desktopTurn, id string) {
	if t == nil || t.id != id || t.finished || t.committed {
		return
	}
	part := t.segment(id)
	if part == nil {
		return
	}
	hadPartial := strings.TrimSpace(part.text) != ""
	_ = s.discardSpeechTurnLocked(t, part)
	if hadPartial {
		s.post(t, Event{Kind: EventReply, Text: fastSpeechCutOff})
	}
}

// resetDroppedASR clears per-socket speech buffers after a speech socket drop
// while leaving any running typed or already-heard request untouched.
func (s *openAISession) resetDroppedASR() {
	s.audioMu.Lock()
	defer s.audioMu.Unlock()
	s.pcm = pcm24{}
	if s.inworld {
		r := &s.routerSpeech
		activeID := r.activeID
		r.stopWatchdogLocked()
		r.stopQuarantineLocked()
		r.activeID = ""
		r.revision = 0
		r.superseded = false
		r.supersededID = ""
		r.stalePrefix = ""
		r.quarantineSawStart = false
		r.finalizedLast = false
		r.lastFinalText = ""
		if activeID != "" {
			s.mu.Lock()
			s.dropCutSpeechLocked(s.turn, activeID)
			s.mu.Unlock()
		}
		return
	}
	s.asrUsage.finish()
	s.asrUsage = speechUsage{report: s.asrUsage.report}
	s.speech.reset()
	s.speech.history.Reset()
	s.speech.written = 0
	s.speech.vadSince = 0
	s.speech.lastCommit = 0
	s.mu.Lock()
	if t := s.turn; t != nil && t.id != "" && !t.finished {
		if !t.committed {
			s.dropCutSpeechLocked(t, t.id)
		} else if !t.transcribed {
			if part := t.segment(t.id); part != nil {
				if ok, _ := s.liveStandsIn(t, part); !ok {
					_ = s.settleTranscript(t, part, "")
				}
			}
		}
	}
	s.mu.Unlock()
}

func (s *openAISession) hasRunningRequest() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.turn
	if t == nil || t.ctx.Err() != nil || t.finished {
		return false
	}
	if len(t.pending) > 0 || t.fastBatch != nil || s.paused || t.due || t.provisional {
		return true
	}
	if r := t.round; r != nil && !r.closed {
		return r.winner != nil || len(r.candidates) > 0 || r.timer != nil || r.recoveryTimer != nil
	}
	return t.finalized && t.inflight != nil
}

func (s *openAISession) reconnectASR(provider string, lastErr error) bool {
	wait := asrReconnectBackoff
	maxWait := min(asrReconnectMaxBackoff, max(asrReconnectBackoff, asrReconnectGrace))
	deadline := time.Now().Add(asrReconnectGrace)
	for s.ctx.Err() == nil {
		if !s.hasRunningRequest() && !time.Now().Before(deadline) {
			s.queue.finish(s.pipe(), Event{Kind: EventError, Err: redactKey(lastErr, s.client.key)})
			return false
		}
		sleep := wait
		if !s.hasRunningRequest() {
			if rem := time.Until(deadline); rem < sleep {
				sleep = max(rem, 0)
			}
		}
		timer := time.NewTimer(sleep)
		select {
		case <-timer.C:
		case <-s.ctx.Done():
			timer.Stop()
			return false
		}
		sock, err := s.dialASR(s.ctx)
		if err == nil {
			s.audioMu.Lock()
			if s.ctx.Err() != nil {
				s.audioMu.Unlock()
				_ = sock.Close()
				return false
			}
			s.asr = sock
			s.audioMu.Unlock()
			if !s.inworld && s.FastLoop() {
				s.warmTranscriber()
			}
			return true
		}
		if s.ctx.Err() != nil {
			return false
		}
		lastErr = err
		if _, rejected := ProviderRejection(provider, err); rejected {
			s.queue.finish(s.pipe(), Event{Kind: EventError, Err: redactKey(err, s.client.key)})
			return false
		}
		if !s.hasRunningRequest() && !time.Now().Before(deadline) {
			s.queue.finish(s.pipe(), Event{Kind: EventError, Err: redactKey(lastErr, s.client.key)})
			return false
		}
		wait = min(wait*2, maxWait)
	}
	return false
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

func (s *openAISession) LiveTranscription() bool {
	s.audioMu.Lock()
	has := s.asr != nil || s.dialASR != nil
	s.audioMu.Unlock()
	return has || s.externalSpeech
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
	if s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	asr := s.asr
	if asr == nil {
		return nil
	}
	var err error
	if s.inworld {
		err = sendInworld(ctx, asr, pcm)
	} else {
		data := s.pcm.resample(pcm)
		s.feedSpeech(data)
		err = asr.send(ctx, map[string]any{"type": "input_audio_buffer.append", "audio": data})
		if err == nil {
			s.asrUsage.sent.Add(int64(len(data)))
		}
	}
	if err != nil && s.dialASR != nil && s.ctx.Err() == nil && ctx.Err() == nil {
		// Speech socket dropped mid-write; let runASR reset and reconnect
		// without tearing down an active typed or already-heard request.
		_ = asr.Close()
		if s.asr == asr {
			s.asr = nil
			s.asrDropErr = err
		}
		return nil
	}
	return err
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
