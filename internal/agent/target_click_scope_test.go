package agent

import (
	"context"
	"errors"
	"image"
	"image/draw"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
)

// The words of the live session that had five points rejected.
const eraseThenDraw = "Okay, great. Now I want you to erase all of this and draw a diagram of the United States government."

const (
	excalidrawTitle = "Excalidraw Whiteboard - Chromium"
	gmailTitle      = "Inbox (3) - me@example.com - Gmail - Chromium"
)

func browser(title string) *hypr.Window { return &hypr.Window{Class: "chromium", Title: title} }

func TestEraseThenDraws(t *testing.T) {
	bare := Action{Op: "click"}
	for _, s := range []string{
		eraseThenDraw,
		"erase all of this and draw a diagram of the United States government",
		"Erase everything on the canvas. Then draw a cat.",
		"delete everything and draw a house",
		"open Excalidraw and wipe the whole canvas, then sketch a tree",
		"remove the old diagram and make a new diagram of the water cycle",
		"erase this and draw 3 branches of government", "erase this and draw three branches of government",
		"erase all of this and draw 2 boxes with 10 arrows from the first to the second",
	} {
		if fastPointNeedsVerify(bare, s, browser(excalidrawTitle)) {
			t.Errorf("%q on a canvas should use the local check", s)
		}
		if !fastPointNeedsVerify(bare, s, nil) || !fastPointNeedsVerify(bare, s, browser(gmailTitle)) {
			t.Errorf("%q must keep the close-up off a canvas", s)
		}
	}
	for _, s := range []string{
		"erase all of this", "erase all of this and",
		"Delete my Sketch account", "Delete the draw.io file", "Delete my sketch from Google Drive", "Remove the Paint app",
		"Delete my Draw.io account", "Remove Draw.io from Chrome", "Delete this and draw from my bank account",
		"Delete this and draw $500", "Delete this and draw €900 from the bank", "Delete this and draw $1,000 from checking",
		"delete this and draw up a contract",
		"delete this and draw funds from my bank account", "delete this and draw five hundred dollars from checking",
		"delete this and draw 500 from checking", "delete this and draw 500 from my joint savings account",
		"delete this and draw 200 USD", "delete this and draw 1,000 € now", "delete this and draw some cash",
		"delete my Sketch account and draw a cat", "delete this file and draw a diagram",
		"delete the drawing file and draw a cat", "delete the emails, then draw a cat",
		"don't erase all of this and draw a diagram",
		"send the email, erase all of this and draw a cat",
		eraseThenDraw + " Send it to Bob.", eraseThenDraw + " Then delete the email.", eraseThenDraw + " Then sign out.",
		"draw a diagram and submit it", "draw a cat then delete everything",
		"delete all of this and withdraw it", "delete all of this and drawer",
		"send the email", "buy it now", "delete this and open the next one",
	} {
		if !fastPointNeedsVerify(bare, s, browser(excalidrawTitle)) {
			t.Errorf("%q must keep the close-up even on a canvas", s)
		}
	}
	for _, label := range []string{"Delete", "Send", "Confirm", "Buy now"} {
		if !fastPointNeedsVerify(Action{Op: "click", Label: label}, eraseThenDraw, browser(excalidrawTitle)) {
			t.Errorf("label %q must keep the close-up", label)
		}
	}
}

