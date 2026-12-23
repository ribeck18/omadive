package agent

import (
	"context"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
)

// reachClick runs one point-first click on the request prepared by setup.
func reachClick(t *testing.T, r *streamRig, saw *screen.Shot, args string, setup func(*desktopRequest)) (*streamRun, error) {
	t.Helper()
	a, err := ParseStreamTool("click", []byte(args))
	if err != nil {
		t.Fatal(err)
	}
	d := newDesktopRequest(t.Context())
	t.Cleanup(d.cancel)
	if setup != nil {
		setup(d)
	}
	run := &streamRun{StreamSession: &r.s}
	_, err = run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw})
	return run, err
}

func TestPointFirstReachesNeighborTileAndBar(t *testing.T) {
	left := hypr.Window{Address: "left", Class: "app", Title: "Left", At: [2]int{-2560, 126}, Size: [2]int{1280, 1414}}
	right := hypr.Window{Address: "right", Class: "app", Title: "Right", At: [2]int{-1280, 126}, Size: [2]int{1280, 1414}}
	// The point (750, 500) is at x=-640: inside the right tile, outside the left one.
	const tile, bar = `{"x":750,"y":500}`, `{"x":500,"y":9}`

	cases := []struct {
		name    string
		args    string
		label   string
		focus   func(warped bool) *hypr.Window // nil: the left tile stays focused
		setup   func(*desktopRequest)
		wrongOn bool
		overlay bool
		wantErr error
	}{
		{name: "neighbor-focus-stays", args: tile},
		{name: "neighbor-focus-follows-mouse", args: tile, focus: func(w bool) *hypr.Window {
			if w {
				return &right
			}
			return &left
		}},
		{name: "bar", args: bar},
		{name: "no-focused-window", args: bar, focus: func(bool) *hypr.Window { return nil }},
		{name: "neighbor-focus-to-window-not-under-pointer", args: tile, wantErr: errTargetChanged, focus: func(w bool) *hypr.Window {
			if w {
				other := right
				other.At = [2]int{0, 126}
				return &other
			}
			return &left
		}},
		{name: "wrong-monitor", args: tile, wrongOn: true, wantErr: errOutsideWindow},
		{name: "overlay", args: tile, overlay: true, wantErr: errOutsideWindow},
		{name: "navigation-pending", args: tile, wantErr: errOutsideWindow, setup: func(d *desktopRequest) {
			d.updateFocus(Action{Op: "browser_navigate", URL: "https://example.com"}, nil)
		}},
		{name: "browser-pinned", args: tile, wantErr: errOutsideWindow, setup: func(d *desktopRequest) {
			d.browserWindow = &left
		}},
		{name: "browser-tab-pinned", args: tile, wantErr: errOutsideWindow, setup: func(d *desktopRequest) {
			d.browserTab = tabSelection{target: "tab"}
		}},
		// Inside the focused window a hover focus change is never accepted.
		{name: "inside-focus-changes", args: `{"x":100,"y":500}`, wantErr: errTargetChanged, focus: func(w bool) *hypr.Window {
			if w {
				return &right
			}
			return &left
		}},
		{name: "inside-window-resized", args: `{"x":100,"y":500}`, wantErr: errTargetChanged, focus: func(w bool) *hypr.Window {
			if w {
				resized := left
				resized.Size[0]--
				return &resized
			}
			return &left
		}},
		{name: "neighbor-title-changes-after-hover", args: tile, wantErr: errTargetChanged, focus: func(w bool) *hypr.Window {
			if w {
				retitled := left
				retitled.Title = "Other"
				return &retitled
			}
			return &left
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, _, saw, _ := newPointFirstRig(t)
			if tc.wrongOn {
				left.Monitor = saw.Monitor.ID + 1
				defer func() { left.Monitor = 0 }()
			}
			r.s.FocusedWindow = func() (*hypr.Window, error) {
				gx, _, _ := r.ptr.CursorPos()
				if tc.focus != nil {
					return tc.focus(gx != 0), nil
				}
				cp := left
				return &cp, nil
			}
			if tc.overlay {
				r.s.IgnoreTarget = func(*screen.Shot, float64, float64) bool { return true }
			}
			_, err := reachClick(t, r, saw, tc.args, tc.setup)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || len(r.keys.log) != 0 {
					t.Fatalf("err=%v clicks=%v, want %v and no click", err, r.keys.log, tc.wantErr)
				}
				return
			}
			if err != nil || len(r.keys.log) != 1 {
				t.Fatalf("err=%v clicks=%v, want one click", err, r.keys.log)
			}
		})
	}
}

