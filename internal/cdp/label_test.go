package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestClickLabelChromium(t *testing.T) {
	c := New(startChrome(t))
	t.Cleanup(c.Close)
	ctx := context.Background()
	srv := testServer(t)
	tab, err := c.NewTab(ctx, srv.URL+"/other")
	if err != nil {
		t.Fatal(err)
	}
	// Headless Chromium has no window manager to give the page OS focus.
	focus := func(t *testing.T, id string, enabled bool) {
		t.Helper()
		if _, err := c.call(ctx, id, "Emulation.setFocusEmulationEnabled", map[string]any{"enabled": enabled}); err != nil {
			t.Fatal(err)
		}
	}
	waitEval(t, c, tab.ID, "document.title", `"Other"`)
	focus(t, tab.ID, true)
	// Scale pixels independently of the CSS viewport, as on a HiDPI display.
	if _, err := c.call(ctx, tab.ID, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width": 870, "height": 600, "deviceScaleFactor": 2.5, "mobile": false,
	}); err != nil {
		t.Fatal(err)
	}
	eval := func(t *testing.T, js string) string {
		t.Helper()
		r, err := c.Eval(ctx, tab.ID, js)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// Capture both press and click. A rejected target must produce neither.
	eval(t, `
	  window.events = [];
	  document.onmousedown = document.onclick = e =>
	    events.push([e.type, e.target.closest('[id]')?.id, e.isTrusted]);
	`)
	t.Run("wrong site after launch", func(t *testing.T) {
		eval(t, `document.body.innerHTML = '<button>Compose</button>'`)
		if err := c.ClickLabelOnHost(ctx, "Compose", "mail.google.com"); !errors.Is(err, ErrLabelNotFound) {
			t.Fatal(err)
		}
		if got := eval(t, "events"); got != "[]" {
			t.Fatal(got)
		}
	})
	for _, tc := range []struct {
		name, html, label string
		want              error
	}{
		{"compose", `<button>Compose options</button>
			<div role="button" id="ok" style="position:absolute;left:487px;top:218px"><span>Compose</span></div>
			<button hidden>Compose</button><button style="opacity:0">Compose</button>
			<button style="position:fixed;top:1000px">Compose</button>`, "   cOMPoSe ", nil},
		{"aria label", `<button id="ok" aria-label="New   message">+</button>`, "new message", nil},
		{"labelled by", `<span id="name">New draft</span><button id="ok" aria-labelledby="name">+</button>`, "New draft", nil},
		{"tooltip", `<button id="ok" data-tooltip="Compose" style="padding:10px"></button>`, "Compose", nil},
		{"quoted label", `<button id="ok">Compose "now" &amp; 'later'</button>`, `Compose "now" & 'later'`, nil},
		{"partial", `<button>Compose options</button>`, "Compose", ErrLabelNotFound},
		{"truncated", `<button>` + strings.Repeat("c", 81) + `</button>`, strings.Repeat("c", 80), ErrLabelNotFound},
		{"empty", `<button></button>`, " ", ErrLabelNotFound},
		{"disabled", `<button disabled>Compose</button><div aria-disabled="true"><button>Compose</button></div>`, "Compose", ErrLabelNotFound},
		{"hidden", `<button aria-hidden="true">Compose</button><button inert>Compose</button><button><span hidden>Compose</span></button>`, "Compose", ErrLabelNotFound},
		{"ambiguous", `<button>Compose</button><a href="#">compose</a>`, "Compose", ErrLabelAmbiguous},
		{"obstructed", `<button>Compose</button><button style="position:fixed;inset:0">Delete</button>`, "Compose", ErrLabelBlocked},
		{"nested control", `<div role="button" aria-label="Compose" style="width:max-content"><button>Delete</button></div>`, "Compose", ErrLabelBlocked},
		{"hover shift", `<button style="position:absolute;top:360px;left:423px" onmouseover="this.style.left='600px'">Compose</button>`, "Compose", ErrLabelChanged},
		{"navigation on hover", `<button style="position:absolute;top:410px" onmouseover="location.hash='other'">Compose</button>`, "Compose", ErrLabelChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			html, err := json.Marshal(tc.html)
			if err != nil {
				t.Fatal(err)
			}
			eval(t, "events = []; document.body.innerHTML = "+string(html))
			if err := c.ClickLabel(ctx, tc.label); !errors.Is(err, tc.want) {
				t.Errorf("ClickLabel = %v, want %v", err, tc.want)
			}
			want := "[]"
			if tc.want == nil {
				want = `[["mousedown","ok",true],["click","ok",true]]`
			}
			if got := eval(t, "events"); got != want {
				t.Errorf("events = %s, want %s", got, want)
			}
		})
	}
	t.Run("never use background tab", func(t *testing.T) {
		eval(t, `events = []; document.body.innerHTML = '<button>Compose</button>'`)
		focus(t, tab.ID, false)
		other, err := c.NewTab(ctx, srv.URL+"/other")
		if err != nil {
			t.Fatal(err)
		}
		waitEval(t, c, other.ID, "document.title", `"Other"`)
		focus(t, other.ID, true)
		waitEval(t, c, other.ID, "document.hasFocus()", "true")
		waitEval(t, c, tab.ID, "document.hasFocus()", "false")
		if err := c.ClickLabel(ctx, "Compose"); !errors.Is(err, ErrLabelNotFound) {
			t.Errorf("ClickLabel = %v, want ErrLabelNotFound", err)
		}
		// Simulate two pages reporting focus during a window switch.
		eval(t, `
			Object.defineProperty(document, "visibilityState", {value:"visible", configurable:true});
			document.hasFocus = () => true;
		`)
		if err := c.ClickLabel(ctx, "Compose"); !errors.Is(err, ErrNoFocusedTab) {
			t.Errorf("ClickLabel with duplicate focus = %v, want ErrNoFocusedTab", err)
		}
		eval(t, "delete document.visibilityState; delete document.hasFocus")
		if _, err := c.Eval(ctx, other.ID, "document.hasFocus = () => false"); err != nil {
			t.Fatal(err)
		}
		if err := c.ClickLabel(ctx, "Compose"); !errors.Is(err, ErrNoFocusedTab) {
			t.Errorf("ClickLabel = %v, want ErrNoFocusedTab", err)
		}
		if got := eval(t, "events"); got != "[]" {
			t.Errorf("background events = %s", got)
		}
	})
}