func TestWindowTitles(t *testing.T) {
	for _, title := range []string{
		"Excalidraw", excalidrawTitle, "EXCALIDRAW WHITEBOARD - Chromium",
		"Untitled — Excalidraw — Mozilla Firefox", "Untitled - Excalidraw - Google Chrome",
		"Org chart | Excalidraw+ - Chromium", "tldraw - Brave",
		"Excalidraw | Hand-drawn look & feel • Collaborative • Secure - Google Chrome",
		"Excalidraw — Collaborative whiteboarding made easy - Chromium",
		"tldraw • very good free whiteboard - Chromium",
	} {
		if !showsCanvas(browser(title)) {
			t.Errorf("%q is a canvas", title)
		}
	}
	for _, title := range []string{
		"", " - Chromium", gmailTitle,
		"Excalidraw - me@example.com - Gmail - Chromium", "Excalidraw — Inbox — Mozilla Firefox",
		"Excalidraw | Delete account - Chromium", "excalidraw - Google Search - Chromium",
		"excalidraw/excalidraw: Virtual whiteboard - Chromium", "Not Excalidraw - Chromium", "myexcalidraw",
		// Dialogs of the browser itself.
		"Open File", "Save File", "Delete Excalidraw?", "DELETE EXCALIDRAW", "Excalidraw wants to delete files",
	} {
		if showsCanvas(browser(title)) {
			t.Errorf("%q is no canvas", title)
		}
	}
	for title, want := range map[string]bool{
		gmailTitle: true, "Gmail": true, "Excalidraw - me@example.com - Gmail - Chromium": true,
		"Gmail - Google Search - Chromium": false, "Excalidraw | Gmail - Chromium": false, "": false,
	} {
		if showsGmail(browser(title)) != want {
			t.Errorf("Gmail in %q = %t", title, !want)
		}
	}
	if !showsCanvas(&hypr.Window{Class: "org.mozilla.firefox", Title: "Untitled — Excalidraw — Mozilla Firefox"}) {
		t.Error("Firefox shows a canvas, too")
	}
	for _, name := range []string{"Excalidraw", "Gmail"} {
		if w := (&hypr.Window{Class: "org.gnome.Nautilus", Title: name}); showsCanvas(w) || showsGmail(w) {
			t.Errorf("a folder named %s is no web page", name)
		}
	}
	if showsCanvas(nil) || showsGmail(nil) {
		t.Error("no window shows nothing")
	}
}

func TestNavigationIcon(t *testing.T) {
	needs := func(icon, instr string, w *hypr.Window) bool {
		return fastPointNeedsVerify(Action{Op: "click", Icon: icon}, instr, w)
	}
	for _, s := range []string{
		"Back to inbox", "Back to inbox arrow", "back arrow", "left-pointing back arrow",
		"Newer", "older message", "older message chevron", "right arrow for older messages",
		"Search", "search mail icon", "magnifying glass", "next email",
	} {
		// A finished or later step of the request says nothing about this icon.
		if needs(s, "", nil) || needs(s, "delete this email and go back to the inbox", nil) {
			t.Errorf("%q should use the local check", s)
		}
	}
	for _, s := range []string{"left arrow", "left-pointing arrow", "left arrow icon in the top toolbar"} {
		if needs(s, "", browser(gmailTitle)) || !needs(s, "", nil) {
			t.Errorf("%q is navigation in Gmail only", s)
		}
	}
	for _, s := range []string{
		"arrow", "right arrow", "up arrow", "send arrow", "left send arrow", "send message arrow", "paper plane", "next arrow",
		"back arrow or trash", "search and delete", "search/delete", "back up", "backup", "backspace",
		"feedback", "research", "send back", "back to checkout", "back 🗑", "search ➤", "zurück", "forward arrow",
		"trash can", "archive box", "shopping cart", "pencil", "inbox", "message button", "x", "→",
	} {
		if !needs(s, "", browser(gmailTitle)) {
			t.Errorf("%q must keep the close-up", s)
		}
	}
}

// localClickCases never had a control the close-up could confirm, or only
// navigate. The preview rig rejects everything, as it did in the live session.
var localClickCases = []struct {
	name, title, line, instr string
	count                    int
}{
	{"canvas point", excalidrawTitle, "click 512 340", eraseThenDraw, 1},
	{"canvas text", excalidrawTitle, "double_click 512 340", eraseThenDraw, 2},
	{"back to inbox", gmailTitle, "click_icon 512 340 Back to inbox arrow", "go back to my inbox", 1},
	{"left arrow", gmailTitle, "click_icon 512 340 left arrow", "go back to my inbox", 1},
	{"older message", gmailTitle, "click_icon 512 340 older message chevron", "delete this email and open the older one", 1},
	{"search", gmailTitle, "click_icon 512 340 search magnifying glass", "search for the invoice", 1},
}

