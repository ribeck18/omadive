package cdp

import (
	"context"
	"encoding/json"
	"fmt"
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
	steps := []map[string]any{
		{"type": "mouseMoved", "x": x, "y": y},
		{"type": "mousePressed", "x": x, "y": y, "button": "left", "buttons": 1, "clickCount": 1},
		{"type": "mouseReleased", "x": x, "y": y, "button": "left", "buttons": 0, "clickCount": 1},
	}
	for _, ev := range steps {
		if _, err := c.call(ctx, id, "Input.dispatchMouseEvent", ev); err != nil {
			return err
		}
	}
	return nil
}
