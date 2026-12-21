package voice

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func directEngine(t testing.TB) *Engine {
	t.Helper()
	e, err := New(Config{
		ModelsDir: t.TempDir(), NoLocalASR: true,
		// Neither a legacy STT choice nor its missing key should matter.
		STTProvider: "deepgram", AlwaysOn: true, WakeEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e
}

func TestDirectAudioPreRoll(t *testing.T) {
	e := directEngine(t)
	if e.asr != nil || e.WakeAvailable() || e.vad != nil || e.ambVAD != nil || e.gateVAD != nil || e.useDeepgram {
		t.Fatal("unexpected recognizer in direct mode")
	}
	e.SetWake(true)
	e.SetAlwaysOn(true)
	samples := make([]float32, 14*liveSamples)
	for i := range samples {
		samples[i] = float32(i) / 32767
	}
	for i := 0; i < 12; i++ {
		e.feed(samples[i*liveSamples : (i+1)*liveSamples])
	}
	e.BeginPTT()
	var got [][]byte
	e.AudioTapWithPreRoll(func(pcm []byte) { got = append(got, pcm) })
	if len(got) != 1 || len(got[0]) != 8000 {
		t.Fatal("expected 250 ms of pre-roll at trigger time")
	}
	e.feed(samples[12*liveSamples : 13*liveSamples])
	e.feed(samples[13*liveSamples:])
	e.AudioTap(nil)
	clear(samples)
	e.feed(samples[:liveSamples])
	if text, err := e.EndPTT(); text != "" || err != nil {
		t.Fatalf("direct PTT transcribed %q, %v", text, err)
	}
	if len(got) != 3 || len(got[1]) != 800 || len(got[2]) != 800 {
		t.Fatal("expected two 25 ms packets after pre-roll and none after detaching")
	}
	all := bytes.Join(got, nil)
	for i := 0; i < len(all)/2; i++ {
		if v := int(binary.LittleEndian.Uint16(all[2*i:])); v != 2*liveSamples+i {
			t.Fatalf("pre-roll or live packet lost sample %d, got %d", 2*liveSamples+i, v)
		}
	}
	if len(e.events) != 15 {
		t.Fatalf("expected 15 RMS events, got %d", len(e.events))
	}
	for len(e.events) != 0 {
		if event := <-e.events; event.Type != Level || event.Value < 0 || event.Value > 1 {
			t.Fatalf("unexpected event %+v", event)
		}
	}
	if e.partJob != nil || e.capturing.Load() {
		t.Fatal("direct mode started local transcription")
	}
}

func TestDirectAudioTapHandoff(t *testing.T) {
	e := directEngine(t)
	e.feed([]float32{0})
	// Race tap registration against the capture goroutine. All audio fits
	// within pre-roll, so the output must contain every sample exactly once.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 1; i < 4000; i++ {
			e.record([]float32{float32(i) / 32767})
		}
	}()
	var got []byte
	e.AudioTapWithPreRoll(func(pcm []byte) { got = append(got, pcm...) })
	<-done
	e.AudioTap(nil)
	if len(got) != 8000 {
		t.Fatalf("got %d bytes, want 8000", len(got))
	}
	for i := range 4000 {
		if int(binary.LittleEndian.Uint16(got[2*i:])) != i {
			t.Fatalf("incorrect PCM sequence at sample %d", i)
		}
	}
}

