package agent

import (
	"context"
	"slices"
	"testing"
)

func TestWindowPlacement(t *testing.T) {
	const appDispatch = `hl.dsp.exec_cmd("'uwsm-app' '-t' 'scope' '--' 'example.desktop'", { workspace = "emptynm" })`
	const urlDispatch = `hl.dsp.exec_cmd("'xdg-open' 'https://example.com/?a=1&b=2'", { workspace = "emptynm" })`
	const target = "https://example.com/?a=1&b=2"
	for _, tt := range []struct {
		name         string
		action       Action
		newWorkspace bool
		want         []string
	}{
		{"app in current workspace", Action{Op: "launch", App: "Example"}, false, []string{"omarchy-launch-or-focus", "example", "--", "uwsm-app", "--", "example.desktop"}},
		{"app in new workspace", Action{Op: "launch", App: "Example"}, true, []string{"omarchy-launch-or-focus", "example", "--", "hyprctl", "dispatch", appDispatch}},
		{"URL in current workspace", Action{Op: "open_url", URL: target}, false, []string{"xdg-open", target}},
		{"URL in new workspace", Action{Op: "open_url", URL: target}, true, []string{"hyprctl", "dispatch", urlDispatch}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var command []string
			ranInCompositor := false
			h := &Hands{
				Apps:               []App{{ID: "example.desktop", Name: "Example"}},
				NewWindowWorkspace: func() bool { return tt.newWorkspace },
				Start: func(name string, args ...string) error {
					command = append([]string{name}, args...)
					return nil
				},
				Run: func(_ context.Context, name string, args ...string) (string, error) {
					ranInCompositor = true
					command = append([]string{name}, args...)
					return "ok\n", nil
				},
			}
			if _, err := h.Exec(context.Background(), tt.action, nil); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(command, tt.want) || ranInCompositor != tt.newWorkspace {
				t.Errorf("ran %q (compositor: %t), want %q (compositor: %t)", command, ranInCompositor, tt.want, tt.newWorkspace)
			}
		})
	}
}

// slowPointer blocks MoveCursor until released, like a glide in flight.
type slowPointer struct {
	fakePointer
	started, release chan struct{}
}

func (s *slowPointer) MoveCursor(x, y float64) error {
	close(s.started)
	<-s.release
	return s.fakePointer.MoveCursor(x, y)
}

func TestUserMovedIgnoresOwnMoves(t *testing.T) {
	p := &slowPointer{started: make(chan struct{}), release: make(chan struct{})}
	h := &Hands{Pointer: p}
	h.Rebaseline() // expected = 0,0

	done := make(chan error)
	go func() { done <- h.setCursor(500, 400) }()
	<-p.started
	// Mid-glide: expected is already the target, the cursor isn't there yet.
	if h.UserMoved(40) {
		t.Fatal("our own glide counted as the user moving")
	}
	h.Rebaseline() // must not record the mid-glide position
	close(p.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if h.UserMoved(40) {
		t.Fatal("cursor at our target counted as moved (stale rebaseline?)")
	}

	// Something else moves the cursor (the user, or a compositor warp).
	p.fakePointer.MoveCursor(900, 100)
	if !h.UserMoved(40) {
		t.Fatal("outside move not seen")
	}
	h.Rebaseline()
	if h.UserMoved(40) {
		t.Fatal("rebaseline did not take")
	}
}
