package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"net/url"
	"strings"
)

var (
	ErrLabelNotFound  = errors.New("cdp: no visible, enabled control with that label")
	ErrLabelAmbiguous = errors.New("cdp: multiple visible controls with that label")
	ErrLabelBlocked   = errors.New("cdp: labelled control is obstructed")
	ErrLabelChanged   = errors.New("cdp: page or target changed before click")
)

// ClickLabel uses a trusted mouse click on one exact label in the focused
// page. It ignores case and whitespace differences. No background tabs,
// scrolling, partial matches or guessed coordinates are used.
func (c *Client) ClickLabel(ctx context.Context, label string) error {
	return c.ClickLabelOnHost(ctx, label, "")
}

// ClickLabelOnHost also verifies the destination of a preceding launch.
// A tab opening in the background cannot redirect a click to another site.
func (c *Client) ClickLabelOnHost(ctx context.Context, label, host string) error {
	if strings.TrimSpace(label) == "" {
		return ErrLabelNotFound
	}
	tab, err := c.FocusedTab(ctx)
	if err != nil {
		return err
	}
	if host != "" {
		u, err := url.Parse(tab.URL)
		if err != nil || normalizeHost(u.Hostname()) != normalizeHost(host) {
			return ErrLabelNotFound
		}
	}
	target, err := json.Marshal(map[string]string{"url": tab.URL, "label": label})
	if err != nil {
		return err
	}
	js := strings.Replace(findLabelJS, "__TARGET__", string(target), 1)
	point, err := c.labelPoint(ctx, tab.ID, js)
	if err != nil {
		return err
	}
	return c.clickAt(ctx, tab.ID, float64(point.X), float64(point.Y), func() error {
		// Hover can open a menu, shift layout or remove the target. Recheck
		// the actual hit at the pointer before pressing the mouse button.
		now, err := c.labelPoint(ctx, tab.ID, js)
		if err != nil {
			return err
		}
		if point != now {
			return ErrLabelChanged
		}
		return nil
	})
}

func (c *Client) labelPoint(ctx context.Context, id, js string) (image.Point, error) {
	raw, err := c.Eval(ctx, id, js)
	if err != nil {
		return image.Point{}, err
	}
	var r struct {
		X, Y  *int
		Error string
	}
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return image.Point{}, fmt.Errorf("cdp: decode label result: %w", err)
	}
	switch r.Error {
	case "focus":
		return image.Point{}, ErrNoFocusedTab
	case "missing":
		return image.Point{}, ErrLabelNotFound
	case "ambiguous":
		return image.Point{}, ErrLabelAmbiguous
	case "blocked":
		return image.Point{}, ErrLabelBlocked
	case "changed":
		return image.Point{}, ErrLabelChanged
	}
	if r.Error != "" || r.X == nil || r.Y == nil {
		return image.Point{}, errors.New("cdp: invalid label result")
	}
	return image.Pt(*r.X, *r.Y), nil
}
