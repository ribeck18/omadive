package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
)

func browserAction(t *testing.T, args string) Action {
	t.Helper()
	a, err := ParseStreamTool("browser", []byte(args))
	if err != nil {
		t.Fatal(err)
	}
	a.focusedOnly = true
	return a
}

func TestNewBrowserWindow(t *testing.T) {
	for _, tc := range []struct{ args, target string }{
		{`{"op":"new_window"}`, "about:blank"},
		{`{"op":"new_window","url":"reader.example.org/a?b=c&d=2"}`, "https://reader.example.org/a?b=c&d=2"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := browserAction(t, tc.args)
				if a.Op != "browser_new_window" || !strings.Contains(a.Summary(), "new browser window") {
					t.Fatal(a)
				}
				// The Omarchy launcher can briefly bring forward a different
				// existing browser window while the new one is being created.
				old := hypr.Window{Class: "chromium", Address: "old"}
				newWindow := hypr.Window{Class: "chromium", Address: "new"}
				var launched time.Time
				h := &Hands{
					Windows: func() ([]hypr.Window, error) {
						return []hypr.Window{old}, nil
					},
					FocusedWindow: func() (*hypr.Window, error) {
						if time.Since(launched) < 80*time.Millisecond {
							return &old, nil
						}
						return &newWindow, nil
					},
					Start: func(name string, args ...string) error {
						if !launched.IsZero() || name != "omarchy-launch-browser" ||
							!slices.Equal(args, []string{"--new-window", tc.target}) {
							t.Errorf("unexpected launch %s %q", name, args)
						}
						launched = time.Now()
						return nil
					},
				}
				if _, err := h.Exec(t.Context(), a, nil); err != nil || launched.IsZero() || time.Since(launched) < 80*time.Millisecond {
					t.Fatalf("premature launch result after %s: %v", time.Since(launched), err)
				}
			})
		})
	}
}

func TestNewBrowserWindowCancellationAndTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := browserAction(t, `{"op":"new_window"}`)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		w := &hypr.Window{Address: "old", Class: "firefox"}
		h := &Hands{
			FocusedWindow: func() (*hypr.Window, error) { return w, nil },
			Start:         func(string, ...string) error { return nil },
		}
		time.AfterFunc(50*time.Millisecond, cancel)
		if _, err := h.Exec(ctx, a, nil); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if _, err := h.Exec(t.Context(), a, nil); err == nil {
			t.Fatal("reported a new window despite unchanged focus")
		}
	})
}

func TestBrowserNavigateStaysInFocusedBrowser(t *testing.T) {
	for _, class := range []string{"chromium", "Google-chrome", "Brave-browser", "firefox", "zen", "org.ladybird.Ladybird"} {
		t.Run(class, func(t *testing.T) {
			a := browserAction(t, `{"op":"navigate","url":"example.org/some page"}`)
			keys := &fakeKeys{}
			h := &Hands{
				Keys: keys,
				FocusedWindow: func() (*hypr.Window, error) {
					return &hypr.Window{Class: class, Address: "browser"}, nil
				},
				TypeText: func(_ context.Context, text string) error { return keys.rec("type " + text) },
			}
			if _, err := h.Exec(t.Context(), a, nil); err != nil || !slices.Equal(keys.log,
				[]string{"combo ctrl+l", "type https://example.org/some%20page", "combo Return"}) {
				t.Fatalf("navigation input %q: %v", keys.log, err)
			}
		})
	}
}

func TestBrowserNavigateCannotChangeTarget(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want []string
	}{
		{"non-browser", nil},
		{"webapp", nil},
		{"missing-focus", nil},
		{"change-window", []string{"combo ctrl+l"}},
		{"change-tab", []string{"combo ctrl+l", "type https://example.org"}},
		{"cancel", []string{"combo ctrl+l", "type https://example.org"}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			a := browserAction(t, `{"op":"navigate","url":"example.org"}`)
			keys := &fakeKeys{}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			h := &Hands{
				Keys: keys,
				FocusedWindow: func() (*hypr.Window, error) {
					w := &hypr.Window{Class: "chromium", Address: "window"}
					switch tc.mode {
					case "non-browser":
						w.Class = "terminal"
					case "webapp":
						w.Class = "chrome-app.example.org__-Default"
					case "missing-focus":
						return nil, nil
					case "change-window":
						if len(keys.log) > 0 {
							w.Address = "another-window"
						}
					case "change-tab":
						if len(keys.log) > 1 {
							w.Title = "New document"
						}
					}
					return w, nil
				},
				TypeText: func(_ context.Context, text string) error {
					if tc.mode == "cancel" {
						cancel()
					}
					return keys.rec("type " + text)
				},
				Start: func(string, ...string) error { t.Fatal("used external handler"); return nil },
			}
			if _, err := h.Exec(ctx, a, nil); err == nil || !slices.Equal(keys.log, tc.want) {
				t.Fatalf("navigation input %q: %v", keys.log, err)
			}
		})
	}
}

func TestBrowserNavigateWithoutFocusSourceDoesNotLaunch(t *testing.T) {
	h := &Hands{
		Start: func(string, ...string) error {
			t.Fatal("used an external URL handler for a focused-tab request")
			return nil
		},
	}
	if _, err := h.Exec(t.Context(), browserAction(t, `{"op":"navigate","url":"example.org"}`), nil); err == nil {
		t.Fatal("reported success with neither Hyprland nor a focused CDP tab")
	}
}

func TestBrowserDestinationsExcludeAppHandlers(t *testing.T) {
	for _, raw := range []string{"mailto:user@example.org", "mailto://user@example.org", "file:///tmp/x", "javascript:alert(1)", "--flag", "a\nb"} {
		if _, err := browserDestination(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, args := range []string{`{"op":"navigate"}`, `{"op":"new_window","js":"alert(1)"}`} {
		if _, err := ParseStreamTool("browser", []byte(args)); err == nil {
			t.Errorf("accepted %s", args)
		}
	}
}

func TestDesktopLaunchDoesNotGuessFromServiceKeywords(t *testing.T) {
	launched := 0
	h := Hands{
		Apps:  []App{{ID: "unrelated-mail.desktop", Name: "Unrelated Mail", Keywords: []string{"email"}}},
		Start: func(string, ...string) error { launched++; return nil },
	}
	if _, err := h.Exec(t.Context(), Action{Op: "launch", App: "email", focusedOnly: true}, nil); err == nil || launched != 0 {
		t.Fatal("generic service name silently launched an app")
	}
	if _, err := h.Exec(t.Context(), Action{Op: "launch", App: "Unrelated Mail", focusedOnly: true}, nil); err != nil || launched != 1 {
		t.Fatal("could not launch explicitly requested app", err)
	}
}
