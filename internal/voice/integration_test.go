package voice

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	sherpa "github.com/k2-fsa/sherpa-onnx-go-linux"
)

func modelsDir() string {
	if d := os.Getenv("OMADIVE_MODELS_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local/share/omadive/models")
}

// readWav reads a 16-bit PCM mono WAV into float32 samples.
func readWav(t testing.TB, path string) ([]float32, int) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 44 || string(b[:4]) != "RIFF" {
		t.Fatalf("%s: not a wav", path)
	}
	rate := int(binary.LittleEndian.Uint32(b[24:]))
	i := 12
	for i+8 <= len(b) {
		id := string(b[i : i+4])
		sz := int(binary.LittleEndian.Uint32(b[i+4:]))
		if id == "data" {
			d := b[i+8:]
			if sz < len(d) {
				d = d[:sz]
			}
			out := make([]float32, len(d)/2)
			for k := range out {
				out[k] = float32(int16(binary.LittleEndian.Uint16(d[k*2:]))) / 32768
			}
			return out, rate
		}
		i += 8 + sz
	}
	t.Fatalf("%s: no data chunk", path)
	return nil, 0
}

var (
	engOnce sync.Once
	eng     *Engine
	engErr  error
)

func testEngine(t *testing.T) *Engine {
	t.Helper()
	if !ModelsPresent(modelsDir()) {
		t.Skip("voice models not present; run TestEnsureModels with OMADIVE_TEST_DOWNLOAD=1")
	}
	engOnce.Do(func() {
		eng, engErr = New(Config{ModelsDir: modelsDir(), WakeWord: "omadive", WakeEnabled: true})
	})
	if engErr != nil {
		t.Fatal(engErr)
	}
	t.Logf("models loaded in %v", eng.LoadTime)
	return eng
}

