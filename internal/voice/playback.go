package voice

import (
	"context"
	"log"
	"os/exec"
	"sync"
	"time"
)

// Playback sends 24 kHz mono PCM16LE replies to PipeWire. The websocket
// reader never waits for pw-play, even if the audio device stalls.
type Playback struct {
	ctx     context.Context
	mu      sync.Mutex
	active  *speaker
	lastErr error
	retryAt time.Time
	closed  bool
	workers sync.WaitGroup
}

// Each uninterrupted run has its own queue. A cancelled writer
// can never take packets from a subsequent reply.
type speaker struct {
	cancel  context.CancelFunc
	pending []byte // under Playback.mu
	wake    chan struct{}
	done    chan struct{}
	err     error // valid after done
}

func NewPlayback(ctx context.Context) *Playback {
	return &Playback{ctx: ctx}
}

// Keep space for bursts of generated speech without accumulating unbounded
// audio if the device stops consuming it.
const maxPendingPCM = 24000 * 2 * 10

// WritePCM queues a copy of pcm. Discard malformed or excess packets whole.
func (p *Playback) WritePCM(pcm []byte) {
	if len(pcm) == 0 || len(pcm)%2 != 0 || len(pcm) > maxPendingPCM {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.ctx.Err() != nil {
		return
	}
	s := p.active
	if s == nil {
		if p.lastErr != nil && time.Now().Before(p.retryAt) {
			return
		}
		ctx, cancel := context.WithCancel(p.ctx)
		s = &speaker{cancel: cancel, wake: make(chan struct{}, 1), done: make(chan struct{})}
		p.active, p.lastErr = s, nil
		p.workers.Go(func() { p.run(ctx, s) })
	}
	if len(pcm) <= maxPendingPCM-len(s.pending) {
		s.pending = append(s.pending, pcm...)
		s.signal()
	}
}

func (p *Playback) run(ctx context.Context, s *speaker) {
	defer close(s.done)
	defer s.cancel()
	for ctx.Err() == nil {
		p.mu.Lock()
		empty, closed := len(s.pending) == 0, p.closed
		p.mu.Unlock()
		if empty {
			if closed {
				break
			}
			select {
			case <-ctx.Done():
			case <-s.wake:
			}
			continue
		}
		if s.err = p.play(ctx, s); s.err != nil {
			break
		}
	}
	if ctx.Err() != nil {
		s.err = ctx.Err()
	}
	p.mu.Lock()
	if p.active == s {
		p.active = nil
		p.lastErr = s.err
		// Avoid a process launch per packet if the player is unavailable.
		p.retryAt = time.Now().Add(time.Second)
	}
	p.mu.Unlock()
	if s.err != nil && ctx.Err() == nil {
		log.Printf("voice playback: %v", s.err)
	}
}

func (s *speaker) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (p *Playback) play(ctx context.Context, s *speaker) error {
	cmd := exec.CommandContext(ctx, "pw-play", "--raw", "--format", "s16",
		"--rate", "24000", "--channels", "1", "--latency", "20ms", "-")
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	// An always-live connection can be silent for hours. Flush the tail
	// and release the audio device between utterances.
	const idle = 500 * time.Millisecond
	timer := time.NewTimer(idle)
	defer timer.Stop()
	var buf []byte
play:
	for ctx.Err() == nil {
		p.mu.Lock()
		buf, s.pending = s.pending, buf[:0]
		closed := p.closed
		p.mu.Unlock()
		if len(buf) > 0 {
			if _, err = in.Write(buf); err != nil {
				break
			}
		}
		if closed {
			break
		}
		timer.Reset(idle)
		select {
		case <-ctx.Done():
		case <-s.wake:
		case <-timer.C:
			break play
		}
	}
	// EOF lets pw-play drain its buffers. CommandContext also unblocks a
	// stalled write by killing the reader on cancellation.
	_ = in.Close()
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	return waitErr
}

// Interrupt discards pending audio and stops the current player. The next
// reply starts a fresh process without waiting for the old one to exit.
func (p *Playback) Interrupt() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.active != nil {
		p.active.cancel()
		p.active = nil
	}
}

// Drain stops accepting input and plays the rest of the reply before
// returning. If the deadline expires, stop playback immediately.
func (p *Playback) Drain(ctx context.Context) error {
	p.mu.Lock()
	p.closed = true
	s, err := p.active, p.lastErr
	p.mu.Unlock()
	if s == nil {
		return err
	}
	s.signal()
	select {
	case <-s.done:
		return s.err
	case <-ctx.Done():
		s.cancel()
		return ctx.Err()
	}
}

// Close immediately stops playback and reaps all players.
func (p *Playback) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.Interrupt()
	p.workers.Wait()
}
