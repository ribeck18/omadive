package agent

import (
	"context"
	"slices"
	"strings"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
)

func (d *desktopRequest) verifyBrowserWindow(w *hypr.Window) error {
	if d.browserWindow != nil && !sameBrowserWindow(d.browserWindow, w) {
		return errBrowserFocus
	}
	return nil
}

func (d *desktopRequest) checkBrowserFocus(h *Hands, a Action) error {
	if d.browserWindow == nil || a.Op == "browser_new_window" || switchesWindow(a) {
		return nil
	}
	if h.FocusedWindow == nil {
		return errBrowserFocus
	}
	w, err := h.FocusedWindow()
	if err != nil {
		return errBrowserFocus
	}
	return d.verifyBrowserWindow(w)
}

// Capture the exact observation that confirmed the new window. A second
// ActiveWindow call here could silently select a different browser.
func (d *desktopRequest) execBrowser(ctx context.Context, h *Hands, a Action) (string, error) {
	result, w, err := h.launchBrowserWindow(ctx, a)
	if err != nil || w == nil {
		return result, err
	}
	d.browserWindow = w
	result = "New browser window focused. URL actions now stay in this window."
	if a.URL == "" {
		result += " Use browser navigate to load the destination."
	}
	return result, nil
}

func (d *desktopRequest) updateBrowserFocus(a Action, origin *hypr.Window) {
	if switchesWindow(a) || switchesTab(a) {
		d.browserTab = tabSelection{}
	}
	if switchesWindow(a) {
		d.browserWindow = nil
	} else if a.Op == "browser_navigate" && d.browserWindow == nil && a.focusedOnly && hasAddressBar(origin) {
		confirmed := *origin
		d.browserWindow = &confirmed
	}
}

// Explicit tab changes hand control to the newly selected tab. In particular
// a retry after Ctrl+Tab must not reactivate the tab we just left.
func switchesTab(a Action) bool {
	if a.Op != "key" {
		return false
	}
	codes, err := input.ParseCombo(a.Keys)
	if err != nil || len(codes) < 2 {
		return false
	}
	has := func(name string) bool {
		code, err := input.KeyCode(name)
		return err == nil && slices.Contains(codes, code)
	}
	if !has("ctrl") && !has("ctrl_r") {
		return false
	}
	for _, key := range []string{"tab", "t", "w", "pageup", "pagedown", "1", "2", "3", "4", "5", "6", "7", "8", "9"} {
		if has(key) {
			return true
		}
	}
	return false
}

// Only explicit changes of application or workspace release the pin.
// Browser shortcuts such as Ctrl+L, Ctrl+Tab and Return keep the same window.
func switchesWindow(a Action) bool {
	switch a.Op {
	case "launch":
		return true
	case "omarchy":
		route := strings.TrimPrefix(strings.Join(strings.Fields(routeKey(a.Command)), " "), "omarchy ") + " "
		return strings.HasPrefix(route, "launch ") || strings.HasPrefix(route, "hyprland focus ") || strings.HasPrefix(route, "menu ")
	case "key":
		codes, err := input.ParseCombo(a.Keys)
		if err != nil || len(codes) < 2 {
			return false
		}
		has := func(name string) bool {
			code, _ := input.KeyCode(name)
			return slices.Contains(codes, code)
		}
		if has("tab") && (has("alt") || has("alt_r")) {
			return true
		}
		if !has("super") && !has("super_r") {
			return false
		}
		// Omarchy application, launcher, directional and workspace shortcuts.
		for _, key := range []string{"shift", "shift_r", "return", "space", "tab", "left", "right", "up", "down",
			"0", "1", "2", "3", "4", "5", "6", "7", "8", "9"} {
			if has(key) {
				return true
			}
		}
	}
	return false
}
