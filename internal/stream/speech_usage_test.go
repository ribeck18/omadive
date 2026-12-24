package stream

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

// The primary socket is always listening. Only the live socket writes from
// the VAD prefix, and a successfully sent prefix counts just once there.
func TestSpeechUsageVADPreRollAndFinal(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		want        time.Duration
	}{
		{"duration", `{"type":"duration","seconds":0.125}`, 125 * time.Millisecond},
		{"reported zero", `{"type":"duration","seconds":0}`, 0},
		{"missing", `null`, 30 * time.Millisecond},
		{"unknown", `{"type":"tokens","seconds":3}`, 30 * time.Millisecond},
		{"bad metadata", `{"type":"duration","seconds":"bad"}`, 30 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type charge struct {
				model string
				d     time.Duration
			}
			charges := make(chan charge, 8)
			p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true,
				OnSpeechUsage: func(model string, d time.Duration) { charges <- charge{model, d} },
			})
			p.microphone(0)
			side := p.transcription(liveAck)
			p.microphone(1)
			p.send(`{"type":"input_audio_buffer.speech_started","item_id":"a","audio_start_ms":20}`)
			p.event(EventSpeechStart)
			side.read("input_audio_buffer.append")
			p.microphone(2)
			side.read("input_audio_buffer.append")
			p.send(`{"type":"input_audio_buffer.speech_stopped","item_id":"a","audio_end_ms":50}`)
			p.endSpeech("a")
			p.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"a","transcript":"done","usage":` + tc.usage + `}`)
			p.event(EventTranscript)
			p.must(p.Close())
			for range p.Events() {
			}
			seen := make(map[string]time.Duration)
			for i := 0; i < 2; i++ {
				select {
				case c := <-charges:
					seen[c.model] = c.d
				case <-p.ctx.Done():
					t.Fatalf("missing charge: %v", seen)
				}
			}
			if len(seen) != 2 || seen["gpt-transcribe"] != tc.want || seen["gpt-live-transcribe"] != 40*time.Millisecond {
				t.Fatalf("wrong charges: %v", seen)
			}
			if len(charges) != 0 {
				t.Fatal("charged the same audio twice")
			}
		})
	}
}

func TestSpeechUsageEvictedCommitIsCountedOnce(t *testing.T) {
	var count int
	u := speechUsage{report: func(string, time.Duration) { count++ }}
	for i := range len(u.items) + 1 {
		u.observe(fmt.Appendf(nil, `{"type":"input_audio_buffer.committed","item_id":"%d"}`, i))
	}
	if count != 1 {
		t.Fatalf("got %d charges before late final, want 1", count)
	}
	u.observe([]byte(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"0","usage":{"type":"duration","seconds":1}}`))
	u.finish()
	if count != len(u.items)+1 {
		t.Fatalf("got %d charges including late final, want %d", count, len(u.items)+1)
	}
}

// A short utterance may end before the first live caption. The side socket
// then commits explicitly and can report its own billed duration.
func TestSpeechUsageLiveDurationReplacesMeasuredAudio(t *testing.T) {
	charges := make(chan time.Duration, 4)
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true, ParseCommand: testFastParser,
		OnSpeechUsage: func(model string, d time.Duration) {
			if model == "gpt-live-transcribe" {
				charges <- d
			}
		},
	})
	p.speechStart("a")
	side := p.transcription(liveAck)
	p.microphone(1)
	side.read("input_audio_buffer.append")
	p.endSpeech("a")
	side.read("input_audio_buffer.commit")
	side.send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"live","transcript":"hello","usage":{"type":"duration","seconds":0.75}}`)
	select {
	case got := <-charges:
		if got != 750*time.Millisecond {
			t.Fatalf("live charge %v, want 750ms", got)
		}
	case <-p.ctx.Done():
		t.Fatal("missing live charge")
	}
}

func TestSpeechUsageLateAndRepeatedFinals(t *testing.T) {
	var got []time.Duration
	u := speechUsage{report: func(model string, d time.Duration) {
		if model != "gpt-transcribe" {
			t.Fatalf("model %q", model)
		}
		got = append(got, d)
	}}
	event := func(raw string) {
		u.observe([]byte(raw))
	}
	u.sent.Store(5000 * asrBytesPerMS)
	event(`{"type":"input_audio_buffer.speech_started","item_id":"a"}`)
	u.sent.Add(250 * asrBytesPerMS)
	event(`{"type":"input_audio_buffer.committed","item_id":"a"}`)
	u.sent.Add(500 * asrBytesPerMS)
	event(`{"type":"input_audio_buffer.committed","item_id":"a"}`)
	event(`{"type":"input_audio_buffer.committed","item_id":"b"}`)
	event(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"b","usage":{"type":"duration","seconds":2}}`)
	event(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"a"}`)
	event(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"b","usage":{"type":"duration","seconds":2}}`)
	event(`{"type":"input_audio_buffer.committed","item_id":"missing"}`)
	event(`{"type":"input_audio_buffer.speech_started","item_id":"uncommitted"}`)
	u.finish()
	u.finish()
	if !slices.Equal(got, []time.Duration{2 * time.Second, 250 * time.Millisecond, -1}) {
		t.Fatalf("unexpected charges %v", got)
	}
}

func TestSpeechUsageUnsentAudioFree(t *testing.T) {
	charges := make(chan time.Duration, 4)
	p := newOpenAIPeer(t, SessionConfig{LiveTranscription: true, OnSpeechUsage: func(_ string, d time.Duration) { charges <- d }})
	// Handshake failure leaves a queued pre-roll entirely unsent.
	p.microphone(1)
	side := p.transcription("")
	p.speechStart("a")
	side.send(`{"type":"error","error":{"message":"unavailable"}}`)
	p.event(EventLiveUnavailable)
	p.must(p.Close())
	for range p.Events() {
	}
	select {
	case got := <-charges:
		t.Fatalf("charged unsent audio %s", got)
	default:
	}
}
