package cdp

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// defaultElementLimit caps Elements when the caller passes limit <= 0.
const defaultElementLimit = 150

// Navigate loads url in the tab with Page.navigate. It returns once the
// browser accepts the navigation, not when the page has finished loading.
func (c *Client) Navigate(ctx context.Context, id, url string) error {
	raw, err := c.call(ctx, id, "Page.navigate", map[string]any{"url": url})
	if err != nil {
		return err
	}
	var r struct {
		ErrorText string `json:"errorText"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("cdp Page.navigate: decode: %w", err)
	}
	if r.ErrorText != "" {
		return fmt.Errorf("navigate %s: %s", url, r.ErrorText)
	}
	return nil
}

// Eval evaluates js in the tab (awaiting promises) and returns the result
// JSON-encoded. A JS exception is returned as an error with its message.
// undefined is reported as "null".
func (c *Client) Eval(ctx context.Context, id, js string) (string, error) {
	raw, err := c.call(ctx, id, "Runtime.evaluate", map[string]any{
		"expression":    js,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	if err != nil {
		return "", err
	}
	var r struct {
		Result struct {
			Type                string          `json:"type"`
			Value               json.RawMessage `json:"value"`
			UnserializableValue string          `json:"unserializableValue"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text      string `json:"text"`
			Exception *struct {
				Description string `json:"description"`
			} `json:"exception"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", fmt.Errorf("cdp Runtime.evaluate: decode: %w", err)
	}
	if ed := r.ExceptionDetails; ed != nil {
		msg := ed.Text
		if ed.Exception != nil && ed.Exception.Description != "" {
			msg = ed.Exception.Description
		}
		return "", fmt.Errorf("js exception: %s", strings.TrimSpace(msg))
	}
	switch {
	case r.Result.UnserializableValue != "":
		return r.Result.UnserializableValue, nil // NaN, Infinity, -0
	case len(r.Result.Value) > 0:
		return string(r.Result.Value), nil
	default:
		return "null", nil // undefined, or no value
	}
}

// Elements lists visible interactive elements in the tab, top to bottom,
// capped at limit (default 150). It also stamps each returned element with
// data-omadive-idx=<Index>, so a later ClickElement or TypeInto uses the same
// numbering until the next Elements call.
func (c *Client) Elements(ctx context.Context, id string, limit int) ([]Element, error) {
	if limit <= 0 {
		limit = defaultElementLimit
	}
	js := strings.Replace(elementsJS, "__LIMIT__", strconv.Itoa(limit), 1)
	s, err := c.Eval(ctx, id, js)
	if err != nil {
		return nil, fmt.Errorf("elements: %w", err)
	}
	var els []Element
	if err := json.Unmarshal([]byte(s), &els); err != nil {
		return nil, fmt.Errorf("elements: decode: %w", err)
	}
	return els, nil
}

// ClickElement scrolls the element into view and clicks its centre with real
// mouse events. If the element has no box, it falls back to el.click().
func (c *Client) ClickElement(ctx context.Context, id string, elem int) error {
	if elem < 0 {
		return fmt.Errorf("click: invalid element index %d", elem)
	}
	s, err := c.Eval(ctx, id, strings.Replace(prepClickJS, "__SEL__", selector(elem), 1))
	if err != nil {
		return fmt.Errorf("click %d: %w", elem, err)
	}
	var box struct {
		Found bool    `json:"found"`
		X     float64 `json:"x"`
		Y     float64 `json:"y"`
		W     float64 `json:"w"`
		H     float64 `json:"h"`
	}
	if err := json.Unmarshal([]byte(s), &box); err != nil {
		return fmt.Errorf("click %d: decode: %w", elem, err)
	}
	if !box.Found {
		return fmt.Errorf("click: element %d not found; call Elements again", elem)
	}
	if box.W <= 0 || box.H <= 0 {
		_, err := c.Eval(ctx, id, strings.Replace(domClickJS, "__SEL__", selector(elem), 1))
		if err != nil {
			return fmt.Errorf("click %d: %w", elem, err)
		}
		return nil
	}
	x, y := box.X+box.W/2, box.Y+box.H/2
	steps := []map[string]any{
		{"type": "mouseMoved", "x": x, "y": y},
		{"type": "mousePressed", "x": x, "y": y, "button": "left", "buttons": 1, "clickCount": 1},
		{"type": "mouseReleased", "x": x, "y": y, "button": "left", "buttons": 0, "clickCount": 1},
	}
	for _, ev := range steps {
		if _, err := c.call(ctx, id, "Input.dispatchMouseEvent", ev); err != nil {
			return fmt.Errorf("click %d: %w", elem, err)
		}
	}
	return nil
}

// TypeInto clicks the element (which focuses it), clears its current text
// for input, textarea and contenteditable elements, and inserts text. With
// submit it then presses Enter, which submits an enclosing form.
func (c *Client) TypeInto(ctx context.Context, id string, elem int, text string, submit bool) error {
	if err := c.ClickElement(ctx, id, elem); err != nil {
		return err
	}
	s, err := c.Eval(ctx, id, strings.Replace(clearJS, "__SEL__", selector(elem), 1))
	if err != nil {
		return fmt.Errorf("type %d: %w", elem, err)
	}
	if s != "true" {
		return fmt.Errorf("type: element %d not found; call Elements again", elem)
	}
	if text != "" {
		if _, err := c.call(ctx, id, "Input.insertText", map[string]any{"text": text}); err != nil {
			return fmt.Errorf("type %d: %w", elem, err)
		}
	}
	if submit {
		enter := []map[string]any{
			// keyDown carries no text so the char event is the only keypress;
			// with text on both, Chrome submits the form twice.
			{"type": "keyDown", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13},
			{"type": "char", "key": "Enter", "code": "Enter", "text": "\r", "unmodifiedText": "\r", "windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13},
			{"type": "keyUp", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13, "nativeVirtualKeyCode": 13},
		}
		for _, ev := range enter {
			if _, err := c.call(ctx, id, "Input.dispatchKeyEvent", ev); err != nil {
				return fmt.Errorf("type %d: submit: %w", elem, err)
			}
		}
	}
	return nil
}

func selector(idx int) string {
	return fmt.Sprintf(`[data-omadive-idx="%d"]`, idx)
}
