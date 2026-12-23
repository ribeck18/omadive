//go:build linux

package waylandbench

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/hypr"
)

// Simulate only the browser chrome. Intercept every launch, keystroke, and
// address-bar edit. The page itself and all pointer input are real.
type fixtureBrowser struct {
	*virtualPointer
	showInbox         func() error
	newWindow, opened atomic.Bool
	// Only accessed by the ordered executor.
	addressBar, enteredURL bool
}

func (b *fixtureBrowser) hands() *agent.Hands {
	return &agent.Hands{
		FastMode: true, Pointer: b, Keys: b, Start: b.start,
		TypeText: b.typeURL, FocusedWindow: b.focus,
		Run: func(context.Context, string, ...string) (string, error) {
			return "", errors.New("commands unavailable on private display")
		},
	}
}

func (b *fixtureBrowser) focus() (*hypr.Window, error) {
	w := &hypr.Window{Class: "chromium", Address: "fixture", Size: [2]int{int(b.width), int(b.height)}}
	if b.newWindow.Load() {
		w.Address = "fixture-new"
	}
	if b.opened.Load() {
		w.Title = "Inbox - Gmail"
	}
	return w, nil
}

func gmailURL(raw string) bool {
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.User == nil && strings.EqualFold(u.Host, "mail.google.com")
}

func (b *fixtureBrowser) open() error {
	if b.opened.Load() {
		return errors.New("duplicate launch")
	}
	if err := b.showInbox(); err != nil {
		return err
	}
	b.opened.Store(true)
	return nil
}

func (b *fixtureBrowser) start(name string, args ...string) error {
	switch {
	case name == "xdg-open" && len(args) == 1 && gmailURL(args[0]):
		if b.newWindow.Load() {
			return errors.New("opened URL outside the requested browser window")
		}
		return b.open()
	case name == "omarchy-launch-browser" && len(args) == 2 && args[0] == "--new-window":
		if b.newWindow.Swap(true) {
			return errors.New("duplicate browser window")
		}
		if args[1] == "about:blank" {
			return nil
		}
		if gmailURL(args[1]) {
			return b.open()
		}
	}
	return errors.New("unexpected launch")
}

func (b *fixtureBrowser) typeURL(_ context.Context, text string) error {
	if !b.addressBar || !gmailURL(text) {
		return errors.New("unexpected text input")
	}
	b.enteredURL = true
	return nil
}

func (b *fixtureBrowser) Combo(key string) error {
	switch {
	case key == "ctrl+l":
		b.addressBar, b.enteredURL = true, false
		return nil
	case key == "Return" && b.addressBar && b.enteredURL:
		b.addressBar, b.enteredURL = false, false
		return b.open()
	default:
		return errors.New("unexpected key")
	}
}
