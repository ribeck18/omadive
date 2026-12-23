package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/grounding"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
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

func TestClickMissReturnsWithoutPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newStreamRig()
		w := hypr.Window{Address: "term", Class: "terminal", Title: "Previous window", Size: [2]int{2560, 1440}}
		r.s.FocusedWindow = func() (*hypr.Window, error) { return &w, nil }
		var captures int
		r.s.CaptureLabel = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			captures++
			return nil, grounding.ErrNotFound
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		origin := w
		d.updateFocus(Action{Op: "open_url", URL: "mail.google.com"}, &origin)
		run := streamRun{StreamSession: &r.s}
		for i, title := range []string{"Previous window", "Inbox - Gmail", "Inbox - Gmail"} {
			if i == 1 {
				w.Address, w.Class, w.Title = "browser", "chromium", title
			}
			if i == 2 {
				// Reusing the focused tab must still attempt a fresh lookup.
				origin = w
				d.updateFocus(Action{Op: "browser_navigate", URL: "mail.google.com"}, &origin)
			}
			start := time.Now()
			job := &streamJob{ctx: d.ctx, request: d, early: true, action: Action{Op: "click", Label: "Compose", Count: 1}}
			_, err := run.groundedClick(job)
			if !errors.Is(err, grounding.ErrNotFound) || !strings.Contains(err.Error(), "switch") || strings.Contains(err.Error(), "browser elements") || time.Since(start) > 0 || captures != i {
				t.Fatalf("%s: %v, elapsed %s, %d captures", title, err, time.Since(start), captures)
			}
		}
	})
}

type explicitClickRig struct{ iconCheckRig }

func (r explicitClickRig) Continue(context.Context) error { return r.write("continue") }

func verifiedIconRig(t *testing.T, r *streamRig) iconCheckRig {
	t.Helper()
	shot := *r.Latest()
	shot.Width, shot.Height = 320, 180
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, shot.Width, shot.Height)), nil); err != nil {
		t.Fatal(err)
	}
	shot.JPEG = b.Bytes()
	r.s.CaptureLabel = func(context.Context, hypr.Monitor) (*screen.Shot, error) { return &shot, nil }
	return iconCheckRig{r, `{"match":true}`}
}

func TestFailedClickAllowsTabSwitchAndRecovery(t *testing.T) {
	for _, combo := range []string{"ctrl+tab", "ctrl+shift+tab", "ctrl+1"} {
		t.Run(combo, func(t *testing.T) {
			r := newStreamRig()
			r.s.GroundClicks = true
			r.s.Session = verifiedIconRig(t, r)
			capture := r.s.CaptureLabel
			first := true
			r.s.CaptureLabel = func(ctx context.Context, m hypr.Monitor) (*screen.Shot, error) {
				if first {
					first = false
					return nil, grounding.ErrNotFound
				}
				return capture(ctx, m)
			}
			r.s.Hands.TypeText = func(_ context.Context, text string) error { return r.write("typed " + text) }
			r.run(t, true)
			r.events <- call("miss", "click", `{"label":"Compose"}`)
			if got := streamRead(t, r.writes); !strings.Contains(got, "ERROR") || !strings.Contains(got, "shortcut") {
				t.Fatal(got)
			}
			r.events <- call("switch", "key", `{"combo":"`+combo+`"}`)
			r.expect(t, "switch true ok")
			// A missed label must never turn a bare coordinate into a press.
			r.events <- call("guess", "click", clickArgs)
			r.expect(t, "guess false ERROR")
			r.events <- call("select", "click_icon", `{"target":"pencil","x":500,"y":500}`)
			r.expect(t, "select true click dispatched")
			r.events <- call("write", "type", `{"text":"draft"}`)
			r.expect(t, "typed draft", "write true ok")
			if !slices.Equal(r.keys.log, []string{"combo " + combo, "click1"}) {
				t.Fatal(r.keys.log)
			}
		})
	}
}

type uncertainClickKeys struct{ fakeKeys }

func (k *uncertainClickKeys) Click(b input.Button, n int) error {
	k.fakeKeys.Click(b, n)
	return errors.New("lost acknowledgement")
}

