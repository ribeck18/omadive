// Package voice implements Omadive's ears: a warm microphone (pw-record),
// direct PCM streaming or speech recognition (Parakeet or Deepgram), and
// Silero VAD for local segmentation.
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

	minTranscribeMs = 120

	ambientSilence   = 500 * time.Millisecond // end of an always-on phrase
	ambientMaxSpeech = 15 * time.Second
	ambientMinSpeech = 150 * time.Millisecond
	ambientQuiet     = 1200 * time.Millisecond // speech flag clears after this without a phrase
	ambientLead      = 600 * time.Millisecond  // Silero flags speech this long after it starts

	// Live transcripts: while someone is talking, the audio so far is
	// re-transcribed this often (Parakeet runs at ~0.06x real time on CPU).
	partialEvery = 250 * time.Millisecond
)

type EventType int

const (
	Level EventType = iota + 1
	Error
	// Hearing signals the start of speech (1), or a discarded phrase (0).
	Hearing
	// Heard carries the final transcript of one complete phrase.
	Heard
	// Partial replaces the previous live transcript of the same phrase.
	Partial
)

func (t EventType) String() string {
	switch t {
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
	}
	return fmt.Sprintf("EventType(%d)", int(t))
}

type Event struct {
	Type  EventType
	Text  string
	Value float64
	Err   error
	Gen   uint64 // listening session generation (SetAlwaysOn transitions)
}

type Config struct {
	ModelsDir        string
	AlwaysOn         bool // enable phrase transcription on startup
	Threads          int  // ASR threads (default 4)
	Device           string
	NoLocalASR       bool   // direct PCM, no local models
	STTProvider      string // "local" (default) | "deepgram"
	DeepgramAPIKey   string
	DeepgramModel    string   // default "nova-3"
	DeepgramLanguage string   // default "en"
	DeepgramKeyterms []string // extra terms boosted on nova-3
	DeepgramURL      string   // optional override (tests or proxy)
}

// Engine owns the microphone and speech models. All methods are safe for
// concurrent use.
type Engine struct {
	cfg   Config
	paths modelPaths

	asrMu    sync.Mutex
	asr      *sherpa.OfflineRecognizer
	partLast partialResult // published under asrMu before the next decode

	useDeepgram  bool
	dgCfg        deepgramConfig
	streamCtx    context.Context
	streamCancel context.CancelFunc
	ambVAD       *sherpa.VoiceActivityDetector // always-on phrase segmentation (processor goroutine)

	ring   *ring
	events chan Event

	tapMu sync.Mutex // serializes live capture with tap replacement
	tap   func([]byte)

	enabledAt atomic.Int64  // oldest sample eligible for transcription, -1 when muted
	listenGen atomic.Uint64 // incremented on every SetAlwaysOn transition
	lifecycle sync.Mutex
	stopMic   context.CancelFunc
	workers   sync.WaitGroup

	// LoadTime is how long New spent loading models.
	LoadTime time.Duration

	// feed is the audio path shared by the mic and by tests.
	proc *processor

	// Live transcripts. partGen identifies the current utterance; partials
	// from an older one are dropped. emitMu orders partials before the final.
	partGen      atomic.Uint64
	partMu       sync.Mutex
	partJob      *partialJob
	partSig      chan struct{}
	partStop     chan struct{}
	emitMu       sync.Mutex
	partLastText string
	partLastGen  uint64
}

type partialJob struct {
	from, to  int64
	gen       uint64
	listenGen uint64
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
	if cfg.ModelsDir == "" {
		home, _ := os.UserHomeDir()
		cfg.ModelsDir = filepath.Join(home, ".local/share/omadive/models")
	}
	provider := strings.ToLower(strings.TrimSpace(cfg.STTProvider))
	switch {
	case cfg.NoLocalASR:
		if provider != "inworld" {
			provider = ""
		}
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
			return nil, fmt.Errorf("Silero VAD missing in %s (run EnsureCoreModels)", cfg.ModelsDir)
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
		events:       make(chan Event, 256),
		partSig:      make(chan struct{}, 1),
		partStop:     make(chan struct{}),
		streamCtx:    sctx,
		streamCancel: scancel,
	}
	if !cfg.AlwaysOn {
		e.enabledAt.Store(-1)
	} else {
		e.listenGen.Store(1)
	}
	e.proc = newProcessor(e)
	if cfg.NoLocalASR {
		e.LoadTime = time.Since(t0)
		return e, nil
	}

	e.ring = newRing(ringSeconds * sampleRate)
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
	e.ambVAD = newAmbientVAD(e.paths.VAD)
	if e.ambVAD == nil {
		e.Close()
		return nil, errors.New("failed to load Silero VAD (always-on)")
	}
	if !e.useDeepgram {
		e.workers.Go(e.partialLoop)
	}
	e.LoadTime = time.Since(t0)
	return e, nil
}

