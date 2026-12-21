package voice

import (
	"context"
	"strings"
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

	ambSpeaking bool  // always-on: Hearing(1) sent, phrase not finished
	ambLastVoc  int64 // ring position of the last chunk Silero called speech
	ambStart    int64 // ring position where the current always-on phrase began

	wakeStream *deepgramStream
	ambStream  *deepgramStream

	lastPartial int64 // ring position of the last live-transcript request
}

// partialDue reports whether another live transcript should be requested.
func (p *processor) partialDue(pos int64) bool {
	if pos-p.lastPartial < samplesOf(partialEvery) {
		return false
	}
	p.lastPartial = pos
	return true
}

func newProcessor(e *Engine) *processor {
	p := &processor{e: e, lastWake: -1 << 40}
	p.freshStream()
	return p
}

func (p *processor) cancelWakeStream() {
	if p.wakeStream != nil {
		p.wakeStream.Cancel()
		p.wakeStream = nil
	}
}

func (p *processor) cancelAmbStream() {
	if p.ambStream != nil {
		p.ambStream.Cancel()
		p.ambStream = nil
	}
}

func (p *processor) close() {
	p.cancelWakeStream()
	p.cancelAmbStream()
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
	if p.e.kws == nil {
		return
	}
	if p.stream != nil {
		sherpa.DeleteOnlineStream(p.stream)
	}
	p.stream = sherpa.NewKeywordStream(p.e.kws)
}

func (p *processor) handle(chunk []float32, pos int64) {
	e := p.e
	if p.reset.Swap(false) {
		p.freshStream()
		p.cancelWakeStream()
		p.capturing = false
		e.capturing.Store(false)
		if e.vad != nil {
			e.vad.Reset()
		}
		p.ambientReset()
	}
	ptt := e.pttActive.Load()
	if e.cfg.NoLocalASR || ptt || p.capturing {
		e.emit(Event{Type: Level, Value: levelFromRMS(rmsOf(chunk))})
	}
	if e.cfg.NoLocalASR {
		p.directStep(chunk, pos)
		return
	}
	if ptt {
		if e.useDeepgram {
			e.pttStreamMu.Lock()
			st := e.pttStream
			e.pttStreamMu.Unlock()
			if st != nil {
				st.SendFromRing(e.ring, pos)
			}
		} else if p.partialDue(pos) {
			e.requestPartial(e.pttMark.Load(), pos, partialPTT)
		}
		return
	}
	if p.capturing {
		p.captureStep(chunk, pos)
		return
	}
	if e.alwaysOn.Load() {
		p.ambientStep(chunk, pos)
	}
	if !e.wakeEnabled.Load() || p.detect(chunk) == "" || pos-p.lastWake < samplesOf(wakeDebounce) {
		return
	}
	p.lastWake = pos
	p.detPos = pos
	p.ambientReset() // the wake capture owns this phrase now
	e.newUtterance()
	p.lastPartial = pos
	p.speechSeen = false
	p.capturing = true
	e.capturing.Store(true)
	e.vad.Reset()
	if e.useDeepgram {
		p.cancelWakeStream()
		p.wakeStream = e.startDeepgramStream(pos-samplesOf(wakePreRoll), pos, partialWake)
	}
	e.emit(Event{Type: WakeDetected})
}

// Direct providers handle VAD and transcription. Locally spot only the
// wake word while idle, or stop while live, including during PTT.
func (p *processor) directStep(chunk []float32, pos int64) {
	if p.stream == nil {
		return
	}
	e := p.e
	live := e.tapped()
	if !live && (e.pttActive.Load() || !e.wakeEnabled.Load()) {
		return
	}
	keyword := p.detect(chunk)
	if keyword == "" || p.reset.Load() {
		return
	}
	if live {
		if keyword == stopKeyword {
			e.emit(Event{Type: StopDetected})
		}
		return
	}
	if strings.EqualFold(keyword, strings.TrimSpace(e.cfg.WakeWord)) && pos-p.lastWake >= samplesOf(wakeDebounce) {
		p.lastWake = pos
		e.emit(Event{Type: WakeDetected})
	}
}

func (p *processor) detect(chunk []float32) string {
	e := p.e
	p.stream.AcceptWaveform(sampleRate, chunk)
	for e.kws.IsReady(p.stream) {
		e.kws.Decode(p.stream)
		r := e.kws.GetResult(p.stream)
		if r.Keyword == "" {
			continue
		}
		e.kws.Reset(p.stream)
		return r.Keyword
	}
	return ""
}

func (p *processor) finish(pos int64) {
	p.e.newUtterance()
	p.capturing = false
	p.e.capturing.Store(false)
	p.lastWake = pos
	p.freshStream()
	p.e.vad.Reset()
}