func fastClickJob(t *testing.T, d *desktopRequest, line, instr string, saw *screen.Shot) *streamJob {
	t.Helper()
	e, err := ParseFastCommand(line)
	if err != nil {
		t.Fatal(err)
	}
	a, err := ParseStreamTool(e.Name, e.Args)
	if err != nil {
		t.Fatal(err)
	}
	return &streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw, instruction: instr}
}

func TestCanvasAndNavigationClicksSkipCloseup(t *testing.T) {
	for _, tc := range localClickCases {
		t.Run(tc.name, func(t *testing.T) {
			r, v, saw, w := newPointFirstRig(t)
			w.Class, w.Title = "chromium", tc.title
			v.answers = []string{`{"match":false}`}
			keys := &captureKeys{}
			r.s.Hands.Keys = keys
			d := newDesktopRequest(t.Context())
			defer d.cancel()
			j := fastClickJob(t, d, tc.line, tc.instr, saw)
			run := streamRun{StreamSession: &r.s}
			if _, err := run.groundedClick(j); err != nil {
				t.Fatal(err)
			}
			// "point" also keeps an unconfirmed click from ending the request.
			if v.calls != 0 || j.timing.Targeting != "point" || keys.button != input.Left || keys.count != tc.count {
				t.Fatalf("verify=%d targeting=%q button=%v count=%d", v.calls, j.timing.Targeting, keys.button, keys.count)
			}
		})
	}
}

func TestLocalClicksKeepEveryOtherGuard(t *testing.T) {
	type rig struct {
		r   *streamRig
		w   *hypr.Window
		saw *screen.Shot
		d   *desktopRequest
		j   *streamJob
	}
	capture := func(g rig, change func()) {
		g.r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			change()
			return cloneShotWithTime(g.saw, time.Now()), nil
		}
	}
	stopped := errors.New("stopped")
	for _, guard := range []struct {
		name  string
		setup func(*testing.T, rig)
		want  error
	}{
		{"changed target", func(t *testing.T, g rig) {
			moved := pointTestShot(t, g.saw.Monitor, g.saw.Width, g.saw.Height, time.Now().Add(time.Second), func(img *image.RGBA) {
				draw.Draw(img, img.Bounds(), image.Black, image.Point{}, draw.Src)
			})
			g.r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) { return moved, nil }
		}, errTargetChanged},
		{"stale frame", func(_ *testing.T, g rig) {
			g.r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
				return cloneShotWithTime(g.saw, g.saw.TakenAt.Add(-time.Second)), nil
			}
		}, errTargetChanged},
		{"other monitor", func(_ *testing.T, g rig) {
			other := *g.saw
			other.Monitor.Name = "DP-2"
			g.r.latest.Store(&other)
		}, errTargetChanged},
		{"window changed", func(_ *testing.T, g rig) { capture(g, func() { g.w.Title = "Other" }) }, errTargetChanged},
		{"overlay", func(_ *testing.T, g rig) {
			g.r.s.IgnoreTarget = func(*screen.Shot, float64, float64) bool { return true }
		}, errOutsideWindow},
		{"cancelled", func(_ *testing.T, g rig) {
			ctx, cancel := context.WithCancelCause(g.j.ctx)
			g.j.ctx = ctx
			capture(g, func() { cancel(stopped) })
		}, stopped},
		{"physical mouse", func(_ *testing.T, g rig) {
			capture(g, func() { g.d.pauseGen.Add(1); g.d.paused.Store(true); g.j.dropped.Store(true) })
		}, nil},
	} {
		for _, tc := range localClickCases {
			t.Run(guard.name+"/"+tc.name, func(t *testing.T) {
				r, _, saw, w := newPointFirstRig(t)
				w.Class, w.Title = "chromium", tc.title
				d := newDesktopRequest(t.Context())
				defer d.cancel()
				j := fastClickJob(t, d, tc.line, tc.instr, saw)
				guard.setup(t, rig{r, w, saw, d, j})
				run := streamRun{StreamSession: &r.s}
				_, err := run.groundedClick(j)
				if err == nil || guard.want != nil && !errors.Is(err, guard.want) || len(r.keys.log) != 0 {
					t.Fatalf("err=%v clicks=%v, want %v and none", err, r.keys.log, guard.want)
				}
			})
		}
	}
}

