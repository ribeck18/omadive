package agent

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ribeck18/omadive/internal/accessibility"
	"github.com/ribeck18/omadive/internal/cdp"
	"github.com/ribeck18/omadive/internal/hypr"
)

// A task owns one selection. Hands also retains a short list of recent
// destinations across speech turns. Titles can change without a tab switch.
type tabSelection struct {
	target     string
	cdpID      string
	native     string
	window     hypr.Window
	opened     time.Time
	afterClick bool
}

type browserTabs struct {
	mu     sync.Mutex
	recent [16]tabSelection
	next   int
}

func (b *browserTabs) rememberTarget(target, id string) {
	b.remember(tabSelection{target: target, cdpID: id})
}

func (b *browserTabs) remember(s tabSelection) {
	if s.target == "" || s.native == "" && s.cdpID == "" && s.opened.IsZero() {
		return
	}
	s.target = tabKey(s.target)
	b.mu.Lock()
	defer b.mu.Unlock()
	for i, old := range b.recent {
		// A reused tab can no longer stand for its old destination.
		if old.target == s.target || s.cdpID != "" && old.cdpID == s.cdpID || s.native != "" && old.native == s.native {
			b.recent[i] = tabSelection{}
		}
	}
	b.recent[b.next] = s
	b.next = (b.next + 1) % len(b.recent)
}

func (b *browserTabs) lookup(target string) tabSelection {
	target = tabKey(target)
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, s := range b.recent {
		if s.target == target {
			return s
		}
	}
	return tabSelection{}
}

func tabKey(target string) string {
	if u, err := url.Parse(target); err == nil && u.Path == "/" {
		u.Path = ""
		return u.String()
	}
	return target
}

// A successful lookup owns the operation, even on activation failure.
// Falling back to xdg-open after a partial success would duplicate the tab.
func (h *Hands) reuseBrowserTab(ctx context.Context, target string) (string, bool, error) {
	previous := h.tabs.lookup(target)
	if h.Browser != nil && h.Browser.Available(ctx) {
		check, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		t, navigate, err := h.Browser.DestinationTab(check, target, previous.cdpID)
		if errors.Is(err, cdp.ErrNoTab) {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		if err := h.Browser.Activate(check, t.ID); err != nil {
			return "", true, err
		}
		h.tabID = t.ID
		if navigate {
			if err := h.Browser.Navigate(check, t.ID, target); err != nil {
				return "", true, err
			}
		}
		h.tabs.rememberTarget(target, t.ID)
		return "selected existing browser tab", true, nil
	}

	if h.FocusedWindow == nil || previous.window.Address == "" {
		return "", false, nil
	}
	w, err := h.FocusedWindow()
	if err != nil {
		return "", false, nil
	}
	if !sameBrowserWindow(&previous.window, w) {
		if previous.native == "" || h.focusTabWindow(ctx, &previous.window) != nil {
			return "", false, nil
		}
		w = &previous.window // a native identity is required for cross-window reuse
	}
	if previous.native != "" {
		if _, err := accessibility.SelectTab(ctx, w.PID, previous.native); err == nil {
			// The browser can retain its accessibility object while the
			// user manually navigates it to an unrelated website.
			current := accessibility.DocumentURL(ctx, w.PID)
			if current != "" && matchesDestination(target, current) {
				return "selected existing browser tab", true, nil
			}
			if current == "" {
				if now, err := h.FocusedWindow(); err == nil && sameBrowserWindow(&previous.window, now) && now.Title != "" && now.Title == previous.window.Title {
					return "selected existing browser tab", true, nil
				}
			}
		}
	}
	if previous.native == "" && w.Title != "" && previous.window.Title == w.Title && time.Since(previous.opened) < 30*time.Second {
		return "requested page already visible", true, nil
	}
	return "", false, nil
}

// xdg-open returns before Chromium creates the tab. Avoid pinning the old
// active tab or navigating an unrelated page, even in the same window.
func (h *Hands) openBrowserURL(ctx context.Context, target string) error {
	var before hypr.Window
	if h.FocusedWindow != nil {
		if w, err := h.FocusedWindow(); err == nil && w != nil {
			before = *w
		}
	}
	if err := h.startWindow(ctx, "", "xdg-open", target); err != nil || h.FocusedWindow == nil {
		return err
	}
	deadline := time.Now().Add(250 * time.Millisecond)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		w, err := h.FocusedWindow()
		if err == nil && hasAddressBar(w) && (!sameBrowserWindow(&before, w) || w.Title != before.Title) {
			h.tabs.remember(tabSelection{target: target, window: *w, opened: time.Now()})
			break
		}
		sleepCtx(ctx, 15*time.Millisecond)
	}
	return ctx.Err()
}

