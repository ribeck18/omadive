package stream

import (
	"bytes"
	"encoding/json"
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
		v.Create == nil || *v.Create || !v.Interrupt {
		t.Fatalf("VAD must await the executor handoff, got %s", raw)
	}
}

func TestOpenAILiveDuringPTT(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{ManualPTT: true, LiveTranscription: true})
	ctx := p.ctx
	p.must(p.StartTurn(ctx))
	p.read("input_audio_buffer.clear")
	p.must(p.SendAudio(ctx, bytes.Repeat([]byte{0, 1}, 1600)))
	main := p.read("input_audio_buffer.append").Audio
	side := p.transcription(liveAck)
	if pcm := side.read("input_audio_buffer.append").Audio; !bytes.Equal(main, pcm) {
		t.Fatal("transcription did not receive the original resampled packet")
	}
	side.send(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"asr","delta":"Open"}`)
	if e := p.event(EventLiveTranscript); e.ID != "" || e.Turn != 1 || e.Text != "Open" || e.Final {
		t.Fatalf("unexpected PTT partial %+v", e)
	}
	side.send(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"asr","delta":" Gmail"}`)
	if e := p.event(EventLiveTranscript); e.ID != "" || e.Text != "Open Gmail" {
		t.Fatalf("non-cumulative partial %+v", e)
	}
	p.must(p.EndTurn(ctx))
	p.read("input_audio_buffer.commit")
	checkLiveVAD(t, p.read("session.update").Session.Audio.Input.VAD)
	p.send(`{"type":"input_audio_buffer.committed","item_id":"ptt"}`)
	if e := p.event(EventSpeechEnd); e.ID != "ptt" || e.Turn != 1 {
		t.Fatalf("unexpected speech boundary %+v", e)
	}
	final := p.Session.(SpeechFinalizer)
	p.must(final.FinalizeSpeech(ctx, "stale", "wrong record"))
	p.must(final.FinalizeSpeech(ctx, "ptt", "Opened Gmail; started draft"))
	item := p.read("conversation.item.create").Item
	if item.Type != "message" || len(item.Content) != 1 || !strings.Contains(item.Content[0].Text, "started draft") {
		t.Fatalf("missing completed actions %+v", item)
	}
	p.read("response.create")
	p.must(final.FinalizeSpeech(ctx, "ptt", "replay"))
	p.must(p.UpdateContext(ctx, "next"))
	p.read("session.update") // duplicate finalization must be a no-op
}

func TestOpenAILiveVADPreRollAndExplicitHandoff(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	checkLiveVAD(t, p.setup.Session.Audio.Input.VAD)
	p.must(p.SendAudio(p.ctx, make([]byte, 640))) // 20 ms before VAD's prefix
	p.read("input_audio_buffer.append")
	p.must(p.SendAudio(p.ctx, bytes.Repeat([]byte{7, 7}, 320)))
	first := p.read("input_audio_buffer.append").Audio
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"a","audio_start_ms":20}`)
	p.event(EventSpeechStart)
	side := p.transcription(liveAck)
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
	p.read("session.update") // no implicit response
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "a", ""))
	p.read("response.create")

	// The next utterance started at 40 ms, before the previous commit
	// reached us at 60 ms. Reuse just the overlapping packet.
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"b","audio_start_ms":40}`)
	p.event(EventSpeechStart)
	next := p.transcription(liveAck)
	if got := next.read("input_audio_buffer.append").Audio; !bytes.Equal(got, main) {
		t.Fatal("back-to-back VAD lost the next instruction or replayed the previous one")
	}
}

func TestOpenAILiveWaitsForSpeechStart(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true})
	s := p.Session.(*openAISession)
	func() {
		// A tool result can still be writing while the ASR socket starts.
		s.mu.Lock()
		defer s.mu.Unlock()
		p.send(`{"type":"input_audio_buffer.speech_started","item_id":"a"}`)
		p.transcription("")
		s.audioMu.Lock()
		defer s.audioMu.Unlock()
		s.publishLive(Event{Kind: EventLiveTranscript, ID: "a", Text: "stop"})
	}()
	p.event(EventSpeechStart)
	if e := p.event(EventLiveTranscript); e.Text != "stop" || e.Turn != 0 {
		t.Fatalf("lost early VAD partial %+v", e)
	}
}

