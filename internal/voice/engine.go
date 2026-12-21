// Package voice implements Omadive's ears: a warm microphone (pw-record),
// direct PCM streaming or speech recognition (Parakeet or Deepgram), a
// streaming keyword spotter, and Silero VAD for local segmentation.
package voice

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sherpa "github.com/k2-fsa/sherpa-onnx-go-linux"
)

const (
	sampleRate   = 16000
	chunkSamples = 800 // 50 ms -> 20 Hz level events
	liveSamples  = 400 // 25 ms -> 800 bytes of PCM16
	ringSeconds  = 30

	pttPreRoll      = 250 * time.Millisecond
	wakePreRoll     = 1000 * time.Millisecond
	wakeSilence     = 500 * time.Millisecond
	wakeMaxCapture  = 12 * time.Second
	wakeNoSpeech    = 3 * time.Second
	wakeDebounce    = 1500 * time.Millisecond
	minTranscribeMs = 120

	ambientSilence   = 500 * time.Millisecond // end of an always-on phrase
	ambientMaxSpeech = 15 * time.Second
	ambientMinSpeech = 350 * time.Millisecond
	ambientQuiet     = 1200 * time.Millisecond // speech flag clears after this without a phrase
	ambientLead      = 600 * time.Millisecond  // Silero flags speech this long after it starts

	// Live transcripts: while someone is talking, the audio so far is
	// re-transcribed this often (Parakeet runs at ~0.06x real time on CPU).
	partialEvery = 250 * time.Millisecond
)

type EventType int

const (
	WakeDetected EventType = iota + 1
	UtteranceStart
	Utterance
	Level
	Error
	// Hearing: always-on speech started (Value 1) or ended without a phrase (Value 0).
	Hearing
	// Heard: an always-on phrase, transcribed. Value is 1 when it began with
	// the wake word (already stripped from Text): the user addressed Omadive.
	Heard
	// Partial: a live transcript of what is being said right now (push-to-talk,
	// a wake-word command, or an always-on phrase). Each one replaces the
	// last; the final text follows as Utterance, Heard or EndPTT's result.
	// For always-on phrases Value is 1 when they began with the wake word.
	Partial
	// StopDetected is a local interruption while a direct audio tap is active.
	StopDetected
)

func (t EventType) String() string {
	switch t {
	case WakeDetected:
		return "WakeDetected"
	case UtteranceStart:
		return "UtteranceStart"
	case Utterance:
		return "Utterance"
	case Level:
		return "Level"
	case Error:
		return "Error"
	case Hearing:
		return "Hearing"
	case Heard:
		return "Heard"
	case Partial:
		return "Partial"
	case StopDetected:
		return "StopDetected"
	}
	return fmt.Sprintf("EventType(%d)", int(t))
}

type Event struct {
	Type  EventType
	Text  string
	Value float64
	Err   error
}

type Config struct {
	ModelsDir        string
	WakeWord         string // "omadive"
	WakeEnabled      bool
	AlwaysOn         bool // transcribe every phrase (the daemon decides what is a command)
	Threads          int  // ASR threads (default 4)
	Device           string
	NoLocalASR       bool   // direct PCM with optional keyword spotting, no STT or Silero
	STTProvider      string // "local" (default) | "deepgram"
	DeepgramAPIKey   string
	DeepgramModel    string   // default "nova-3"
	DeepgramLanguage string   // default "en"
	DeepgramKeyterms []string // extra terms boosted on nova-3
	DeepgramURL      string   // optional override (tests or proxy)
}

