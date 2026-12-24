package agent

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
)

func TestRiskyLabels(t *testing.T) {
	for _, s := range []string{"Send", "SUBMIT ORDER", "Delete…", "Sign out", "Yes", "OK", "Buy now", "削除", "Löschen", "×", "42", "Move to trash"} {
		if !riskyLabel(s) {
			t.Errorf("%q skipped the check", s)
		}
	}
	for _, s := range []string{"Issues", "Pull requests", "Compose", "Settings", "Search mail", "README.md", "Senders", "Watch later", "Checkouts"} {
		if riskyLabel(s) {
			t.Errorf("%q needs no check", s)
		}
	}
}

// drawnPointer records the order of drawn and real pointer events.
type drawnPointer struct {
	fakePointer
	log       []string
	clearance float64
}

func (p *drawnPointer) MoveUnpublished(x, y float64) error {
	p.log = append(p.log, "warp")
	return p.fakePointer.MoveCursor(x, y)
}
func (p *drawnPointer) Approach(_, _, clearance float64) {
	p.clearance = clearance
	p.log = append(p.log, "approach")
}
func (p *drawnPointer) ShowPosition(float64, float64) time.Duration {
	p.log = append(p.log, "land")
	return 150 * time.Millisecond
}

type timedKeys struct {
	fakeKeys
	at time.Time
}

func (k *timedKeys) Click(b input.Button, n int) error {
	k.at = time.Now()
	return k.fakeKeys.Click(b, n)
}

func TestPressWaitsForDrawnPointer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newStreamRig()
		r.s.Session = verifiedIconRig(t, r)
		p, k := &drawnPointer{}, &timedKeys{}
		capture := r.s.CaptureLabel
		r.s.CaptureLabel = func(ctx context.Context, m hypr.Monitor) (*screen.Shot, error) {
			p.log = append(p.log, "capture")
			return capture(ctx, m)
		}
		r.s.Hands.Pointer, r.s.Hands.Keys = p, k
		d := newDesktopRequest(t.Context())
		defer d.cancel()
		a, err := ParseStreamTool("click_icon", []byte(`{"target":"pencil","x":500,"y":500}`))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		run := streamRun{StreamSession: &r.s}
		if _, err := run.groundedClick(&streamJob{ctx: d.ctx, request: d, action: a}); err != nil {
			t.Fatal(err)
		}
		// The pointer must be out of both captures, and arrive before the press.
		if !slices.Equal(p.log, []string{"capture", "approach", "warp", "capture", "land"}) || k.at.Sub(start) != 150*time.Millisecond {
			t.Fatal(p.log, k.at.Sub(start))
		}
	})
}

type scrollScreen struct {
	*streamRig
	shots []*screen.Shot
	n     int
}

func (s *scrollScreen) Kick() {
	if s.n < len(s.shots)-1 {
		s.n++
	}
}
func (s *scrollScreen) Latest() *screen.Shot { return s.shots[s.n] }

func TestScrollAimsAtWindowAndReportsNoMovement(t *testing.T) {
	for _, moved := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			r := newStreamRig()
			first, second := *r.Latest(), *r.Latest()
			first.Thumb = make([]byte, screen.ThumbW*screen.ThumbH)
			second.Thumb = slices.Clone(first.Thumb)
			if moved {
				for i := range second.Thumb[:screen.ThumbW*20] {
					second.Thumb[i] = 200
				}
			}
			view := &scrollScreen{streamRig: r, shots: []*screen.Shot{&first, &second}}
			r.s.Screen, r.s.GroundClicks = view, true
			r.s.FocusedWindow = func() (*hypr.Window, error) {
				return &hypr.Window{Address: "a", Class: "terminal", At: [2]int{-2560, 100}, Size: [2]int{1280, 1440}}, nil
			}
			d := newDesktopRequest(t.Context())
			defer d.cancel()
			a, err := ParseStreamTool("scroll", []byte(`{"dx":0,"dy":5}`))
			if err != nil {
				t.Fatal(err)
			}
			j := &streamJob{ctx: d.ctx, request: d, action: a, shot: &first, batch: new(streamBatch)}
			run := streamRun{StreamSession: &r.s}
			run.perform(j)
			if x, y, _ := r.ptr.CursorPos(); x != -2560+640 || y != 100+720 {
				t.Fatalf("scrolled at %v,%v", x, y)
			}
			if j.timing.Err != nil || strings.Contains(j.result, "nothing on screen moved") == moved || !slices.Equal(r.keys.log, []string{"scroll5"}) {
				t.Fatal(j.result, j.timing.Err, r.keys.log)
			}
			if !strings.Contains(j.timing.Arguments, "dy=5 at=250,500") {
				t.Fatal(j.timing.Arguments)
			}
		})
	}
}
