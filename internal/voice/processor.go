package voice

import (
	"context"
	"strings"
	"time"
)

// The processor meters direct audio and segments local speech on one goroutine.
type processor struct {
	e         *Engine
	enabledAt int64  // sample boundary of the current listening session
	listenGen uint64 // listening generation matching enabledAt

	ambSpeaking bool  // always-on: Hearing(1) sent, phrase not finished
	ambLastVoc  int64 // ring position of the last chunk Silero called speech
	ambStart    int64 // ring position where the current always-on phrase began

	ambStream *deepgramStream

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
	return &processor{e: e}
}

func (p *processor) cancelAmbStream() {
	if p.ambStream != nil {
		p.ambStream.Cancel()
		p.ambStream = nil
	}
}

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

func (p *processor) handle(chunk []float32, pos int64) {
	e := p.e
	if e.cfg.NoLocalASR {
		e.emit(Event{Type: Level, Value: levelFromRMS(rmsOf(chunk))})
		return
	}
	gen := e.listenGen.Load()
	at := e.enabledAt.Load()
	if at != p.enabledAt || gen != p.listenGen {
		p.ambientReset()
		p.enabledAt = at
		p.listenGen = gen
	}
	if at >= 0 && pos > at {
		p.ambientStep(chunk, pos)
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
		p.e.emit(Event{Type: Hearing, Value: 0, Gen: p.listenGen})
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
			p.ambStart = max(p.enabledAt, pos-samplesOf(ambientLead))
			// Request the first partial immediately when Silero detects speech.
			p.lastPartial = pos - samplesOf(partialEvery)
			e.newUtterance()
			e.emit(Event{Type: Hearing, Value: 1, Gen: p.listenGen})
			if e.useDeepgram {
				p.cancelAmbStream()
				p.ambStream = e.startDeepgramStream(p.ambStart, pos, p.listenGen)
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
		var err error
		if st := p.ambStream; st != nil {
			p.ambStream = nil
			e.newUtterance()
			ctx, cancel := context.WithTimeout(e.streamCtx, deepgramDialTimeout+deepgramFinishTimeout)
			text, err = st.Finish(ctx)
			cancel()
		} else if e.useDeepgram {
			e.newUtterance()
			text, err = e.Transcribe(e.ring.Slice(p.ambStart, pos))
		} else {
			text, err = e.finishLocal(p.ambStart, pos)
		}
		if p.enabledAt != e.enabledAt.Load() || p.listenGen != e.listenGen.Load() {
			continue
		}
		if err != nil {
			e.emit(Event{Type: Hearing, Value: 0, Gen: p.listenGen})
			e.emit(Event{Type: Error, Err: err})
		} else {
			e.emit(Event{Type: Heard, Text: strings.TrimSpace(text), Gen: p.listenGen})
		}
	}
	if p.ambSpeaking && pos-p.ambLastVoc > samplesOf(ambientQuiet) {
		p.cancelAmbStream()
		p.ambSpeaking = false // too short to be a phrase
		e.newUtterance()
		e.emit(Event{Type: Hearing, Value: 0, Gen: p.listenGen})
		return
	}
	if !e.useDeepgram && p.ambSpeaking && p.partialDue(pos) {
		e.requestPartial(p.ambStart, pos, p.listenGen)
	}
}