// Engine owns the microphone, models and wake loop. All methods are safe for
// concurrent use.
type Engine struct {
	cfg   Config
	paths modelPaths

	asrMu sync.Mutex
	asr   *sherpa.OfflineRecognizer

	useDeepgram  bool
	dgCfg        deepgramConfig
	streamCtx    context.Context
	streamCancel context.CancelFunc
	pttStreamMu  sync.Mutex
	pttStream    *deepgramStream

	kws     *sherpa.KeywordSpotter
	kwsLine string
	vad     *sherpa.VoiceActivityDetector // used only by the processor goroutine

	ambVAD *sherpa.VoiceActivityDetector // always-on phrase segmentation (processor goroutine)

	gateMu  sync.Mutex
	gateVAD *sherpa.VoiceActivityDetector // PTT: skip audio that holds no speech

	ring   *ring
	events chan Event

	tapMu sync.Mutex // serializes ring writes with tap replacement + pre-roll
	tap   func([]byte)

	wakeEnabled atomic.Bool
	alwaysOn    atomic.Bool
	pttActive   atomic.Bool
	pttMark     atomic.Int64
	capturing   atomic.Bool // wake capture in progress
	lifecycle   sync.Mutex
	stopMic     context.CancelFunc
	workers     sync.WaitGroup

	// LoadTime is how long New spent loading models.
	LoadTime time.Duration

	// feed is the audio path shared by the mic and by tests.
	proc *processor

	// Live transcripts. partGen identifies the current utterance; partials
	// from an older one are dropped. emitMu orders partials before the final.
	partGen      atomic.Uint64
	partMu       sync.Mutex
	partJob      *partialJob
	partLast     partialResult
	partSig      chan struct{}
	partStop     chan struct{}
	emitMu       sync.Mutex
	partLastText string
	partLastGen  uint64
}

type partialMode int

const (
	partialPTT partialMode = iota
	partialWake
	partialAmbient
)

type partialJob struct {
	from, to int64
	gen      uint64
	mode     partialMode
}

type partialResult struct {
	raw string
	to  int64
	gen uint64
}

// New loads the models required by the selected speech backend.
func New(cfg Config) (*Engine, error) {
	if cfg.Threads <= 0 {
		cfg.Threads = 4
	}
	if cfg.WakeWord == "" {
		cfg.WakeWord = "omadive"
	}
	if cfg.ModelsDir == "" {
		home, _ := os.UserHomeDir()
		cfg.ModelsDir = filepath.Join(home, ".local/share/omadive/models")
	}
	capacity := ringSeconds * sampleRate
	provider := strings.ToLower(strings.TrimSpace(cfg.STTProvider))
	switch {
	case cfg.NoLocalASR:
		capacity = int(samplesOf(pttPreRoll))
		provider = ""
	case provider == "" || provider == "local":
		provider = "local"
		if !ModelsPresent(cfg.ModelsDir) {
			return nil, fmt.Errorf("voice models missing in %s (run EnsureModels)", cfg.ModelsDir)
		}
	case provider == "deepgram":
		if strings.TrimSpace(cfg.DeepgramAPIKey) == "" {
			return nil, errors.New("deepgram STT selected but no API key set (set DEEPGRAM_API_KEY or deepgram_api_key)")
		}
		if !CoreModelsPresent(cfg.ModelsDir) {
			return nil, fmt.Errorf("core voice models (VAD/KWS) missing in %s (run EnsureCoreModels)", cfg.ModelsDir)
		}
	default:
		return nil, fmt.Errorf("unknown stt_provider %q (want local or deepgram)", cfg.STTProvider)
	}
	cfg.STTProvider = provider

	t0 := time.Now()
	sctx, scancel := context.WithCancel(context.Background())
	e := &Engine{
		cfg:          cfg,
		paths:        pathsFor(cfg.ModelsDir),
		ring:         newRing(capacity),
		events:       make(chan Event, 256),
		partSig:      make(chan struct{}, 1),
		partStop:     make(chan struct{}),
		streamCtx:    sctx,
		streamCancel: scancel,
	}
	e.wakeEnabled.Store(cfg.WakeEnabled)
	e.alwaysOn.Store(cfg.AlwaysOn)

	if !cfg.NoLocalASR || kwsPresent(e.paths.KWSDir) {
		var err error
		e.kws, e.kwsLine, err = newKWS(e.paths.KWSDir, cfg.WakeWord, cfg.NoLocalASR)
		if err != nil {
			if !cfg.NoLocalASR {
				e.Close()
				return nil, err
			}
			e.emit(Event{Type: Error, Err: fmt.Errorf("local wake and stop detection unavailable: %w", err)})
		}
	}
	e.proc = newProcessor(e)
	if cfg.NoLocalASR {
		e.LoadTime = time.Since(t0)
		return e, nil
	}

	if provider == "deepgram" {
		model := strings.TrimSpace(cfg.DeepgramModel)
		if model == "" {
			model = defaultDeepgramModel
		}
		lang := strings.TrimSpace(cfg.DeepgramLanguage)
		if lang == "" {
			lang = defaultDeepgramLang
		}
		e.useDeepgram = true
		e.dgCfg = deepgramConfig{
			URL:      cfg.DeepgramURL,
			APIKey:   strings.TrimSpace(cfg.DeepgramAPIKey),
			Model:    model,
			Language: lang,
			Keyterms: cfg.DeepgramKeyterms,
		}
	} else {
		e.asr = newASR(e.paths.ASRDir, cfg.Threads)
		if e.asr == nil {
			e.Close()
			return nil, errors.New("failed to load Parakeet model")
		}
	}
	e.vad = newVAD(e.paths.VAD)
	if e.vad == nil {
		e.Close()
		return nil, errors.New("failed to load Silero VAD")
	}
	e.ambVAD = newAmbientVAD(e.paths.VAD)
	if e.ambVAD == nil {
		e.Close()
		return nil, errors.New("failed to load Silero VAD (always-on)")
	}
	e.gateVAD = newGateVAD(e.paths.VAD)
	if e.gateVAD == nil {
		e.Close()
		return nil, errors.New("failed to load Silero VAD (gate)")
	}
	if !e.useDeepgram {
		e.workers.Go(e.partialLoop)
	}
	e.LoadTime = time.Since(t0)
	return e, nil
}

