package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/grounding"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

func TestNamedClickAlwaysDropsCoordinates(t *testing.T) {
	a, err := ParseStreamTool("click", []byte(`{"x":888,"y":12,"label":" Compose "}`))
	if err != nil || a.Label != "Compose" || a.X != nil || a.Y != nil || a.Count != 1 || a.Summary() != "click Compose" {
		t.Fatalf("%+v %v", a, err)
	}
	for _, bad := range []struct{ name, data string }{
		{"click", `{"x":23,"y":14,"label":""}`},
		{"click", `{"label":" \n "}`},
		{"click_icon", `{"label":"Send","x":450,"y":128}`},
		{"click_icon", `{"target":"pencil"}`},
		{"click_icon", `{"target":"pencil","x":1001,"y":12}`},
	} {
		if _, err := ParseStreamTool(bad.name, []byte(bad.data)); err == nil {
			t.Fatalf("accepted %q", bad.data)
		}
	}
}

func TestEarlyClickWaitsForLaunchedWindow(t *testing.T) {
	for _, tc := range []struct {
		action       Action
		title, label string
	}{
		{Action{Op: "open_url", URL: "mail.google.com"}, "Inbox - Gmail", "Compose"},
		{Action{Op: "open_url", URL: "github.com"}, "Settings - GitHub", "Settings"},
		{Action{Op: "launch", App: "Files"}, "Home - Files", "Downloads"},
	} {
		t.Run(tc.title, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newStreamRig()
				start := time.Now()
				r.s.FocusedWindow = func() (*hypr.Window, error) {
					w := &hypr.Window{Address: "same", Class: "chromium", Title: "Previously open tab", Size: [2]int{2560, 1440}}
					if time.Since(start) >= 3*time.Second {
						w.Title = tc.title
					}
					return w, nil
				}
				lookup := errors.New("reached intended window")
				r.s.CaptureLabel = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
					if time.Since(start) < 3*time.Second {
						t.Fatal("looked for a control in the previous window")
					}
					return nil, lookup
				}
				request := newDesktopRequest(t.Context())
				defer request.cancel()
				request.lastVisual = start
				request.expectedSite = tc.action.URL
				request.progress = []Action{tc.action}
				run := streamRun{StreamSession: &r.s}
				job := &streamJob{ctx: request.ctx, request: request, early: true, action: Action{Op: "click", Label: tc.label, Count: 1}}
				if _, err := run.groundedClick(job); !errors.Is(err, lookup) {
					t.Fatalf("gave up after %s: %v", time.Since(start), err)
				}
				// A final handoff must not be held up by the extended
				// grace period when the new page never appeared.
				request.handoffPending.Store(true)
				request.lastVisual = time.Now().Add(-3 * time.Second)
				r.s.FocusedWindow = func() (*hypr.Window, error) {
					return &hypr.Window{Address: "old", Title: "Wrong page", Size: [2]int{500, 500}}, nil
				}
				start = time.Now()
				if _, err := run.groundedClick(job); !errors.Is(err, grounding.ErrNotFound) || time.Since(start) > 0 {
					t.Fatalf("delayed final response by %s: %v", time.Since(start), err)
				}
			})
		})
	}
}

func TestMissPreventsFurtherInputAcrossBatches(t *testing.T) {
	r := newStreamRig()
	r.s.GroundClicks = true
	r.s.Hands.TypeText = func(context.Context, string) error { t.Error("typed into wrong field"); return nil }
	r.run(t, true)
	r.events <- call("wrong", "click", clickArgs)
	r.expect(t, "wrong false ERROR")
	r.events <- call("again", "click_icon", `{"target":"pen","x":300,"y":400}`)
	r.events <- call("type", "type", `{"text":"private"}`)
	r.expect(t, "again true ERROR", "type true ERROR")
	if len(r.keys.log) > 0 {
		t.Fatal(r.keys.log)
	}
	if x, y, _ := r.ptr.CursorPos(); x != 0 || y != 0 {
		t.Fatal("hovered an unverified point")
	}
}

type iconCheckRig struct {
	*streamRig
	answer string
}

func (s iconCheckRig) Preview(_ context.Context, req stream.PreviewRequest) (json.RawMessage, error) {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(req.JPEG))
	if err != nil || req.Tool.Name != "verify" || cfg.Width != 384 || cfg.Height != 224 || !strings.Contains(req.Text, "pencil") {
		return nil, errors.New("bad preview context")
	}
	return json.RawMessage(s.answer), nil
}

type missPointer struct{ fakePointer }

func (p *missPointer) CursorPos() (float64, float64, error) {
	x, y, e := p.fakePointer.CursorPos()
	return x + 13, y, e
}

