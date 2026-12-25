package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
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

type fastLoopPreviewRig struct {
	*streamRig
	fast     bool
	answers  []string
	err      error
	calls    int
	texts    []string
	onVerify func(call int, req stream.PreviewRequest)
}

func (s *fastLoopPreviewRig) FastLoop() bool { return s.fast }

func (s *fastLoopPreviewRig) Preview(ctx context.Context, req stream.PreviewRequest) (json.RawMessage, error) {
	s.calls++
	s.texts = append(s.texts, req.Text)
	if s.onVerify != nil {
		s.onVerify(s.calls, req)
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if s.err != nil {
		return nil, s.err
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(req.JPEG))
	if err != nil || req.Tool.Name != "verify" || cfg.Width != 384 || cfg.Height != 224 {
		return nil, errors.New("bad preview request")
	}
	if len(s.answers) == 0 {
		return json.RawMessage(`{"match":true}`), nil
	}
	idx := min(s.calls-1, len(s.answers)-1)
	return json.RawMessage(s.answers[idx]), nil
}

type fastLoopNoPreviewRig struct {
	*streamRig
	fast bool
}

func (s *fastLoopNoPreviewRig) FastLoop() bool { return s.fast }

func pointTestShot(t testing.TB, mon hypr.Monitor, w, h int, taken time.Time, mutate func(*image.RGBA)) *screen.Shot {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{240, 244, 248, 255}), image.Point{}, draw.Src)
	// Draw a clear target box around (512, 340) and (250, 500) on 0..1000.
	for _, pt := range [][2]float64{{512, 340}, {250, 500}, {500, 500}} {
		cx, cy := int(pt[0]*float64(w)/1000), int(pt[1]*float64(h)/1000)
		draw.Draw(img, image.Rect(cx-24, cy-12, cx+24, cy+12), image.NewUniform(color.RGBA{40, 100, 210, 255}), image.Point{}, draw.Src)
	}
	if mutate != nil {
		mutate(img)
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 70}); err != nil {
		t.Fatal(err)
	}
	return &screen.Shot{
		JPEG:      b.Bytes(),
		Width:     w,
		Height:    h,
		Monitor:   mon,
		StartedAt: taken,
		TakenAt:   taken,
	}
}

func cloneShotWithTime(src *screen.Shot, taken time.Time) *screen.Shot {
	cp := *src
	cp.StartedAt, cp.TakenAt = taken, taken
	return &cp
}

func newPointFirstRig(t testing.TB) (*streamRig, *fastLoopPreviewRig, *screen.Shot, *hypr.Window) {
	t.Helper()
	r := newStreamRig()
	mon := hypr.Monitor{Name: "DP-1", X: -2560, Y: 100, Width: 5120, Height: 2880, Scale: 2}
	t0 := time.Now()
	saw := pointTestShot(t, mon, 640, 360, t0, nil)
	r.latest.Store(saw)
	w := &hypr.Window{Address: "win-1", Class: "app", Title: "Workspace", At: [2]int{-2560, 100}, Size: [2]int{2560, 1440}}
	v := &fastLoopPreviewRig{streamRig: r, fast: true}
	r.s.Session = v
	r.s.GroundClicks = true
	r.s.FocusedWindow = func() (*hypr.Window, error) {
		cp := *w
		return &cp, nil
	}
	r.s.CaptureLabel = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
		t.Errorf("label capture should not run for supplied points")
		return nil, errors.New("unexpected label capture")
	}
	r.s.CapturePoint = func(_ context.Context, got hypr.Monitor) (*screen.Shot, error) {
		if got != mon {
			return nil, errors.New("wrong monitor")
		}
		return cloneShotWithTime(saw, time.Now()), nil
	}
	return r, v, saw, w
}

func TestPointFirstRiskClassification(t *testing.T) {
	for _, label := range []string{
		"Send", "Delete", "Delete…", "Buy now", "SUBMIT ORDER", "Pay $19",
		"Purchase", "Checkout", "Transfer", "Publish", "Post", "Confirm",
		"Approve", "Authorize", "Revoke", "Merge", "Deploy", "Uninstall",
		"Format", "Wipe", "Erase", "Destroy", "Trash", "Remove",
		"Sign out", "Log out", "Shut down", "Power off", "Place order", "Move to trash",
	} {
		if !pointNeedsVerify(Action{Op: "click", Label: label}, "") {
			t.Errorf("irreversible label %q did not require close-up", label)
		}
	}

	for _, label := range []string{
		"OK", "Okay", "Save", "Apply", "Update", "Yes", "No",
		"Continue", "Proceed", "Finish", "Done",
		"Close", "Back", "Forward", "Cancel", "Restart", "Reboot",
		"Next", "Previous", "Skip", "Dismiss",
		"Compose", "Issues", "Pull requests", "Settings", "Search mail",
		"README.md", "Senders", "Watch later", "Checkouts",
		"Reply", "Comment", "Share",
		"Café", "設定", "Menü", "Suivant", "42", "×",
	} {
		if pointNeedsVerify(Action{Op: "click", Label: label}, "") {
			t.Errorf("ordinary/non-English label %q should not force close-up", label)
		}
	}

	for _, icon := range []string{"pencil", "close x", "back arrow", "settings gear", "OK"} {
		if !pointNeedsVerify(Action{Op: "click", Icon: icon}, "") {
			t.Errorf("click_icon %q must always require close-up", icon)
		}
	}

	for _, instr := range []string{
		"send the email", "sending it now", "delete that file", "deleting the draft",
		"buy it now", "buying this item", "pay for the order", "submit the form",
		"transfer 50 dollars", "sign out", "signing out", "log out",
		"shut down the computer", "merge the pull request", "deploy to production",
		"uninstall this app", "move to trash", "confirm the payment",
	} {
		if !pointNeedsVerify(Action{Op: "click"}, instr) {
			t.Errorf("bare point with irreversible instruction %q did not require close-up", instr)
		}
	}

	for _, instr := range []string{
		"", "   ", "click 512 340", "click the blue square", "move to e4",
		"move forward", "click the empty square", "click the green block",
		"place a stone on the board", "click OK", "save the document",
		"close the dialog", "cancel", "restart level", "設定を開く",
	} {
		if pointNeedsVerify(Action{Op: "click"}, instr) {
			t.Errorf("bare point with ordinary/game instruction %q should not force close-up", instr)
		}
	}
}

func TestPointFirstSuppliedCoordinatesSkipLabelSearchAndClick(t *testing.T) {
	for _, tc := range []struct {
		name, args, instr string
		wantX, wantY      float64
		wantBtn           input.Button
		wantCount         int
	}{
		{"labeled-compose", `{"label":"Compose","x":250,"y":500}`, "open compose", -1920, 820, input.Left, 1},
		{"everyday-ok", `{"label":"OK","x":250,"y":500}`, "click OK", -1920, 820, input.Left, 1},
		{"everyday-save", `{"label":"Save","x":250,"y":500}`, "save file", -1920, 820, input.Left, 1},
		{"everyday-close", `{"label":"Close","x":250,"y":500}`, "close popup", -1920, 820, input.Left, 1},
		{"everyday-cancel", `{"label":"Cancel","x":250,"y":500}`, "cancel dialog", -1920, 820, input.Left, 1},
		{"everyday-restart", `{"label":"Restart","x":250,"y":500}`, "restart game", -1920, 820, input.Left, 1},
		{"non-english-label", `{"label":"設定","x":250,"y":500}`, "open settings", -1920, 820, input.Left, 1},
		{"bare-game-target", `{"x":512,"y":340}`, "", -2560 + 512*2.56, 100 + 340*1.44, input.Left, 1},
		{"bare-game-instruction", `{"x":512,"y":340,"button":"right","count":2}`, "move to e4", -2560 + 512*2.56, 100 + 340*1.44, input.Right, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, v, saw, _ := newPointFirstRig(t)
			keys := &captureKeys{}
			r.s.Hands.Keys = keys
			// Simulate an unrelated screen update in the top-right corner so
			// Unchanged exercises actual pixel comparison, not just bytes.Equal.
			clockTick := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
				draw.Draw(img, image.Rect(580, 4, 636, 20), image.Black, image.Point{}, draw.Src)
			})
			var captures int
			r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
				captures++
				return clockTick, nil
			}
			a, err := ParseStreamTool("click", []byte(tc.args))
			if err != nil {
				t.Fatal(err)
			}
			d := newDesktopRequest(t.Context())
			defer d.cancel()
			job := &streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw, instruction: tc.instr}
			run := streamRun{StreamSession: &r.s}
			out, err := run.groundedClick(job)
			if err != nil || out != "click dispatched" {
				t.Fatalf("got %q, %v", out, err)
			}
			if job.timing.Targeting != "point" || v.calls != 0 || captures != 1 {
				t.Fatalf("targeting=%q verify=%d captures=%d", job.timing.Targeting, v.calls, captures)
			}
			if keys.button != tc.wantBtn || keys.count != tc.wantCount {
				t.Fatalf("button=%v count=%d, want %v %d", keys.button, keys.count, tc.wantBtn, tc.wantCount)
			}
			if gx, gy, _ := r.ptr.CursorPos(); math.Abs(gx-tc.wantX) > 1e-6 || math.Abs(gy-tc.wantY) > 1e-6 {
				t.Fatalf("cursor at (%v,%v), want (%v,%v)", gx, gy, tc.wantX, tc.wantY)
			}
		})
	}
}