// Select all, Delete and a drag don't show that a window is a canvas.
func TestKeyboardEraseIsNoProofOfCanvas(t *testing.T) {
	for _, tc := range []struct{ class, title string }{
		{"chromium", gmailTitle}, {"org.gnome.Nautilus", "Files"}, {"org.gnome.Nautilus", "Excalidraw"},
	} {
		t.Run(tc.class+" "+tc.title, func(t *testing.T) {
			r, v, saw, w := newPointFirstRig(t)
			w.Class, w.Title, v.answers = tc.class, tc.title, []string{`{"match":false}`}
			d := newDesktopRequest(t.Context())
			defer d.cancel()
			run := streamRun{StreamSession: &r.s, request: d}
			batch := new(streamBatch)
			var j *streamJob
			for _, line := range []string{"key ctrl+a", "key Delete", "drag 300 300 400 400", "click 512 340"} {
				if j != nil && j.timing.Err != nil {
					t.Fatal(j.timing.Err)
				}
				r.keys.log = nil
				j = fastClickJob(t, d, line, eraseThenDraw, saw)
				j.batch, j.frame = batch, saw.JPEG
				run.perform(j)
			}
			if !errors.Is(j.timing.Err, errCheckRejected) || v.calls != 1 || len(r.keys.log) != 0 {
				t.Fatalf("err=%v verify=%d input=%v", j.timing.Err, v.calls, r.keys.log)
			}
		})
	}
}

// The focused canvas says nothing about a neighboring tile.
func TestPointBesideCanvasKeepsCloseup(t *testing.T) {
	r, v, saw, w := newPointFirstRig(t)
	w.Class, w.Title, w.Size[0], v.answers = "chromium", excalidrawTitle, 600, []string{`{"match":false}`}
	d := newDesktopRequest(t.Context())
	defer d.cancel()
	run := streamRun{StreamSession: &r.s}
	j := fastClickJob(t, d, "click 512 340", eraseThenDraw, saw)
	if _, err := run.groundedClick(j); !errors.Is(err, errCheckRejected) || v.calls != 1 || len(r.keys.log) != 0 {
		t.Fatalf("err=%v verify=%d clicks=%v", err, v.calls, r.keys.log)
	}
}

func TestCloseupRulesUnchangedOutsideFastLoop(t *testing.T) {
	for _, tc := range localClickCases {
		t.Run(tc.name, func(t *testing.T) {
			r, v, saw, w := newPointFirstRig(t)
			w.Class, w.Title = "chromium", tc.title
			v.fast, v.answers = false, []string{`{"match":false}`}
			d := newDesktopRequest(t.Context())
			defer d.cancel()
			run := streamRun{StreamSession: &r.s}
			_, err := run.groundedClick(fastClickJob(t, d, tc.line, tc.instr, saw))
			if !errors.Is(err, errCheckRejected) || v.calls != 1 || len(r.keys.log) != 0 {
				t.Fatalf("err=%v verify=%d clicks=%v", err, v.calls, r.keys.log)
			}
		})
	}
}
