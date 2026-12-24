package agent

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

func TestIconHoverFirst(t *testing.T) {
	for _, icon := range []string{"pencil", "settings gear", "back arrow", "close x", "pin"} {
		if !iconHoverFirst(Action{Op: "click", Icon: icon}, "open it") {
			t.Errorf("%q should be checked once, while hovered", icon)
		}
	}
	for _, c := range [][2]string{
		{"trash can", ""}, {"delete x", ""}, {"paper plane", ""}, {"garbage bin", ""}, {"shopping cart", ""},
		{"power symbol", ""}, {"pencil", "send the email"}, {"pencil", "メールを送って"}, {"ゴミ箱", ""}, {"→", ""}, {"", "click it"},
	} {
		if iconHoverFirst(Action{Op: "click", Icon: c[0]}, c[1]) {
			t.Errorf("%q for %q must be checked before hovering", c[0], c[1])
		}
	}
}

func TestIconCheckedOnceWhileHovered(t *testing.T) {
	const yes, no = `{"match":true}`, `{"match":false}`
	gray := func(v uint8) *image.Uniform { return image.NewUniform(color.RGBA{v, v, v, 255}) }
	mon := hypr.Monitor{Name: "DP-1", X: -2560, Y: 100, Width: 5120, Height: 2880, Scale: 2}
	// The icon is centered on (640, 360). Its core spans 632..648 by 355..365.
	icon := func(bg uint8, extra func(*image.RGBA)) *screen.Shot {
		return pointTestShot(t, mon, 1280, 720, time.Now(), func(img *image.RGBA) {
			draw.Draw(img, image.Rect(600, 330, 680, 390), gray(bg), image.Point{}, draw.Src)
			draw.Draw(img, image.Rect(635, 357, 645, 363), gray(30), image.Point{}, draw.Src)
			if extra != nil {
				extra(img)
			}
		})
	}
	rest, hover := icon(240, nil), icon(215, nil)
	tooltip := icon(215, func(img *image.RGBA) {
		draw.Draw(img, image.Rect(600, 330, 630, 390), gray(20), image.Point{}, draw.Src)
	})
	tooltip2 := icon(215, func(img *image.RGBA) {
		draw.Draw(img, image.Rect(600, 330, 630, 390), gray(120), image.Point{}, draw.Src)
	})
	otherIcon := icon(215, func(img *image.RGBA) {
		draw.Draw(img, image.Rect(638, 357, 648, 363), gray(30), image.Point{}, draw.Src)
	})

	for _, tc := range []struct {
		name    string
		frames  []*screen.Shot // captured in order, then the last one repeats
		answers []string
		verify  int
		crop    *screen.Shot // what the last close-up must show
		titled  bool         // the window title changes during the close-up
		covered bool         // an overlay covers the point once hovered
		wantErr error
	}{
		{name: "no hover effect", frames: []*screen.Shot{rest}, verify: 1, crop: rest},
		{name: "hover effect", frames: []*screen.Shot{rest, hover}, verify: 1, crop: hover},
		{name: "hover effect one frame late", frames: []*screen.Shot{rest, rest, hover}, verify: 1, crop: hover},
		{name: "rejected", frames: []*screen.Shot{rest, hover}, answers: []string{no}, verify: 1, wantErr: errCheckRejected},
		{name: "icon moves during check", frames: []*screen.Shot{rest, hover, hover, otherIcon}, verify: 1, wantErr: errTargetChanged},
		{name: "icon restyled during check", frames: []*screen.Shot{rest, rest, rest, hover}, verify: 1, wantErr: errTargetChanged},
		{name: "tooltip during check", frames: []*screen.Shot{rest, hover, hover, tooltip}, verify: 2, crop: tooltip},
		{name: "tooltip frame rejected", frames: []*screen.Shot{rest, hover, hover, tooltip}, answers: []string{yes, no}, verify: 2, wantErr: errCheckRejected},
		{name: "still changing after second check", frames: []*screen.Shot{rest, hover, hover, tooltip, tooltip, tooltip2}, verify: 2, wantErr: errTargetChanged},
		{name: "never settles", frames: []*screen.Shot{rest, hover, rest, hover, rest, hover, rest, hover}, wantErr: errTargetChanged},
		{name: "changed before hover", frames: []*screen.Shot{hover}, wantErr: errTargetChanged},
		{name: "window changes during check", frames: []*screen.Shot{rest}, verify: 1, titled: true, wantErr: errTargetChanged},
		{name: "covered while hovered", frames: []*screen.Shot{rest}, covered: true, wantErr: errOutsideWindow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, v, _, w := newPointFirstRig(t)
			saw := cloneShotWithTime(rest, time.Now())
			r.latest.Store(saw)
			v.answers = tc.answers
			var crop []byte
			v.onVerify = func(_ int, req stream.PreviewRequest) {
				crop = req.JPEG
				if x, _, _ := r.ptr.CursorPos(); x == 0 {
					t.Error("close-up ran before the pointer reached the icon")
				}
				if tc.titled {
					w.Title = "Other"
				}
			}
			n := 0
			r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
				s := tc.frames[min(n, len(tc.frames)-1)]
				n++
				return cloneShotWithTime(s, time.Now()), nil
			}
			r.s.IgnoreTarget = func(*screen.Shot, float64, float64) bool {
				x, _, _ := r.ptr.CursorPos()
				return tc.covered && x != 0
			}
			a, err := ParseStreamTool("click_icon", []byte(`{"target":"pencil","x":500,"y":500}`))
			if err != nil {
				t.Fatal(err)
			}
			d := newDesktopRequest(t.Context())
			defer d.cancel()
			run := streamRun{StreamSession: &r.s}
			_, err = run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw})
			clicks := 1
			if tc.wantErr != nil {
				clicks = 0
			}
			if !errors.Is(err, tc.wantErr) || len(r.keys.log) != clicks || v.calls != tc.verify {
				t.Fatalf("err=%v clicks=%v verify=%d, want %v, %d clicks and %d checks", err, r.keys.log, v.calls, tc.wantErr, clicks, tc.verify)
			}
			if tc.crop != nil {
				if want, err := controlCrop(tc.crop, 500, 500); err != nil || !bytes.Equal(crop, want) {
					t.Fatal("the click was not confirmed on the final frame")
				}
			}
		})
	}
}

