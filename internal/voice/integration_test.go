package voice

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
		eng, engErr = New(Config{ModelsDir: modelsDir(), AlwaysOn: true})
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
					if ev.Type == Heard {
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

func TestLiveCapture(t *testing.T) {
	if os.Getenv("OMADIVE_TEST_MIC") != "1" {
		t.Skip("set OMADIVE_TEST_MIC=1 to record from the real microphone")
	}
	e, err := New(Config{NoLocalASR: true})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := e.Start(ctx); err != nil {
		t.Skipf("cannot start: %v", err)
	}
	var samples []float32
	e.AudioTap(func(pcm []byte) {
		for i := 0; i < len(pcm); i += 2 {
			samples = append(samples, float32(int16(binary.LittleEndian.Uint16(pcm[i:])))/32767)
		}
	})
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
	e.AudioTap(nil)
	rms := rmsOf(samples)
	t.Logf("live capture: %d samples (%.2fs), rms=%.5f, level events=%d (max %.2f)",
		len(samples), float64(len(samples))/sampleRate, rms, levels, maxLevel)
	if len(samples) < sampleRate {
		t.Fatalf("too few samples captured: %d", len(samples))
	}
	if rms == 0 {
		t.Fatal("captured audio is digital silence")
	}
	if levels < 20 {
		t.Fatalf("expected ~80 level events in 2 s, got %d", levels)
	}
}

// TestAlwaysOnTTS checks successive phrases in one continuous recording.
func TestAlwaysOnTTS(t *testing.T) {
	e := testEngine(t)
	cmd := ttsSamples(t, "Open YouTube and play some music.")
	chat := ttsSamples(t, "I told him we would be there by six.")
	e.SetAlwaysOn(true)
	defer e.SetAlwaysOn(false)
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

		}
	}
	t.Logf("heard=%+v hearing=%d slowest chunk=%v", heard, hearingOn, slowest)
	if len(heard) != 2 || hearingOn < 2 {
		t.Fatalf("want 2 phrases with Hearing starts, got %d phrases, %d starts", len(heard), hearingOn)
	}
	if !strings.Contains(strings.ToLower(heard[0].Text), "youtube") || !strings.Contains(strings.ToLower(heard[1].Text), "six") {
		t.Fatalf("transcripts: %q / %q", heard[0].Text, heard[1].Text)
	}

}
