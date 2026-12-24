package input

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// HoldCombo presses the keys in combo (modifiers first), holds them for dur,
// and releases every pressed key in reverse order on completion, failure, or
// cancellation.
func (d *Device) HoldCombo(ctx context.Context, combo string, dur time.Duration) error {
	return d.Commands(ctx, false).HoldCombo(combo, dur)
}

// HoldCombo presses the keys in combo (modifiers first), holds them for dur,
// and releases every pressed key in reverse order on completion, failure, or
// cancellation. The device lock is not held during the wait so Close cannot
// deadlock if called concurrently.
func (c Commands) HoldCombo(combo string, dur time.Duration) error {
	if dur <= 0 {
		return fmt.Errorf("input: hold duration must be positive")
	}
	codes, err := ParseCombo(combo)
	if err != nil {
		return err
	}
	codes = uniqueCodes(codes)
	if c.ctx == nil {
		c.ctx = context.Background()
	}
	if err := context.Cause(c.ctx); err != nil {
		return err
	}
	if c.Device == nil {
		return errors.New("input: nil device")
	}

	held := make([]uint16, 0, len(codes))
	for i, code := range codes {
		if err = context.Cause(c.ctx); err != nil {
			break
		}
		emitted, emitErr := c.emitKeyDown(code)
		if emitted {
			held = append(held, code)
		}
		if emitErr != nil {
			err = emitErr
			break
		}
		if i < len(codes)-1 {
			if err = c.pause(c.keyInterval); err != nil {
				break
			}
		}
	}
	if err == nil {
		err = c.pause(dur)
	}
	// Release every pressed key in reverse order on completion, failure, and
	// cancellation. Never skip remaining keys if one release fails or ctx ends.
	for i := len(held) - 1; i >= 0; i-- {
		if releaseErr := c.emitKeyUp(held[i]); err == nil {
			err = releaseErr
		}
		if i > 0 && err == nil {
			err = c.pause(c.keyInterval)
		}
	}
	return err
}

// HoldButton presses a mouse button, holds it for dur, and releases it on
// completion, failure, or cancellation.
func (d *Device) HoldButton(ctx context.Context, b Button, dur time.Duration) error {
	return d.Commands(ctx, false).HoldButton(b, dur)
}

// HoldButton presses a mouse button, holds it for dur, and releases it on
// completion, failure, or cancellation. The device lock is not held during the
// wait so Close cannot deadlock if called concurrently.
func (c Commands) HoldButton(b Button, dur time.Duration) error {
	if dur <= 0 {
		return fmt.Errorf("input: hold duration must be positive")
	}
	code, err := b.code()
	if err != nil {
		return err
	}
	if c.ctx == nil {
		c.ctx = context.Background()
	}
	if err := context.Cause(c.ctx); err != nil {
		return err
	}
	if c.Device == nil {
		return errors.New("input: nil device")
	}

	emitted, err := c.emitKeyDown(code)
	if err == nil {
		err = c.pause(dur)
	}
	if emitted {
		if releaseErr := c.emitKeyUp(code); err == nil {
			err = releaseErr
		}
	}
	return err
}

// emitKeyDown writes a key/button press event and SYN_REPORT. It reports
// whether the press event itself was written (even if SYN_REPORT failed) so the
// caller knows it must still attempt to release the code. Like Commands.Press
// it checks the context under the device lock, so a pause that arrives while
// another writer holds the device never lets a late press through. Releases
// never check it.
func (c Commands) emitKeyDown(code uint16) (bool, error) {
	d := c.Device
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := context.Cause(c.ctx); err != nil {
		return false, err
	}
	if d.closed {
		return false, errors.New("input: device closed")
	}
	if err := d.write(evKey, code, 1); err != nil {
		return false, err
	}
	if err := d.write(evSyn, 0, 0); err != nil {
		return true, err
	}
	return true, nil
}

func (d *Device) emitKeyUp(code uint16) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.emit(evKey, code, 0)
}

func uniqueCodes(codes []uint16) []uint16 {
	if len(codes) <= 1 {
		return codes
	}
	out := make([]uint16, 0, len(codes))
	seen := make(map[uint16]struct{}, len(codes))
	for _, c := range codes {
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out
}