func TestUncertainClickDoesNotRetryOrBlockTabRecovery(t *testing.T) {
	r := newStreamRig()
	keys := &uncertainClickKeys{}
	r.s.Hands.Keys, r.s.GroundClicks = keys, true
	r.s.Session = verifiedIconRig(t, r)
	r.run(t, true)
	r.events <- call("click", "click_icon", `{"target":"pencil","x":500,"y":500}`)
	if got := streamRead(t, r.writes); !strings.Contains(got, "may have taken effect") {
		t.Fatal(got)
	}
	r.events <- call("recover", "key", `{"combo":"ctrl+tab"}`)
	r.expect(t, "recover true ok")
	if !slices.Equal(keys.log, []string{"click1", "combo ctrl+tab"}) {
		t.Fatal(keys.log)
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
	for _, mode := range []string{"verified", "rejected", "moved", "warped-wrong", "wrong-window", "overlay", "lost-focus", "tab-switch", "hover-style", "never-settles"} {
		t.Run(mode, func(t *testing.T) {
			r := newStreamRig()
			v := &sequenceCheckRig{iconCheckRig: iconCheckRig{r, `{"match":true}`}}
			if mode == "rejected" {
				v.answer = `{"match":false}`
			}
			if mode == "moved" {
				v.then = `{"match":false}` // something else is under the pointer now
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
				if (mode == "moved" || mode == "hover-style") && n > 1 || mode == "never-settles" && n%2 == 0 {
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
			if mode == "verified" || mode == "hover-style" {
				if !strings.Contains(result, "click dispatched") || len(r.keys.log) != 1 {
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

// sequenceCheckRig can answer later close-ups differently from the first.
type sequenceCheckRig struct {
	iconCheckRig
	then  string
	calls int
	texts []string
}

func (s *sequenceCheckRig) Preview(_ context.Context, req stream.PreviewRequest) (json.RawMessage, error) {
	s.calls++
	s.texts = append(s.texts, req.Text)
	if s.calls > 1 && s.then != "" {
		return json.RawMessage(s.then), nil
	}
	return json.RawMessage(s.answer), nil
}

// A blank frame has no text for OCR to find, so each click depends on the
// model's own point. Only a confirmed point may be pressed.
func TestMissedLabelFallsBackToCheckedPoint(t *testing.T) {
	for _, tc := range []struct {
		name, args, answer, want string
		checks, clicks           int
	}{
		{"confirmed", `{"label":"Delete","x":250,"y":500}`, `{"match":true}`, "click dispatched", 1, 1},
		{"rejected", `{"label":"Delete","x":250,"y":500}`, `{"match":false}`, "close-up did not confirm", 1, 0},
		{"garbled", `{"label":"Delete","x":250,"y":500}`, `nope`, "close-up did not confirm", 1, 0},
		{"harmless", `{"label":"Compose","x":250,"y":500}`, `{"match":false}`, "click dispatched", 0, 1},
		{"no point", `{"label":"Delete"}`, `{"match":true}`, "ERROR", 0, 0},
		{"invalid point", `{"label":"Delete","x":1200,"y":500}`, `{"match":true}`, "ERROR", 0, 0},
		{"outside window", `{"label":"Delete","x":900,"y":500}`, `{"match":true}`, "outside focused window", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newStreamRig()
			v := &sequenceCheckRig{iconCheckRig: verifiedIconRig(t, r)}
			v.answer = tc.answer
			r.s.Session, r.s.GroundClicks = v, true
			r.s.FocusedWindow = func() (*hypr.Window, error) {
				return &hypr.Window{Address: "a", Class: "terminal", At: [2]int{-2560, 100}, Size: [2]int{1280, 1440}}, nil
			}
			r.run(t, true)
			r.events <- call("c", "click", tc.args)
			if got := streamRead(t, r.writes); !strings.Contains(got, tc.want) {
				t.Fatal(got)
			}
			if v.calls != tc.checks || len(r.keys.log) != tc.clicks {
				t.Fatalf("%d checks, input %v", v.calls, r.keys.log)
			}
			if tc.checks > 0 && !strings.Contains(v.texts[0], "Delete") {
				t.Fatal(v.texts)
			}
			if tc.clicks > 0 {
				if x, y, _ := r.ptr.CursorPos(); x != -2560+640 || y != 100+720 {
					t.Fatalf("pressed at %v,%v", x, y)
				}
			}
		})
	}
}

func TestSameSpotToleratesOnlyHoverDecoration(t *testing.T) {
	s := &screen.Shot{Width: 2560, Height: 1440}
	if !sameSpot(s, 500, 500, 500, 500+1000*2.0/1440) || sameSpot(s, 500, 500, 500, 500+1000*12.0/1440) || sameSpot(s, 500, 500, 510, 500) {
		t.Fatal("wrong hover tolerance")
	}
}

func TestDifferentPageIsNotDuplicateLaunch(t *testing.T) {
	d := desktopRequest{}
	d.recordAction(Action{Op: "open_url", URL: "mail.google.com"})
	if d.alreadyPerformed(Action{Op: "open_url", URL: "https://mail.google.com/mail/u/2/#inbox/messageID"}) {
		t.Fatal("suppressed deep link")
	}
}

func TestOpenAIClickThenTypeInOneBatch(t *testing.T) {
	r := newStreamRig()
	r.s.GroundClicks = true
	r.s.Session = explicitClickRig{verifiedIconRig(t, r)}
	r.s.Hands.TypeText = func(_ context.Context, text string) error {
		return r.write("typed " + text)
	}
	r.run(t, true)
	first := call("edit", "click_icon", `{"target":"pencil","x":500,"y":500}`)
	first.MoreInBatch = true
	r.events <- first
	r.expect(t, "edit true click dispatched")
	r.events <- call("type", "type", `{"text":"draft"}`)
	r.expect(t, "typed draft", "type true ok")
	fresh := *r.Latest()
	fresh.TakenAt, fresh.JPEG = time.Now(), []byte("B")
	r.frames <- &fresh
	r.expect(t, "frame B", "continue")
}

func TestUnverifiedPointAndDependentTypingNeverReachDesktop(t *testing.T) {
	r := newStreamRig()
	r.s.GroundClicks = true
	r.s.Hands.TypeText = func(context.Context, string) error { return r.write("unexpected typing") }
	r.s.OnEvent = func(e Event) {
		if e.Kind == "action" && e.Op == "click" {
			t.Error("announced a rejected click to the overlay")
		}
	}
	r.run(t, true)
	point := call("miss", "click", clickArgs)
	point.MoreInBatch = true
	r.events <- point
	r.events <- call("dependent", "type", `{"text":"wrong field"}`)
	r.expect(t, "miss true ERROR", "dependent false ERROR")
	if x, y, _ := r.ptr.CursorPos(); x != 0 || y != 0 || len(r.keys.log) != 0 {
		t.Fatalf("moved to %v,%v with %v", x, y, r.keys.log)
	}
}

func TestCoordinateProviderChecksActualCursorBeforePress(t *testing.T) {
	r := newStreamRig()
	r.s.Hands.Pointer = &missPointer{}
	r.run(t, true)
	r.events <- call("point", "click", clickArgs)
	r.expect(t, "point false ERROR")
	if len(r.keys.log) != 0 {
		t.Fatal(r.keys.log)
	}
}