func TestOpenAILiveAudioBackpressureReportsLoss(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true, ManualPTT: true})
	p.must(p.StartTurn(p.ctx))
	p.read("input_audio_buffer.clear")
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
		if e := <-p.Events(); e.Kind == EventLiveUnavailable && e.Turn == 1 && e.Err != nil {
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
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "late", ""))
	p.read("response.create")
}

func TestOpenAILiveFailureStillUsesFullAudio(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{ManualPTT: true, LiveTranscription: true})
	p.must(p.StartTurn(p.ctx))
	p.read("input_audio_buffer.clear")
	p.transcription(`{"type":"error","error":{"code":"model_not_found","message":"denied test-key"}}`)
	e := p.event(EventLiveUnavailable)
	if e.Err == nil || strings.Contains(e.Err.Error(), "test-key") || !strings.Contains(e.Err.Error(), "model_not_found") {
		t.Fatalf("expected redacted live error, got %+v", e)
	}
	p.must(p.SendAudio(p.ctx, make([]byte, 3200)))
	p.read("input_audio_buffer.append")
	p.must(p.EndTurn(p.ctx))
	p.read("input_audio_buffer.commit")
	p.read("session.update")
	p.send(`{"type":"input_audio_buffer.committed","item_id":"full"}`)
	p.event(EventSpeechEnd)
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "full", ""))
	p.read("response.create")
	p.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"full","transcript":"Open Gmail"}`)
	if e := p.event(EventTranscript); !e.Final || e.Text != "Open Gmail" {
		t.Fatalf("lost final transcript %+v", e)
	}
}

func TestOpenAILiveSupersededSpeech(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{ManualPTT: true, LiveTranscription: true})
	for i := range 2 {
		p.must(p.StartTurn(p.ctx))
		if i > 0 {
			p.read("session.update")
		}
		p.read("input_audio_buffer.clear")
		p.transcription("") // even a stalled ASR handshake cannot stall release
		p.must(p.SendAudio(p.ctx, make([]byte, 3200)))
		p.read("input_audio_buffer.append")
		p.must(p.EndTurn(p.ctx))
		p.read("input_audio_buffer.commit")
		p.read("session.update")
	}
	// A stale VAD prefix from before the manual press can also arrive
	// after its release. It must not clear the pending manual handoff.
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"old-vad","audio_start_ms":0}`)
	p.send(`{"type":"input_audio_buffer.committed","item_id":"old-vad"}`)
	p.send(`{"type":"input_audio_buffer.committed","item_id":"old"}`)
	p.send(`{"type":"input_audio_buffer.committed","item_id":"old"}`)
	p.send(`{"type":"input_audio_buffer.committed","item_id":"new"}`)
	if e := p.event(EventSpeechEnd); e.ID != "new" || e.Turn != 2 {
		t.Fatalf("superseded turn authorized work %+v", e)
	}
	p.send(`{"type":"input_audio_buffer.speech_started","item_id":"interruption"}`)
	p.event(EventSpeechStart)
	p.transcription("")
	p.must(p.Session.(SpeechFinalizer).FinalizeSpeech(p.ctx, "new", "stale record"))
	p.must(p.UpdateContext(p.ctx, "interrupt"))
	p.read("session.update")
}

func TestOpenAILiveEmptyPTTThenVoice(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true, ManualPTT: true})
	p.must(p.StartTurn(p.ctx))
	p.read("input_audio_buffer.clear")
	p.transcription(liveAck)
	p.must(p.EndTurn(p.ctx))
	if e := p.event(EventSpeechEnd); e.ID != "" || e.Turn != 1 {
		t.Fatal(e)
	}
	p.read("session.update")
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

func TestOpenAILiveCloseDuringSetup(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{ManualPTT: true, LiveTranscription: true})
	p.must(p.StartTurn(p.ctx))
	p.read("input_audio_buffer.clear")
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
