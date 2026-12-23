package screen

import (
	"context"
	"errors"

	"github.com/ribeck18/omadive/internal/hypr"
)

// Snapshot captures one frame for a local lookup. It keeps the raw pixels and
// skips the JPEG, so callers don't pay to encode and repeatedly decode it.
// Native capture is about twice as fast as starting grim, which remains the
// fallback.
func Snapshot(ctx context.Context, mon hypr.Monitor, opt Options) (*Shot, error) {
	f, err := grabWayland(ctx, mon, opt)
	if ctx.Err() != nil {
		f.release()
		return nil, ctx.Err()
	}
	if errors.Is(err, ErrCaptureStopped) {
		return nil, err // permission was revoked, never switch backends
	}
	if err != nil {
		if f, err = grabGrim(ctx, mon, opt); err != nil {
			return nil, err
		}
	}
	// The shot owns these pixels now. They must not return to the pool.
	f.Pixels = f.img
	return &f.Shot, nil
}

func grabWayland(ctx context.Context, mon hypr.Monitor, opt Options) (*rawFrame, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	o := &output{mon: mon, opts: StreamOptions{Options: opt.norm()}, ready: make(chan struct{}, 1), kick: make(chan struct{}, 1)}
	done := make(chan error, 1)
	go func() { done <- captureWayland(ctx, o) }()
	var err error
	select {
	case <-o.ready:
		cancel()
		<-done // the mapped buffer is released before returning
	case err = <-done:
	}
	f := o.raw.Swap(nil)
	if f != nil {
		return f, nil
	}
	if err == nil {
		err = errors.New("screen: no frame captured")
	}
	return nil, err
}
