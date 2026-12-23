package screen

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
)

// ErrCaptureStopped means the compositor explicitly ended capture (for
// example, the user revoked permission). Do not switch backends or retry it.
var ErrCaptureStopped = errors.New("screen: compositor stopped capture")

// Stream keeps an output hot while a provider is listening. Shots are immutable.
// Start returns before the first frame. Cancellation or a terminal capture error
// closes Frames. Slow readers skip intermediate images instead of queuing them.
type Stream interface {
	Start(context.Context) error
	Latest() *Shot // last sampled JPEG, nil until ready or during an output switch
	Frames() <-chan *Shot
	Kick() // wake capture and check focus without bypassing either gate
	Close() error
}

type StreamOptions struct {
	Options
	FocusedMonitor func() (hypr.Monitor, error)
	FPSMax         float64 // default 5, up to the local capture rate of 30
	FPSIdle        float64 // 0 disables heartbeats
	Ignore         func(hypr.Monitor) []image.Rectangle
	OnError        func(error) // diagnostics, including fallback. Must not block.
}

const captureInterval = time.Second / 30

type liveStream struct {
	StreamOptions
	gap, heartbeat time.Duration
	sent           time.Time // sampler-owned. Rate limit spans output switches.
	latest         atomic.Pointer[Shot]
	frames         chan *Shot
	kick           chan struct{}
	done           chan struct{}
	mu             sync.Mutex
	cancel         context.CancelFunc
	closed         bool
	capture        func(context.Context, *output) error
}

func NewStream(o StreamOptions) Stream {
	o.Options = o.Options.norm()
	if !(o.FPSMax > 0) {
		o.FPSMax = 5
	}
	s := &liveStream{
		StreamOptions: o,
		gap:           fpsPeriod(o.FPSMax),
		frames:        make(chan *Shot, 1),
		kick:          make(chan struct{}, 1),
		done:          make(chan struct{}),
		capture:       captureOutput,
	}
	if o.FPSIdle > 0 {
		s.heartbeat = max(s.gap, fpsPeriod(o.FPSIdle))
	}
	return s
}

func fpsPeriod(fps float64) time.Duration {
	return time.Duration(math.Ceil(float64(time.Second) / min(30, max(0.001, fps))))
}

func (s *liveStream) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.cancel != nil {
		return errors.New("screen: stream already started or closed")
	}
	if s.FocusedMonitor == nil {
		return errors.New("screen: no focused monitor callback")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, s.cancel = context.WithCancel(ctx)
	go s.run(ctx)
	return nil
}

func (s *liveStream) Close() error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		if s.cancel != nil {
			s.cancel()
		} else {
			close(s.frames)
			close(s.done)
		}
	}
	s.mu.Unlock()
	<-s.done
	return nil
}

func (s *liveStream) Latest() *Shot        { return s.latest.Load() }
func (s *liveStream) Frames() <-chan *Shot { return s.frames }
func (s *liveStream) Kick()                { wake(s.kick) }

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (s *liveStream) report(err error) {
	if s.OnError != nil {
		s.OnError(err)
	}
}

func (s *liveStream) run(ctx context.Context) {
	defer close(s.done)
	defer close(s.frames)
	mon, err := s.FocusedMonitor()
	for ctx.Err() == nil && err == nil {
		mon, err = s.follow(ctx, mon)
	}
	if ctx.Err() == nil && err != nil {
		s.report(err)
	}
}

// One capture goroutine owns the Wayland socket and mapped buffer. The
// sampler exchanges scaled frames with it through a single latest-frame slot.
// JPEG, focus checks and network backpressure never hold up the compositor.
type output struct {
	mon   hypr.Monitor
	opts  StreamOptions
	raw   atomic.Pointer[rawFrame]
	ready chan struct{}
	kick  chan struct{}
}

func (o *output) offer(f *rawFrame) {
	o.raw.Swap(f).release()
	wake(o.ready)
}

