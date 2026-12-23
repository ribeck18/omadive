package stream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

const liveAck = `{"type":"session.updated"}`

// Keep the side handshake under test control. The primary connection must
// make progress even before the transcription model has accepted the setup.
func (p *openAIPeer) transcription(ack string) *openAIPeer {
	p.t.Helper()
	select {
	case side := <-p.live:
		p.t.Cleanup(func() { side.conn.CloseNow() })
		setup := side.read("session.update").Session
		input := setup.Audio.Input
		if setup.Type != "transcription" || len(setup.Tools) != 0 ||
			input.Format.Type != "audio/pcm" || input.Format.Rate != 24000 ||
			string(input.VAD) != "null" || input.Transcription.Model != "gpt-live-transcribe" ||
			input.Transcription.Delay != "minimal" {
			p.t.Fatalf("unexpected live transcription configuration %+v", setup)
		}
		if ack != "" {
			side.send(ack)
		}
		return side
	case <-p.ctx.Done():
		p.t.Fatal("missing transcription connection")
		return nil
	}
}

func checkLiveVAD(t *testing.T, raw []byte) {
	t.Helper()
	var v struct {
		Type      string
		Create    *bool `json:"create_response"`
		Interrupt bool  `json:"interrupt_response"`
	}
	if err := json.Unmarshal(raw, &v); err != nil || v.Type != "server_vad" ||
		v.Create != nil || v.Interrupt {
		t.Fatalf("VAD must await the executor handoff, got %s", raw)
	}
}

func (p *openAIPeer) speechStart(id string) {
	p.t.Helper()
	p.send(fmt.Sprintf(`{"type":"input_audio_buffer.speech_started","item_id":%q}`, id))
	if e := p.event(EventSpeechStart); e.ID != id {
		p.t.Fatalf("expected speech start %q, got %+v", id, e)
	}
}

func TestOpenAILiveCumulativeTranscription(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	ctx := p.ctx
	p.speechStart("first")
	p.must(p.SendAudio(ctx, bytes.Repeat([]byte{0, 1}, 1600)))
	main := p.read("input_audio_buffer.append").Audio
	side := p.transcription(liveAck)
	if pcm := side.read("input_audio_buffer.append").Audio; !bytes.Equal(main, pcm) {
		t.Fatal("transcription did not receive the original resampled packet")
	}
	side.send(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"asr","delta":"Open"}`)
	if e := p.event(EventLiveTranscript); e.ID != "first" || e.Text != "Open" || e.Final {
		t.Fatalf("unexpected live partial %+v", e)
	}
	side.send(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"asr","delta":" Gmail"}`)
	if e := p.event(EventLiveTranscript); e.ID != "first" || e.Text != "Open Gmail" {
		t.Fatalf("non-cumulative partial %+v", e)
	}
	p.send(`{"type":"input_audio_buffer.committed","item_id":"first"}`)
	if e := p.event(EventSpeechEnd); e.ID != "first" {
		t.Fatalf("unexpected speech boundary %+v", e)
	}
	final := p.Session.(SpeechFinalizer)
	p.must(final.FinalizeSpeech(ctx, "stale", "wrong record", ""))
	p.must(final.FinalizeSpeech(ctx, "first", "Opened Gmail; started draft", ""))
	p.final("first", "Open Gmail")
	r := p.next()
	if !strings.Contains(r.body, "started draft") {
		t.Fatal("missing progress")
	}
	r.respond <- emptyResponse
	p.event(EventTurnEnd)
	p.must(final.FinalizeSpeech(ctx, "first", "replay", ""))
	select {
	case <-p.requests:
		t.Fatal("repeated finalization")
	default:
	}
}

func (p *openAIPeer) final(id, text string) {
	p.t.Helper()
	p.send(fmt.Sprintf(`{"type":"conversation.item.input_audio_transcription.completed","item_id":%q,"transcript":%q}`, id, text))
	if e := p.event(EventTranscript); !e.Final || e.Text != text {
		p.t.Fatal(e)
	}
}