func TestIconRequiresCurrentVerifiedTargetAndActualCursor(t *testing.T) {
	for _, mode := range []string{"verified", "rejected", "moved", "warped-wrong", "wrong-window", "overlay", "lost-focus", "tab-switch"} {
		t.Run(mode, func(t *testing.T) {
			r := newStreamRig()
			v := iconCheckRig{r, `{"match":true}`}
			if mode == "rejected" {
				v.answer = `{"match":false}`
			}
			if mode == "warped-wrong" {
				r.s.Hands.Pointer = &missPointer{}
			}
			base := *r.Latest()
			base.Width, base.Height = 320, 180
			render := func(shade byte) *screen.Shot {
				s := base
				img := image.NewGray(image.Rect(0, 0, s.Width, s.Height))
				for i := range img.Pix {
					img.Pix[i] = shade
				}
				var b bytes.Buffer
				if err := jpeg.Encode(&b, img, nil); err != nil {
					t.Fatal(err)
				}
				s.JPEG = b.Bytes()
				return &s
			}
			before, after := render(170), render(10)
			n := 0
			r.s.CaptureLabel = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
				n++
				if mode == "moved" && n > 1 {
					return after, nil
				}
				return before, nil
			}
			calls := 0
			r.s.FocusedWindow = func() (*hypr.Window, error) {
				calls++
				w := &hypr.Window{Address: "a", At: [2]int{-2560, 100}, Size: [2]int{2560, 1440}}
				if mode == "wrong-window" {
					w.Size[0] = 200
				}
				if mode == "lost-focus" && calls > 1 {
					w.Address = "b"
				}
				if mode == "tab-switch" && calls > 1 {
					w.Title = "different tab in same window"
				}
				return w, nil
			}
			r.s.IgnoreTarget = func(*screen.Shot, float64, float64) bool { return mode == "overlay" }
			r.s.Session = v
			r.s.GroundClicks = true
			r.run(t, true)
			r.events <- call("i", "click_icon", `{"target":"pencil","x":500,"y":500}`)
			result := streamRead(t, r.writes)
			if mode == "verified" {
				if !strings.Contains(result, "verified click dispatched") || len(r.keys.log) != 1 {
					t.Fatal(result, r.keys.log)
				}
				return
			}
			if !strings.Contains(result, "ERROR") || len(r.keys.log) > 0 {
				t.Fatal(result, r.keys.log)
			}
		})
	}
}

type hotkeyPointer struct {
	fakePointer
	clicks int
	err    error
}

func (p *hotkeyPointer) ClickUnmodified() error {
	p.clicks++
	return p.err
}

func TestClickWhileHoldingPushToTalk(t *testing.T) {
	for _, fail := range []bool{false, true} {
		r := newStreamRig()
		p := &hotkeyPointer{}
		if fail {
			p.err = errors.New("uncertain dispatch")
		}
		r.s.Hands.Pointer = p
		x, y := 120.0, 200.0
		a := Action{Op: "click", Label: "Compose", X: &x, Y: &y, Count: 1, unmodified: true}
		_, err := r.s.Hands.exec(t.Context(), a, r.Latest(), func() error {
			if p.clicks != 0 {
				t.Error("clicked before checking hover")
			}
			return nil
		})
		if err != p.err || p.clicks != 1 || len(r.keys.log) != 0 {
			t.Errorf("wanted one unmodified click, got %d, other inputs %v, err %v", p.clicks, r.keys.log, err)
		}
	}
}

func TestDifferentPageIsNotDuplicateLaunch(t *testing.T) {
	d := desktopRequest{progress: []Action{{Op: "open_url", URL: "mail.google.com"}}}
	if d.alreadyPerformed(Action{Op: "open_url", URL: "https://mail.google.com/mail/u/2/#inbox/messageID"}) {
		t.Fatal("suppressed deep link")
	}
}

type explicitClickRig struct{ iconCheckRig }

func (r explicitClickRig) Continue(context.Context) error { return r.write("continue") }

func TestOpenAIDefersKeystrokesPlannedBeforeClick(t *testing.T) {
	r := newStreamRig()
	r.s.GroundClicks = true
	r.s.Session = explicitClickRig{iconCheckRig{r, `{"match":true}`}}
	r.s.Hands.TypeText = func(_ context.Context, text string) error {
		return r.write("typed " + text)
	}
	shot := *r.Latest()
	shot.Width, shot.Height = 320, 180
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, shot.Width, shot.Height)), nil); err != nil {
		t.Fatal(err)
	}
	shot.JPEG = b.Bytes()
	r.s.CaptureLabel = func(context.Context, hypr.Monitor) (*screen.Shot, error) { return &shot, nil }
	r.run(t, true)
	first := call("edit", "click_icon", `{"target":"pencil","x":500,"y":500}`)
	first.MoreInBatch = true
	r.events <- first
	r.events <- call("stale", "type", `{"text":"wrong focus"}`)
	if result := streamRead(t, r.writes); !strings.Contains(result, "verified click dispatched") {
		t.Fatal(result)
	}
	r.expect(t, "stale true ERROR")
	fresh := *r.Latest()
	fresh.TakenAt, fresh.JPEG = time.Now(), []byte("B")
	r.frames <- &fresh
	r.expect(t, "frame B", "continue")
	// The next response, made with the updated screen, can still type.
	r.events <- call("fresh", "type", `{"text":"correct focus"}`)
	r.expect(t, "typed correct focus", "fresh true ok")
}