// Provider describes the active speech-to-text backend (e.g. "local (parakeet)",
// "deepgram (nova-3)", "inworld (PCM)", or "direct (PCM)").
func (e *Engine) Provider() string {
	if e.cfg.NoLocalASR {
		if e.cfg.STTProvider == "inworld" {
			return "inworld (PCM)"
		}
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
func (e *Engine) requestPartial(from, to int64, listenGen uint64) {
	e.partMu.Lock()
	e.partJob = &partialJob{from: from, to: to, gen: e.partGen.Load(), listenGen: listenGen}
	e.partMu.Unlock()
	select {
	case e.partSig <- struct{}{}:
	default:
	}
}

// finishLocal drops queued partials and reuses a decode already in progress
// when it covers the end of speech. Starting a second decode on this same
// recognizer would have to wait for the first to finish anyway.
func (e *Engine) finishLocal(from, to int64) (string, error) {
	e.partMu.Lock()
	e.partJob = nil
	e.partMu.Unlock()
	e.asrMu.Lock()
	defer e.asrMu.Unlock()
	p := e.partLast
	gen := e.partGen.Load()
	e.newUtterance()
	if p.gen == gen && p.to >= to-samplesOf(ambientSilence-150*time.Millisecond) && p.raw != "" {
		return p.raw, nil
	}
	return e.decodeLocal(e.ring.Slice(from, to))
}

func (e *Engine) emitPartial(raw string, gen, listenGen uint64) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return
	}
	e.emitMu.Lock()
	defer e.emitMu.Unlock()
	if gen != e.partGen.Load() || listenGen != e.listenGen.Load() || !e.AlwaysOn() {
		return
	}
	if text == e.partLastText && gen == e.partLastGen {
		return
	}
	e.partLastText, e.partLastGen = text, gen
	e.emit(Event{Type: Partial, Text: text, Gen: listenGen})
}

func (e *Engine) startDeepgramStream(from, pos int64, listenGen uint64) *deepgramStream {
	gen := e.partGen.Load()
	preRoll := e.ring.Slice(from, pos)
	return newDeepgramStream(e.streamCtx, e.dgCfg, preRoll, pos, func(raw string) {
		e.emitPartial(raw, gen, listenGen)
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
		if job == nil {
			continue
		}
		e.asrMu.Lock()
		if job.gen != e.partGen.Load() || job.listenGen != e.listenGen.Load() {
			e.asrMu.Unlock()
			continue
		}
		raw, err := e.decodeLocal(e.ring.Slice(job.from, job.to))
		if err == nil {
			e.partLast = partialResult{raw: raw, to: job.to, gen: job.gen}
		}
		e.asrMu.Unlock()
		if err == nil {
			e.emitPartial(raw, job.gen, job.listenGen)
		}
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
	e.workers.Wait()
	e.AudioTap(nil)
	e.asrMu.Lock()
	defer e.asrMu.Unlock()
	if e.proc != nil {
		e.proc.cancelAmbStream()
	}
	if e.ambVAD != nil {
		sherpa.DeleteVoiceActivityDetector(e.ambVAD)
		e.ambVAD = nil
	}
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

// SetAlwaysOn enables or disables always-on listening.
func (e *Engine) SetAlwaysOn(enabled bool) {
	e.tapMu.Lock()
	defer e.tapMu.Unlock()
	if enabled == e.AlwaysOn() {
		return
	}
	e.listenGen.Add(1)
	// Publish the new state and its sample boundary together. Old chunks
	// can still be queued while a recognizer finishes the previous phrase.
	if !enabled {
		e.enabledAt.Store(-1)
		e.newUtterance()
		return
	}
	var pos int64
	if e.ring != nil {
		pos = e.ring.Pos()
	}
	e.enabledAt.Store(pos)
}

// AlwaysOn reports whether always-on listening is enabled.
func (e *Engine) AlwaysOn() bool { return e.enabledAt.Load() >= 0 }

// ListenGen returns the monotonic listening-session generation, which advances
// on every SetAlwaysOn transition so consumers can drop buffered stale events.
func (e *Engine) ListenGen() uint64 { return e.listenGen.Load() }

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
	e.asrMu.Lock()
	defer e.asrMu.Unlock()
	return e.decodeLocal(samples)
}

// decodeLocal runs under asrMu.
func (e *Engine) decodeLocal(samples []float32) (string, error) {
	// Parakeet is happier with a little silence padding at the end.
	padded := make([]float32, len(samples)+sampleRate/4)
	copy(padded, samples)
	if e.asr == nil {
		return "", errors.New("engine closed")
	}
	st := sherpa.NewOfflineStream(e.asr)
	defer sherpa.DeleteOfflineStream(st)
	st.AcceptWaveform(sampleRate, padded)
	e.asr.Decode(st)
	return strings.TrimSpace(st.GetResult().Text), nil
}

// Start launches the long-lived pw-record process and the audio processor. It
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
		backlog = 10 // only levels are queued, PCM goes directly to the tap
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
	e.tapMu.Lock()
	defer e.tapMu.Unlock()
	e.tap = fn
}

func (e *Engine) record(chunk []float32) int64 {
	e.tapMu.Lock()
	defer e.tapMu.Unlock()
	if e.tap != nil {
		e.tap(float32ToPCM16(chunk))
	}
	if e.ring == nil {
		return 0 // direct audio has no local transcription buffer
	}
	e.ring.Write(chunk)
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
		// Keep recording even when the processor is busy transcribing.
		end := e.record(chunk)
		select {
		case out <- audioChunk{chunk, end}:
		default: // processor far behind: drop a chunk, never block the mic
		}
	}
}
