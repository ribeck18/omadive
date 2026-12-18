package voice

import (
	"context"
	"sync/atomic"
	"time"

	sherpa "github.com/k2-fsa/sherpa-onnx-go-linux"
)

// processor is the audio consumer: levels, keyword spotting, VAD and the
// wake-capture state machine. handle is called from a single goroutine.
type processor struct {
	e         *Engine
	stream    *sherpa.OnlineStream
	reset     atomic.Bool
	capturing bool

	lastWake   int64 // ring position of last detection/finish (debounce)
	detPos     int64
	speechSeen bool
}

func newProcessor(e *Engine) *processor {
	return &processor{e: e, stream: sherpa.NewKeywordStream(e.kws), lastWake: -1 << 40}
}

func (p *processor) close() {
	if p.stream != nil {
		sherpa.DeleteOnlineStream(p.stream)
		p.stream = nil
	}
}

func (p *processor) requestReset() { p.reset.Store(true) }

type audioChunk struct {
	s   []float32
	end int64 // ring position at the end of s
}

func (p *processor) run(ctx context.Context, in <-chan audioChunk) {
	for {
		select {
		case <-ctx.Done():
			return
		case c := <-in:
			p.handle(c.s, c.end)
		}
	}
}

func ms(n int64) time.Duration        { return time.Duration(n) * time.Second / sampleRate }
func samplesOf(d time.Duration) int64 { return int64(d * sampleRate / time.Second) }

func (p *processor) freshStream() {
	if p.stream != nil {
		sherpa.DeleteOnlineStream(p.stream)
	}
	p.stream = sherpa.NewKeywordStream(p.e.kws)
}

func (p *processor) handle(chunk []float32, pos int64) {
	e := p.e
	if p.reset.Swap(false) {
		p.freshStream()
		p.capturing = false
		e.capturing.Store(false)
		e.vad.Reset()
	}
	ptt := e.pttActive.Load()
	if ptt || p.capturing {
		e.emit(Event{Type: Level, Value: levelFromRMS(rmsOf(chunk))})
	}
	if ptt {
		return
	}
	if p.capturing {
		p.captureStep(chunk, pos)
		return
	}
	if !e.wakeEnabled.Load() {
		return
	}
	p.stream.AcceptWaveform(sampleRate, chunk)
	for e.kws.IsReady(p.stream) {
		e.kws.Decode(p.stream)
		r := e.kws.GetResult(p.stream)
		if r.Keyword == "" {
			continue
		}
		e.kws.Reset(p.stream)
		if pos-p.lastWake < samplesOf(wakeDebounce) {
			continue
		}
		p.lastWake = pos
		p.detPos = pos
		p.speechSeen = false
		p.capturing = true
		e.capturing.Store(true)
		e.vad.Reset()
		e.emit(Event{Type: WakeDetected})
		return
	}
}

func (p *processor) finish(pos int64) {
	p.capturing = false
	p.e.capturing.Store(false)
	p.lastWake = pos
	p.freshStream()
	p.e.vad.Reset()
}

func (p *processor) captureStep(chunk []float32, pos int64) {
	e := p.e
	e.vad.AcceptWaveform(chunk)
	elapsed := pos - p.detPos
	if !p.speechSeen && e.vad.IsSpeech() {
		p.speechSeen = true
		e.emit(Event{Type: UtteranceStart})
	}
	segDone := false
	for !e.vad.IsEmpty() {
		p.speechSeen = true
		segDone = true
		e.vad.Pop()
	}
	switch {
	case segDone || elapsed >= samplesOf(wakeMaxCapture):
		p.finish(pos)
		samples := e.ring.Slice(p.detPos-samplesOf(wakePreRoll), pos)
		text, err := e.Transcribe(samples)
		if err != nil {
			e.emit(Event{Type: Error, Err: err})
			return
		}
		out, ok := StripWakeStrict(text, e.cfg.WakeWord)
		if !ok {
			out = "" // keyword spotter fired but ASR did not hear the wake word: ignore
		}
		e.emit(Event{Type: Utterance, Text: out})
	case !p.speechSeen && elapsed >= samplesOf(wakeNoSpeech):
		p.finish(pos)
		e.emit(Event{Type: Utterance, Text: ""})
	}
}
