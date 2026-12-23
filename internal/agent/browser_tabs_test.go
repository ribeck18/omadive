package agent

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ribeck18/omadive/internal/cdp"
	"github.com/ribeck18/omadive/internal/hypr"
)

func TestBrowserRestoreSelectedTabAndExplicitSwitch(t *testing.T) {
	var mu sync.Mutex
	var activated []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			fmt.Fprint(w, "{}")
		case "/json/list":
			fmt.Fprint(w, `[
				{"id":"other","type":"page","url":"https://mail.example.org/inbox"},
				{"id":"selected","type":"page","url":"https://mail.example.org/inbox"}
			]`)
		case "/json/activate/selected":
			mu.Lock()
			activated = append(activated, r.URL.Path)
			mu.Unlock()
		case "/devtools/page/selected":
			// No visibility result forces the recovery path.
			http.NotFound(w, r)
		default:
			t.Errorf("unexpected request %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	const target = "https://mail.example.org"
	h := &Hands{
		Browser: cdp.New(s.Listener.Addr().(*net.TCPAddr).Port),
		FocusedWindow: func() (*hypr.Window, error) {
			return &hypr.Window{Address: "one", Class: "chromium", Title: "Duplicate title"}, nil
		},
	}
	// Seed a prior speech request's selection. Two tabs have the same URL.
	h.tabs.rememberTarget(target, "selected")
	d := newDesktopRequest(t.Context())
	a := Action{Op: "open_url", URL: target}
	if _, err := h.Exec(t.Context(), a, nil); err != nil {
		t.Fatal(err)
	}
	d.trackBrowserTab(t.Context(), h, a)
	if d.browserTab.cdpID != "selected" {
		t.Fatal("lost selected tab")
	}
	if err := d.ensureBrowserFocus(t.Context(), h, Action{Op: "type"}); err != nil {
		t.Fatal(err)
	}
	for _, combo := range []string{"ctrl+1", "ctrl+tab", "ctrl+shift+tab", "ctrl+PgUp", "ctrl+9"} {
		a := Action{Op: "key", Keys: combo}
		d.browserTab = tabSelection{cdpID: "selected"}
		if err := d.ensureBrowserFocus(t.Context(), h, a); err != nil {
			t.Fatal(err)
		}
		d.updateBrowserFocus(a, nil)
		if d.browserTab.cdpID != "" || d.browserWindow == nil {
			t.Fatalf("did not release tab for %s", combo)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(activated, []string{"/json/activate/selected", "/json/activate/selected"}) {
		t.Fatalf("wrong activations: %v", activated)
	}
}

func TestBrowserReuseNativeWindowAfterLaunch(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	w := hypr.Window{Class: "chromium", Address: "browser", Title: "Unrelated document"}
	var launches int
	h := &Hands{
		Keys:          &fakeKeys{},
		TypeText:      func(context.Context, string) error { t.Fatal("replaced an unrelated tab"); return nil },
		FocusedWindow: func() (*hypr.Window, error) { snap := w; return &snap, nil },
		Start: func(name string, args ...string) error {
			if name != "xdg-open" || !slices.Equal(args, []string{"https://mail.example.org"}) {
				t.Fatalf("wrong launch %s %v", name, args)
			}
			launches++
			w.Title = "Inbox"
			return nil
		},
	}
	for _, target := range []string{"mail.example.org", "mail.example.org/"} {
		if _, err := h.Exec(t.Context(), Action{Op: "open_url", URL: target}, nil); err != nil {
			t.Fatal(err)
		}
		h.NewWindowWorkspace = func() bool { return true }
	}
	if launches != 1 {
		t.Fatalf("opened %d tabs", launches)
	}
}

func TestBrowserRestoreWindowAndReleaseClosedTab(t *testing.T) {
	w := hypr.Window{Class: "chromium", Address: "first", PID: 7}
	focus := w
	focus.Address = "second"
	windows := []hypr.Window{w, focus}
	d := newDesktopRequest(t.Context())
	d.browserWindow = &w
	h := &Hands{
		FocusedWindow: func() (*hypr.Window, error) { return &focus, nil },
		Windows:       func() ([]hypr.Window, error) { return windows, nil },
		Run: func(_ context.Context, cmd string, args ...string) (string, error) {
			if cmd != "hyprctl" || !strings.Contains(args[len(args)-1], "address:first") {
				t.Fatal(cmd, args)
			}
			focus = w
			return "ok", nil
		},
	}
	if err := d.ensureBrowserFocus(t.Context(), h, Action{Op: "click"}); err != nil {
		t.Fatal(err)
	}
	focus.Address = "second"
	windows = windows[1:]
	d.destination = Action{Op: "open_url", URL: "example.org"}
	if err := d.ensureBrowserFocus(t.Context(), h, Action{Op: "click"}); err == nil || d.browserWindow != nil || d.destination.Op != "" {
		t.Fatalf("closed window was not released, err=%v", err)
	}
}

func TestBrowserClickDriftAllowsReturnToOriginalPage(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	for _, tc := range []struct {
		title  string
		replay bool
	}{
		{"Inbox", true},
		{"Unrelated page", false},
	} {
		t.Run(tc.title, func(t *testing.T) {
			w := hypr.Window{Class: "chromium", Address: "browser", Title: "Inbox"}
			h := &Hands{FocusedWindow: func() (*hypr.Window, error) { snap := w; return &snap, nil }}
			d := newDesktopRequest(t.Context())
			nav := Action{Op: "browser_navigate", URL: "https://mail.example.org", focusedOnly: true}
			d.afterAction(t.Context(), h, nav, &w)
			d.afterAction(t.Context(), h, Action{Op: "click", Label: "Open"}, nil)
			w.Title = tc.title
			a, err := d.prepareBrowser(t.Context(), h, nav)
			if err != nil || d.repeatedDestination(a) != tc.replay {
				t.Fatalf("destination after click: %+v, err %v", d.destination, err)
			}
		})
	}
	if !sameBrowserSite("https://mail.example.org/inbox", "https://mail.example.org/draft") ||
		sameBrowserSite("https://mail.example.org", "https://other.example.org") ||
		matchesDestination("https://mail.example.org/inbox", "https://mail.example.org/draft") {
		t.Fatal("confused origin and document identity")
	}
}

func TestBlankWindowAcrossSpeechBoundary(t *testing.T) {
	w := hypr.Window{Class: "chromium", Address: "owned", Title: "about:blank - Chromium"}
	h := &Hands{FocusedWindow: func() (*hypr.Window, error) { snap := w; return &snap, nil }}
	open := Action{Op: "open_url", URL: "https://mail.example.org"}
	route := func() string {
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		return d.routeBrowser(h, open).Op
	}
	if route() != "open_url" {
		t.Fatal("took over an unrelated blank page")
	}
	d := newDesktopRequest(t.Context())
	defer d.cancel()
	d.trackBrowserTab(t.Context(), h, Action{Op: "browser_new_window"})
	if route() != "browser_navigate" {
		t.Fatal("created an extra tab after a pause")
	}
	w.Title = "A different document"
	if route() != "open_url" {
		t.Fatal("overwrote a nonempty tab")
	}
}
