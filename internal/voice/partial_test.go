package voice

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// feedRealtime pushes samples through the mic code path at real-time pace
// and returns every non-Level event with when it arrived (since the start).
func feedRealtime(e *Engine, s []float32, collect time.Duration) (evs []Event, at []time.Duration) {
	t0 := time.Now()
	take := func() {
		for {
			select {
			case ev := <-e.events:
				if ev.Type != Level {
					evs = append(evs, ev)
					at = append(at, time.Since(t0))
				}
			default:
				return
			}
		}
	}
	for i := 0; i < len(s); i += chunkSamples {
		j := min(i+chunkSamples, len(s))
		e.feed(s[i:j])
		take()
		if wait := time.Duration(j)*time.Second/sampleRate - time.Since(t0); wait > 0 {
			time.Sleep(wait)
		}
	}
	end := time.Now().Add(collect)
	for time.Now().Before(end) {
		take()
		time.Sleep(10 * time.Millisecond)
	}
	return
}

func sampleSpeech(t *testing.T, e *Engine) ([]float32, time.Duration) {
	s, rate := readWav(t, filepath.Join(e.paths.ASRDir, "test_wavs", "0.wav"))
	if rate != sampleRate {
		t.Skip("sample wav is not 16 kHz")
	}
	return s, time.Duration(len(s)) * time.Second / sampleRate
}

// TestLivePartialsAlwaysOn checks that an always-on phrase produces growing
// live transcripts while it is being spoken, and a final Heard soon after.
func TestLivePartialsAlwaysOn(t *testing.T) {
	e := testEngine(t)
	speech, dur := sampleSpeech(t, e)
	e.SetWake(false)
	e.SetAlwaysOn(true)
	defer func() { e.SetAlwaysOn(false); e.SetWake(true) }()

	lead := 1.0
	evs, at := feedRealtime(e, cat(silence(lead), speech, silence(1.5)), 500*time.Millisecond)
	speechEnd := time.Duration(lead*float64(time.Second)) + dur
	var partials, during int
	var first, final time.Duration
	var finalText, lastPartial string
	for i, ev := range evs {
		switch ev.Type {
		case Partial:
			partials++
			lastPartial = ev.Text
			if first == 0 {
				first = at[i]
			}
			if at[i] < speechEnd {
				during++
			}
		case Heard:
			final, finalText = at[i], ev.Text
		}
	}
	t.Logf("%d partials (%d while speaking), first %v after speech start; final %v after speech end: %q",
		partials, during, first-time.Duration(lead*float64(time.Second)), final-speechEnd, finalText)
	if during < 5 {
		t.Fatalf("only %d partials while speaking", during)
	}
	if finalText == "" || !strings.Contains(strings.ToLower(finalText), "portrait") {
		t.Fatalf("final %q (last partial %q)", finalText, lastPartial)
	}
	if final-speechEnd > ambientSilence+250*time.Millisecond {
		t.Errorf("final took %v after speech end (silence wait is %v): partial not reused?", final-speechEnd, ambientSilence)
	}
}

// TestLivePartialsPTT checks live transcripts while push-to-talk is held.
func TestLivePartialsPTT(t *testing.T) {
	e := testEngine(t)
	speech, _ := sampleSpeech(t, e)
	e.SetWake(false)
	defer e.SetWake(true)
	e.BeginPTT()
	evs, _ := feedRealtime(e, cat(speech, silence(0.3)), 300*time.Millisecond)
	text, err := e.EndPTT()
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, ev := range evs {
		if ev.Type == Partial {
			texts = append(texts, ev.Text)
		}
	}
	if len(texts) < 5 {
		t.Fatalf("only %d partials: %q", len(texts), texts)
	}
	t.Logf("%d partials; first %q; final %q", len(texts), texts[0], text)
	if len(texts[len(texts)-1]) <= len(texts[0]) {
		t.Fatalf("partials did not grow: %q", texts)
	}
}

func TestAmbientFallbackKeepsFirstWord(t *testing.T) {
	e := testEngine(t)
	speech, _ := sampleSpeech(t, e)
	e.SetWake(false)
	e.SetAlwaysOn(true)
	defer func() { e.SetAlwaysOn(false); e.SetWake(true) }()
	feedAll(e, silence(1))
	// The mic buffered the beginning of "Well" before the detector saw it.
	delay := samplesOf(700 * time.Millisecond)
	e.ring.Write(speech[:delay])
	split := delay + samplesOf(500*time.Millisecond)
	feedAll(e, speech[delay:split])
	if !e.proc.ambSpeaking {
		t.Fatal("speech detector did not start")
	}
	// Suppress live requests so the final must transcribe the audio again.
	e.proc.lastPartial = e.ring.Pos() + int64(len(speech))
	events, _, _ := feedAll(e, cat(speech[split:], silence(1)))
	for _, ev := range events {
		if ev.Type == Heard {
			if !strings.HasPrefix(strings.ToLower(ev.Text), "well") {
				t.Fatalf("lost first word in %q", ev.Text)
			}
			return
		}
	}
	t.Fatal("no final transcript")
}
