package cdp

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

const indexHTML = `<!DOCTYPE html>
<html><head><title>Home</title></head>
<body>
  <a href="/other" id="link">Go other</a>
  <button id="btn" onclick="this.textContent='clicked'">Press me</button>
  <button id="hidden" style="display:none">Secret</button>
  <form action="/submit" onsubmit="window.__submits = window.__submits || []; window.__submits.push(this.q.value); return false;">
    <input name="q" id="q" aria-label="Search box" placeholder="Type here">
    <button type="submit">Go</button>
  </form>
</body></html>`

const otherHTML = `<!DOCTYPE html><html><head><title>Other</title></head><body><p>other page</p></body></html>`

func testServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, indexHTML)
	})
	mux.HandleFunc("/other", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, otherHTML)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// startChrome launches a private headless Chromium and returns its DevTools
// port. The process is killed when the test ends.
func startChrome(t *testing.T) int {
	t.Helper()
	bin, err := exec.LookPath("chromium")
	if err != nil {
		t.Skip("chromium not installed")
	}
	port := freePort(t)
	dir := t.TempDir() // registered first, so it is removed after Chrome exits
	cmd := exec.Command(bin,
		"--headless=new",
		fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir="+dir,
		"--no-first-run",
		"--no-default-browser-check",
		"about:blank",
	)
	// Own process group, so the renderer and GPU children die with it and
	// the profile directory can be removed afterwards.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start chromium: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		time.Sleep(200 * time.Millisecond)
	})

	c := New(port)
	deadline := time.Now().Add(20 * time.Second)
	for !c.Available(context.Background()) {
		if time.Now().After(deadline) {
			t.Fatal("chromium did not open its DevTools port")
		}
		time.Sleep(100 * time.Millisecond)
	}
	return port
}

