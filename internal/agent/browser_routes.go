package agent

import (
	"fmt"
	"strings"
)

// Omarchy passes every positional argument to the browser. A model's
// "launch browser app https://..." opens both https://app/ and the requested
// URL unless the stray word is removed before dispatch.
func browserLaunchArgs(args []string) (Action, error) {
	a := Action{Op: "open_url"}
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "--private", "--incognito":
			a.privateBrowser = true
			a.Op = "browser_new_window"
		case "--new-window":
			a.Op = "browser_new_window"
		default:
			// An explicit --app=URL asks for a standalone web app.
			if len(args) == 1 && strings.HasPrefix(args[0], "--app=") && a.Op == "open_url" {
				if _, err := browserDestination(strings.TrimPrefix(args[0], "--app=")); err != nil {
					return Action{}, err
				}
				return Action{Op: "omarchy"}, nil
			}
			return Action{}, fmt.Errorf("use open_url with one URL or browser new_window")
		}
		args = args[1:]
	}
	if len(args) == 0 {
		a.Op = "browser_new_window"
		return a, nil
	}
	if len(args) == 2 && strings.EqualFold(args[0], "app") {
		args = args[1:]
	}
	if len(args) != 1 {
		return Action{}, fmt.Errorf("launch browser takes one destination at a time, use open_url")
	}
	raw := strings.TrimSpace(args[0])
	// A trailing command word (app, prewarm, etc.) isn't a destination.
	// Fully qualified intranet URLs and localhost still work.
	if !strings.ContainsAny(raw, ".:") && raw != "localhost" {
		return Action{}, fmt.Errorf("launch browser needs a URL, use open_url with the site's address")
	}
	target, err := browserDestination(raw)
	if err != nil {
		return Action{}, err
	}
	a.URL = target
	return a, nil
}

// Map equivalent tools to the same action before deduplication. Keep
// named applications, standalone web apps and unrelated commands intact.
func canonicalBrowserAction(a Action) (Action, error) {
	switch a.Op {
	case "launch":
		switch strings.ToLower(strings.Join(strings.Fields(a.App), " ")) {
		case "browser", "default browser", "web browser", "omarchy browser":
			if a.URL != "" {
				return canonicalBrowserAction(Action{Op: "open_url", URL: a.URL})
			}
			return browserLaunchArgs(nil)
		}
		a.URL = ""
	case "omarchy":
		args, err := splitArgs(a.Command)
		if err != nil {
			return Action{}, err
		}
		if len(args) > 0 && args[0] == "omarchy" {
			args = args[1:]
		}
		switch {
		case len(args) >= 2 && args[0] == "launch" && args[1] == "browser":
			args = args[2:]
		case len(args) >= 1 && (args[0] == "launch-browser" || args[0] == "omarchy-launch-browser"):
			args = args[1:]
		default:
			return a, nil
		}
		launch, err := browserLaunchArgs(args)
		if launch.Op == "omarchy" {
			return a, nil
		}
		return launch, err
	case "browser_new_window", "browser_navigate", "open_url":
		a.URL = strings.TrimSpace(a.URL)
		if a.Op != "browser_new_window" || a.URL != "" {
			if _, err := browserDestination(a.URL); err != nil {
				return Action{}, err
			}
		}
	}
	return a, nil
}

// A selected window can belong to a different profile from the default
// browser. Resolve this per action, after previous actions in the batch.
func (d *desktopRequest) routeBrowser(h *Hands, a Action) Action {
	if a.Op == "open_url" && d.browserWindow == nil {
		d.browserWindow = h.focusedBlank()
	}
	if a.Op == "open_url" && d.browserWindow != nil {
		a.Op, a.focusedOnly = "browser_navigate", true
	} else if a.Op == "browser_navigate" && d.browserWindow == nil && h.FocusedWindow != nil {
		// There is no current tab from a terminal or another desktop app.
		// Let open_url find the existing destination or start the browser.
		if w, err := h.FocusedWindow(); err == nil && !hasAddressBar(w) {
			a.Op = "open_url"
		}
	}
	return a
}
