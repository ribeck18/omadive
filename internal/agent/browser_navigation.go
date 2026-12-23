package agent

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
)

var errBrowserFocus = errors.New("requested browser window lost focus. Restore its focus before continuing")

// A page load changes the title. A different window of the same profile
// often has the same PID and class, so compare the Hyprland address too.
func sameBrowserWindow(want, got *hypr.Window) bool {
	return got != nil && got.Address != "" && got.Address == want.Address && got.PID == want.PID && got.Class == want.Class
}

// These operations target a web browser. A non-web scheme such as mailto:
// can transfer the request to a different application.
func browserDestination(raw string) (string, error) {
	if raw == "about:blank" {
		return raw, nil
	}
	target, err := normalizeURL(raw)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.Hostname() == "" || strings.HasPrefix(u.Host, "-") || strings.HasSuffix(u.Host, ":") {
		return "", errors.New("browser needs an HTTP or HTTPS URL")
	}
	return target, nil
}

// Match the browser's top-level window, excluding site-specific app windows
// (e.g. chrome-<host>_<path>-<profile>) which have no address bar.
func hasAddressBar(w *hypr.Window) bool {
	if w == nil || w.Address == "" {
		return false
	}
	switch strings.ToLower(w.Class) {
	case "chromium", "org.chromium.chromium", "chrome", "google-chrome", "google-chrome-stable", "com.google.chrome",
		"brave", "brave-browser", "brave-origin", "com.brave.browser", "microsoft-edge", "microsoft-edge-stable",
		"firefox", "firefox-esr", "org.mozilla.firefox", "zen", "zen-browser", "ladybird", "org.ladybird.ladybird",
		"vivaldi", "vivaldi-stable", "helium":
		return true
	}
	return false
}

func (h *Hands) newBrowserWindow(ctx context.Context, a Action) (string, error) {
	result, _, err := h.launchBrowserWindow(ctx, a)
	return result, err
}

func (h *Hands) launchBrowserWindow(ctx context.Context, a Action) (string, *hypr.Window, error) {
	// Firefox requires an argument to --new-window. Omarchy passes these
	// arguments through to whichever browser the user has configured.
	target := "about:blank"
	if a.URL != "" {
		var err error
		target, err = browserDestination(a.URL)
		if err != nil {
			return "", nil, err
		}
	}

	// The launcher can briefly focus an existing window before the new
	// one appears. Don't let a following navigate action target that one.
	existing := make(map[string]bool)
	if h.Windows != nil {
		windows, err := h.Windows()
		if err != nil {
			return "", nil, fmt.Errorf("list windows before launch: %w", err)
		}
		for _, w := range windows {
			existing[w.Address] = true
		}
	} else if h.FocusedWindow != nil {
		w, err := h.FocusedWindow()
		if err != nil {
			return "", nil, err
		}
		if w != nil {
			existing[w.Address] = true
		}
	}
	args := []string{"--new-window", target}
	if a.privateBrowser {
		args = []string{"--private", target}
	}
	if err := h.startWindow(ctx, "", "omarchy-launch-browser", args...); err != nil {
		return "", nil, err
	}
	if h.FocusedWindow == nil {
		return "requested new browser window", nil, nil
	}
	deadline := time.Now().Add(4 * time.Second)
	for delay := 10 * time.Millisecond; time.Now().Before(deadline); delay = min(delay*2, 100*time.Millisecond) {
		if err := context.Cause(ctx); err != nil {
			return "", nil, err
		}
		w, err := h.FocusedWindow()
		if err == nil && hasAddressBar(w) && !existing[w.Address] {
			confirmed := *w
			return "new browser window focused", &confirmed, nil
		}
		sleepCtx(ctx, delay)
	}
	return "", nil, errors.New("browser launch requested but new window focus unconfirmed. Inspect the screen before retrying")
}

// The active browser may use a different profile or process than the CDP
// endpoint. When Hyprland can identify it, use its own address bar. Never
// fall back to xdg-open, creating a tab or navigating a background page.
func (h *Hands) navigateFocused(ctx context.Context, a Action, keys Keyboard, typeText func(context.Context, string) error) (string, error) {
	target, err := browserDestination(a.URL)
	if err != nil {
		return "", err
	}
	if h.FocusedWindow == nil {
		if a.browserWindow != nil {
			return "", errBrowserFocus
		}
		bctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		tab, err := h.activeTab(bctx, true)
		if err != nil {
			return "", err
		}
		return "navigated", h.Browser.Navigate(bctx, tab, target)
	}
	if keys == nil || typeText == nil {
		return "", errors.New("browser navigation requires keyboard input")
	}
	w, err := h.FocusedWindow()
	if err != nil || !hasAddressBar(w) {
		return "", errors.New("no full browser window focused")
	}
	initial := *w
	if a.browserWindow != nil && !sameBrowserWindow(a.browserWindow, &initial) {
		return "", errBrowserFocus
	}
	stillFocused := func() error {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		now, err := h.FocusedWindow()
		if err != nil || !sameBrowserWindow(&initial, now) || now.Title != initial.Title {
			return errors.New("browser focus changed during navigation")
		}
		return context.Cause(ctx)
	}
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	if err := keys.Combo("ctrl+l"); err != nil {
		return "", err
	}
	// uinput and wtype use separate queues. Allow the address-bar shortcut
	// to reach the browser before handing over to the text input device.
	sleepCtx(ctx, 12*time.Millisecond)
	if err := stillFocused(); err != nil {
		return "", err
	}
	if err := typeText(ctx, target); err != nil {
		return "", err
	}
	if err := stillFocused(); err != nil {
		return "", err
	}
	if err := keys.Combo("Return"); err != nil {
		return "", err
	}
	return "requested navigation in focused tab", nil
}
