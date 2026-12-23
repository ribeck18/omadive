package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
)

const (
	minHoldMs     = 1
	maxHoldMs     = 30000
	defaultDrawMs = 6000
)

// ErrPaused is returned when an action is stopped by a pause signal.
var ErrPaused = errors.New("paused")

// ErrDrawUnavailable reports that temporary screen drawing has no active overlay.
var ErrDrawUnavailable = errors.New("screen drawing overlay unavailable")

// KeyHolder is an optional Keyboard extension for cancel-safe timed key or
// chord holds.
type KeyHolder interface {
	HoldCombo(ctx context.Context, combo string, d time.Duration) error
}

// ButtonHolder is an optional Keyboard extension for cancel-safe timed mouse
// button holds.
type ButtonHolder interface {
	HoldButton(ctx context.Context, b input.Button, d time.Duration) error
}

type cmdKeyHolder interface {
	HoldCombo(combo string, d time.Duration) error
}

type cmdButtonHolder interface {
	HoldButton(b input.Button, d time.Duration) error
}

// DrawSpec describes a temporary click-through screen annotation in global
// logical Hyprland coordinates, or a request to clear active annotations.
type DrawSpec struct {
	Monitor          string
	Shape            string // line | arrow | box | circle | clear
	X, Y, EndX, EndY float64
	Duration         time.Duration
	Clear            bool
}

func (h *Hands) actionContext(ctx context.Context) (context.Context, func()) {
	if h.PauseSignal == nil {
		return ctx, func() {}
	}
	ch := h.PauseSignal()
	if ch == nil {
		return ctx, func() {}
	}
	select {
	case <-ch:
		pctx, cancel := context.WithCancelCause(ctx)
		cancel(ErrPaused)
		return pctx, func() {}
	default:
	}
	actCtx, cancel := context.WithCancelCause(ctx)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		select {
		case <-ch:
			cancel(ErrPaused)
		case <-actCtx.Done():
		}
	}()
	return actCtx, func() {
		cancel(nil)
		<-exited
	}
}

func validButton(b input.Button) bool {
	return b == input.Left || b == input.Right || b == input.Middle
}

func buttonName(b input.Button) string {
	switch b {
	case input.Left:
		return "left"
	case input.Right:
		return "right"
	case input.Middle:
		return "middle"
	default:
		return fmt.Sprintf("button(%d)", int(b))
	}
}

func (h *Hands) holdKey(ctx context.Context, keys Keyboard, a Action) (string, error) {
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	combo := strings.TrimSpace(a.Keys)
	if combo == "" {
		return "", fmt.Errorf("hold_key needs keys")
	}
	if a.Ms < minHoldMs || a.Ms > maxHoldMs {
		return "", fmt.Errorf("hold_key duration must be %d..%d ms (got %d)", minHoldMs, maxHoldMs, a.Ms)
	}
	if _, err := input.ParseCombo(combo); err != nil {
		return "", err
	}
	if keys == nil {
		return "", errors.New("virtual input device unavailable")
	}
	dur := time.Duration(a.Ms) * time.Millisecond
	var runHold func() error
	switch kh := keys.(type) {
	case cmdKeyHolder:
		runHold = func() error { return kh.HoldCombo(combo, dur) }
	case KeyHolder:
		runHold = func() error { return kh.HoldCombo(ctx, combo, dur) }
	default:
		return "", errors.New("hold_key unavailable: virtual input device does not support key holds")
	}
	if h.BeforeHold != nil {
		cleanup, err := h.BeforeHold(ctx, combo, dur)
		if cleanup != nil {
			defer cleanup()
		}
		if err != nil {
			return "", err
		}
		if err := context.Cause(ctx); err != nil {
			return "", err
		}
	}
	if err := runHold(); err != nil {
		return "", err
	}
	return fmt.Sprintf("held %s for %d ms", combo, a.Ms), nil
}