// Provider describes the active speech-to-text backend (e.g. "local (parakeet)"
// or "deepgram (nova-3)").
func (e *Engine) Provider() string {
	if e.cfg.NoLocalASR {
		return "direct (PCM)"
	}
	if e.useDeepgram {
		return "deepgram (" + e.dgCfg.Model + ")"
	}
	return "local (parakeet)"
}

// newUtterance starts a new live-transcript generation: partials still being
// computed for the previous one are dropped.
func (e *Engine) newUtterance() {
	e.emitMu.Lock()
	e.partGen.Add(1)
	e.emitMu.Unlock()
}

// requestPartial asks the partial worker to transcribe [from, to). Only the
// newest request is kept; the worker never queues up behind the speaker.
func (e *Engine) requestPartial(from, to int64, mode partialMode) {
	e.partMu.Lock()
	e.partJob = &partialJob{from: from, to: to, gen: e.partGen.Load(), mode: mode}
	e.partMu.Unlock()
	select {
	case e.partSig <- struct{}{}:
	default:
	}
}

// lastPartial returns the raw text of the newest partial of the current
// utterance when it covers audio up to at least pos.
func (e *Engine) lastPartial(pos int64) (string, bool) {
	e.partMu.Lock()
	defer e.partMu.Unlock()
	p := e.partLast
	if p.gen != e.partGen.Load() || p.to < pos || p.raw == "" {
		return "", false
	}
	return p.raw, true
}

func (e *Engine) emitPartial(raw string, gen uint64, mode partialMode) {
	text, addressed := raw, 0.0
	switch mode {
	case partialWake:
		// Same check as the final transcript: if ASR doesn't hear the
		// wake word, the keyword spotter misfired and nothing is acted on.
		if out, ok := StripWakeStrict(raw, e.cfg.WakeWord); ok {
			text = out
		} else {
			text = ""
		}
	case partialAmbient:
		if out, ok := StripWakeStrict(raw, e.cfg.WakeWord); ok {
			text, addressed = out, 1
		}
	}
	text = strings.TrimSpace(text)
	// A one-word partial is never actionable yet (and local Parakeet can make up
	// a word on near-silence): wait for at least two words.
	if len(strings.Fields(text)) < 2 {
		return
	}
	e.emitMu.Lock()
	defer e.emitMu.Unlock()
	if gen != e.partGen.Load() {
		return
	}
	if text == e.partLastText && gen == e.partLastGen {
		return
	}
	e.partLastText, e.partLastGen = text, gen
	e.emit(Event{Type: Partial, Text: text, Value: addressed})
}