// Hovering another tile can move the focus there, so that icon is still
// checked before the pointer goes near it.
func TestIconOutsideFocusedWindowCheckedBeforeHover(t *testing.T) {
	r, v, saw, w := newPointFirstRig(t)
	w.Size[0] = 600
	v.answers = []string{`{"match":false}`}
	a, _ := ParseStreamTool("click_icon", []byte(`{"target":"pencil","x":500,"y":500}`))
	d := newDesktopRequest(t.Context())
	defer d.cancel()
	run := streamRun{StreamSession: &r.s}
	_, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw})
	if x, y, _ := r.ptr.CursorPos(); !errors.Is(err, errCheckRejected) || v.calls != 1 || x != 0 || y != 0 {
		t.Fatalf("err=%v verify=%d pointer=(%v,%v), want a rejection before any move", err, v.calls, x, y)
	}
}

// The model's frame is decoded while the fresh capture is under way.
func BenchmarkPointFirstClickDuringCapture(b *testing.B) {
	r, _, saw, _ := newPointFirstRig(b)
	base := pointTestShot(b, saw.Monitor, 1280, 720, time.Now(), nil)
	updated := pointTestShot(b, saw.Monitor, 1280, 720, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
		draw.Draw(img, image.Rect(1180, 8, 1268, 28), image.Black, image.Point{}, draw.Src)
	})
	r.latest.Store(updated)
	r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
		time.Sleep(20 * time.Millisecond)
		return updated, nil
	}
	a, err := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
	if err != nil {
		b.Fatal(err)
	}
	d := newDesktopRequest(context.Background())
	defer d.cancel()
	run := streamRun{StreamSession: &r.s}
	for b.Loop() {
		r.keys.log = r.keys.log[:0]
		if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: base, shot: updated}); err != nil {
			b.Fatal(err)
		}
	}
}