// waitEval polls js until it returns want (JSON-encoded) or the timeout passes.
func waitEval(t *testing.T, c *Client, id, js, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var got string
	var err error
	for {
		got, err = c.Eval(context.Background(), id, js)
		if err == nil && got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("eval %q: got %q (err %v), want %q", js, got, err, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func findElement(t *testing.T, els []Element, pred func(Element) bool) Element {
	t.Helper()
	for _, e := range els {
		if pred(e) {
			return e
		}
	}
	t.Fatalf("no matching element in %+v", els)
	return Element{}
}

func TestAvailableUnusedPort(t *testing.T) {
	c := New(freePort(t))
	start := time.Now()
	if c.Available(context.Background()) {
		t.Fatal("Available() = true with nothing listening")
	}
	if d := time.Since(start); d > 400*time.Millisecond {
		t.Fatalf("Available() took %v with nothing listening; want about 150ms", d)
	}
}

func TestChromeEndToEnd(t *testing.T) {
	port := startChrome(t)
	srv := testServer(t)
	c := New(port)
	t.Cleanup(c.Close)
	ctx := context.Background()

	if !c.Available(ctx) {
		t.Fatal("Available() = false with chromium running")
	}

	tab, err := c.NewTab(ctx, srv.URL+"/")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	waitEval(t, c, tab.ID, `location.pathname + "|" + document.readyState + "|" + document.title`, `"/|complete|Home"`)

	t.Run("tabs and find", func(t *testing.T) {
		tabs, err := c.Tabs(ctx)
		if err != nil {
			t.Fatalf("Tabs: %v", err)
		}
		found := false
		for _, tb := range tabs {
			if tb.ID == tab.ID {
				found = true
			}
		}
		if !found {
			t.Fatalf("Tabs did not include %s: %+v", tab.ID, tabs)
		}
		ft, err := c.FindTab(ctx, "127.0.0.1")
		if err != nil {
			t.Fatalf("FindTab(127.0.0.1): %v", err)
		}
		if ft.ID != tab.ID {
			t.Fatalf("FindTab returned %s, want %s", ft.ID, tab.ID)
		}
		if _, err := c.FindTab(ctx, "nomatch.invalid"); err == nil {
			t.Fatal("FindTab on unknown host returned no error")
		}
	})

	t.Run("eval", func(t *testing.T) {
		cases := map[string]string{
			`1 + 2`:                         `3`,
			`"a" + "b"`:                     `"ab"`,
			`({x: [1, 2]})`:                 `{"x":[1,2]}`,
			`Promise.resolve(5)`:            `5`,
			`undefined`:                     `null`,
			`[document.hasFocus() || true]`: `[true]`,
		}
		for js, want := range cases {
			got, err := c.Eval(ctx, tab.ID, js)
			if err != nil {
				t.Fatalf("Eval(%s): %v", js, err)
			}
			if got != want {
				t.Fatalf("Eval(%s) = %s, want %s", js, got, want)
			}
		}
		if _, err := c.Eval(ctx, tab.ID, `throw new Error("boom")`); err == nil || !strings.Contains(err.Error(), "boom") {
			t.Fatalf("Eval throw: err = %v, want one mentioning boom", err)
		}
	})

	t.Run("elements", func(t *testing.T) {
		els, err := c.Elements(ctx, tab.ID, 0)
		if err != nil {
			t.Fatalf("Elements: %v", err)
		}
		link := findElement(t, els, func(e Element) bool { return e.Name == "Go other" })
		if link.Role != "link" || link.Tag != "a" || !strings.HasSuffix(link.Href, "/other") {
			t.Fatalf("link element = %+v", link)
		}
		findElement(t, els, func(e Element) bool { return e.Name == "Press me" && e.Role == "button" })
		findElement(t, els, func(e Element) bool { return e.Name == "Search box" && e.Role == "textbox" })
		for _, e := range els {
			if e.Name == "Secret" {
				t.Fatal("hidden button was listed")
			}
		}
		for i := 1; i < len(els); i++ {
			if els[i].Y < els[i-1].Y {
				t.Fatalf("elements not ordered top to bottom: %+v", els)
			}
		}
		n, err := c.Eval(ctx, tab.ID, `document.querySelectorAll('[data-omadive-idx]').length`)
		if err != nil || n != fmt.Sprint(len(els)) {
			t.Fatalf("data-omadive-idx count = %s (err %v), want %d", n, err, len(els))
		}
		limited, err := c.Elements(ctx, tab.ID, 2)
		if err != nil || len(limited) != 2 {
			t.Fatalf("Elements(limit 2) = %d items, err %v", len(limited), err)
		}
	})

	t.Run("click", func(t *testing.T) {
		els, err := c.Elements(ctx, tab.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		btn := findElement(t, els, func(e Element) bool { return e.Name == "Press me" })
		if err := c.ClickElement(ctx, tab.ID, btn.Index); err != nil {
			t.Fatalf("ClickElement: %v", err)
		}
		waitEval(t, c, tab.ID, `document.getElementById('btn').textContent`, `"clicked"`)
	})

	t.Run("type and submit", func(t *testing.T) {
		els, err := c.Elements(ctx, tab.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		input := findElement(t, els, func(e Element) bool { return e.Name == "Search box" })
		if err := c.TypeInto(ctx, tab.ID, input.Index, "stale", false); err != nil {
			t.Fatalf("TypeInto without submit: %v", err)
		}
		if err := c.TypeInto(ctx, tab.ID, input.Index, "hello", true); err != nil {
			t.Fatalf("TypeInto with submit: %v", err)
		}
		waitEval(t, c, tab.ID, `JSON.stringify(window.__submits)`, `"[\"hello\"]"`)
	})

	t.Run("navigate", func(t *testing.T) {
		if err := c.Navigate(ctx, tab.ID, srv.URL+"/other"); err != nil {
			t.Fatalf("Navigate: %v", err)
		}
		waitEval(t, c, tab.ID, `document.title`, `"Other"`)
	})

	t.Run("new tab, active tab, activate", func(t *testing.T) {
		second, err := c.NewTab(ctx, srv.URL+"/")
		if err != nil {
			t.Fatalf("NewTab: %v", err)
		}
		waitEval(t, c, second.ID, `document.title`, `"Home"`)
		found, reload, err := c.DestinationTab(ctx, srv.URL+"/other", second.ID)
		if err != nil || reload || found.ID != tab.ID {
			t.Fatalf("wrong document among competing tabs: %+v, reload=%t, err=%v", found, reload, err)
		}
		if err := c.Activate(ctx, found.ID); err != nil {
			t.Fatalf("Activate: %v", err)
		}
		active, err := c.ActiveTab(ctx)
		if err != nil {
			t.Fatalf("ActiveTab: %v", err)
		}
		tabs, _ := c.Tabs(ctx)
		ok := false
		for _, tb := range tabs {
			if tb.ID == active.ID {
				ok = true
			}
		}
		if !ok {
			t.Fatalf("ActiveTab %s is not an open tab", active.ID)
		}
	})

	t.Run("pool reuse and idle expiry", func(t *testing.T) {
		old := idleTTL
		idleTTL = 300 * time.Millisecond
		defer func() { idleTTL = old }()

		fresh, err := c.NewTab(ctx, srv.URL+"/other")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Eval(ctx, fresh.ID, `1`); err != nil {
			t.Fatal(err)
		}
		c.mu.Lock()
		first := c.pool[fresh.ID]
		c.mu.Unlock()
		if first == nil {
			t.Fatal("no pooled socket after Eval")
		}
		if _, err := c.Eval(ctx, fresh.ID, `2`); err != nil {
			t.Fatal(err)
		}
		c.mu.Lock()
		second := c.pool[fresh.ID]
		c.mu.Unlock()
		if first != second {
			t.Fatal("socket was not reused across calls")
		}
		// Keep it busy past the original TTL: calls must refresh the timer.
		for i := 0; i < 3; i++ {
			time.Sleep(150 * time.Millisecond)
			if _, err := c.Eval(ctx, fresh.ID, `3`); err != nil {
				t.Fatal(err)
			}
		}
		if c.poolSize() == 0 {
			t.Fatal("active socket was expired")
		}
		time.Sleep(600 * time.Millisecond)
		c.mu.Lock()
		_, still := c.pool[fresh.ID]
		c.mu.Unlock()
		if still {
			t.Fatal("idle socket was not expired")
		}
		if _, err := c.Eval(ctx, fresh.ID, `4`); err != nil {
			t.Fatalf("Eval after expiry: %v", err)
		}
	})
}
