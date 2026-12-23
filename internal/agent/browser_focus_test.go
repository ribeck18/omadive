package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ribeck18/omadive/internal/hypr"
)

func TestBrowserRequestPinsConfirmedWindow(t *testing.T) {
	focus := hypr.Window{Class: "chromium", PID: 12, Address: "existing"}
	keys := &fakeKeys{}
	h := &Hands{
		Keys: keys,
		Start: func(string, ...string) error {
			focus.Address = "new"
			return nil
		},
		FocusedWindow: func() (*hypr.Window, error) { return &focus, nil },
		TypeText:      func(context.Context, string) error { t.Fatal("typed in another window"); return nil },
	}
	d := newDesktopRequest(t.Context())
	launch := browserAction(t, `{"op":"new_window"}`)
	if _, err := d.execBrowser(t.Context(), h, launch); err != nil {
		t.Fatal(err)
	}
	d.updateBrowserFocus(launch, nil)
	focus.Title = "Page finished loading"
	nav := browserAction(t, `{"op":"navigate","url":"example.org"}`)
	if err := d.checkBrowserFocus(h, nav); err != nil {
		t.Fatal(err)
	}
	// Another window in the same browser steals focus between the
	// scheduler check and the first keypress in navigateFocused.
	nav.browserWindow = d.browserWindow
	focus.Address = "existing"
	if _, err := h.Exec(t.Context(), nav, nil); !errors.Is(err, errBrowserFocus) || len(keys.log) != 0 {
		t.Fatalf("wrong window received %q: %v", keys.log, err)
	}
	for _, a := range []Action{nav, {Op: "click"}, {Op: "type"}, {Op: "key", Keys: "Return"}, {Op: "scroll"}} {
		if !errors.Is(d.checkBrowserFocus(h, a), errBrowserFocus) {
			t.Fatalf("lost pin for %s", a.Op)
		}
	}
	if err := newDesktopRequest(t.Context()).checkBrowserFocus(h, nav); err != nil {
		t.Fatal("pin leaked to next request")
	}
	focus.Address, focus.PID = "new", 99
	if d.verifyBrowserWindow(&focus) == nil || d.verifyBrowserWindow(nil) == nil {
		t.Fatal("accepted reused address or missing window")
	}
	focus.PID = 12
	if err := d.verifyBrowserWindow(&focus); err != nil {
		t.Fatal("could not resume in original window")
	}
}

func TestBrowserRequestReleasesOnlyOnWindowSwitch(t *testing.T) {
	w := &hypr.Window{Class: "firefox", PID: 12, Address: "new"}
	d := newDesktopRequest(t.Context())
	d.updateBrowserFocus(browserAction(t, `{"op":"navigate","url":"example.org"}`), w)
	for _, a := range []Action{
		{Op: "click"}, {Op: "type"}, {Op: "open_url"}, {Op: "key", Keys: "ctrl+l"}, {Op: "key", Keys: "Tab"},
		{Op: "key", Keys: "ctrl+tab"}, {Op: "key", Keys: "super+f"}, {Op: "omarchy", Command: "theme list"},
	} {
		d.updateBrowserFocus(a, nil)
		if d.browserWindow == nil {
			t.Fatalf("lost browser after %s", a.Summary())
		}
	}
	for _, a := range []Action{
		{Op: "launch"}, {Op: "key", Keys: "SUPER+SHIFT+B"},
		{Op: "key", Keys: "super+code:10"}, {Op: "key", Keys: "alt+shift+Tab"},
		{Op: "omarchy", Command: "launch terminal"}, {Op: "omarchy", Command: "hyprland focus app Mail"},
	} {
		d.browserWindow = w
		if err := d.checkBrowserFocus(&Hands{}, a); err != nil || d.browserWindow == nil {
			t.Fatalf("cannot switch, or pin released before success: %v", err)
		}
		d.updateBrowserFocus(a, nil)
		if d.browserWindow != nil {
			t.Fatalf("retained pin after %s", a.Summary())
		}
	}
}

func TestBrowserRequestKeepsOpenURLInNewWindow(t *testing.T) {
	rig := newStreamRig()
	rig.s.GroundClicks = true
	focus := hypr.Window{Class: "chromium", PID: 12, Address: "old", Size: [2]int{1024, 768}}
	rig.s.FocusedWindow = func() (*hypr.Window, error) {
		snapshot := focus
		return &snapshot, nil
	}
	rig.s.Hands.FocusedWindow = rig.s.FocusedWindow
	rig.s.Hands.Start = func(name string, args ...string) error {
		if name != "omarchy-launch-browser" || focus.Address != "old" {
			t.Fatalf("unexpected external launch %s %v", name, args)
		}
		focus.Address = "new"
		return nil
	}
	rig.s.Hands.TypeText = func(_ context.Context, text string) error { return rig.keys.rec("type " + text) }
	r := &streamRun{StreamSession: &rig.s}
	d := newDesktopRequest(t.Context())
	run := func(a Action) *streamJob {
		j := &streamJob{ctx: t.Context(), request: d, batch: new(streamBatch), action: a}
		r.perform(j)
		return j
	}
	j := run(browserAction(t, `{"op":"new_window"}`))
	if j.timing.Err != nil || !strings.Contains(j.result, "browser navigate") {
		t.Fatal(j.result)
	}
	j = run(Action{Op: "open_url", URL: "mail.example.org", focusedOnly: true})
	if j.timing.Err != nil || !slices.Equal(rig.keys.log, []string{"combo ctrl+l", "type https://mail.example.org", "combo Return"}) {
		t.Fatalf("navigation %q: %s", rig.keys.log, j.result)
	}
	focus.Address = "old"
	j = run(Action{Op: "type", Text: "draft"})
	if !errors.Is(j.timing.Err, errBrowserFocus) || len(rig.keys.log) != 3 {
		t.Fatalf("focus stolen, input %q: %s", rig.keys.log, j.result)
	}
}