func (d *desktopRequest) trackBrowserTab(ctx context.Context, h *Hands, a Action) {
	switch a.Op {
	case "open_url", "browser_navigate", "browser_new_window":
	case "click", "browser_click":
		// A tab strip click or a link can intentionally change the page.
		// Bind the new selection at the next observation, after the UI updates.
		d.browserTab.afterClick = d.browserWindow != nil || d.destination.URL != ""
		return
	default:
		return
	}
	target, _ := browserDestination(a.URL)
	if a.Op == "browser_new_window" && a.URL == "" {
		target = "about:blank"
	}
	d.browserTab = tabSelection{target: target, opened: time.Now()}
	if a.Op == "open_url" {
		d.browserTab = h.tabs.lookup(target)
		if d.browserTab.target == "" {
			return
		}
	}
	if h.FocusedWindow == nil {
		return
	}
	w, err := h.FocusedWindow()
	if err != nil || !hasAddressBar(w) || d.verifyBrowserWindow(w) != nil {
		return
	}
	confirmed := *w
	d.browserWindow = &confirmed
	d.browserTab.window = confirmed
	if d.browserTab.cdpID == "" && h.Browser != nil && browserWindow(w) && h.Browser.Available(ctx) {
		check, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		if t, err := h.Browser.FocusedTab(check); err == nil {
			d.browserTab.cdpID = t.ID
			if target == "" {
				d.browserTab.target = t.URL
			}
		}
	}
	if d.browserTab.cdpID == "" && w.PID > 0 {
		d.browserTab.native, _ = accessibility.SelectTab(ctx, w.PID, "")
	}
	// The address bar returns before the page loads. Do not associate
	// the previous page's title with this destination.
	titlePending := a.Op == "browser_navigate" && (d.origin == nil || d.origin.Title == w.Title)
	if target != "" && (!titlePending || d.browserTab.native != "" || d.browserTab.cdpID != "") {
		h.tabs.remember(d.browserTab)
	}
}

// A pause can split "open a browser … and go to my inbox" at a speech
// boundary. Only fill a blank page we just opened in the focused window.
func (h *Hands) focusedBlank() *hypr.Window {
	blank := h.tabs.lookup("about:blank")
	if h.FocusedWindow == nil || blank.window.Address == "" || time.Since(blank.opened) > 30*time.Second {
		return nil
	}
	w, err := h.FocusedWindow()
	if err != nil || !sameBrowserWindow(&blank.window, w) {
		return nil
	}
	if title := strings.Fields(w.Title); len(title) == 0 || title[0] != "about:blank" {
		return nil
	}
	confirmed := *w
	return &confirmed
}

func sameBrowserSite(target, current string) bool {
	want, err := url.Parse(target)
	if err != nil || want.Host == "" {
		return false
	}
	got, err := url.Parse(current)
	return err == nil && got.Scheme == want.Scheme && got.Host == want.Host
}

func matchesDestination(target, current string) bool {
	if !sameBrowserSite(target, current) {
		return false
	}
	want, _ := url.Parse(target)
	root := (want.Path == "" || want.Path == "/") && want.RawQuery == "" && want.Fragment == ""
	return root || tabKey(target) == tabKey(current)
}