func (h *Hands) holdButton(ctx context.Context, keys Keyboard, a Action, shot *screen.Shot) (string, error) {
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	if !validButton(a.Button) {
		return "", fmt.Errorf("hold_button needs left, right, or middle button (got %d)", int(a.Button))
	}
	if a.Ms < minHoldMs || a.Ms > maxHoldMs {
		return "", fmt.Errorf("hold_button duration must be %d..%d ms (got %d)", minHoldMs, maxHoldMs, a.Ms)
	}
	if keys == nil {
		return "", errors.New("virtual input device unavailable")
	}
	if a.X != nil || a.Y != nil {
		if err := h.moveTo(ctx, a, shot); err != nil {
			return "", err
		}
		if err := context.Cause(ctx); err != nil {
			return "", err
		}
	}
	dur := time.Duration(a.Ms) * time.Millisecond
	switch bh := keys.(type) {
	case cmdButtonHolder:
		if err := bh.HoldButton(a.Button, dur); err != nil {
			return "", err
		}
	case ButtonHolder:
		if err := bh.HoldButton(ctx, a.Button, dur); err != nil {
			return "", err
		}
	default:
		if err := context.Cause(ctx); err != nil {
			return "", err
		}
		if err := keys.Press(a.Button); err != nil {
			return "", err
		}
		sleepCtx(ctx, dur)
		err := context.Cause(ctx)
		if releaseErr := keys.Release(a.Button); err == nil {
			err = releaseErr
		}
		if err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("held %s button for %d ms", buttonName(a.Button), a.Ms), nil
}

func (h *Hands) listMonitors(ctx context.Context) (string, error) {
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	if h.Monitors == nil {
		return "", errors.New("monitor listing unavailable")
	}
	ms, err := h.Monitors()
	if err != nil {
		return "", err
	}
	active := hypr.ActiveMonitors(ms)
	if len(active) == 0 {
		return "", errors.New("no active monitors available")
	}
	return hypr.FormatMonitors(active), nil
}

func (h *Hands) switchMonitor(ctx context.Context, a Action) (string, error) {
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	if h.Monitors == nil || h.FocusMonitor == nil {
		return "", errors.New("monitor switching unavailable")
	}
	ms, err := h.Monitors()
	if err != nil {
		return "", err
	}
	want, err := hypr.ResolveMonitor(ms, a.Text)
	if err != nil {
		return "", err
	}
	if soleFocusedMonitor(hypr.ActiveMonitors(ms), want.Name) {
		return "already focused on monitor " + hypr.FormatMonitor(want), nil
	}
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	if err := h.FocusMonitor(ctx, want.Name); err != nil {
		return "", err
	}
	got, err := hypr.VerifyFocusedMonitor(ctx, h.Monitors, want.Name)
	if err != nil {
		return "", err
	}
	h.Rebaseline()
	return "focused monitor " + hypr.FormatMonitor(got), nil
}

func soleFocusedMonitor(active []hypr.Monitor, name string) bool {
	found := false
	for _, m := range active {
		if m.Focused {
			if m.Name != name {
				return false
			}
			found = true
		}
	}
	return found
}

func validNormCoord(p *float64) bool {
	if p == nil {
		return false
	}
	v := *p
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 1000
}

func (h *Hands) draw(ctx context.Context, a Action, shot *screen.Shot) (string, error) {
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	shape := strings.ToLower(strings.TrimSpace(a.Text))
	if shape == "clear" {
		if h.Draw == nil {
			return "", ErrDrawUnavailable
		}
		if err := h.Draw(ctx, DrawSpec{Shape: "clear", Clear: true}); err != nil {
			return "", err
		}
		return "cleared drawings", nil
	}
	switch shape {
	case "line", "arrow", "box", "circle":
	default:
		return "", fmt.Errorf("draw shape must be line, arrow, box, circle, or clear (got %q)", a.Text)
	}
	if a.X == nil || a.Y == nil || a.EndX == nil || a.EndY == nil {
		return "", fmt.Errorf("draw %s needs x, y, end_x, and end_y in 0..1000", shape)
	}
	if !validNormCoord(a.X) || !validNormCoord(a.Y) || !validNormCoord(a.EndX) || !validNormCoord(a.EndY) {
		return "", fmt.Errorf("draw %s coordinates must be in 0..1000", shape)
	}
	ms := a.Ms
	if ms == 0 {
		ms = defaultDrawMs
	}
	if ms < minHoldMs || ms > maxHoldMs {
		return "", fmt.Errorf("draw duration must be %d..%d ms (got %d)", minHoldMs, maxHoldMs, a.Ms)
	}
	if shot == nil {
		return "", errors.New("no screenshot to map draw coordinates")
	}
	lw, lh := shot.Monitor.LogicalSize()
	if lw <= 0 || lh <= 0 {
		return "", errors.New("screenshot has invalid monitor dimensions")
	}
	if h.Draw == nil {
		return "", ErrDrawUnavailable
	}

	gx1, gy1 := shot.ToGlobalNorm(*a.X, *a.Y)
	gx2, gy2 := shot.ToGlobalNorm(*a.EndX, *a.EndY)
	spec := DrawSpec{
		Monitor:  shot.Monitor.Name,
		Shape:    shape,
		X:        gx1,
		Y:        gy1,
		EndX:     gx2,
		EndY:     gy2,
		Duration: time.Duration(ms) * time.Millisecond,
	}
	if err := h.Draw(ctx, spec); err != nil {
		return "", err
	}
	if spec.Monitor != "" {
		return fmt.Sprintf("drew %s on %s (%.0f,%.0f -> %.0f,%.0f, %d ms)", shape, spec.Monitor, gx1, gy1, gx2, gy2, ms), nil
	}
	return fmt.Sprintf("drew %s (%.0f,%.0f -> %.0f,%.0f, %d ms)", shape, gx1, gy1, gx2, gy2, ms), nil
}