func (e *Engine) startDeepgramStream(from, pos int64, mode partialMode) *deepgramStream {
	gen := e.partGen.Load()
	preRoll := e.ring.Slice(from, pos)
	return newDeepgramStream(e.streamCtx, e.dgCfg, preRoll, pos, func(raw string) {
		e.emitPartial(raw, gen, mode)
	})
}

func (e *Engine) partialLoop() {
	for {
		select {
		case <-e.partStop:
			return
		case <-e.partSig:
		}
		e.partMu.Lock()
		job := e.partJob
		e.partJob = nil
		e.partMu.Unlock()
		if job == nil || job.gen != e.partGen.Load() {
			continue
		}
		raw, err := e.Transcribe(e.ring.Slice(job.from, job.to))
		if err != nil {
			continue
		}
		e.partMu.Lock()
		e.partLast = partialResult{raw: raw, to: job.to, gen: job.gen}
		e.partMu.Unlock()
		e.emitPartial(raw, job.gen, job.mode)
	}
}

func newASR(dir string, threads int) *sherpa.OfflineRecognizer {
	c := sherpa.OfflineRecognizerConfig{}
	c.FeatConfig = sherpa.FeatureConfig{SampleRate: sampleRate, FeatureDim: 80}
	c.ModelConfig.Transducer = sherpa.OfflineTransducerModelConfig{
		Encoder: filepath.Join(dir, "encoder.int8.onnx"),
		Decoder: filepath.Join(dir, "decoder.int8.onnx"),
		Joiner:  filepath.Join(dir, "joiner.int8.onnx"),
	}
	c.ModelConfig.Tokens = filepath.Join(dir, "tokens.txt")
	c.ModelConfig.NumThreads = threads
	c.ModelConfig.Provider = "cpu"
	c.ModelConfig.ModelType = "nemo_transducer"
	c.DecodingMethod = "greedy_search"
	return sherpa.NewOfflineRecognizer(&c)
}

func newVAD(model string) *sherpa.VoiceActivityDetector {
	c := sherpa.VadModelConfig{}
	c.SileroVad = sherpa.SileroVadModelConfig{
		Model:              model,
		Threshold:          0.5,
		MinSilenceDuration: float32(wakeSilence) / float32(time.Second),
		MinSpeechDuration:  0.15,
		WindowSize:         512,
		MaxSpeechDuration:  float32(wakeMaxCapture) / float32(time.Second),
	}
	c.SampleRate = sampleRate
	c.NumThreads = 1
	c.Provider = "cpu"
	return sherpa.NewVoiceActivityDetector(&c, 30)
}

func newAmbientVAD(model string) *sherpa.VoiceActivityDetector {
	c := sherpa.VadModelConfig{}
	c.SileroVad = sherpa.SileroVadModelConfig{
		Model:              model,
		Threshold:          0.5,
		MinSilenceDuration: float32(ambientSilence) / float32(time.Second),
		MinSpeechDuration:  float32(ambientMinSpeech) / float32(time.Second),
		WindowSize:         512,
		MaxSpeechDuration:  float32(ambientMaxSpeech) / float32(time.Second),
	}
	c.SampleRate = sampleRate
	c.NumThreads = 1
	c.Provider = "cpu"
	return sherpa.NewVoiceActivityDetector(&c, 30)
}