func TestOpenAILiveVADPreRollAndExplicitHandoff(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	checkLiveVAD(t, p.setup.Session.Audio.Input.VAD)
	p.must(p.SendAudio(p.ctx, make([]byte, 640))) // 20 ms before VAD's prefix
	p.read("input_audio_buffer.append")
	// The side socket must already be connecting during silence. The
	// first packet it receives must still begin at the VAD boundary.
	side := p.transcription(liveAck)
	p.must(p.SendAudio(p.ctx, bytes.Repeat([]byte{7, 7}, 320)))
	first := p.read("input_audio_buffer.append").Audio
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"a","audio_start_ms":20}`)
	p.event(EventSpeechStart)
	if got := side.read("input_audio_buffer.append").Audio; !bytes.Equal(got, first) {
		t.Fatal("VAD pre-roll omitted the beginning of speech")
	}
	p.must(p.SendAudio(p.ctx, make([]byte, 640)))
	main := p.read("input_audio_buffer.append").Audio
	if got := side.read("input_audio_buffer.append").Audio; !bytes.Equal(got, main) {
		t.Fatal("VAD audio duplicated or dropped")
	}
	side.send(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"other","delta":"Open Gmail"}`)
	if e := p.event(EventLiveTranscript); e.ID != "a" || e.Text != "Open Gmail" {
		t.Fatalf("unexpected VAD partial %+v", e)
	}
	p.send(`{"type":"input_audio_buffer.committed","item_id":"a"}`)
	p.event(EventSpeechEnd)
	p.must(p.UpdateContext(p.ctx, "handoff"))
	p.final("a", "Open Gmail")
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "a", "", ""))
	r := p.next()
	if !strings.Contains(r.body, "handoff") {
		t.Fatal("missing updated instructions")
	}
	r.respond <- emptyResponse
	p.event(EventTurnEnd)

	p.must(p.SendAudio(p.ctx, bytes.Repeat([]byte{8, 8}, 320)))
	second := p.read("input_audio_buffer.append").Audio
	next := p.transcription(liveAck)
	// The next utterance started at 40 ms, before the previous commit
	// reached us at 60 ms. Include that packet and the new one.
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"b","audio_start_ms":40}`)
	p.event(EventSpeechStart)
	if got := next.read("input_audio_buffer.append").Audio; !bytes.Equal(got, append(main, second...)) {
		t.Fatal("back-to-back VAD lost the next instruction or replayed the previous one")
	}
	next.send(`{"type":"conversation.item.input_audio_transcription.delta","delta":"go back"}`)
	if e := p.event(EventLiveTranscript); e.ID != "b" || e.Text != "go back" {
		t.Fatalf("transcript carried across VAD boundary %+v", e)
	}
}

func TestOpenAILiveWaitsForSpeechStart(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"a"}`)
	side := p.transcription(liveAck)
	side.send(`{"type":"conversation.item.input_audio_transcription.delta","delta":"open"}`)
	p.event(EventSpeechStart)
	if e := p.event(EventLiveTranscript); e.ID != "a" || e.Text != "open" {
		t.Fatal(e)
	}
}

func TestOpenAILiveIdleTranscriberReplacedOnSpeech(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.must(p.SendAudio(p.ctx, make([]byte, 640)))
	p.read("input_audio_buffer.append")
	s := p.Session.(*openAISession)
	s.audioMu.Lock()
	idle := s.speech.standby
	s.audioMu.Unlock()
	if idle == nil {
		t.Fatal("missing idle transcriber")
	}
	p.transcription(`{"type":"error","error":{"code":"timeout","message":"idle"}}`)
	select {
	case <-idle.ctx.Done():
	case <-p.ctx.Done():
		t.Fatal("idle failure did not release the transcriber")
	}
	p.must(p.SendAudio(p.ctx, bytes.Repeat([]byte{3, 3}, 320)))
	main := p.read("input_audio_buffer.append").Audio
	s.audioMu.Lock()
	retried := s.speech.standby != nil
	s.audioMu.Unlock()
	if retried {
		t.Fatal("retry storm during silence")
	}
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"a","audio_start_ms":20}`)
	p.event(EventSpeechStart)
	next := p.transcription(liveAck)
	if got := next.read("input_audio_buffer.append").Audio; !bytes.Equal(got, main) {
		t.Fatal("replacement transcriber lost initial speech")
	}
}

func TestOpenAILiveBackpressureKeepsLatestCorrection(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"a"}`)
	p.event(EventSpeechStart)
	p.transcription(liveAck)
	s := p.Session.(*openAISession)
	s.audioMu.Lock()
	for range cap(s.events) {
		s.publishLive(Event{Kind: EventLiveTranscript, ID: "a", Text: "open"})
	}
	s.publishLive(Event{Kind: EventLiveTranscript, ID: "a", Text: "open mail"})
	s.publishLive(Event{Kind: EventLiveTranscript, ID: "a", Text: "open mail in the second tab"})
	s.audioMu.Unlock()
	for len(p.Events()) > 0 {
		p.event(EventLiveTranscript)
	}
	p.must(p.SendAudio(p.ctx, make([]byte, 640)))
	p.read("input_audio_buffer.append")
	if e := p.event(EventLiveTranscript); e.ID != "a" || e.Text != "open mail in the second tab" {
		t.Fatalf("lost last correction %+v", e)
	}
}

func TestOpenAILiveAudioBackpressureReportsLoss(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.speechStart("first")
	p.transcription("") // intentionally block ASR while audio piles up
	s := p.Session.(*openAISession)
	s.audioMu.Lock()
	for range cap(s.events) {
		s.publishLive(Event{Kind: EventLiveTranscript, Text: "open"})
	}
	for range cap(s.speech.turn.pcm) + 1 {
		s.feedSpeech([]byte{0, 0})
	}
	s.audioMu.Unlock()
	for len(p.Events()) > 0 {
		if e := <-p.Events(); e.Kind == EventLiveUnavailable && e.ID == "first" && e.Err != nil {
			return
		}
	}
	t.Fatal("partial transcript flood hid the audio loss notification")
}

