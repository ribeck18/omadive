package cdp

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// CaptureJPEG captures the visible viewport, without inspecting the document.
func (c *Client) CaptureJPEG(ctx context.Context, id string, quality int) ([]byte, error) {
	raw, err := c.call(ctx, id, "Page.captureScreenshot", map[string]any{
		"format": "jpeg", "quality": quality, "captureBeyondViewport": false,
	})
	if err != nil {
		return nil, err
	}
	var res struct{ Data []byte }
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("cdp screenshot: %w", err)
	}
	return res.Data, nil
}

// ClickAt performs a left click in viewport CSS pixels.
func (c *Client) ClickAt(ctx context.Context, id string, x, y float64) error {
	return c.clickAt(ctx, id, x, y, nil)
}

func (c *Client) clickAt(ctx context.Context, id string, x, y float64, afterMove func() error) error {
	if _, err := c.call(ctx, id, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseMoved", "x": x, "y": y,
	}); err != nil {
		return err
	}
	if afterMove != nil {
		if err := afterMove(); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, pressErr := c.call(ctx, id, "Input.dispatchMouseEvent", map[string]any{
		"type": "mousePressed", "x": x, "y": y, "button": "left", "buttons": 1, "clickCount": 1,
	})
	// A cancelled call may already have pressed the button. Always make a
	// bounded attempt to release it, even if the acknowledgement was lost.
	release, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_, releaseErr := c.call(release, id, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseReleased", "x": x, "y": y, "button": "left", "buttons": 0, "clickCount": 1,
	})
	if pressErr != nil {
		return pressErr
	}
	return releaseErr
}