func TestPointFirstDoesNotWaitOnDrawnPointer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		p, k := &drawnPointer{}, &timedKeys{}
		r.s.Hands.Pointer, r.s.Hands.Keys = p, k
		capture := r.s.CapturePoint
		r.s.CapturePoint = func(ctx context.Context, m hypr.Monitor) (*screen.Shot, error) {
			p.log = append(p.log, "capture")
			return capture(ctx, m)
		}
		a, err := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
		if err != nil {
			t.Fatal(err)
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		start := time.Now()
		run := streamRun{StreamSession: &r.s}
		if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw}); err != nil {
			t.Fatal(err)
		}
		if elapsed := k.at.Sub(start); elapsed != 0 {
			t.Fatalf("fast click waited %v for drawn pointer", elapsed)
		}
		if p.clearance != 90 {
			t.Fatalf("ordinary point clearance = %v", p.clearance)
		}
		if !slices.Equal(p.log, []string{"approach", "capture", "warp", "land"}) {
			t.Fatalf("pointer log = %v, want [approach capture warp land]", p.log)
		}
	})
}

func TestPointFirstLatestFallbackRequiresFreshFrame(t *testing.T) {
	t.Run("same-old-screenshot-refused", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		r.s.CapturePoint = nil // FastLoop() == true, no CapturePoint
		r.latest.Store(saw)    // exact same old screenshot
		a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := streamRun{StreamSession: &r.s}
		if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw}); !errors.Is(err, errTargetChanged) {
			t.Fatalf("expected errTargetChanged for stale same shot, got %v", err)
		}
		if len(r.keys.log) != 0 {
			t.Fatalf("clicked despite missing fresh capture: %v", r.keys.log)
		}
	})

	t.Run("cloned-same-timestamp-refused", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		r.s.CapturePoint = nil
		// Simulates shownFrames.find cloning the same old screenshot.
		cloned := cloneShotWithTime(saw, saw.TakenAt)
		r.latest.Store(cloned)
		a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := streamRun{StreamSession: &r.s}
		if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: cloned}); !errors.Is(err, errTargetChanged) {
			t.Fatalf("expected errTargetChanged for same-timestamp clone, got %v", err)
		}
		if len(r.keys.log) != 0 {
			t.Fatal(r.keys.log)
		}
	})

	t.Run("newer-matching-latest-accepted", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		r.s.CapturePoint = nil
		fresh := cloneShotWithTime(saw, saw.TakenAt.Add(20*time.Millisecond))
		r.latest.Store(fresh)
		a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := streamRun{StreamSession: &r.s}
		if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: fresh}); err != nil {
			t.Fatal(err)
		}
		if len(r.keys.log) != 1 {
			t.Fatalf("expected 1 click, got %v", r.keys.log)
		}
	})

	t.Run("slow-verify-without-new-latest-refused", func(t *testing.T) {
		r, v, saw, _ := newPointFirstRig(t)
		r.s.CapturePoint = nil
		fresh := cloneShotWithTime(saw, saw.TakenAt.Add(20*time.Millisecond))
		r.latest.Store(fresh)
		a, _ := ParseStreamTool("click", []byte(`{"label":"Delete","x":250,"y":500}`))
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := streamRun{StreamSession: &r.s}
		// After slow verify, Latest() still holds the pre-verify frame -> must refuse!
		if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: fresh}); !errors.Is(err, errTargetChanged) {
			t.Fatalf("expected errTargetChanged when no fresh frame arrived after verify, got %v", err)
		}
		if v.calls != 1 || len(r.keys.log) != 0 {
			t.Fatalf("verify=%d clicks=%v", v.calls, r.keys.log)
		}
	})
}

func TestPointFirstIrreversibleAndIconRequireCloseupAndRecheck(t *testing.T) {
	cases := []struct {
		name, tool, args, instr, wantTargeting, wantText string
	}{
		{"send-label", "click", `{"label":"Send","x":250,"y":500}`, "", "point-check", "Send"},
		{"delete-label", "click", `{"label":"Delete","x":250,"y":500}`, "", "point-check", "Delete"},
		{"buy-label", "click", `{"label":"Buy now","x":250,"y":500}`, "", "point-check", "Buy now"},
		{"bare-irreversible-instruction", "click", `{"x":512,"y":340}`, "send the email", "point-check", "send the email"},
		{"irreversible-icon", "click_icon", `{"target":"trash can","x":500,"y":500}`, "", "icon", "trash can"},
		{"icon-for-irreversible-instruction", "click_icon", `{"target":"pencil","x":500,"y":500}`, "send the email", "icon", "pencil"},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/confirmed", func(t *testing.T) {
			r, v, saw, _ := newPointFirstRig(t)
			var captures int
			r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
				captures++
				return cloneShotWithTime(saw, time.Now()), nil
			}
			a, err := ParseStreamTool(tc.tool, []byte(tc.args))
			if err != nil {
				t.Fatal(err)
			}
			d := newDesktopRequest(t.Context())
			defer d.cancel()
			job := &streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw, instruction: tc.instr}
			run := streamRun{StreamSession: &r.s}
			if out, err := run.groundedClick(job); err != nil || out != "click dispatched" {
				t.Fatalf("got %q, %v", out, err)
			}
			// Capture 1: before verify; Capture 2: post-verify recheck; Capture 3: hover check.
			if job.timing.Targeting != tc.wantTargeting || v.calls != 1 || captures != 3 || len(r.keys.log) != 1 {
				t.Fatalf("targeting=%q verify=%d captures=%d clicks=%v", job.timing.Targeting, v.calls, captures, r.keys.log)
			}
			if !strings.Contains(v.texts[0], tc.wantText) {
				t.Fatalf("verify prompt %q missing %q", v.texts[0], tc.wantText)
			}
		})

		t.Run(tc.name+"/changed-during-slow-verify", func(t *testing.T) {
			r, v, saw, _ := newPointFirstRig(t)
			moved := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Second), func(img *image.RGBA) {
				draw.Draw(img, img.Bounds(), image.Black, image.Point{}, draw.Src)
			})
			var captures int
			r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
				captures++
				if captures >= 2 {
					return moved, nil
				}
				return cloneShotWithTime(saw, time.Now()), nil
			}
			a, _ := ParseStreamTool(tc.tool, []byte(tc.args))
			d := newDesktopRequest(t.Context())
			defer d.cancel()
			run := streamRun{StreamSession: &r.s}
			if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw, instruction: tc.instr}); !errors.Is(err, errTargetChanged) {
				t.Fatalf("expected errTargetChanged after target changed during verify, got %v", err)
			}
			if v.calls != 1 || captures != 2 || len(r.keys.log) != 0 {
				t.Fatalf("verify=%d captures=%d clicks=%v", v.calls, captures, r.keys.log)
			}
			// Cursor must never have moved onto the changed target.
			if x, y, _ := r.ptr.CursorPos(); x != 0 || y != 0 {
				t.Fatalf("cursor moved to (%v,%v) despite failed post-verify recheck", x, y)
			}
		})

		t.Run(tc.name+"/rejected-closeup", func(t *testing.T) {
			r, v, saw, _ := newPointFirstRig(t)
			v.answers = []string{`{"match":false}`}
			a, _ := ParseStreamTool(tc.tool, []byte(tc.args))
			d := newDesktopRequest(t.Context())
			defer d.cancel()
			run := streamRun{StreamSession: &r.s}
			if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw, instruction: tc.instr}); !errors.Is(err, errCheckRejected) {
				t.Fatalf("expected errCheckRejected, got %v", err)
			}
			if len(r.keys.log) != 0 {
				t.Fatal(r.keys.log)
			}
		})
	}
}

func TestPointFirstHoverChecksOnVerifiedClick(t *testing.T) {
	for _, mode := range []string{"hover-style-ok", "hover-moved-rejected", "hover-never-settles"} {
		t.Run(mode, func(t *testing.T) {
			r, v, saw, _ := newPointFirstRig(t)
			hovered := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Second), func(img *image.RGBA) {
				draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{80, 80, 90, 255}), image.Point{}, draw.Src)
			})
			if mode == "hover-moved-rejected" {
				v.answers = []string{`{"match":true}`, `{"match":false}`}
			} else {
				v.answers = []string{`{"match":true}`, `{"match":true}`}
			}
			n := 0
			r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
				n++
				switch {
				case n <= 2:
					return cloneShotWithTime(saw, time.Now()), nil
				case mode == "hover-never-settles" && n%2 == 0:
					return cloneShotWithTime(saw, time.Now()), nil
				default:
					return cloneShotWithTime(hovered, time.Now()), nil
				}
			}
			a, _ := ParseStreamTool("click_icon", []byte(`{"target":"trash can","x":500,"y":500}`))
			d := newDesktopRequest(t.Context())
			defer d.cancel()
			run := streamRun{StreamSession: &r.s}
			_, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw})
			if mode == "hover-style-ok" {
				if err != nil || len(r.keys.log) != 1 || v.calls != 2 {
					t.Fatalf("got err=%v clicks=%v verify=%d", err, r.keys.log, v.calls)
				}
				return
			}
			if !errors.Is(err, errTargetChanged) || len(r.keys.log) != 0 {
				t.Fatalf("mode %s: err=%v clicks=%v", mode, err, r.keys.log)
			}
		})
	}
}