// Leaving the focused window never skips the exact close-up checks.
func TestPointFirstNeighborTileStillVerifiesIrreversible(t *testing.T) {
	r, v, saw, w := newPointFirstRig(t)
	w.At, w.Size = [2]int{-2560, 126}, [2]int{1280, 1414}
	v.answers = []string{`{"match":false}`}
	_, err := reachClick(t, r, saw, `{"label":"Delete","x":750,"y":500}`, nil)
	if !errors.Is(err, errCheckRejected) || v.calls != 1 || len(r.keys.log) != 0 {
		t.Fatalf("err=%v verify=%d clicks=%v, want rejected close-up and no click", err, v.calls, r.keys.log)
	}
	r, v, saw, w = newPointFirstRig(t)
	w.At, w.Size = [2]int{-2560, 126}, [2]int{1280, 1414}
	if _, err := reachClick(t, r, saw, `{"label":"Delete","x":750,"y":500}`, nil); err != nil || v.calls != 1 || len(r.keys.log) != 1 {
		t.Fatalf("err=%v verify=%d clicks=%v, want one close-up and one click", err, v.calls, r.keys.log)
	}
}

func TestPointFirstPublishesMismatchedFrameBeforeError(t *testing.T) {
	paint := func(rc image.Rectangle, c color.Color) func(*image.RGBA) {
		return func(img *image.RGBA) { draw.Draw(img, rc, image.NewUniform(c), image.Point{}, draw.Src) }
	}
	for _, tc := range []struct {
		name    string
		mut     func(*image.RGBA)
		blocked string // "overlay", "canceled" or ""
		publish bool
	}{
		{name: "caret", mut: paint(image.Rect(330, 118, 331, 127), color.Black), publish: true},
		{name: "shade-plus-4", mut: paint(image.Rect(303, 110, 351, 134), color.RGBA{44, 104, 214, 255}), publish: true},
		{name: "overlay", mut: paint(image.Rect(330, 118, 331, 127), color.Black), blocked: "overlay"},
		{name: "canceled", mut: paint(image.Rect(330, 118, 331, 127), color.Black), blocked: "canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, saw, _ := newPointFirstRig(t)
			changed := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), tc.mut)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
				if tc.blocked == "canceled" {
					cancel(errSpeechChanged)
				}
				return cloneShotWithTime(changed, time.Now()), nil
			}
			if tc.blocked == "overlay" {
				n := 0
				r.s.IgnoreTarget = func(*screen.Shot, float64, float64) bool { n++; return n > 1 } // only the fresh frame is covered
			}
			a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
			d := newDesktopRequest(ctx)
			defer d.cancel()
			run := &streamRun{StreamSession: &r.s, pushFrame: make(chan framePush, 4)}
			pushed := make(chan *screen.Shot, 4)
			go func() {
				for p := range run.pushFrame {
					pushed <- p.shot
					p.done <- nil
				}
			}()
			_, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw})
			if !errors.Is(err, errTargetChanged) && tc.blocked != "canceled" || len(r.keys.log) != 0 {
				t.Fatalf("err=%v clicks=%v, want strict refusal and no click", err, r.keys.log)
			}
			select {
			case got := <-pushed:
				if !tc.publish {
					t.Fatalf("published a frame despite %q", tc.blocked)
				}
				if got.Monitor != saw.Monitor || got.Pixels != nil || len(got.JPEG) == 0 || string(got.JPEG) != string(changed.JPEG) {
					t.Fatalf("published frame is not the validated capture: %+v", got)
				}
			default:
				if tc.publish {
					t.Fatal("mismatched capture was not published before the error returned")
				}
			}
		})
	}
}

func TestPointFirstDoesNotRepublishSameMismatchedFrame(t *testing.T) {
	r, _, saw, _ := newPointFirstRig(t)
	changed := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
		draw.Draw(img, image.Rect(330, 118, 331, 127), image.Black, image.Point{}, draw.Src)
	})
	r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
		return cloneShotWithTime(changed, time.Now()), nil
	}
	run := &streamRun{StreamSession: &r.s, pushFrame: make(chan framePush, 4)}
	run.last.Store(&sentFrame{shot: changed, fresh: true})
	a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
	d := newDesktopRequest(t.Context())
	defer d.cancel()
	if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw}); !errors.Is(err, errTargetChanged) {
		t.Fatal(err)
	}
	if len(run.pushFrame) != 0 {
		t.Fatal("republished the frame already sent")
	}
}
