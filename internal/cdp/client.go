// Package cdp drives a Chromium/Chrome instance that was started with
// --remote-debugging-port. It talks to the /json HTTP endpoints for target
// management and to each page's DevTools websocket for everything else.
//
// The package never launches or connects to a browser on its own: if nothing
// listens on the port, every call fails fast (see Available).
package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ErrNoTab is returned when no page tab exists or matches a lookup.
var ErrNoTab = errors.New("cdp: no matching page tab")

// ErrNoFocusedTab means that exactly one visible, focused page could not be confirmed.
var ErrNoFocusedTab = errors.New("cdp: no uniquely focused, visible page")

// defaultTimeout applies to calls whose context has no deadline.
const defaultTimeout = 3 * time.Second

// Tab is a page target as reported by /json/list.
type Tab struct {
	ID                   string `json:"id"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// Element is an interactive element found by Elements. Index is the value
// stored in the element's data-omadive-idx attribute and is what ClickElement and
// TypeInto take. X, Y, W, H are CSS pixels relative to the viewport.
type Element struct {
	Index int     `json:"index"`
	Role  string  `json:"role"`
	Name  string  `json:"name"`
	Tag   string  `json:"tag"`
	Href  string  `json:"href,omitempty"`
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	W     float64 `json:"w"`
	H     float64 `json:"h"`
}

// Client talks to one DevTools endpoint on 127.0.0.1:<port>.
type Client struct {
	port int
	base string
	hc   *http.Client

	mu   sync.Mutex
	pool map[string]*conn // tab id -> websocket, guarded by mu
}

// New returns a client for the DevTools endpoint on 127.0.0.1:port. It does
// not touch the network.
func New(port int) *Client {
	return &Client{
		port: port,
		base: fmt.Sprintf("http://127.0.0.1:%d", port),
		hc:   &http.Client{},
		pool: map[string]*conn{},
	}
}

// Available reports whether a DevTools endpoint answers on the port. It gives
// up after about 150 ms, so it is safe to call on every turn.
func (c *Client) Available(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	_, err := c.httpDo(ctx, http.MethodGet, "/json/version")
	return err == nil
}

// Tabs lists page targets (service workers, iframes and the like are skipped).
func (c *Client) Tabs(ctx context.Context) ([]Tab, error) {
	var all []struct {
		Tab
		Type string `json:"type"`
	}
	body, err := c.httpDo(ctx, http.MethodGet, "/json/list")
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, &all); err != nil {
		return nil, fmt.Errorf("cdp: decode /json/list: %w", err)
	}
	tabs := make([]Tab, 0, len(all))
	for _, t := range all {
		if t.Type == "page" {
			tabs = append(tabs, t.Tab)
		}
	}
	return tabs, nil
}

// ActiveTab returns the page the user is most likely looking at. Pages are
// probed concurrently: a focused page beats a visible one, and ties go to the
// first page in /json/list order. If no probe answers, the first page wins.
func (c *Client) ActiveTab(ctx context.Context) (*Tab, error) {
	return c.selectTab(ctx, false)
}

// FocusedTab requires a single page with both visibility and document focus.
// Use it for actions that must never fall back to a background tab.
func (c *Client) FocusedTab(ctx context.Context) (*Tab, error) {
	return c.selectTab(ctx, true)
}

func (c *Client) selectTab(ctx context.Context, requireFocus bool) (*Tab, error) {
	tabs, err := c.Tabs(ctx)
	if err != nil {
		return nil, err
	}
	if len(tabs) == 0 {
		if requireFocus {
			return nil, ErrNoFocusedTab
		}
		return nil, ErrNoTab
	}

	const probe = `[document.visibilityState === 'visible', document.hasFocus()]`
	scores := make([]int, len(tabs))
	var wg sync.WaitGroup
	for i := range tabs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			pctx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			raw, err := c.Eval(pctx, tabs[i].ID, probe)
			if err != nil {
				return
			}
			var st [2]bool
			if json.Unmarshal([]byte(raw), &st) != nil {
				return
			}
			switch {
			case st[1] && st[0]:
				scores[i] = 3
			case st[1]:
				scores[i] = 2
			case st[0]:
				scores[i] = 1
			}
		}(i)
	}
	wg.Wait()

	best, focused := 0, 0
	for i := range tabs {
		if scores[i] == 3 {
			focused++
		}
		if scores[i] > scores[best] {
			best = i
		}
	}
	if requireFocus && focused != 1 {
		return nil, ErrNoFocusedTab
	}
	t := tabs[best]
	return &t, nil
}

// Activate brings a tab to the front (GET /json/activate/<id>).
func (c *Client) Activate(ctx context.Context, id string) error {
	_, err := c.httpDo(ctx, http.MethodGet, "/json/activate/"+id)
	return err
}

// NewTab opens a new tab at url (PUT /json/new?<url>). An empty url opens
// about:blank.
func (c *Client) NewTab(ctx context.Context, rawURL string) (*Tab, error) {
	if rawURL == "" {
		rawURL = "about:blank"
	}
	body, err := c.httpDo(ctx, http.MethodPut, "/json/new?"+rawURL)
	if err != nil {
		return nil, err
	}
	var t Tab
	if err := json.Unmarshal(body, &t); err != nil {
		return nil, fmt.Errorf("cdp: decode /json/new: %w", err)
	}
	return &t, nil
}

// FindTab returns the first page whose host equals host or ends with "."+host.
// A leading "www." is ignored on both sides. It returns ErrNoTab (wrapped)
// when nothing matches.
func (c *Client) FindTab(ctx context.Context, host string) (*Tab, error) {
	want := normalizeHost(host)
	tabs, err := c.Tabs(ctx)
	if err != nil {
		return nil, err
	}
	for i := range tabs {
		u, err := url.Parse(tabs[i].URL)
		if err != nil {
			continue
		}
		h := normalizeHost(u.Hostname())
		if h == "" || want == "" {
			continue
		}
		if h == want || strings.HasSuffix(h, "."+want) {
			t := tabs[i]
			return &t, nil
		}
	}
	return nil, fmt.Errorf("cdp: no tab for host %q: %w", host, ErrNoTab)
}

// Close drops every pooled websocket. The client stays usable afterwards.
func (c *Client) Close() {
	c.mu.Lock()
	conns := make([]*conn, 0, len(c.pool))
	for id, cn := range c.pool {
		conns = append(conns, cn)
		delete(c.pool, id)
	}
	c.mu.Unlock()
	for _, cn := range conns {
		cn.close()
	}
}

// poolSize reports how many websockets are pooled (used by tests).
func (c *Client) poolSize() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pool)
}

// httpDo performs a request against the /json endpoints and returns the body.
// Non-2xx responses are errors.
func (c *Client) httpDo(ctx context.Context, method, target string) ([]byte, error) {
	ctx, cancel := withDefaultTimeout(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.base+target, nil)
	if err != nil {
		return nil, fmt.Errorf("cdp: %s %s: %w", method, target, err)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cdp: %s %s: %w", method, target, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("cdp: %s %s: read: %w", method, target, err)
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("cdp: %s %s: HTTP %d: %s", method, target, resp.StatusCode, body)
	}
	return body, nil
}

func withDefaultTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, defaultTimeout)
}

func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	return strings.TrimPrefix(h, "www.")
}
