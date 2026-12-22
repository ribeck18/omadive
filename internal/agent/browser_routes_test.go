package agent

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/ribeck18/omadive/internal/cdp"
	"github.com/ribeck18/omadive/internal/hypr"
)

func TestBrowserLaunchRoutes(t *testing.T) {
	for _, tc := range []struct {
		tool, args, op, url string
		private             bool
	}{
		{"omarchy", `{"command":"launch browser app https://mail.google.com"}`, "open_url", "https://mail.google.com", false},
		{"omarchy", `{"command":"omarchy launch browser 'https://example.org/a?x=1&b=2'"}`, "open_url", "https://example.org/a?x=1&b=2", false},
		{"omarchy", `{"command":"launch-browser --new-window example.org"}`, "browser_new_window", "https://example.org", false},
		{"omarchy", `{"command":"omarchy-launch-browser --private example.org"}`, "browser_new_window", "https://example.org", true},
		{"omarchy", `{"command":"launch browser"}`, "browser_new_window", "", false},
		{"launch", `{"app":"Browser"}`, "browser_new_window", "", false},
		{"launch", `{"app":"Web Browser","url":"example.org"}`, "open_url", "example.org", false},
		{"launch", `{"app":"Firefox"}`, "launch", "", false},
		{"omarchy", `{"command":"launch webapp https://example.org"}`, "omarchy", "", false},
		{"omarchy", `{"command":"launch browser --app=https://example.org"}`, "omarchy", "", false},
		{"omarchy", `{"command":"launch terminal"}`, "omarchy", "", false},
	} {
		a, err := ParseStreamTool(tc.tool, []byte(tc.args))
		if err != nil || a.Op != tc.op || a.URL != tc.url || a.privateBrowser != tc.private {
			t.Errorf("%s(%s): %+v, %v", tc.tool, tc.args, a, err)
		}
	}
}

func TestBrowserLaunchTakesOneDestination(t *testing.T) {
	c, err := ParseCatalog([]byte(`[{"route":"omarchy launch browser","group":"launch","args":"[url]"}]`))
	if err != nil {
		t.Fatal(err)
	}
	const command = "launch browser app https://mail.google.com"
	argv, err := c.Resolve(command)
	if err != nil || !slices.Equal(argv, []string{"omarchy", "launch", "browser", "https://mail.google.com"}) {
		t.Fatalf("catalog forwarded an extra argument: %q, %v", argv, err)
	}
	for _, suffix := range []string{
		"app", "app app", "first.example.com second.example.com",
		"app https://example.org another.example", "--bad-option example.org",
		"file:///path", "app javascript:alert(1)", "--app=https://a.org https://b.org",
	} {
		line := "launch browser " + suffix
		if _, err := c.Resolve(line); err == nil {
			t.Errorf("catalog accepted malformed %q", line)
		}
		args, _ := json.Marshal(map[string]string{"command": line})
		if _, err := ParseStreamTool("omarchy", args); err == nil {
			t.Errorf("model tool accepted malformed %q", line)
		}
	}
}

func TestBrowserLaunchUsesSelectedWindow(t *testing.T) {
	h := &Hands{}
	keys := &fakeKeys{}
	h.Keys = keys
	current := hypr.Window{Address: "selected", Class: "chromium", PID: 234}
	h.FocusedWindow = func() (*hypr.Window, error) { return &current, nil }
	h.TypeText = func(_ context.Context, s string) error { return keys.rec("type " + s) }
	h.Start = func(name string, args ...string) error {
		t.Fatalf("opened another tab: %q %q", name, args)
		return nil
	}
	a, err := ParseStreamTool("omarchy", []byte(`{"command":"launch browser app https://mail.google.com"}`))
	if err != nil {
		t.Fatal(err)
	}
	d := &desktopRequest{browserWindow: &current}
	a = d.routeBrowser(h, a)
	if _, err := h.Exec(t.Context(), a, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys.log, []string{"combo ctrl+l", "type https://mail.google.com", "combo Return"}) {
		t.Fatalf("expected one destination, got %q", keys.log)
	}
}

func TestBrowserLaunchDoesNotRetryUnconfirmedNewTab(t *testing.T) {
	var creations atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json/version":
			w.Write([]byte("{}"))
		case "/json/list":
			w.Write([]byte("[]"))
		case "/json/new":
			creations.Add(1)
			// The browser created the tab but the response was interrupted.
			w.Write([]byte("{"))
		default:
			t.Errorf("unexpected request %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer s.Close()
	h := Hands{
		Browser: cdp.New(s.Listener.Addr().(*net.TCPAddr).Port),
		Start: func(name string, args ...string) error {
			t.Fatalf("second launch %q %q", name, args)
			return nil
		},
	}
	if _, err := h.Exec(t.Context(), Action{Op: "open_url", URL: "https://mail.google.com"}, nil); err == nil || creations.Load() != 1 {
		t.Errorf("created %d tabs, err %v", creations.Load(), err)
	}
}