func TestOpenAILateVADDoesNotInterpretTruncatedAudio(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.conn.SetReadLimit(1 << 20)
	p.must(p.SendAudio(p.ctx, make([]byte, 3*16000*2)))
	p.read("input_audio_buffer.append")
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"late","audio_start_ms":0}`)
	p.event(EventSpeechStart)
	if e := p.event(EventLiveUnavailable); e.ID != "late" || e.Err == nil {
		t.Fatalf("missing late VAD diagnostic %+v", e)
	}
	p.send(`{"type":"input_audio_buffer.committed","item_id":"late"}`)
	p.event(EventSpeechEnd)
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "late", "", ""))
	p.final("late", "Full instruction")
	p.next().respond <- emptyResponse
	p.event(EventTurnEnd)
}

func TestOpenAILiveFailureStillUsesFullAudio(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.speechStart("full")
	p.transcription(`{"type":"error","error":{"code":"model_not_found","message":"denied test-key"}}`)
	e := p.event(EventLiveUnavailable)
	if e.Err == nil || strings.Contains(e.Err.Error(), "test-key") || !strings.Contains(e.Err.Error(), "model_not_found") {
		t.Fatalf("expected redacted live error, got %+v", e)
	}
	p.must(p.SendAudio(p.ctx, make([]byte, 3200)))
	p.read("input_audio_buffer.append")
	p.send(`{"type":"input_audio_buffer.committed","item_id":"full"}`)
	p.event(EventSpeechEnd)
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "full", "", ""))
	select {
	case <-p.requests:
		t.Fatal("acted before final transcript")
	default:
	}
	p.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"full","transcript":"Open Gmail"}`)
	if e := p.event(EventTranscript); !e.Final || e.Text != "Open Gmail" {
		t.Fatalf("lost final transcript %+v", e)
	}
	p.next().respond <- emptyResponse
	p.event(EventTurnEnd)
}

func TestOpenAILiveSupersededSpeech(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	for _, id := range []string{"old", "new"} {
		p.speechStart(id)
		p.transcription("") // even a stalled ASR handshake cannot stall speech
		p.must(p.SendAudio(p.ctx, make([]byte, 3200)))
		p.read("input_audio_buffer.append")
	}
	// Ignore late and repeated boundaries from the superseded utterance.
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"old"}`)
	p.send(`{"type":"input_audio_buffer.committed","item_id":"old"}`)
	p.send(`{"type":"input_audio_buffer.committed","item_id":"old"}`)
	p.send(`{"type":"input_audio_buffer.committed","item_id":"new"}`)
	if e := p.event(EventSpeechEnd); e.ID != "new" {
		t.Fatalf("superseded turn authorized work %+v", e)
	}
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"interruption"}`)
	p.event(EventSpeechStart)
	p.transcription("")
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "new", "stale record", ""))
	p.must(p.UpdateContext(p.ctx, "interrupt"))
	select {
	case <-p.requests:
		t.Fatal("acted on prior turn")
	default:
	}
}

func TestOpenAILiveEmptyAndDuplicateSpeechBoundaries(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":""}`)
	p.send(`{"type":"input_audio_buffer.committed","item_id":""}`)
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"one"}`)
	p.event(EventSpeechStart)
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"one"}`)
	p.send(`{"type":"input_audio_buffer.committed","item_id":"one"}`)
	p.event(EventSpeechEnd)
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"one"}`)
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"two"}`)
	if e := p.event(EventSpeechStart); e.ID != "two" {
		t.Fatal(e)
	}
}

func TestOpenAILiveTypedRequestSupersedesDelayedSpeech(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.must(p.SendAudio(p.ctx, make([]byte, 3200)))
	p.read("input_audio_buffer.append")
	side := p.transcription(liveAck)
	p.must(p.SendText(p.ctx, "type this"))
	r := p.next()
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"late","audio_start_ms":0}`)
	p.send(`{"type":"input_audio_buffer.committed","item_id":"late"}`)
	r.respond <- emptyResponse
	p.event(EventTurnEnd)
	p.must(p.SendAudio(p.ctx, bytes.Repeat([]byte{7, 7}, 320)))
	main := p.read("input_audio_buffer.append").Audio
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"next","audio_start_ms":100}`)
	if e := p.event(EventSpeechStart); e.ID != "next" {
		t.Fatal(e)
	}
	if got := side.read("input_audio_buffer.append").Audio; !bytes.Equal(got, main) {
		t.Fatal("transcriber replayed audio from before the typed request")
	}
}

func TestOpenAILiveCloseDuringSetup(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	p.speechStart("first")
	p.transcription("")
	p.must(p.Close())
	select {
	case e, ok := <-p.Events():
		if ok {
			t.Fatalf("late event after close %+v", e)
		}
	case <-p.ctx.Done():
		t.Fatal("stalled handshake kept event stream alive")
	}
}