func TestEnsureModels(t *testing.T) {
	dir := modelsDir()
	if !ModelsPresent(dir) {
		if os.Getenv("OMADIVE_TEST_DOWNLOAD") != "1" {
			t.Skip("models absent; set OMADIVE_TEST_DOWNLOAD=1 to download (~500 MB)")
		}
		last := map[string]int{}
		err := EnsureModels(context.Background(), dir, func(name string, done, total int64) {
			if total > 0 {
				pct := int(done * 100 / total)
				if pct/10 != last[name]/10 {
					t.Logf("%s: %d%%", name, pct)
				}
				last[name] = pct
			}
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if !ModelsPresent(dir) {
		t.Fatal("ModelsPresent false after EnsureModels")
	}
	// Idempotent and quick when everything is there.
	t0 := time.Now()
	called := false
	if err := EnsureModels(context.Background(), dir, func(string, int64, int64) { called = true }); err != nil || called {
		t.Fatalf("second EnsureModels: err=%v progress=%v", err, called)
	}
	t.Logf("idempotent EnsureModels: %v", time.Since(t0))
}

func TestTranscribeParakeetWavs(t *testing.T) {
	e := testEngine(t)
	wavs, _ := filepath.Glob(filepath.Join(e.paths.ASRDir, "test_wavs", "*.wav"))
	if len(wavs) == 0 {
		t.Skip("no test wavs in archive")
	}
	for _, w := range wavs {
		s, rate := readWav(t, w)
		if rate != sampleRate {
			t.Logf("skip %s: rate %d", w, rate)
			continue
		}
		t0 := time.Now()
		text, err := e.Transcribe(s)
		el := time.Since(t0)
		if err != nil || len(strings.Fields(text)) < 2 {
			t.Fatalf("%s: %q %v", w, text, err)
		}
		dur := time.Duration(len(s)) * time.Second / sampleRate
		t.Logf("%s: %.1fs audio, %d ms, RTF %.3f: %q", filepath.Base(w), dur.Seconds(), el.Milliseconds(), el.Seconds()/dur.Seconds(), text)
	}
}

func TestKWSArchiveKeywords(t *testing.T) {
	e := testEngine(t)
	dir := e.paths.KWSDir
	kw, err := os.ReadFile(filepath.Join(dir, "test_wavs", "test_keywords.txt"))
	if err != nil {
		t.Skip("no test keywords")
	}
	sp := newKWSWithKeywords(dir, string(kw), 1.0, 0.25)
	if sp == nil {
		t.Fatal("spotter")
	}
	defer sherpa.DeleteKeywordSpotter(sp)
	found := map[string]bool{}
	for _, f := range []string{"0.wav", "1.wav"} {
		s, rate := readWav(t, filepath.Join(dir, "test_wavs", f))
		if rate != sampleRate {
			t.Fatal(rate)
		}
		st := sherpa.NewKeywordStream(sp)
		s = append(s, make([]float32, sampleRate)...)
		for i := 0; i < len(s); i += chunkSamples {
			j := min(i+chunkSamples, len(s))
			st.AcceptWaveform(sampleRate, s[i:j])
			for sp.IsReady(st) {
				sp.Decode(st)
				if r := sp.GetResult(st); r.Keyword != "" {
					found[r.Keyword] = true
					sp.Reset(st)
				}
			}
		}
		sherpa.DeleteOnlineStream(st)
	}
	t.Logf("keywords detected: %v", found)
	if !found["LIGHT UP"] && !found["LOVELY CHILD"] {
		t.Fatalf("expected LIGHT UP / LOVELY CHILD, got %v", found)
	}
}

// ---- TTS-driven offline tests ------------------------------------------

func ttsSamples(t *testing.T, text string) []float32 {
	t.Helper()
	dir := os.Getenv("OMADIVE_TEST_TTS")
	if dir == "" {
		t.Skip("set OMADIVE_TEST_TTS to an extracted vits-piper-en_US-amy-low(-int8) dir to run TTS tests")
	}
	cfg := sherpa.OfflineTtsConfig{}
	cfg.Model.Vits = sherpa.OfflineTtsVitsModelConfig{
		Model:       filepath.Join(dir, "en_US-amy-low.onnx"),
		Tokens:      filepath.Join(dir, "tokens.txt"),
		DataDir:     filepath.Join(dir, "espeak-ng-data"),
		NoiseScale:  0.667,
		NoiseScaleW: 0.8,
		LengthScale: 1,
	}
	cfg.Model.NumThreads = 2
	cfg.Model.Provider = "cpu"
	tts := sherpa.NewOfflineTts(&cfg)
	if tts == nil {
		t.Fatal("tts load failed")
	}
	defer sherpa.DeleteOfflineTts(tts)
	a := tts.Generate(text, 0, 1.0)
	if a == nil || len(a.Samples) == 0 {
		t.Fatal("tts empty")
	}
	return resample(a.Samples, a.SampleRate, sampleRate)
}

func resample(s []float32, from, to int) []float32 {
	if from == to {
		return s
	}
	n := len(s) * to / from
	out := make([]float32, n)
	for i := range out {
		p := float64(i) * float64(from) / float64(to)
		j := int(p)
		f := float32(p - float64(j))
		a := s[min(j, len(s)-1)]
		b := s[min(j+1, len(s)-1)]
		out[i] = a + (b-a)*f
	}
	return out
}

// silence returns a quiet noise floor (~-54 dBFS), like a real room; exact
// digital zeros are unrealistically easy for the VAD and unrealistically hard
// for streaming feature extractors.
func silence(sec float64) []float32 {
	out := make([]float32, int(sec*sampleRate))
	var x uint32 = 12345
	for i := range out {
		x = x*1664525 + 1013904223
		out[i] = (float32(x>>8)/float32(1<<24) - 0.5) * 0.004
	}
	return out
}

func cat(parts ...[]float32) []float32 {
	var o []float32
	for _, p := range parts {
		o = append(o, p...)
	}
	return o
}

// feedAll pushes samples through the exact mic code path in 50 ms chunks and
// returns every non-Level event plus how long the slowest chunk took.
func feedAll(e *Engine, s []float32) (evs []Event, slowest time.Duration, utteranceAt time.Duration) {
	for i := 0; i < len(s); i += chunkSamples {
		j := min(i+chunkSamples, len(s))
		t0 := time.Now()
		e.feed(s[i:j])
		if d := time.Since(t0); d > slowest {
			slowest = d
		}
		for drained := false; !drained; {
			select {
			case ev := <-e.events:
				if ev.Type != Level {
					evs = append(evs, ev)
					if ev.Type == Utterance {
						utteranceAt = time.Since(t0)
					}
				}
			default:
				drained = true
			}
		}
	}
	return
}

func TestWakeFlowTTS(t *testing.T) {
	e := testEngine(t)
	cases := []struct {
		say      string
		wantWake bool
		want     string
	}{
		{"Omadive, open YouTube.", true, "open youtube"},
		{"Hey Omadive, what is the weather today?", true, "what is the weather today"},
		{"Open YouTube and search for cat videos.", false, ""},
	}
	for _, c := range cases {
		t.Run(c.say, func(t *testing.T) {
			sp := ttsSamples(t, c.say)
			e.proc.requestReset()
			stream := cat(silence(2), sp, silence(2.5))
			evs, slowest, _ := feedAll(e, stream)
			var types []string
			var got *Event
			for i := range evs {
				types = append(types, evs[i].Type.String())
				if evs[i].Type == Utterance {
					got = &evs[i]
				}
			}
			t.Logf("events: %v (slowest chunk %v, speech %.1fs)", types, slowest, float64(len(sp))/sampleRate)
			if !sawWake(evs) && c.wantWake {
				t.Fatalf("no WakeDetected")
			}
			if !c.wantWake {
				if sawWake(evs) {
					t.Fatalf("false wake on %q", c.say)
				}
				return
			}
			if got == nil {
				t.Fatalf("no Utterance")
			}
			t.Logf("utterance text: %q; end-of-speech->text compute ~%v + 700ms VAD silence", got.Text, slowest)
			norm := strings.ToLower(strings.Trim(got.Text, " .?!,"))
			if norm != c.want {
				t.Fatalf("got %q want %q", got.Text, c.want)
			}
		})
	}
}

func sawWake(evs []Event) bool {
	for _, e := range evs {
		if e.Type == WakeDetected {
			return true
		}
	}
	return false
}

func TestWakeOnlyThenSilence(t *testing.T) {
	e := testEngine(t)
	sp := ttsSamples(t, "Omadive.")
	e.proc.requestReset()
	evs, _, _ := feedAll(e, cat(silence(3), sp, silence(5)))
	var types []string
	for _, ev := range evs {
		types = append(types, ev.Type.String()+":"+ev.Text)
	}
	t.Logf("events: %v", types)
	for _, ev := range evs {
		if ev.Type == Utterance && ev.Text != "" {
			t.Fatalf("unexpected text %q", ev.Text)
		}
	}
	// A lone keyword is the weakest case for the spotter; log whether it fired.
	t.Logf("lone keyword detected: %v", sawWake(evs))
}

func TestPTTTTS(t *testing.T) {
	e := testEngine(t)
	sp := ttsSamples(t, "Open YouTube and search for cat videos.")
	e.proc.requestReset()
	feedAll(e, silence(1))
	e.BeginPTT()
	feedAll(e, cat(silence(0.3), sp, silence(0.2)))
	t0 := time.Now()
	text, err := e.EndPTT()
	el := time.Since(t0)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("PTT %.1fs speech -> %q in %d ms", float64(len(sp))/sampleRate, text, el.Milliseconds())
	if !strings.Contains(strings.ToLower(text), "youtube") {
		t.Fatalf("got %q", text)
	}
	// Very short / empty audio -> "".
	e.BeginPTT()
	if s, _ := e.EndPTT(); s != "" {
		t.Fatalf("empty PTT gave %q", s)
	}
	e.BeginPTT()
	e.CancelPTT()
	if s, _ := e.EndPTT(); s != "" {
		t.Fatalf("cancelled PTT gave %q", s)
	}
}

func cpuTime() time.Duration {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// TestIdleWakeLoopCPU measures CPU cost of the wake loop (KWS only; no VAD)
// on 30 s of non-keyword speech with pauses, as a fraction of one core and
// of the 12 hardware threads.
func TestIdleWakeLoopCPU(t *testing.T) {
	e := testEngine(t)
	sp := ttsSamples(t, "Open YouTube and search for cat videos. Then play some music and turn up the volume.")
	e.proc.requestReset()
	var s []float32
	for len(s) < 30*sampleRate {
		s = append(s, cat(sp, silence(2))...)
	}
	c0 := cpuTime()
	t0 := time.Now()
	evs, _, _ := feedAll(e, s)
	wall := time.Since(t0)
	cpu := cpuTime() - c0
	audio := float64(len(s)) / sampleRate
	t.Logf("%.0fs audio processed in %v wall, %v cpu => %.2f%% of one core when running live (events=%d)",
		audio, wall.Round(time.Millisecond), cpu.Round(time.Millisecond), cpu.Seconds()/audio*100, len(evs))
}

func TestLiveCapture(t *testing.T) {
	if os.Getenv("OMADIVE_TEST_MIC") != "1" {
		t.Skip("set OMADIVE_TEST_MIC=1 to record from the real microphone")
	}
	e, err := New(Config{ModelsDir: modelsDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := e.Start(ctx); err != nil {
		t.Skipf("cannot start: %v", err)
	}
	e.SetWake(false)
	e.BeginPTT()
	time.Sleep(2 * time.Second)
	levels, maxLevel := 0, 0.0
	for drained := false; !drained; {
		select {
		case ev := <-e.events:
			if ev.Type == Level {
				levels++
				maxLevel = max(maxLevel, ev.Value)
			} else if ev.Type == Error {
				t.Logf("error event: %v", ev.Err)
			}
		default:
			drained = true
		}
	}
	samples := e.ring.Slice(e.pttMark.Load(), e.ring.Pos())
	rms := rmsOf(samples)
	t0 := time.Now()
	text, err := e.EndPTT()
	t.Logf("live capture: %d samples (%.2fs), rms=%.5f, level events=%d (max %.2f), transcribe %d ms -> %q err=%v",
		len(samples), float64(len(samples))/sampleRate, rms, levels, maxLevel, time.Since(t0).Milliseconds(), text, err)
	if len(samples) < sampleRate {
		t.Fatalf("too few samples captured: %d", len(samples))
	}
	if rms == 0 {
		t.Fatal("captured audio is digital silence")
	}
	if levels < 20 {
		t.Fatalf("expected ~40 level events in 2 s, got %d", levels)
	}
	_ = fmt.Sprint
}

// TestAlwaysOnTTS: with always-on enabled, every phrase is transcribed and
// reported as Heard; a phrase that starts with the wake word is marked
// addressed (Value 1) with the wake word stripped.
func TestAlwaysOnTTS(t *testing.T) {
	e := testEngine(t)
	cmd := ttsSamples(t, "Open YouTube and play some music.")
	chat := ttsSamples(t, "I told him we would be there by six.")
	e.SetWake(false)
	e.SetAlwaysOn(true)
	defer func() { e.SetAlwaysOn(false); e.SetWake(true) }()
	feedAll(e, silence(0.5))
	evs, slowest, _ := feedAll(e, cat(silence(1), cmd, silence(1.5), chat, silence(1.5)))
	var heard []Event
	hearingOn := 0
	for _, ev := range evs {
		switch ev.Type {
		case Heard:
			heard = append(heard, ev)
		case Hearing:
			if ev.Value == 1 {
				hearingOn++
			}
		case Utterance, WakeDetected:
			t.Fatalf("unexpected %v with wake disabled", ev.Type)
		}
	}
	t.Logf("heard=%+v hearing=%d slowest chunk=%v", heard, hearingOn, slowest)
	if len(heard) != 2 || hearingOn < 2 {
		t.Fatalf("want 2 phrases with Hearing starts, got %d phrases, %d starts", len(heard), hearingOn)
	}
	if !strings.Contains(strings.ToLower(heard[0].Text), "youtube") || !strings.Contains(strings.ToLower(heard[1].Text), "six") {
		t.Fatalf("transcripts: %q / %q", heard[0].Text, heard[1].Text)
	}

	addr := ttsSamples(t, "Omadive, close this window.")
	evs, _, _ = feedAll(e, cat(silence(1), addr, silence(1.5)))
	for _, ev := range evs {
		if ev.Type == Heard {
			t.Logf("addressed: %+v", ev)
			if ev.Value != 1 || strings.Contains(strings.ToLower(ev.Text), "dive") {
				t.Fatalf("wake word phrase not marked addressed/stripped: %+v", ev)
			}
			return
		}
	}
	t.Fatal("no Heard event for the addressed phrase")
}
