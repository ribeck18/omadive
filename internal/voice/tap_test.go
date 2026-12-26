package voice

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func directEngine(t testing.TB) *Engine {
	t.Helper()
	e, err := New(Config{
		ModelsDir: t.TempDir(), NoLocalASR: true,
		// Neither a legacy STT choice nor its missing key should matter.
		STTProvider: "deepgram", AlwaysOn: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e
}

func TestDirectAudioStartsAtAttachment(t *testing.T) {
	e := directEngine(t)
	if e.asr != nil || e.ring != nil || e.ambVAD != nil || e.useDeepgram {
		t.Fatal("unexpected recognizer in direct mode")
	}
	e.SetAlwaysOn(true)
	samples := make([]float32, 14*liveSamples)
	for i := range samples {
		samples[i] = float32(i) / 32767
	}
	for i := 0; i < 12; i++ {
		e.feed(samples[i*liveSamples : (i+1)*liveSamples])
	}
	var got [][]byte
	e.AudioTap(func(pcm []byte) { got = append(got, pcm) })
	if len(got) != 0 {
		t.Fatal("tap received samples from before attachment")
	}
	e.feed(samples[12*liveSamples : 13*liveSamples])
	e.feed(samples[13*liveSamples:])
	e.AudioTap(nil)
	clear(samples)
	e.feed(samples[:liveSamples])
	if len(got) != 2 || len(got[0]) != 800 || len(got[1]) != 800 {
		t.Fatal("expected two 25 ms packets and none after detaching")
	}
	all := bytes.Join(got, nil)
	for i := 0; i < len(all)/2; i++ {
		if v := int(binary.LittleEndian.Uint16(all[2*i:])); v != 12*liveSamples+i {
			t.Fatalf("live packet lost sample %d, got %d", 12*liveSamples+i, v)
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
	if e.partJob != nil {
		t.Fatal("direct mode started local transcription")
	}
}

func TestDirectAudioTapHandoff(t *testing.T) {
	e := directEngine(t)
	// Replace a running tap and verify samples are neither lost nor replayed.
	var first, second []byte
	e.AudioTap(func(pcm []byte) { first = append(first, pcm...) })
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 4000 {
			e.record([]float32{float32(i) / 32767})
			if i == 0 {
				close(started)
			}
		}
	}()
	<-started
	e.AudioTap(func(pcm []byte) { second = append(second, pcm...) })
	<-done
	e.AudioTap(nil)
	got := append(first, second...)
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
	if e.tap != nil {
		t.Fatal("tap still active after close")
	}
	if err := e.Start(t.Context()); err == nil {
		t.Fatal("started closed engine")
	}
}

func TestOnlySpeechModelsAreRequired(t *testing.T) {
	dir := t.TempDir()
	paths := pathsFor(dir)
	write := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(paths.VAD)
	if !CoreModelsPresent(dir) || ModelsPresent(dir) {
		t.Fatal("cloud recognition only needs VAD")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // no download may be needed with just the requisite models
	if err := EnsureCoreModels(ctx, dir, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(paths.ASRDir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"encoder.int8.onnx", "decoder.int8.onnx", "joiner.int8.onnx", "tokens.txt"} {
		write(filepath.Join(paths.ASRDir, name))
	}
	if !ModelsPresent(dir) {
		t.Fatal("local recognition only needs VAD and ASR")
	}
	if err := EnsureModels(ctx, dir, nil); err != nil {
		t.Fatal(err)
	}
}

func TestInworldNoLocalModelsAndListenGen(t *testing.T) {
	e, err := New(Config{
		ModelsDir:   t.TempDir(),
		NoLocalASR:  true,
		STTProvider: "inworld",
		AlwaysOn:    false,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if e.asr != nil || e.ring != nil || e.ambVAD != nil || e.useDeepgram {
		t.Fatal("inworld direct mode loaded local models")
	}
	if got := e.Provider(); got != "inworld (PCM)" {
		t.Fatalf("Provider() = %q, want %q", got, "inworld (PCM)")
	}
	if g0 := e.ListenGen(); g0 != 0 {
		t.Fatalf("initial ListenGen = %d, want 0", g0)
	}
	e.SetAlwaysOn(false) // no-op when already off
	if g := e.ListenGen(); g != 0 {
		t.Fatalf("no-op SetAlwaysOn(false) changed ListenGen to %d", g)
	}
	e.SetAlwaysOn(true)
	g1 := e.ListenGen()
	if g1 != 1 {
		t.Fatalf("ListenGen after enable = %d, want 1", g1)
	}
	// Stale generation partial must be dropped even while AlwaysOn is true.
	e.emitPartial("stale", e.partGen.Load(), g1-1)
	select {
	case ev := <-e.Events():
		t.Fatalf("unexpected stale partial: %+v", ev)
	default:
	}
	// Matching generation partial is emitted with Gen stamped.
	e.emitPartial("fresh", e.partGen.Load(), g1)
	select {
	case ev := <-e.Events():
		if ev.Type != Partial || ev.Text != "fresh" || ev.Gen != g1 {
			t.Fatalf("partial = %+v, want text=fresh gen=%d", ev, g1)
		}
	default:
		t.Fatal("expected matching-generation partial")
	}
	// Disable then re-enable advances generation even with zero audio samples.
	e.SetAlwaysOn(false)
	e.SetAlwaysOn(true)
	if g2 := e.ListenGen(); g2 <= g1 {
		t.Fatalf("ListenGen did not advance across off/on cycle: %d -> %d", g1, g2)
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