func newGateVAD(model string) *sherpa.VoiceActivityDetector {
	c := sherpa.VadModelConfig{}
	c.SileroVad = sherpa.SileroVadModelConfig{
		Model: model, Threshold: 0.4, MinSilenceDuration: 0.2, MinSpeechDuration: 0.12,
		WindowSize: 512, MaxSpeechDuration: 60,
	}
	c.SampleRate = sampleRate
	c.NumThreads = 1
	c.Provider = "cpu"
	return sherpa.NewVoiceActivityDetector(&c, 60)
}

// hasSpeech reports whether Silero finds any speech in samples. Parakeet
// hallucinates words ("Yeah.") on silence, so PTT audio is gated with this.
func (e *Engine) hasSpeech(samples []float32) bool {
	e.gateMu.Lock()
	defer e.gateMu.Unlock()
	if e.gateVAD == nil {
		return true
	}
	v := e.gateVAD
	v.Reset()
	for i := 0; i < len(samples); i += 512 {
		j := min(i+512, len(samples))
		if j-i < 512 {
			break
		}
		v.AcceptWaveform(samples[i:j])
	}
	v.Flush()
	found := !v.IsEmpty()
	v.Clear()
	return found
}

// Close releases native resources. The engine must not be used afterwards.
func (e *Engine) Close() {
	e.lifecycle.Lock()
	defer e.lifecycle.Unlock()
	select {
	case <-e.partStop:
		return
	default:
		close(e.partStop)
	}
	if e.stopMic != nil {
		e.stopMic()
	}
	if e.streamCancel != nil {
		e.streamCancel()
	}
	// The processor can still be decoding a native keyword stream when
	// cancellation arrives. Join it before destroying the stream or model.
	e.workers.Wait()
	e.AudioTap(nil)
	e.pttStreamMu.Lock()
	if e.pttStream != nil {
		e.pttStream.Cancel()
		e.pttStream = nil
	}
	e.pttStreamMu.Unlock()
	e.asrMu.Lock()
	defer e.asrMu.Unlock()
	if e.proc != nil {
		e.proc.close()
	}
	if e.kws != nil {
		sherpa.DeleteKeywordSpotter(e.kws)
		e.kws = nil
	}
	if e.vad != nil {
		sherpa.DeleteVoiceActivityDetector(e.vad)
		e.vad = nil
	}
	if e.ambVAD != nil {
		sherpa.DeleteVoiceActivityDetector(e.ambVAD)
		e.ambVAD = nil
	}
	e.gateMu.Lock()
	if e.gateVAD != nil {
		sherpa.DeleteVoiceActivityDetector(e.gateVAD)
		e.gateVAD = nil
	}
	e.gateMu.Unlock()
	if e.asr != nil {
		sherpa.DeleteOfflineRecognizer(e.asr)
		e.asr = nil
	}
}

// Events returns the event stream. Level events are dropped when the
// consumer is slow; the others are delivered (with a short timeout).
func (e *Engine) Events() <-chan Event { return e.events }

func (e *Engine) emit(ev Event) {
	if ev.Type == Level {
		select {
		case e.events <- ev:
		default:
		}
		return
	}
	select {
	case e.events <- ev:
	case <-time.After(500 * time.Millisecond):
	}
}

// SetWake enables or disables the wake-word loop.
func (e *Engine) SetWake(enabled bool) {
	e.wakeEnabled.Store(enabled)
	e.proc.requestReset()
}

// WakeAvailable reports whether New loaded a keyword spotter. This is
// independent of whether wake detection is currently enabled.
func (e *Engine) WakeAvailable() bool { return e.kwsLine != "" }

// SetAlwaysOn enables or disables always-on listening.
func (e *Engine) SetAlwaysOn(enabled bool) {
	e.alwaysOn.Store(enabled)
	e.proc.requestReset()
}

// AlwaysOn reports whether always-on listening is enabled.
func (e *Engine) AlwaysOn() bool { return e.alwaysOn.Load() }

