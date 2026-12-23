package voice

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fakePlayback(t *testing.T, script string) (*Playback, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("PLAYER_DIR", dir)
	if err := os.WriteFile(filepath.Join(dir, "pw-play"), []byte("#!/bin/sh\nset -eu\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	p := NewPlayback(t.Context())
	t.Cleanup(p.Close)
	return p, dir
}

func TestPlaybackDrain(t *testing.T) {
	p, dir := fakePlayback(t, `
[ "$*" = "--raw --format s16 --rate 24000 --channels 1 --latency 20ms -" ]
exec /usr/bin/cat > "$PLAYER_DIR/out"
`)
	p.WritePCM(nil)
	p.WritePCM([]byte{1})
	p.WritePCM(make([]byte, maxPendingPCM+2))
	var want []byte
	packet := make([]byte, 2400)
	for i := range 100 {
		packet[0] = byte(i)
		want = append(want, packet...)
		p.WritePCM(packet)
	}
	clear(packet) // the caller can reuse the packet immediately
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := p.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	p.WritePCM([]byte{0, 1})
	p.Close()
	got, err := os.ReadFile(filepath.Join(dir, "out"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("want %d bytes of ordered audio, got %d, error %v", len(want), len(got), err)
	}
}

func TestPlaybackInterrupt(t *testing.T) {
	p, dir := fakePlayback(t, `
if [ ! -e "$PLAYER_DIR/blocked" ]; then
    : > "$PLAYER_DIR/blocked"
    exec /usr/bin/sleep 15
fi
exec /usr/bin/cat > "$PLAYER_DIR/out"
`)
	// Fill stdin and stall the player, then queue more audio behind it.
	packet := make([]byte, maxPendingPCM)
	p.WritePCM(packet)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		if _, err := os.Stat(filepath.Join(dir, "blocked")); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("fake player did not start")
		case <-time.After(time.Millisecond):
		}
	}
	for range 100 {
		p.WritePCM(packet)
	}
	p.Interrupt()
	want := []byte{1, 2, 3, 4}
	p.WritePCM(want)
	if err := p.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	p.Close()
	got, err := os.ReadFile(filepath.Join(dir, "out"))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("want fresh reply only, got %d bytes, error %v", len(got), err)
	}
}

func TestPlaybackDrainCancelled(t *testing.T) {
	p, _ := fakePlayback(t, "exec /usr/bin/sleep 15")
	p.WritePCM([]byte{0, 0})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := p.Drain(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancelled drain, got %v", err)
	}
	p.Close()
	p.WritePCM([]byte{1, 1})
	if p.active != nil {
		t.Fatal("playback restarted after close")
	}
}

func TestPlaybackPlayerFailed(t *testing.T) {
	p, _ := fakePlayback(t, "exit 1")
	p.WritePCM([]byte{0, 0})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := p.Drain(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("expected player error, got %v", err)
	}
}

func TestPlaybackFlushesOnIdle(t *testing.T) {
	p, dir := fakePlayback(t, `
/usr/bin/cat >> "$PLAYER_DIR/out"
: > "$PLAYER_DIR/flushed"
`)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	p.WritePCM([]byte{1, 2})
	for {
		if _, err := os.Stat(filepath.Join(dir, "flushed")); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("idle player did not receive EOF")
		case <-time.After(10 * time.Millisecond):
		}
	}
	p.WritePCM([]byte{3, 4})
	if err := p.Drain(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "out"))
	if err != nil || !bytes.Equal(got, []byte{1, 2, 3, 4}) {
		t.Fatalf("missing audio across pause, got %v, error %v", got, err)
	}
}
