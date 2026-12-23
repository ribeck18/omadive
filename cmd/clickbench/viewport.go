package main

import (
	"bytes"
	"context"
	"errors"
	"image/jpeg"
	"sync/atomic"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
)

// viewport substitutes a single Chromium tab for the compositor and input
// devices. The page only changes in response to clicks, so capture once on
// start and once per action, observing the selected provider's frame budget.
type viewport struct {
	b      *browser
	gap    time.Duration
	ctx    context.Context
	stop   context.CancelFunc
	frames chan *screen.Shot
	kick   chan struct{}
	done   chan struct{}
	latest atomic.Pointer[screen.Shot]
	err    error
	x, y   float64 // only accessed by the action executor
}

func (v *viewport) Start(parent context.Context) error {
	v.ctx, v.stop = context.WithCancel(parent)
	v.frames, v.kick, v.done = make(chan *screen.Shot), make(chan struct{}, 1), make(chan struct{})
	go func() {
		defer close(v.done)
		defer close(v.frames)
		v.err = v.capture()
	}()
	return nil
}

func (v *viewport) capture() error {
	var next time.Time
	for {
		start := time.Now()
		data, err := v.b.CaptureJPEG(v.ctx, v.b.tab, 70)
		if err != nil {
			return err
		}
		img, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return err
		}
		shot := &screen.Shot{
			JPEG: data, Width: img.Width, Height: img.Height, StartedAt: start, TakenAt: time.Now(),
			Monitor: hypr.Monitor{Name: "Chromium", Width: img.Width, Height: img.Height, Scale: 1},
		}
		if delay := time.Until(next); delay > 0 {
			select {
			case <-time.After(delay):
			case <-v.ctx.Done():
				return nil
			}
		}
		v.latest.Store(shot)
		select {
		case v.frames <- shot:
		case <-v.ctx.Done():
			return nil
		}
		next = time.Now().Add(v.gap)
		select {
		case <-v.kick:
		case <-v.ctx.Done():
			return nil
		}
	}
}

func (v *viewport) Close() error {
	v.stop()
	<-v.done
	return v.err
}

func (v *viewport) Latest() *screen.Shot        { return v.latest.Load() }
func (v *viewport) Frames() <-chan *screen.Shot { return v.frames }
func (v *viewport) Kick() {
	select {
	case v.kick <- struct{}{}:
	default:
	}
}

func (v *viewport) MoveCursor(x, y float64) error {
	v.x, v.y = x, y
	return nil
}
func (v *viewport) CursorPos() (float64, float64, error) { return v.x, v.y, nil }

var errOnlyClick = errors.New("only single left clicks are supported")

func (v *viewport) Click(button input.Button, count int) error {
	if button != input.Left || count != 1 {
		return errOnlyClick
	}
	return v.b.ClickAt(v.ctx, v.b.tab, v.x, v.y)
}
func (v *viewport) Press(input.Button) error   { return errOnlyClick }
func (v *viewport) Release(input.Button) error { return errOnlyClick }
func (v *viewport) Scroll(int, int) error      { return errOnlyClick }
func (v *viewport) Combo(string) error         { return errOnlyClick }