// BeginPTT marks the start of a push-to-talk recording (with pre-roll).
// Direct callers attach AudioTapWithPreRoll at trigger time instead.
func (e *Engine) BeginPTT() {
	pos := e.ring.Pos()
	mark := pos - int64(pttPreRoll*sampleRate/time.Second)
	if mark < 0 {
		mark = 0
	}
	e.newUtterance()
	e.pttMark.Store(mark)
	if e.useDeepgram {
		st := e.startDeepgramStream(mark, pos, partialPTT)
		e.pttStreamMu.Lock()
		if e.pttStream != nil {
			e.pttStream.Cancel()
		}
		e.pttStream = st
		e.pttStreamMu.Unlock()
	}
	e.pttActive.Store(true)
}

// CancelPTT drops a push-to-talk recording.
func (e *Engine) CancelPTT() {
	e.newUtterance()
	e.pttActive.Store(false)
	e.pttStreamMu.Lock()
	if e.pttStream != nil {
		e.pttStream.Cancel()
		e.pttStream = nil
	}
	e.pttStreamMu.Unlock()
	e.proc.requestReset()
}

// EndPTT transcribes everything since BeginPTT. In direct mode the provider
// handles transcription, so this only resets PTT and returns empty text.
func (e *Engine) EndPTT() (string, error) {
	if !e.pttActive.Swap(false) {
		return "", nil
	}
	if e.cfg.NoLocalASR {
		e.proc.requestReset()
		return "", nil
	}
	endPos := e.ring.Pos()
	samples := e.ring.Slice(e.pttMark.Load(), endPos)
	e.pttStreamMu.Lock()
	st := e.pttStream
	e.pttStream = nil
	e.pttStreamMu.Unlock()
	e.newUtterance()
	e.proc.requestReset()
	if !e.hasSpeech(samples) {
		if st != nil {
			st.Cancel()
		}
		return "", nil
	}
	if st != nil {
		st.SendFromRing(e.ring, endPos)
		ctx, cancel := context.WithTimeout(e.streamCtx, deepgramDialTimeout+deepgramFinishTimeout)
		defer cancel()
		return st.Finish(ctx)
	}
	return e.Transcribe(samples)
}

// Transcribe runs speech recognition on 16 kHz mono samples.
func (e *Engine) Transcribe(samples []float32) (string, error) {
	if e.cfg.NoLocalASR {
		return "", errors.New("transcription is disabled for direct audio")
	}
	if len(samples)*1000/sampleRate < minTranscribeMs {
		return "", nil
	}
	if e.useDeepgram {
		st := newDeepgramStream(e.streamCtx, e.dgCfg, samples, 0, nil)
		ctx, cancel := context.WithTimeout(e.streamCtx, deepgramDialTimeout+deepgramFinishTimeout)
		defer cancel()
		return st.Finish(ctx)
	}
	// Parakeet is happier with a little silence padding at the end.
	padded := make([]float32, len(samples)+sampleRate/4)
	copy(padded, samples)
	e.asrMu.Lock()
	defer e.asrMu.Unlock()
	if e.asr == nil {
		return "", errors.New("engine closed")
	}
	st := sherpa.NewOfflineStream(e.asr)
	defer sherpa.DeleteOfflineStream(st)
	st.AcceptWaveform(sampleRate, padded)
	e.asr.Decode(st)
	return strings.TrimSpace(st.GetResult().Text), nil
}

// Start launches the long-lived pw-record process and the wake loop. It
// returns once they are running; they stop when ctx is cancelled.
func (e *Engine) Start(ctx context.Context) error {
	e.lifecycle.Lock()
	defer e.lifecycle.Unlock()
	select {
	case <-e.partStop:
		return errors.New("voice engine closed")
	default:
	}
	if e.stopMic != nil {
		return errors.New("voice engine already started")
	}
	if _, err := exec.LookPath("pw-record"); err != nil {
		return fmt.Errorf("pw-record not found: %w", err)
	}
	ctx, e.stopMic = context.WithCancel(ctx)
	backlog := 400 // allow 20 s for local transcription
	if e.cfg.NoLocalASR {
		backlog = 10 // keep wake and stop events within the pre-roll interval
	}
	chunks := make(chan audioChunk, backlog)
	e.workers.Go(func() { e.proc.run(ctx, chunks) })
	e.workers.Go(func() { e.captureLoop(ctx, chunks) })
	return nil
}