func TestDirectRecord(t *testing.T) {
	e := directEngine(t)
	e.cfg.Device = "fixture"
	// Exercise pw-record invocation, fragmented reads, clipping, metering,
	// cancellation and joining the child without accessing a real microphone.
	dir := t.TempDir()
	s := make([]float32, liveSamples)
	copy(s, []float32{0.5, -1.1, 1.1, float32(math.NaN()), float32(math.Inf(1)), 5})
	var data bytes.Buffer
	if err := binary.Write(&data, binary.LittleEndian, s); err != nil {
		t.Fatal(err)
	}
	recorder := filepath.Join(dir, "pw-record")
	if err := os.WriteFile(recorder+".raw", data.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	const script = `#!/bin/sh
[ "$*" = "--raw --rate 16000 --channels 1 --format f32 --latency 25ms --target fixture -" ] || exit 2
dd if="$0.raw" bs=160 count=10 2>/dev/null
exec sleep 30
`
	if err := os.WriteFile(recorder, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	packet := make(chan []byte, 1)
	e.AudioTap(func(pcm []byte) { packet <- pcm })
	if err := e.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := e.Start(t.Context()); err == nil {
		t.Fatal("second capture loop started")
	}
	select {
	case pcm := <-packet:
		if len(pcm) != 800 {
			t.Fatalf("packet length %d, want 800 bytes", len(pcm))
		}
		for i, want := range []int16{16384, -32767, 32767, 0, 0, 0} {
			if got := int16(binary.LittleEndian.Uint16(pcm[2*i:])); got != want {
				t.Fatalf("sample %d = %d, want %d", i, got, want)
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no audio packet from test recorder")
	}
	select {
	case event := <-e.Events():
		if event.Type != Level || !(event.Value > 0 && event.Value <= 1) {
			t.Fatalf("bad RMS event %+v", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no level from test recorder")
	}
	e.Close()
	if e.tapped() {
		t.Fatal("tap still active after close")
	}
	if err := e.Start(t.Context()); err == nil {
		t.Fatal("started closed engine")
	}
}

func TestDirectKeywords(t *testing.T) {
	dir := modelsDir()
	if !WakeModelPresent(dir) {
		t.Skip("optional keyword model is absent")
	}
	e, err := New(Config{NoLocalASR: true, ModelsDir: dir, WakeEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if !e.WakeAvailable() || !strings.Contains(e.kwsLine, "@STOP") || !strings.Contains(e.kwsLine, "@OMADIVE") ||
		e.vad != nil || e.asr != nil || e.ambVAD != nil || e.gateVAD != nil {
		t.Fatal("direct engine should load only a wake and stop spotter")
	}
	e.AudioTap(func([]byte) {})
	e.SetWake(false)
	events, _, _ := feedAll(e, silence(2))
	if len(events) > 0 {
		t.Fatalf("false detection on silence: %+v", events)
	}
}

func TestDirectOptionalModel(t *testing.T) {
	dir := t.TempDir()
	d := pathsFor(dir).KWSDir
	if err := os.Mkdir(d, 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"encoder-" + kwsSuffix, "decoder-" + kwsSuffix, "joiner-" + kwsSuffix, "tokens.txt"} {
		if err := os.WriteFile(filepath.Join(d, file), []byte("X 0\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if !WakeModelPresent(dir) || CoreModelsPresent(dir) || ModelsPresent(dir) {
		t.Fatal("wake-only model detection requires unrelated files")
	}
	if err := EnsureWakeModel(t.Context(), dir, nil); err != nil {
		t.Fatal(err)
	}
	// An incompatible vocabulary must not disable direct audio.
	e, err := New(Config{NoLocalASR: true, ModelsDir: dir, WakeEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if e.WakeAvailable() || len(e.events) == 0 || (<-e.events).Type != Error {
		t.Fatal("unusable keyword model should be reported")
	}
	e.feed(make([]float32, liveSamples))
}

func TestDirectWakeAndStop(t *testing.T) {
	dir := pathsFor(modelsDir()).KWSDir
	wav := filepath.Join(dir, "test_wavs")
	if !kwsPresent(dir) || !fileOK(filepath.Join(wav, "0.wav")) || !fileOK(filepath.Join(wav, "1.wav")) {
		t.Skip("optional keyword test recordings are absent")
	}
	// The bundled recordings say “light up” and “lovely child”. Label
	// those phrases as wake and stop to exercise native streaming KWS.
	e := directEngine(t)
	e.kws = newKWSWithKeywords(dir, "▁ L IGHT ▁UP @OMADIVE\n▁LOVE LY ▁CHI L D @STOP\n", 1, 0.25)
	if e.kws == nil {
		t.Fatal("failed to load keyword model")
	}
	e.proc.freshStream()
	wake, _ := readWav(t, filepath.Join(wav, "0.wav"))
	stop, _ := readWav(t, filepath.Join(wav, "1.wav"))
	for _, tc := range []struct {
		live bool
		want EventType
	}{
		{false, WakeDetected},
		{true, StopDetected},
	} {
		if tc.live {
			e.SetWake(false)
			e.AudioTap(func([]byte) {})
		}
		events, _, _ := feedAll(e, cat(wake, silence(1), stop, silence(1)))
		if len(events) != 1 || events[0].Type != tc.want {
			t.Fatalf("live=%t, events %+v, want %v", tc.live, events, tc.want)
		}
	}
}

func BenchmarkDirectAudioTap(b *testing.B) {
	e := directEngine(b)
	e.AudioTap(func([]byte) {})
	samples := silence(0.025)
	b.ReportAllocs()
	for b.Loop() {
		e.feed(samples)
	}
}