func TestPointFirstRefusals(t *testing.T) {
	cases := []struct {
		name    string
		setup   func(t *testing.T, r *streamRig, v *fastLoopPreviewRig, saw *screen.Shot, w *hypr.Window, d *desktopRequest, cancel context.CancelCauseFunc) (Action, *screen.Shot)
		wantErr error
	}{
		{
			name: "missing-saw",
			setup: func(t *testing.T, _ *streamRig, _ *fastLoopPreviewRig, _ *screen.Shot, _ *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				return a, nil
			},
			wantErr: errTargetChanged,
		},
		{
			name: "stripped-saw-no-jpeg",
			setup: func(t *testing.T, _ *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, _ *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				bad := *saw
				bad.JPEG = nil
				return a, &bad
			},
			wantErr: errTargetChanged,
		},
		{
			name: "corrupt-saw-jpeg",
			setup: func(t *testing.T, r *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, _ *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				bad := *saw
				bad.JPEG = []byte("A")
				r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
					return cloneShotWithTime(&bad, time.Now()), nil
				}
				return a, &bad
			},
			wantErr: errTargetChanged,
		},
		{
			name: "capture-point-error-no-fallback",
			setup: func(t *testing.T, r *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, _ *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				r.latest.Store(cloneShotWithTime(saw, time.Now().Add(time.Second)))
				r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
					return nil, errors.New("capture failed")
				}
				return a, saw
			},
		},
		{
			name: "stale-capture-older-than-saw",
			setup: func(t *testing.T, r *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, _ *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
					return cloneShotWithTime(saw, saw.TakenAt.Add(-time.Second)), nil
				}
				return a, saw
			},
			wantErr: errTargetChanged,
		},
		{
			name: "moved-target",
			setup: func(t *testing.T, r *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, _ *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				moved := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
					cx, cy := int(512*float64(saw.Width)/1000), int(340*float64(saw.Height)/1000)
					draw.Draw(img, image.Rect(cx-10, cy-10, cx+10, cy+10), image.Black, image.Point{}, draw.Src)
				})
				r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) { return moved, nil }
				return a, saw
			},
			wantErr: errTargetChanged,
		},
		{
			name: "mismatched-dimensions",
			setup: func(t *testing.T, r *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, _ *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				other := pointTestShot(t, saw.Monitor, 320, 180, time.Now().Add(time.Millisecond), nil)
				r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) { return other, nil }
				return a, saw
			},
			wantErr: errTargetChanged,
		},
		{
			name: "monitor-changed",
			setup: func(t *testing.T, r *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, _ *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				other := *saw
				other.Monitor.Name = "DP-2"
				r.latest.Store(&other)
				return a, saw
			},
			wantErr: errTargetChanged,
		},
		{
			name: "outside-focused-window-while-pinned",
			setup: func(t *testing.T, _ *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, w *hypr.Window, d *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":900,"y":500}`))
				w.Size[0] = 600
				d.browserWindow = w
				return a, saw
			},
			wantErr: errOutsideWindow,
		},
		{
			name: "changed-focus-before-press",
			setup: func(t *testing.T, r *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, w *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				calls := 0
				r.s.FocusedWindow = func() (*hypr.Window, error) {
					calls++
					cp := *w
					if calls > 1 {
						cp.Address = "win-2"
					}
					return &cp, nil
				}
				return a, saw
			},
			wantErr: errTargetChanged,
		},
		{
			name: "changed-window-title-tab-switch",
			setup: func(t *testing.T, r *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, w *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				calls := 0
				r.s.FocusedWindow = func() (*hypr.Window, error) {
					calls++
					cp := *w
					if calls > 1 {
						cp.Title = "Different Tab"
					}
					return &cp, nil
				}
				return a, saw
			},
			wantErr: errTargetChanged,
		},
		{
			name: "resized-window-before-press",
			setup: func(t *testing.T, r *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, w *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				calls := 0
				r.s.FocusedWindow = func() (*hypr.Window, error) {
					calls++
					cp := *w
					if calls > 1 {
						cp.Size[0] -= 40
					}
					return &cp, nil
				}
				return a, saw
			},
			wantErr: errTargetChanged,
		},
		{
			name: "overlay-ignore-target",
			setup: func(t *testing.T, r *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, _ *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				r.s.IgnoreTarget = func(*screen.Shot, float64, float64) bool { return true }
				return a, saw
			},
			wantErr: errOutsideWindow,
		},
		{
			name: "overlay-own-areas",
			setup: func(t *testing.T, r *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, _ *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				gx, gy := saw.ToGlobalNorm(512, 340)
				r.s.OwnAreas = func(hypr.Monitor) []image.Rectangle {
					return []image.Rectangle{image.Rect(int(gx)-20, int(gy)-20, int(gx)+20, int(gy)+20)}
				}
				return a, saw
			},
			wantErr: errOutsideWindow,
		},
		{
			name: "cursor-miss",
			setup: func(t *testing.T, r *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, _ *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				r.s.Hands.Pointer = &missPointer{}
				return a, saw
			},
			wantErr: errCursorMiss,
		},
		{
			name: "physical-takeback-during-move",
			setup: func(t *testing.T, r *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, _ *hypr.Window, _ *desktopRequest, cancel context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				r.s.Hands.Pointer = &takebackPointer{stopAt: 1, stop: cancel}
				return a, saw
			},
			wantErr: ErrUserMoved,
		},
		{
			name: "missing-previewer-for-irreversible",
			setup: func(t *testing.T, r *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, _ *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"label":"Delete","x":250,"y":500}`))
				r.s.Session = &fastLoopNoPreviewRig{streamRig: r, fast: true}
				return a, saw
			},
			wantErr: errCheckFailed,
		},
		{
			name: "unnormalized-bare-point",
			setup: func(t *testing.T, _ *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, _ *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				x, y := 512.0, 340.0
				return Action{Op: "click", X: &x, Y: &y, Normalized: false}, saw
			},
		},
		{
			name: "nan-guess-point",
			setup: func(t *testing.T, _ *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, _ *hypr.Window, _ *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				x, y := math.NaN(), 340.0
				return Action{Op: "click", Label: "Compose", GuessX: &x, GuessY: &y}, saw
			},
		},
		{
			name: "still-on-previous-window-after-navigation",
			setup: func(t *testing.T, _ *streamRig, _ *fastLoopPreviewRig, saw *screen.Shot, w *hypr.Window, d *desktopRequest, _ context.CancelCauseFunc) (Action, *screen.Shot) {
				a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
				origin := *w
				d.updateFocus(Action{Op: "launch", App: "Firefox"}, &origin)
				return a, saw
			},
			wantErr: grounding.ErrNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, v, saw, w := newPointFirstRig(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			d := newDesktopRequest(ctx)
			defer d.cancel()
			a, jobSaw := tc.setup(t, r, v, saw, w, d, cancel)
			run := streamRun{StreamSession: &r.s}
			_, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: jobSaw, shot: saw})
			if err == nil {
				t.Fatalf("expected error, got nil")
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("got %v, want %v", err, tc.wantErr)
			}
			if tc.name == "cursor-miss" && strings.Contains(err.Error(), "may have taken effect") {
				t.Fatalf("cursor miss should not claim press may have taken effect: %v", err)
			}
			if len(r.keys.log) != 0 {
				t.Fatalf("unexpected desktop click: %v", r.keys.log)
			}
		})
	}
}

func TestPointFirstSupersededAndCanceledDuringVerify(t *testing.T) {
	t.Run("superseded-during-verify", func(t *testing.T) {
		r, v, saw, _ := newPointFirstRig(t)
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		p := &drawnPointer{}
		r.s.Hands.Pointer = p
		v.onVerify = func(int, stream.PreviewRequest) {
			d.invalidLive.Store(3)
		}
		a, _ := ParseStreamTool("click", []byte(`{"label":"Delete","x":250,"y":500}`))
		run := streamRun{StreamSession: &r.s}
		_, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, early: true, revision: 3, action: a, saw: saw, shot: saw})
		if !errors.Is(err, errSpeechChanged) || len(r.keys.log) != 0 {
			t.Fatalf("got err=%v clicks=%v", err, r.keys.log)
		}
		// One image pixel spans four logical pixels on this monitor.
		if !slices.Equal(p.log, []string{"approach"}) || p.clearance < math.Hypot(192*4, 112*4)+35 {
			t.Fatalf("superseded close-up: log=%v clearance=%v", p.log, p.clearance)
		}
	})

	t.Run("user-takeback-during-capture", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		d := newDesktopRequest(ctx)
		defer d.cancel()
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			cancel(ErrUserMoved)
			return nil, context.Canceled
		}
		a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
		run := streamRun{StreamSession: &r.s}
		_, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw})
		if !errors.Is(err, ErrUserMoved) || len(r.keys.log) != 0 {
			t.Fatalf("got err=%v clicks=%v", err, r.keys.log)
		}
	})

	t.Run("paused-during-verify", func(t *testing.T) {
		r, v, saw, _ := newPointFirstRig(t)
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		v.onVerify = func(int, stream.PreviewRequest) {
			d.paused.Store(true)
		}
		a, _ := ParseStreamTool("click", []byte(`{"label":"Delete","x":250,"y":500}`))
		run := streamRun{StreamSession: &r.s}
		_, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw})
		if !errors.Is(err, errPaused) || len(r.keys.log) != 0 {
			t.Fatalf("got err=%v clicks=%v", err, r.keys.log)
		}
	})

	t.Run("invalidated-job", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		inv := make(chan struct{})
		close(inv)
		a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
		run := streamRun{StreamSession: &r.s}
		_, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw, invalidated: inv})
		if !errors.Is(err, errInvalidated) || len(r.keys.log) != 0 {
			t.Fatalf("got err=%v clicks=%v", err, r.keys.log)
		}
	})
}

func TestPointFirstCapturePointAloneEnablesPointFirst(t *testing.T) {
	r, _, saw, _ := newPointFirstRig(t)
	r.s.Session = r // does not implement FastLoop()
	a, err := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
	if err != nil {
		t.Fatal(err)
	}
	d := newDesktopRequest(t.Context())
	defer d.cancel()
	job := &streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw}
	run := streamRun{StreamSession: &r.s}
	if out, err := run.groundedClick(job); err != nil || out != "click dispatched" {
		t.Fatalf("got %q, %v", out, err)
	}
	if job.timing.Targeting != "point" || len(r.keys.log) != 1 {
		t.Fatalf("targeting=%q clicks=%v", job.timing.Targeting, r.keys.log)
	}
}

func TestPointFirstLabelOnlyFallsBackToLegacyFlow(t *testing.T) {
	r, _, saw, _ := newPointFirstRig(t)
	labelCaptures := 0
	r.s.CaptureLabel = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
		labelCaptures++
		return nil, grounding.ErrNotFound
	}
	a, err := ParseStreamTool("click", []byte(`{"label":"Compose"}`))
	if err != nil {
		t.Fatal(err)
	}
	d := newDesktopRequest(t.Context())
	defer d.cancel()
	run := streamRun{StreamSession: &r.s}
	if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw}); !errors.Is(err, grounding.ErrNotFound) {
		t.Fatalf("got %v, want grounding.ErrNotFound", err)
	}
	if labelCaptures != 1 || len(r.keys.log) != 0 {
		t.Fatalf("labelCaptures=%d clicks=%v", labelCaptures, r.keys.log)
	}
}

func boxDownscaleTest(src *image.RGBA, ow, oh int) *image.RGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dst := image.NewRGBA(image.Rect(0, 0, ow, oh))
	for oy := range oh {
		y0 := oy * h / oh
		y1 := max(y0+1, (oy+1)*h/oh)
		for ox := range ow {
			x0 := ox * w / ow
			x1 := max(x0+1, (ox+1)*w/ow)
			var sr, sg, sb, n uint32
			for y := y0; y < y1; y++ {
				for x := x0; x < x1; x++ {
					off := src.PixOffset(x, y)
					sr += uint32(src.Pix[off])
					sg += uint32(src.Pix[off+1])
					sb += uint32(src.Pix[off+2])
					n++
				}
			}
			doff := dst.PixOffset(ox, oy)
			dst.Pix[doff] = uint8(sr / n)
			dst.Pix[doff+1] = uint8(sg / n)
			dst.Pix[doff+2] = uint8(sb / n)
			dst.Pix[doff+3] = 255
		}
	}
	return dst
}

func encodeTestShot(t testing.TB, mon hypr.Monitor, img *image.RGBA, taken time.Time) *screen.Shot {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 70}); err != nil {
		t.Fatal(err)
	}
	return &screen.Shot{
		JPEG:      buf.Bytes(),
		Width:     img.Bounds().Dx(),
		Height:    img.Bounds().Dy(),
		Monitor:   mon,
		StartedAt: taken,
		TakenAt:   taken,
	}
}

func TestPointFirstCaretBlinkAndNoise(t *testing.T) {
	for _, res := range []struct {
		name           string
		physW, physH   int
		scale          float64
		caretW, caretH int
	}{
		{"1280x720@1x-1px", 1280, 720, 1, 1, 16},
		{"1920x1080@1x-1px", 1920, 1080, 1, 1, 16},
		{"2560x1440@1x-1px", 2560, 1440, 1, 1, 16},
		{"5120x2880@2x-2px", 5120, 2880, 2, 2, 20},
	} {
		t.Run("plain-caret/"+res.name, func(t *testing.T) {
			mon := hypr.Monitor{ID: 1, Name: "DP-1", Width: res.physW, Height: res.physH, Scale: res.scale}
			lw, lh := mon.LogicalSize()
			ow, oh := screen.TargetSize(res.physW, res.physH, screen.Options{})
			base := image.NewRGBA(image.Rect(0, 0, res.physW, res.physH))
			draw.Draw(base, base.Bounds(), image.NewUniform(color.RGBA{245, 245, 245, 255}), image.Point{}, draw.Src)
			blinked := image.NewRGBA(base.Bounds())
			copy(blinked.Pix, base.Pix)
			cx, cy := res.physW/2, res.physH/2
			dx := int(12 * res.scale)
			cw := max(1, int(float64(res.caretW)*res.scale))
			ch := max(1, int(float64(res.caretH)*res.scale))
			draw.Draw(blinked, image.Rect(cx-dx, cy-ch/2, cx-dx+cw, cy-ch/2+ch), image.NewUniform(color.RGBA{20, 20, 20, 255}), image.Point{}, draw.Src)

			t0 := time.Now()
			saw := encodeTestShot(t, mon, boxDownscaleTest(base, ow, oh), t0)
			fresh := encodeTestShot(t, mon, boxDownscaleTest(blinked, ow, oh), t0.Add(time.Millisecond))

			r, v, _, _ := newPointFirstRig(t)
			r.latest.Store(saw)
			w := &hypr.Window{Address: "win-1", Class: "app", Title: "Editor", Size: [2]int{int(lw), int(lh)}}
			r.s.FocusedWindow = func() (*hypr.Window, error) { cp := *w; return &cp, nil }
			captures := 0
			r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
				captures++
				return cloneShotWithTime(fresh, time.Now()), nil
			}
			a, _ := ParseStreamTool("click", []byte(`{"x":500,"y":500}`))
			d := newDesktopRequest(t.Context())
			defer d.cancel()
			run := streamRun{StreamSession: &r.s}
			if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw}); err != nil {
				t.Fatalf("plain click refused on blinking caret: %v", err)
			}
			if captures != 1 || v.calls != 0 || len(r.keys.log) != 1 {
				t.Fatalf("captures=%d verify=%d clicks=%v", captures, v.calls, r.keys.log)
			}

			// Irreversible buttons and icons keep strict exact pixel checks.
			for _, strict := range []struct {
				name, tool, args string
			}{
				{"irreversible-delete", "click", `{"label":"Delete","x":500,"y":500}`},
				{"icon-trash", "click_icon", `{"target":"trash can","x":500,"y":500}`},
			} {
				r.keys.log = nil
				v.calls = 0
				sa, _ := ParseStreamTool(strict.tool, []byte(strict.args))
				if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: sa, saw: saw, shot: saw}); !errors.Is(err, errTargetChanged) {
					t.Errorf("%s: got %v, want strict errTargetChanged", strict.name, err)
				}
				if len(r.keys.log) != 0 {
					t.Errorf("%s: clicked despite changed pixels: %v", strict.name, r.keys.log)
				}
			}
		})
	}

	t.Run("plain-tiny-compression-noise", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		// Slightly perturb RGB by +2/-2 on alternating 8x8 blocks so decoded
		// YCbCr pixels differ by 1-2 levels after JPEG Q=70 encoding.
		noisy := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
			for y := range img.Bounds().Dy() {
				for x := range img.Bounds().Dx() {
					off := img.PixOffset(x, y)
					delta := 1
					if ((x/8)+(y/8))%2 == 1 {
						delta = -1
					}
					for c := range 3 {
						v := int(img.Pix[off+c]) + delta
						if v < 0 {
							v = 0
						} else if v > 255 {
							v = 255
						}
						img.Pix[off+c] = uint8(v)
					}
				}
			}
		})
		if grounding.Unchanged(saw, noisy, 512, 340) {
			t.Fatal("test setup failed: expected exact pixel difference")
		}
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			return cloneShotWithTime(noisy, time.Now()), nil
		}
		a, _ := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := streamRun{StreamSession: &r.s}
		if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw}); err != nil {
			t.Fatalf("plain click refused on tiny compression noise: %v", err)
		}
		if len(r.keys.log) != 1 {
			t.Fatalf("clicks=%v, want 1", r.keys.log)
		}
	})

	t.Run("plain-shifted-label-still-refused", func(t *testing.T) {
		mon := hypr.Monitor{ID: 1, Name: "DP-1", Width: 1280, Height: 720, Scale: 1}
		mk := func(off int) *screen.Shot {
			img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
			draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)
			draw.Draw(img, image.Rect(620+off, 354, 660+off, 366), image.Black, image.Point{}, draw.Src)
			return encodeTestShot(t, mon, img, time.Now())
		}
		saw, shifted := mk(0), mk(1)
		shifted.TakenAt = saw.TakenAt.Add(time.Millisecond)
		r, _, _, _ := newPointFirstRig(t)
		r.latest.Store(saw)
		w := &hypr.Window{Address: "win-1", Class: "app", Title: "App", Size: [2]int{1280, 720}}
		r.s.FocusedWindow = func() (*hypr.Window, error) { cp := *w; return &cp, nil }
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) { return shifted, nil }
		a, _ := ParseStreamTool("click", []byte(`{"x":500,"y":500}`))
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := streamRun{StreamSession: &r.s}
		if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: saw, shot: saw}); !errors.Is(err, errTargetChanged) {
			t.Fatalf("1px shifted label accepted: err=%v", err)
		}
		if len(r.keys.log) != 0 {
			t.Fatalf("clicks=%v, want 0", r.keys.log)
		}
	})
}

func runBatchLine(t *testing.T, run *streamRun, d *desktopRequest, b *streamBatch, line, instr string, saw *screen.Shot) *streamJob {
	t.Helper()
	j := fastClickJob(t, d, line, instr, saw)
	j.batch, j.frame = b, saw.JPEG
	if b.failed || b.unseen && blindInput(j.action) {
		if !b.failed {
			b.failed, b.dropErr = true, errContextChanged
		}
		j.timing.Err = b.dropError()
		return j
	}
	run.perform(j)
	if j.timing.Err != nil {
		b.failed = true
	}
	return j
}

func TestPointFirstBatchAdvancesReferenceAfterOwnSteps(t *testing.T) {
	t.Run("click-then-click-local-highlight-and-type", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		typed := ""
		r.s.Hands.TypeText = func(_ context.Context, s string) error { typed += s; return nil }
		after1 := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
			// Local control highlight (24x10 img px = 96x40 logical px) over (250, 500).
			draw.Draw(img, image.Rect(148, 175, 172, 185), image.NewUniform(color.RGBA{200, 30, 30, 255}), image.Point{}, draw.Src)
		})
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			if len(r.keys.log) > 0 {
				return cloneShotWithTime(after1, time.Now()), nil
			}
			return cloneShotWithTime(saw, time.Now()), nil
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		for _, line := range []string{"click 512 340", "click 250 500", "type ok"} {
			j := runBatchLine(t, run, d, b, line, "tick both boxes", saw)
			if j.timing.Err != nil {
				t.Fatalf("%s failed: %v", line, j.timing.Err)
			}
		}
		if len(r.keys.log) != 2 || typed != "ok" {
			t.Fatalf("clicks=%v typed=%q, want 2 clicks and ok", r.keys.log, typed)
		}
	})

	t.Run("click-and-draw-overlay-then-click-and-type", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		typed := ""
		drew := false
		r.s.Hands.TypeText = func(_ context.Context, s string) error { typed += s; return nil }
		r.s.Hands.Draw = func(_ context.Context, _ DrawSpec) error { drew = true; return nil }
		withOverlay := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
			// Draw overlay box over (200..320, 450..560) normalized -> (128..205, 162..202) img px.
			draw.Draw(img, image.Rect(128, 162, 205, 202), image.NewUniform(color.RGBA{220, 80, 40, 255}), image.Point{}, draw.Src)
		})
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			if drew {
				return cloneShotWithTime(withOverlay, time.Now()), nil
			}
			return cloneShotWithTime(saw, time.Now()), nil
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		for _, line := range []string{"click 512 340", "draw box 200 450 320 560", "click 250 500", "type labeled"} {
			j := runBatchLine(t, run, d, b, line, "highlight and click", saw)
			if j.timing.Err != nil {
				t.Fatalf("%s failed: %v", line, j.timing.Err)
			}
		}
		if len(r.keys.log) != 2 || typed != "labeled" {
			t.Fatalf("clicks=%v typed=%q", r.keys.log, typed)
		}
	})

	t.Run("draw-only-covering-click", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		drew := false
		r.s.Hands.Draw = func(_ context.Context, _ DrawSpec) error { drew = true; return nil }
		withArrow := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
			// Arrow across (450..550, 300..380) normalized -> (288..352, 108..137) img px.
			draw.Draw(img, image.Rect(288, 108, 352, 137), image.NewUniform(color.RGBA{230, 120, 20, 255}), image.Point{}, draw.Src)
		})
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			if drew {
				return cloneShotWithTime(withArrow, time.Now()), nil
			}
			return cloneShotWithTime(saw, time.Now()), nil
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		for _, line := range []string{"draw arrow 450 300 550 380", "click 512 340"} {
			j := runBatchLine(t, run, d, b, line, "point and click", saw)
			if j.timing.Err != nil {
				t.Fatalf("%s failed: %v", line, j.timing.Err)
			}
		}
		if len(r.keys.log) != 1 {
			t.Fatalf("clicks=%v, want 1", r.keys.log)
		}
	})

	t.Run("drag-covering-click", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		afterDrag := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
			// Drag (200..400, 200..400) normalized -> (128..256, 72..144) img px.
			draw.Draw(img, image.Rect(128, 72, 256, 144), image.NewUniform(color.RGBA{80, 160, 90, 255}), image.Point{}, draw.Src)
		})
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			if len(r.keys.log) > 0 {
				return cloneShotWithTime(afterDrag, time.Now()), nil
			}
			return cloneShotWithTime(saw, time.Now()), nil
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		for _, line := range []string{"drag 200 200 400 400", "click 300 300"} {
			j := runBatchLine(t, run, d, b, line, "draw box and click inside", saw)
			if j.timing.Err != nil {
				t.Fatalf("%s failed: %v", line, j.timing.Err)
			}
		}
	})

	t.Run("key-focus-ring-and-type-then-click", func(t *testing.T) {
		for _, step := range []string{"key Tab", "type hello"} {
			t.Run(step, func(t *testing.T) {
				r, _, saw, _ := newPointFirstRig(t)
				acted := false
				r.s.Hands.TypeText = func(_ context.Context, _ string) error { acted = true; return nil }
				after := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
					// Control-sized focus/text change (20x10 img px = 80x40 logical px).
					draw.Draw(img, image.Rect(318, 118, 338, 128), image.NewUniform(color.RGBA{20, 180, 90, 255}), image.Point{}, draw.Src)
				})
				r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
					if acted || len(r.keys.log) > 0 {
						return cloneShotWithTime(after, time.Now()), nil
					}
					return cloneShotWithTime(saw, time.Now()), nil
				}
				d := newDesktopRequest(t.Context())
				defer d.cancel()
				run := &streamRun{StreamSession: &r.s, request: d}
				b := new(streamBatch)
				for _, line := range []string{step, "click 512 340"} {
					j := runBatchLine(t, run, d, b, line, "edit and click", saw)
					if j.timing.Err != nil {
						t.Fatalf("%s failed: %v", line, j.timing.Err)
					}
				}
			})
		}
	})

	t.Run("canvas-erase-then-click", func(t *testing.T) {
		r, _, saw, w := newPointFirstRig(t)
		w.Class, w.Title = "chromium", excalidrawTitle
		// Pre-erase canvas has shapes across ~30% of the window; after Delete, they clear.
		withDrawings := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, saw.TakenAt, func(img *image.RGBA) {
			draw.Draw(img, image.Rect(80, 40, 440, 220), image.NewUniform(color.RGBA{30, 80, 140, 255}), image.Point{}, draw.Src)
		})
		r.latest.Store(withDrawings)
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			if len(r.keys.log) >= 2 {
				return cloneShotWithTime(saw, time.Now()), nil
			}
			return cloneShotWithTime(withDrawings, time.Now()), nil
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		for _, line := range []string{"key ctrl+a", "key Delete", "click 512 340"} {
			j := runBatchLine(t, run, d, b, line, eraseThenDraw, withDrawings)
			if j.timing.Err != nil {
				t.Fatalf("%s failed: %v", line, j.timing.Err)
			}
		}
	})

	t.Run("multi-click-chain-moves-reference-forward", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		// 8 sequential clicks; each click leaves a 15x15 img-px (60x60 lg-px)
		// highlight at the NEXT click's spot. Comparing everything against the
		// original saw would accumulate ~72 tiles (>20); moving ref forward
		// keeps each incremental delta to ~9 tiles.
		pts := [][2]int{
			{100, 200}, {200, 200}, {300, 200}, {400, 200},
			{500, 200}, {600, 200}, {700, 200}, {800, 200},
		}
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			n := len(r.keys.log)
			shot := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now(), func(img *image.RGBA) {
				for i := 1; i <= n && i < len(pts); i++ {
					cx := pts[i][0] * saw.Width / 1000
					cy := pts[i][1] * saw.Height / 1000
					draw.Draw(img, image.Rect(cx-8, cy-5, cx+8, cy+5), image.NewUniform(color.RGBA{180, 40, 40, 255}), image.Point{}, draw.Src)
				}
			})
			return shot, nil
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		for i, pt := range pts {
			line := "click " + string(rune('0'+pt[0]/100)) + "00 " + string(rune('0'+pt[1]/100)) + "00"
			j := runBatchLine(t, run, d, b, line, "tick all items", saw)
			if j.timing.Err != nil {
				t.Fatalf("click %d (%s) failed: %v", i+1, line, j.timing.Err)
			}
		}
		if len(r.keys.log) != len(pts) {
			t.Fatalf("clicks=%d, want %d", len(r.keys.log), len(pts))
		}
	})

	t.Run("type-then-title-change-with-unchanged-patch", func(t *testing.T) {
		r, _, saw, w := newPointFirstRig(t)
		w.Title = "notes.md - Editor"
		r.s.Hands.TypeText = func(_ context.Context, _ string) error {
			// Editor adds a modified marker to its window title, while the
			// toolbar button at (512, 340) is completely unchanged.
			w.Title = "*notes.md - Editor"
			return nil
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		for _, line := range []string{"type hello", "click 512 340"} {
			j := runBatchLine(t, run, d, b, line, "type and save", saw)
			if j.timing.Err != nil {
				t.Fatalf("%s failed despite unchanged toolbar patch: %v", line, j.timing.Err)
			}
		}
		if len(r.keys.log) != 1 {
			t.Fatalf("clicks=%v, want 1", r.keys.log)
		}
	})

	t.Run("focus-ring-and-typed-text-in-400x40-field", func(t *testing.T) {
		mon := hypr.Monitor{ID: 1, Name: "DP-1", Width: 1280, Height: 720, Scale: 1}
		baseImg := func() *image.RGBA {
			img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
			draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{245, 246, 248, 255}), image.Point{}, draw.Src)
			// 400x40 logical-px input field centered at (640, 360) -> (440..840, 340..380).
			draw.Draw(img, image.Rect(440, 340, 840, 380), image.White, image.Point{}, draw.Src)
			return img
		}
		for _, tc := range []struct {
			name, first string
			mutate      func(*image.RGBA)
		}{
			{
				name:  "focus-ring-400x40",
				first: "key Tab",
				mutate: func(img *image.RGBA) {
					ring := image.NewUniform(color.RGBA{30, 110, 230, 255})
					draw.Draw(img, image.Rect(440, 340, 840, 343), ring, image.Point{}, draw.Src)
					draw.Draw(img, image.Rect(440, 377, 840, 380), ring, image.Point{}, draw.Src)
					draw.Draw(img, image.Rect(440, 340, 443, 380), ring, image.Point{}, draw.Src)
					draw.Draw(img, image.Rect(837, 340, 840, 380), ring, image.Point{}, draw.Src)
					// Slight focused background tint inside the 400x40 control.
					draw.Draw(img, image.Rect(443, 343, 837, 377), image.NewUniform(color.RGBA{235, 243, 255, 255}), image.Point{}, draw.Src)
				},
			},
			{
				name:  "typed-text-400x40",
				first: "type copper sky across the field",
				mutate: func(img *image.RGBA) {
					// Simulate typed glyphs across the 400x40 field including under (640, 360).
					for x := 452; x < 828; x += 12 {
						draw.Draw(img, image.Rect(x, 352, x+8, 368), image.Black, image.Point{}, draw.Src)
					}
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t0 := time.Now()
				saw := encodeTestShot(t, mon, baseImg(), t0)
				afterImg := baseImg()
				tc.mutate(afterImg)
				after := encodeTestShot(t, mon, afterImg, t0.Add(time.Millisecond))

				r, _, _, _ := newPointFirstRig(t)
				r.latest.Store(saw)
				acted := false
				r.s.Hands.TypeText = func(_ context.Context, _ string) error { acted = true; return nil }
				w := &hypr.Window{Address: "win-1", Class: "app", Title: "Form", Size: [2]int{1280, 720}}
				r.s.FocusedWindow = func() (*hypr.Window, error) { cp := *w; return &cp, nil }
				r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
					if acted || len(r.keys.log) > 0 {
						return cloneShotWithTime(after, time.Now()), nil
					}
					return cloneShotWithTime(saw, time.Now()), nil
				}
				d := newDesktopRequest(t.Context())
				defer d.cancel()
				run := &streamRun{StreamSession: &r.s, request: d}
				b := new(streamBatch)
				for _, line := range []string{tc.first, "click 500 500"} {
					j := runBatchLine(t, run, d, b, line, "edit field", saw)
					if j.timing.Err != nil {
						t.Fatalf("%s failed on 400x40 field: %v", line, j.timing.Err)
					}
				}
			})
		}
	})

	t.Run("draw-clear-then-click", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		cleared := false
		r.s.Hands.Draw = func(_ context.Context, spec DrawSpec) error {
			cleared = spec.Clear
			return nil
		}
		withOldOverlay := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, saw.TakenAt, func(img *image.RGBA) {
			draw.Draw(img, image.Rect(318, 118, 338, 128), image.NewUniform(color.RGBA{230, 90, 30, 255}), image.Point{}, draw.Src)
		})
		r.latest.Store(withOldOverlay)
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			if cleared {
				return cloneShotWithTime(saw, time.Now()), nil
			}
			return cloneShotWithTime(withOldOverlay, time.Now()), nil
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		for _, line := range []string{"draw clear", "click 512 340"} {
			j := runBatchLine(t, run, d, b, line, "clear and click", withOldOverlay)
			if j.timing.Err != nil {
				t.Fatalf("%s failed: %v", line, j.timing.Err)
			}
		}
		if !cleared || len(r.keys.log) != 1 {
			t.Fatalf("cleared=%t clicks=%v", cleared, r.keys.log)
		}
	})

	t.Run("full-stream-session-batch", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		typed := ""
		drew := false
		r.s.Hands.TypeText = func(_ context.Context, s string) error { typed += s; return nil }
		r.s.Hands.Draw = func(_ context.Context, _ DrawSpec) error { drew = true; return nil }
		withOverlay := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
			draw.Draw(img, image.Rect(128, 162, 205, 202), image.NewUniform(color.RGBA{220, 80, 40, 255}), image.Point{}, draw.Src)
		})
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			if drew {
				return cloneShotWithTime(withOverlay, time.Now()), nil
			}
			return cloneShotWithTime(saw, time.Now()), nil
		}
		ended := make(chan struct{}, 1)
		r.s.OnEvent = func(e Event) {
			if e.Kind == "done" {
				select {
				case ended <- struct{}{}:
				default:
				}
			}
		}
		ctx, cancel := context.WithCancelCause(t.Context())
		done := make(chan error, 1)
		r.text <- "highlight and fill"
		go func() { done <- r.s.Run(ctx); close(done) }()
		t.Cleanup(func() { cancel(nil); streamRead(t, done) })
		// Drain initial frame and text turn sent to the session.
		_ = streamRead(t, r.writes)
		_ = streamRead(t, r.writes)

		lines := []string{
			"click 512 340",
			"draw box 200 450 320 560",
			"click 250 500",
			"type ok",
			"done",
		}
		for i, line := range lines {
			ev, err := ParseFastCommand(line)
			if err != nil {
				t.Fatal(err)
			}
			ev.ID = "step-" + string(rune('1'+i))
			ev.Frame = saw.JPEG
			ev.Asked = "highlight and fill"
			ev.MoreInBatch = i < len(lines)-1
			r.events <- ev
		}
		r.events <- stream.Event{Kind: stream.EventTurnEnd}

		for i := range lines {
			got := streamRead(t, r.writes)
			if strings.Contains(got, "ERROR:") {
				t.Fatalf("step %d (%s) failed: %s", i+1, lines[i], got)
			}
		}
		streamRead(t, ended)
		if !drew || len(r.keys.log) != 2 || typed != "ok" {
			t.Fatalf("drew=%t clicks=%v typed=%q", drew, r.keys.log, typed)
		}
	})
}

func TestPointFirstBatchStillRefusesWhenTargetGone(t *testing.T) {
	t.Run("spa-navigation-same-title", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		navigated := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
			draw.Draw(img, image.Rect(40, 40, 600, 320), image.NewUniform(color.RGBA{30, 35, 45, 255}), image.Point{}, draw.Src)
		})
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			if len(r.keys.log) > 0 {
				return cloneShotWithTime(navigated, time.Now()), nil
			}
			return cloneShotWithTime(saw, time.Now()), nil
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		if j1 := runBatchLine(t, run, d, b, "click 512 340", "open item", saw); j1.timing.Err != nil {
			t.Fatal(j1.timing.Err)
		}
		j2 := runBatchLine(t, run, d, b, "click 250 500", "open item", saw)
		if !errors.Is(j2.timing.Err, errTargetChanged) || len(r.keys.log) != 1 {
			t.Fatalf("SPA nav allowed blind click: err=%v clicks=%v", j2.timing.Err, r.keys.log)
		}
	})

	t.Run("sparse-text-list-reflow", func(t *testing.T) {
		// Thin 2px-tall black text strokes on white across 4 rows (400 logical px wide)
		// shifting up after Click 1. Even with low raw pixel count, tile count catches it.
		mon := hypr.Monitor{ID: 1, Name: "DP-1", Width: 1280, Height: 720, Scale: 1}
		makeList := func(yShift int) *screen.Shot {
			img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
			draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)
			for row := range 5 {
				y := 260 + row*36 + yShift
				// Give each row distinct text columns so shifting rows changes
				// what sits under (320, 360).
				for x := 180 + row*7; x < 580; x += 24 + (row%3)*4 {
					draw.Draw(img, image.Rect(x, y, x+12, y+4), image.Black, image.Point{}, draw.Src)
				}
			}
			return encodeTestShot(t, mon, img, time.Now())
		}
		saw := makeList(0)
		reflowed := makeList(-36)
		reflowed.TakenAt = saw.TakenAt.Add(time.Millisecond)
		r, _, _, _ := newPointFirstRig(t)
		r.latest.Store(saw)
		w := &hypr.Window{Address: "win-1", Class: "app", Title: "Inbox", Size: [2]int{1280, 720}}
		r.s.FocusedWindow = func() (*hypr.Window, error) { cp := *w; return &cp, nil }
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			if len(r.keys.log) > 0 {
				return cloneShotWithTime(reflowed, time.Now()), nil
			}
			return cloneShotWithTime(saw, time.Now()), nil
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		if j1 := runBatchLine(t, run, d, b, "click 100 100", "click items", saw); j1.timing.Err != nil {
			t.Fatal(j1.timing.Err)
		}
		// (250, 500) -> (320, 360) sits right in the shifted list rows.
		j2 := runBatchLine(t, run, d, b, "click 250 500", "click items", saw)
		if !errors.Is(j2.timing.Err, errTargetChanged) || len(r.keys.log) != 1 {
			t.Fatalf("list reflow allowed blind click: err=%v clicks=%v", j2.timing.Err, r.keys.log)
		}
	})

	t.Run("menus-and-popovers-over-target-refused", func(t *testing.T) {
		mon := hypr.Monitor{ID: 1, Name: "DP-1", Width: 1280, Height: 720, Scale: 1}
		for _, tc := range []struct {
			name        string
			w, h        int
			title       string
			instr       string
			bordered    bool
			subtleShade bool
		}{
			{"menu-96x128", 96, 128, "App", "click items", false, false},
			{"menu-128x224", 128, 224, "App", "click items", false, false},
			{"menu-200x90", 200, 90, "App", "click items", false, false},
			{"bordered-white-menu-96x128", 96, 128, "App", "click items", true, false},
			{"subtle-gray-menu-128x224", 128, 224, "App", "click items", false, true},
			{"canvas-popover-128x160", 128, 160, excalidrawTitle, eraseThenDraw, false, false},
			{"canvas-popover-200x90", 200, 90, excalidrawTitle, eraseThenDraw, false, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				base := image.NewRGBA(image.Rect(0, 0, 1280, 720))
				draw.Draw(base, base.Bounds(), image.White, image.Point{}, draw.Src)
				// Original target button at (640, 360).
				draw.Draw(base, image.Rect(600, 344, 680, 376), image.NewUniform(color.RGBA{230, 236, 245, 255}), image.Point{}, draw.Src)
				menuImg := image.NewRGBA(base.Bounds())
				copy(menuImg.Pix, base.Pix)
				// Place menu covering the target (640, 360), aligned to 32px tiles
				// so the menu uses the minimum possible tile footprint.
				x0 := ((640 - tc.w/2) / 32) * 32
				y0 := ((360 - tc.h/2) / 32) * 32
				rect := image.Rect(x0, y0, x0+tc.w, y0+tc.h)
				switch {
				case tc.bordered:
					draw.Draw(menuImg, rect, image.White, image.Point{}, draw.Src)
					border := image.NewUniform(color.RGBA{180, 180, 185, 255})
					draw.Draw(menuImg, image.Rect(rect.Min.X, rect.Min.Y, rect.Max.X, rect.Min.Y+2), border, image.Point{}, draw.Src)
					draw.Draw(menuImg, image.Rect(rect.Min.X, rect.Max.Y-2, rect.Max.X, rect.Max.Y), border, image.Point{}, draw.Src)
					draw.Draw(menuImg, image.Rect(rect.Min.X, rect.Min.Y, rect.Min.X+2, rect.Max.Y), border, image.Point{}, draw.Src)
					draw.Draw(menuImg, image.Rect(rect.Max.X-2, rect.Min.Y, rect.Max.X, rect.Max.Y), border, image.Point{}, draw.Src)
					for y := rect.Min.Y + 14; y < rect.Max.Y-10; y += 26 {
						draw.Draw(menuImg, image.Rect(rect.Min.X+12, y, rect.Max.X-12, y+8), image.Black, image.Point{}, draw.Src)
					}
				case tc.subtleShade:
					draw.Draw(menuImg, rect, image.NewUniform(color.RGBA{242, 242, 242, 255}), image.Point{}, draw.Src)
				default:
					draw.Draw(menuImg, rect, image.NewUniform(color.RGBA{45, 48, 56, 255}), image.Point{}, draw.Src)
				}
				t0 := time.Now()
				saw := encodeTestShot(t, mon, base, t0)
				withMenu := encodeTestShot(t, mon, menuImg, t0.Add(time.Millisecond))

				r, _, _, _ := newPointFirstRig(t)
				r.latest.Store(saw)
				w := &hypr.Window{Address: "win-1", Class: "chromium", Title: tc.title, Size: [2]int{1280, 720}}
				r.s.FocusedWindow = func() (*hypr.Window, error) { cp := *w; return &cp, nil }
				r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
					if len(r.keys.log) > 0 {
						return cloneShotWithTime(withMenu, time.Now()), nil
					}
					return cloneShotWithTime(saw, time.Now()), nil
				}
				d := newDesktopRequest(t.Context())
				defer d.cancel()
				run := &streamRun{StreamSession: &r.s, request: d}
				b := new(streamBatch)
				if j1 := runBatchLine(t, run, d, b, "click 150 150", tc.instr, saw); j1.timing.Err != nil {
					t.Fatal(j1.timing.Err)
				}
				j2 := runBatchLine(t, run, d, b, "click 500 500", tc.instr, saw)
				if !errors.Is(j2.timing.Err, errTargetChanged) || len(r.keys.log) != 1 {
					t.Fatalf("%s allowed blind click: err=%v clicks=%v", tc.name, j2.timing.Err, r.keys.log)
				}
			})
		}
	})

	t.Run("in-page-popup-dialog", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		popup := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
			// 320x200 logical px popup = 80x50 img px over (250, 500) = (160, 180).
			draw.Draw(img, image.Rect(120, 155, 200, 205), image.NewUniform(color.RGBA{250, 250, 250, 255}), image.Point{}, draw.Src)
			draw.Draw(img, image.Rect(120, 155, 200, 165), image.NewUniform(color.RGBA{40, 40, 50, 255}), image.Point{}, draw.Src)
		})
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			if len(r.keys.log) > 0 {
				return cloneShotWithTime(popup, time.Now()), nil
			}
			return cloneShotWithTime(saw, time.Now()), nil
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		if j1 := runBatchLine(t, run, d, b, "click 512 340", "click buttons", saw); j1.timing.Err != nil {
			t.Fatal(j1.timing.Err)
		}
		j2 := runBatchLine(t, run, d, b, "click 250 500", "click buttons", saw)
		if !errors.Is(j2.timing.Err, errTargetChanged) || len(r.keys.log) != 1 {
			t.Fatalf("popup allowed blind click: err=%v clicks=%v", j2.timing.Err, r.keys.log)
		}
	})

	for _, tc := range []struct {
		name   string
		mutate func(w *hypr.Window)
	}{
		{"window-title-changed", func(w *hypr.Window) { w.Title = "Different Page" }},
		{"window-resized", func(w *hypr.Window) { w.Size[0] -= 40 }},
		{"window-moved", func(w *hypr.Window) { w.At[0] += 20 }},
		{"window-switched", func(w *hypr.Window) { w.Address = "win-2" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _, saw, w := newPointFirstRig(t)
			// Even a small local pixel change at the target must be refused once
			// the window identity, geometry, or title changed.
			changed := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
				draw.Draw(img, image.Rect(318, 118, 338, 128), image.NewUniform(color.RGBA{20, 180, 90, 255}), image.Point{}, draw.Src)
			})
			r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
				return cloneShotWithTime(changed, time.Now()), nil
			}
			d := newDesktopRequest(t.Context())
			defer d.cancel()
			run := &streamRun{StreamSession: &r.s, request: d}
			b := new(streamBatch)
			if j1 := runBatchLine(t, run, d, b, "key Tab", "move and click", saw); j1.timing.Err != nil {
				t.Fatal(j1.timing.Err)
			}
			tc.mutate(w)
			j2 := runBatchLine(t, run, d, b, "click 512 340", "move and click", saw)
			if !errors.Is(j2.timing.Err, errTargetChanged) || len(r.keys.log) != 1 {
				t.Fatalf("%s: err=%v keys=%v", tc.name, j2.timing.Err, r.keys.log)
			}
		})
	}

	t.Run("draw-elsewhere-does-not-excuse-change-at-click", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		drew := false
		r.s.Hands.Draw = func(_ context.Context, _ DrawSpec) error { drew = true; return nil }
		changed := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
			// Unrelated small change at (512, 340), far from draw at (50..120, 50..120).
			draw.Draw(img, image.Rect(318, 115, 338, 130), image.Black, image.Point{}, draw.Src)
		})
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			if drew {
				return cloneShotWithTime(changed, time.Now()), nil
			}
			return cloneShotWithTime(saw, time.Now()), nil
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		if j1 := runBatchLine(t, run, d, b, "draw box 50 50 120 120", "draw and click", saw); j1.timing.Err != nil {
			t.Fatal(j1.timing.Err)
		}
		j2 := runBatchLine(t, run, d, b, "click 512 340", "draw and click", saw)
		if !errors.Is(j2.timing.Err, errTargetChanged) || len(r.keys.log) != 0 {
			t.Fatalf("unrelated draw excused click change: err=%v clicks=%v", j2.timing.Err, r.keys.log)
		}
	})

	t.Run("draw-at-click-with-background-navigation", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		drew := false
		r.s.Hands.Draw = func(_ context.Context, _ DrawSpec) error { drew = true; return nil }
		navigated := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
			draw.Draw(img, image.Rect(40, 40, 600, 320), image.NewUniform(color.RGBA{30, 35, 45, 255}), image.Point{}, draw.Src)
		})
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			if drew {
				return cloneShotWithTime(navigated, time.Now()), nil
			}
			return cloneShotWithTime(saw, time.Now()), nil
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		if j1 := runBatchLine(t, run, d, b, "draw box 450 300 550 380", "draw and click", saw); j1.timing.Err != nil {
			t.Fatal(j1.timing.Err)
		}
		j2 := runBatchLine(t, run, d, b, "click 512 340", "draw and click", saw)
		if !errors.Is(j2.timing.Err, errTargetChanged) || len(r.keys.log) != 0 {
			t.Fatalf("draw hid background navigation: err=%v clicks=%v", j2.timing.Err, r.keys.log)
		}
	})

	t.Run("drag-scrollbar-scrolls-page", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		scrolled := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
			draw.Draw(img, image.Rect(60, 40, 560, 320), image.NewUniform(color.RGBA{180, 190, 200, 255}), image.Point{}, draw.Src)
		})
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			if len(r.keys.log) > 0 {
				return cloneShotWithTime(scrolled, time.Now()), nil
			}
			return cloneShotWithTime(saw, time.Now()), nil
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		if j1 := runBatchLine(t, run, d, b, "drag 980 200 980 600", "drag scrollbar", saw); j1.timing.Err != nil {
			t.Fatal(j1.timing.Err)
		}
		j2 := runBatchLine(t, run, d, b, "click 512 340", "drag scrollbar", saw)
		if !errors.Is(j2.timing.Err, errTargetChanged) {
			t.Fatalf("scrollbar drag allowed blind click: err=%v", j2.timing.Err)
		}
	})

	for _, tc := range []struct {
		name, first string
	}{
		{"scroll", "scroll down 5"},
		{"context-switch-key", "key Ctrl+Tab"},
		{"page-down-key", "key Page_Down"},
		{"right-click-menu", "right_click 512 340"},
	} {
		t.Run(tc.name+"-does-not-relax-later-click", func(t *testing.T) {
			r, _, saw, _ := newPointFirstRig(t)
			changed := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
				draw.Draw(img, image.Rect(150, 170, 170, 190), image.NewUniform(color.RGBA{200, 30, 30, 255}), image.Point{}, draw.Src)
			})
			r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
				if len(r.keys.log) > 0 {
					return cloneShotWithTime(changed, time.Now()), nil
				}
				return cloneShotWithTime(saw, time.Now()), nil
			}
			d := newDesktopRequest(t.Context())
			defer d.cancel()
			run := &streamRun{StreamSession: &r.s, request: d}
			if tc.name == "scroll" {
				// checkedScroll needs screen movement so scroll itself succeeds.
				r.s.GroundClicks = false
				defer func() { r.s.GroundClicks = true }()
			}
			b := new(streamBatch)
			if j1 := runBatchLine(t, run, d, b, tc.first, "act then click", saw); j1.timing.Err != nil {
				t.Fatalf("%s failed: %v", tc.first, j1.timing.Err)
			}
			r.s.GroundClicks = true
			prevKeys := len(r.keys.log)
			j2 := runBatchLine(t, run, d, b, "click 250 500", "act then click", saw)
			if !errors.Is(j2.timing.Err, errTargetChanged) || len(r.keys.log) != prevKeys {
				t.Fatalf("%s relaxed click: err=%v keys=%v", tc.name, j2.timing.Err, r.keys.log)
			}
		})
	}

	for _, tc := range []struct {
		name, second string
	}{
		{"irreversible-delete", "click 250 500 Delete"},
		{"irreversible-icon", "click_icon 250 500 trash can"},
	} {
		t.Run(tc.name+"-keeps-strict-check-after-own-step", func(t *testing.T) {
			r, _, saw, _ := newPointFirstRig(t)
			after1 := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
				draw.Draw(img, image.Rect(150, 170, 170, 190), image.NewUniform(color.RGBA{200, 30, 30, 255}), image.Point{}, draw.Src)
			})
			r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
				if len(r.keys.log) > 0 {
					return cloneShotWithTime(after1, time.Now()), nil
				}
				return cloneShotWithTime(saw, time.Now()), nil
			}
			d := newDesktopRequest(t.Context())
			defer d.cancel()
			run := &streamRun{StreamSession: &r.s, request: d}
			b := new(streamBatch)
			if j1 := runBatchLine(t, run, d, b, "click 512 340", "select and delete", saw); j1.timing.Err != nil {
				// Bare click under "select and delete" requires close-up; rig approves by default.
				t.Fatal(j1.timing.Err)
			}
			j2 := runBatchLine(t, run, d, b, tc.second, "select and delete", saw)
			if !errors.Is(j2.timing.Err, errTargetChanged) || len(r.keys.log) != 1 {
				t.Fatalf("%s: err=%v clicks=%v, want strict errTargetChanged", tc.name, j2.timing.Err, r.keys.log)
			}
		})
	}

	t.Run("canvas-dimmed-modal-still-refused", func(t *testing.T) {
		r, _, saw, w := newPointFirstRig(t)
		w.Class, w.Title = "chromium", excalidrawTitle
		dimmed := pointTestShot(t, saw.Monitor, saw.Width, saw.Height, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
			draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{80, 82, 86, 255}), image.Point{}, draw.Src)
		})
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			if len(r.keys.log) > 0 {
				return cloneShotWithTime(dimmed, time.Now()), nil
			}
			return cloneShotWithTime(saw, time.Now()), nil
		}
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		if j1 := runBatchLine(t, run, d, b, "click 512 340", eraseThenDraw, saw); j1.timing.Err != nil {
			t.Fatal(j1.timing.Err)
		}
		j2 := runBatchLine(t, run, d, b, "click 250 500", eraseThenDraw, saw)
		if !errors.Is(j2.timing.Err, errTargetChanged) || len(r.keys.log) != 1 {
			t.Fatalf("dimmed modal on canvas allowed click: err=%v clicks=%v", j2.timing.Err, r.keys.log)
		}
	})

	t.Run("user-takeover-after-own-step", func(t *testing.T) {
		r, _, saw, _ := newPointFirstRig(t)
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		captures := 0
		r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			captures++
			if captures >= 2 {
				cancel(ErrUserMoved)
				return nil, context.Canceled
			}
			return cloneShotWithTime(saw, time.Now()), nil
		}
		d := newDesktopRequest(ctx)
		defer d.cancel()
		run := &streamRun{StreamSession: &r.s, request: d}
		b := new(streamBatch)
		if j1 := runBatchLine(t, run, d, b, "click 512 340", "click both", saw); j1.timing.Err != nil {
			t.Fatal(j1.timing.Err)
		}
		j2 := runBatchLine(t, run, d, b, "click 250 500", "click both", saw)
		if !errors.Is(j2.timing.Err, ErrUserMoved) || len(r.keys.log) != 1 {
			t.Fatalf("takeover: err=%v clicks=%v", j2.timing.Err, r.keys.log)
		}
	})
}

func BenchmarkPointFirstClickIdenticalFrame(b *testing.B) {
	r, _, saw, _ := newPointFirstRig(b)
	shot := pointTestShot(b, saw.Monitor, 1280, 720, time.Now(), nil)
	r.latest.Store(shot)
	r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) { return shot, nil }
	a, err := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
	if err != nil {
		b.Fatal(err)
	}
	d := newDesktopRequest(context.Background())
	defer d.cancel()
	run := streamRun{StreamSession: &r.s}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r.keys.log = r.keys.log[:0]
		if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: shot, shot: shot}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPointFirstClickUnrelatedUpdate(b *testing.B) {
	r, _, saw, _ := newPointFirstRig(b)
	base := pointTestShot(b, saw.Monitor, 1280, 720, time.Now(), nil)
	updated := pointTestShot(b, saw.Monitor, 1280, 720, time.Now().Add(time.Millisecond), func(img *image.RGBA) {
		draw.Draw(img, image.Rect(1180, 8, 1268, 28), image.Black, image.Point{}, draw.Src)
	})
	r.latest.Store(updated)
	r.s.CapturePoint = func(context.Context, hypr.Monitor) (*screen.Shot, error) { return updated, nil }
	a, err := ParseStreamTool("click", []byte(`{"x":512,"y":340}`))
	if err != nil {
		b.Fatal(err)
	}
	d := newDesktopRequest(context.Background())
	defer d.cancel()
	run := streamRun{StreamSession: &r.s}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		r.keys.log = r.keys.log[:0]
		if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a, saw: base, shot: updated}); err != nil {
			b.Fatal(err)
		}
	}
}