// AudioTap replaces the live 16 kHz mono PCM16LE consumer. Each slice is
// owned by fn. It runs on the microphone thread and must only enqueue audio
// without blocking or calling back into Engine. Passing nil detaches it and
// waits for any in-progress callback to return.
func (e *Engine) AudioTap(fn func(pcm16k []byte)) {
	e.setTap(fn, false)
}

// AudioTapWithPreRoll also delivers up to 250 ms of buffered audio in one
// packet, synchronously. The first live packet follows with no gap or overlap.
func (e *Engine) AudioTapWithPreRoll(fn func(pcm16k []byte)) {
	e.setTap(fn, true)
}

func (e *Engine) setTap(fn func([]byte), preRoll bool) {
	e.tapMu.Lock()
	defer e.tapMu.Unlock()
	if e.cfg.NoLocalASR && e.proc != nil && (e.tap == nil) != (fn == nil) {
		// A partial keyword must not cross a mute or session boundary.
		e.proc.requestReset()
	}
	e.tap = fn
	if preRoll && fn != nil {
		end := e.ring.Pos()
		if pre := e.ring.Slice(end-samplesOf(pttPreRoll), end); len(pre) > 0 {
			fn(float32ToPCM16(pre))
		}
	}
}

func (e *Engine) tapped() bool {
	e.tapMu.Lock()
	defer e.tapMu.Unlock()
	return e.tap != nil
}

func (e *Engine) record(chunk []float32) int64 {
	e.tapMu.Lock()
	defer e.tapMu.Unlock()
	e.ring.Write(chunk)
	if e.tap != nil {
		e.tap(float32ToPCM16(chunk))
	}
	return e.ring.Pos()
}

// feed runs the microphone path synchronously in offline tests.
func (e *Engine) feed(chunk []float32) {
	e.proc.handle(chunk, e.record(chunk))
}

func (e *Engine) captureLoop(ctx context.Context, out chan<- audioChunk) {
	backoff := 200 * time.Millisecond
	for ctx.Err() == nil {
		started := time.Now()
		err := e.runRecord(ctx, out)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > 10*time.Second {
			backoff = 200 * time.Millisecond
		}
		e.emit(Event{Type: Error, Err: fmt.Errorf("microphone capture stopped: %v (restarting)", err)})
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 5*time.Second {
			backoff *= 2
		}
	}
}

func (e *Engine) runRecord(ctx context.Context, out chan<- audioChunk) error {
	n := chunkSamples
	if e.cfg.NoLocalASR {
		n = liveSamples
	}
	args := []string{"--raw", "--rate", "16000", "--channels", "1", "--format", "f32", "--latency", ms(int64(n)).String()}
	if e.cfg.Device != "" {
		args = append(args, "--target", e.cfg.Device)
	}
	args = append(args, "-")
	cmd := exec.CommandContext(ctx, "pw-record", args...)
	cmd.Stderr = io.Discard
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	buf := make([]byte, n*4)
	for {
		if _, err := io.ReadFull(stdout, buf); err != nil {
			return err
		}
		chunk := make([]float32, n)
		for i := range chunk {
			v := math.Float32frombits(binary.LittleEndian.Uint32(buf[i*4:]))
			if v != v || v > 4 || v < -4 { // NaN / garbage guard
				v = 0
			}
			chunk[i] = v
		}
		// Ring is written here, immediately, so PTT never loses audio even if
		// the processor is busy transcribing.
		end := e.record(chunk)
		select {
		case out <- audioChunk{chunk, end}:
		default: // processor far behind: drop wake audio, never block the mic
		}
	}
}