// Wait until the next operation to observe the effect of a click. A form
// opening on the same site must not discard the destination and replay a
// launch. A new tab or site must let the model navigate back.
func (d *desktopRequest) reconcileBrowserTab(ctx context.Context, h *Hands, a Action) {
	if !d.browserTab.afterClick || a.Op == "wait" || switchesTab(a) || switchesWindow(a) {
		return
	}
	d.browserTab.afterClick = false
	before := d.browserTab
	d.browserWindow = nil
	d.trackBrowserTab(ctx, h, Action{Op: "browser_navigate"})
	now := d.browserTab
	if now.native != "" && before.native == now.native {
		now.target = accessibility.DocumentURL(ctx, now.window.PID)
	}
	tabChanged := !sameBrowserWindow(&before.window, &now.window) ||
		before.cdpID != "" && now.cdpID != "" && before.cdpID != now.cdpID ||
		before.native != "" && now.native != "" && before.native != now.native
	siteChanged := now.target != "" && before.target != "" && !sameBrowserSite(before.target, now.target)
	if now.target == "" && before.window.Title != "" && now.window.Title != before.window.Title {
		// No location API. A changed title is a hint that the destination
		// needs checking. Leave the next explicit navigation available.
		siteChanged = true
	}
	if !tabChanged && !siteChanged {
		d.browserTab = before
		return
	}
	d.forgetDestination()
	if tabChanged && a.Op == "open_url" {
		// Let URL lookup find the old tab instead of overwriting the new one.
		d.browserWindow, d.browserTab = nil, tabSelection{}
	}
}

// Re-select the task's tab before a dependent step. A deliberate switch
// replaces the selection instead of fighting the shortcut. If a tab has
// gone away, release its stale identity so the model can choose another.
func (d *desktopRequest) ensureBrowserFocus(ctx context.Context, h *Hands, a Action) error {
	if a.Op == "browser_new_window" || a.Op == "wait" || switchesWindow(a) {
		return nil
	}
	if err := d.checkBrowserFocus(h, a); err != nil {
		if focusErr := h.focusTabWindow(ctx, d.browserWindow); focusErr != nil {
			if errors.Is(focusErr, errBrowserClosed) {
				d.browserWindow, d.browserTab = nil, tabSelection{}
				d.forgetDestination()
			}
			return focusErr
		}
	}
	if switchesTab(a) {
		return nil
	}
	if d.browserWindow != nil && d.browserTab == (tabSelection{}) {
		d.trackBrowserTab(ctx, h, Action{Op: "browser_navigate"})
		return ctx.Err()
	}
	if a.Op == "click" && d.browserWindow != nil && h.FocusedWindow != nil {
		if w, err := h.FocusedWindow(); err == nil && sameBrowserWindow(d.browserWindow, w) {
			d.browserTab.window = *w
			h.tabs.remember(d.browserTab)
		}
	}
	s := d.browserTab
	if s.cdpID != "" && h.Browser != nil {
		check, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
		defer cancel()
		// document.hasFocus() is false during address bar / toolbar input.
		// Reactivating a visible tab would steal that input.
		visible, err := h.Browser.Eval(check, s.cdpID, "document.visibilityState === 'visible'")
		if err == nil && visible == "true" {
			return nil
		}
		if err := h.Browser.Activate(check, s.cdpID); err != nil {
			d.browserTab = tabSelection{}
			d.forgetDestination()
			return fmt.Errorf("cannot restore tab, inspect the screen or select another tab: %w", err)
		}
		return d.checkBrowserFocus(h, a)
	}
	if s.native != "" {
		if _, err := accessibility.SelectTab(ctx, s.window.PID, s.native); err != nil {
			d.browserTab = tabSelection{}
			d.forgetDestination()
			return fmt.Errorf("browser tab unavailable, select another tab or retry: %w", err)
		}
	}
	return ctx.Err()
}

var errBrowserClosed = errors.New("browser window is closed, select a new destination or retry")

func (h *Hands) focusTabWindow(ctx context.Context, want *hypr.Window) error {
	if h.Windows == nil || h.Run == nil || h.FocusedWindow == nil || want == nil {
		return errBrowserFocus
	}
	windows, err := h.Windows()
	if err != nil {
		return err
	}
	for _, w := range windows {
		if !sameBrowserWindow(want, &w) {
			continue
		}
		for _, args := range [][]string{
			{"dispatch", fmt.Sprintf("hl.dsp.focus({window=%q})", "address:"+w.Address)},
			{"dispatch", "focuswindow", "address:" + w.Address},
		} {
			if _, err := h.Run(ctx, "hyprctl", args...); err != nil {
				continue
			}
			if active, err := h.FocusedWindow(); err == nil && sameBrowserWindow(want, active) {
				return nil
			}
		}
		return errBrowserFocus
	}
	return errBrowserClosed
}