func (p *processor) captureStep(chunk []float32, pos int64) {
	e := p.e
	if p.wakeStream != nil {
		p.wakeStream.SendFromRing(e.ring, pos)
	}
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
		var text string
		if st := p.wakeStream; st != nil {
			p.wakeStream = nil
			p.finish(pos)
			ctx, cancel := context.WithTimeout(e.streamCtx, deepgramDialTimeout+deepgramFinishTimeout)
			var err error
			text, err = st.Finish(ctx)
			cancel()
			if err != nil {
				e.emit(Event{Type: Error, Err: err})
				return
			}
		} else {
			// The newest live transcript is the final one when it already
			// covers all the speech (it usually does: they keep coming during
			// the trailing silence), which saves a whole transcription.
			// Silero ends a segment after wakeSilence of quiet: speech ended
			// about then.
			ok := false
			if segDone {
				text, ok = e.lastPartial(pos - samplesOf(wakeSilence-150*time.Millisecond))
			}
			p.finish(pos)
			if !ok {
				var err error
				text, err = e.Transcribe(e.ring.Slice(p.detPos-samplesOf(wakePreRoll), pos))
				if err != nil {
					e.emit(Event{Type: Error, Err: err})
					return
				}
			}
		}
		out, ok := StripWakeStrict(text, e.cfg.WakeWord)
		if !ok {
			out = "" // keyword spotter fired but ASR did not hear the wake word: ignore
		}
		e.emit(Event{Type: Utterance, Text: out})
	case !p.speechSeen && elapsed >= samplesOf(wakeNoSpeech):
		p.cancelWakeStream()
		p.finish(pos)
		e.emit(Event{Type: Utterance, Text: ""})
	default:
		if !e.useDeepgram && p.speechSeen && p.partialDue(pos) {
			e.requestPartial(p.detPos-samplesOf(wakePreRoll), pos, partialWake)
		}
	}
}

func (p *processor) ambientReset() {
	p.cancelAmbStream()
	if p.e.ambVAD != nil {
		p.e.ambVAD.Reset()
	}
	if p.ambSpeaking {
		p.ambSpeaking = false
		p.e.newUtterance()
		p.e.emit(Event{Type: Hearing, Value: 0})
	}
}

// ambientStep segments always-on audio into phrases with Silero and
// transcribes each one. Deciding whether a phrase is a command is the
// daemon's job.
func (p *processor) ambientStep(chunk []float32, pos int64) {
	e := p.e
	v := e.ambVAD
	v.AcceptWaveform(chunk)
	if v.IsSpeech() {
		p.ambLastVoc = pos
		if !p.ambSpeaking {
			p.ambSpeaking = true
			p.ambStart = max(0, pos-samplesOf(ambientLead))
			p.lastPartial = pos
			e.newUtterance()
			e.emit(Event{Type: Hearing, Value: 1})
			if e.useDeepgram {
				p.cancelAmbStream()
				p.ambStream = e.startDeepgramStream(p.ambStart, pos, partialAmbient)
			}
		}
	}
	if p.ambSpeaking {
		e.emit(Event{Type: Level, Value: levelFromRMS(rmsOf(chunk))})
		if p.ambStream != nil {
			p.ambStream.SendFromRing(e.ring, pos)
		}
	}
	for !v.IsEmpty() {
		v.Pop()
		p.ambSpeaking = false
		var text string
		if st := p.ambStream; st != nil {
			p.ambStream = nil
			e.newUtterance()
			ctx, cancel := context.WithTimeout(e.streamCtx, deepgramDialTimeout+deepgramFinishTimeout)
			var err error
			text, err = st.Finish(ctx)
			cancel()
			if err != nil {
				e.emit(Event{Type: Error, Err: err})
				continue
			}
		} else {
			var ok bool
			text, ok = e.lastPartial(pos - samplesOf(ambientSilence-150*time.Millisecond))
			e.newUtterance()
			if !ok {
				var err error
				// Use the same lead-in as live transcripts. Silero can miss the first word.
				if text, err = e.Transcribe(e.ring.Slice(p.ambStart, pos)); err != nil {
					e.emit(Event{Type: Error, Err: err})
					continue
				}
			}
		}
		addressed := 0.0
		if out, ok := StripWakeStrict(text, e.cfg.WakeWord); ok {
			text, addressed = out, 1
		}
		e.emit(Event{Type: Heard, Text: strings.TrimSpace(text), Value: addressed})
	}
	if p.ambSpeaking && pos-p.ambLastVoc > samplesOf(ambientQuiet) {
		p.cancelAmbStream()
		p.ambSpeaking = false // too short to be a phrase
		e.newUtterance()
		e.emit(Event{Type: Hearing, Value: 0})
		return
	}
	if !e.useDeepgram && p.ambSpeaking && p.partialDue(pos) {
		e.requestPartial(p.ambStart, pos, partialAmbient)
	}
}