func (s *liveStream) follow(ctx context.Context, mon hypr.Monitor) (hypr.Monitor, error) {
	ctx, cancel := context.WithCancel(ctx)
	o := &output{mon: mon, opts: s.StreamOptions, ready: make(chan struct{}, 1), kick: make(chan struct{}, 1)}
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- s.capture(ctx, o)
	}()
	defer func() {
		s.latest.Store(nil)
		select {
		case <-s.frames:
		default:
		}
		cancel()
		<-done
		o.raw.Swap(nil).release()
	}()

	focus := time.NewTicker(500 * time.Millisecond)
	defer focus.Stop()
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	var alarm <-chan time.Time
	var last *Shot
	for {
		select {
		case <-ctx.Done():
			return mon, ctx.Err()
		case err := <-done:
			return mon, err
		case <-s.kick:
			wake(o.kick)
			monNow, err := s.FocusedMonitor()
			if err != nil || monNow != mon {
				return monNow, err
			}
			continue
		case <-focus.C:
			monNow, err := s.FocusedMonitor()
			if err != nil || monNow != mon {
				return monNow, err
			}
			continue
		case <-o.ready:
		case <-alarm:
		}

		// At the send deadline sample the newest available frame, including
		// a change that occurred during throttling and then stayed still.
		elapsed := time.Since(s.sent)
		if elapsed < s.gap {
			timer.Reset(s.gap - elapsed)
			alarm = timer.C
			continue
		}
		next, err := s.sample(o.raw.Swap(nil), last)
		if err != nil {
			return mon, err
		}
		if next == nil && last != nil && s.heartbeat > 0 && elapsed >= s.heartbeat {
			heartbeat := *last // distinct event, same immutable pixels and capture time
			next = &heartbeat
		}
		if next != nil && ctx.Err() == nil {
			s.latest.Store(next)
			select {
			case <-s.frames:
			default:
			}
			s.frames <- next
			last, s.sent = next, time.Now()
		}
		alarm = nil
		if s.heartbeat > 0 && last != nil {
			timer.Reset(s.heartbeat - time.Since(s.sent))
			alarm = timer.C
		}
	}
}

func (s *liveStream) sample(f *rawFrame, last *Shot) (*Shot, error) {
	if f == nil {
		return nil, nil
	}
	defer f.release()
	f.Thumb = Thumbnail(f.img)
	var ignore []image.Rectangle
	if s.Ignore != nil {
		ignore = s.Ignore(f.Monitor)
	}
	if !Changed(last, &f.Shot, ignore...) {
		return nil, nil
	}
	return f.encode(s.Quality)
}

func captureOutput(ctx context.Context, o *output) error {
	err := captureWayland(ctx, o)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, ErrCaptureStopped) {
		return err
	}
	if o.opts.OnError != nil {
		o.opts.OnError(fmt.Errorf("screen: Wayland capture failed, falling back to grim: %w", err))
	}

	// Bound subprocess cost on compositors without persistent capture.
	for ctx.Err() == nil {
		start := time.Now()
		grab, cancel := context.WithTimeout(ctx, 2*time.Second)
		f, err := grabGrim(grab, o.mon, o.opts.Options)
		cancel()
		if err != nil {
			return err
		}
		o.offer(f)
		o.wait(ctx, start, time.Second/10)
	}
	return ctx.Err()
}

func (o *output) wait(ctx context.Context, start time.Time, interval time.Duration) {
	if d := interval - time.Since(start); d > 0 {
		select {
		case <-ctx.Done():
		case <-o.kick:
		case <-time.After(d):
		}
	}
}

type rawFrame struct {
	Shot
	img *image.RGBA
}

var scaledImages sync.Pool

func frameImage(w, h int) *image.RGBA {
	if img, ok := scaledImages.Get().(*image.RGBA); ok && len(img.Pix) == w*h*4 {
		// Portrait rotations exchange width and height without changing size.
		img.Rect, img.Stride = image.Rect(0, 0, w, h), w*4
		return img
	}
	return image.NewRGBA(image.Rect(0, 0, w, h))
}

func (f *rawFrame) release() {
	if f != nil && f.img != nil {
		scaledImages.Put(f.img)
		f.img = nil
	}
}

func (f *rawFrame) encode(quality int) (*Shot, error) {
	start := time.Now()
	if f.Thumb == nil {
		f.Thumb = Thumbnail(f.img)
	}
	f.Hash = DHash(f.img)
	f.JPEG = fastJPEG(f.img, quality)
	if f.JPEG == nil {
		var dst bytes.Buffer
		dst.Grow(f.Width * f.Height / 6)
		if err := jpeg.Encode(&dst, f.img, &jpeg.Options{Quality: quality}); err != nil {
			return nil, err
		}
		f.JPEG = dst.Bytes()
	}
	f.Timing.Encode = time.Since(start)
	f.Timing.Total = time.Since(f.StartedAt)
	return &f.Shot, nil
}
