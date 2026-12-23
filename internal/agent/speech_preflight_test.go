package agent

import (
	"errors"
	"testing"
	"testing/synctest"

	"github.com/ribeck18/omadive/internal/hypr"
)

func TestSpeechCorrectionDuringLaunchPreflight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		entered, release := make(chan struct{}), make(chan struct{})
		lookups := 0
		r.s.FocusedWindow = func() (*hypr.Window, error) {
			lookups++
			if lookups == 2 { // first lookup plans the request, second captures the launch origin
				close(entered)
				<-release
			}
			return &hypr.Window{Address: "a", Size: [2]int{400, 300}}, nil
		}
		r.run(t, false)
		r.start("voice")
		r.partial("Open a new browser")
		req := r.expectRequest(t, "Open a new browser")
		r.respond(req, call("open", "browser", `{"op":"new_window"}`))
		streamRead(t, entered)
		r.partial("Actually just press Tab")
		synctest.Wait()
		close(release)
		// Report the skipped tool so the revised request can make progress.
		r.expect(t, "open true ERROR")
		req = r.expectRequest(t, "Actually just press Tab")
		r.respond(req, call("tab", "key", `{"combo":"Tab"}`))
		r.expect(t, "tab true ok")
	})
}

func TestSpeechCorrectionDuringClickLookup(t *testing.T) {
	for _, tc := range []struct {
		name, tool, args string
		correctAt        int
	}{
		{"label", "click", `{"label":"Save"}`, 1},
		{"after hover", "click_icon", `{"target":"pencil","x":500,"y":500}`, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newStreamRig()
			r.s.Session = verifiedIconRig(t, r)
			d := newDesktopRequest(t.Context())
			defer d.cancel()
			lookups := 0
			r.s.FocusedWindow = func() (*hypr.Window, error) {
				lookups++
				if lookups == tc.correctAt {
					d.invalidLive.Store(1)
				}
				return &hypr.Window{Address: "a", At: [2]int{-2560, 100}, Size: [2]int{2560, 1440}}, nil
			}
			a, err := ParseStreamTool(tc.tool, []byte(tc.args))
			if err != nil {
				t.Fatal(err)
			}
			j := &streamJob{ctx: d.ctx, request: d, action: a, early: true, revision: 1, batch: new(streamBatch)}
			run := streamRun{StreamSession: &r.s}
			run.perform(j)
			if tc.tool == "click" && j.timing.Targeting != "" {
				t.Fatalf("started %s after correction", j.timing.Targeting)
			}
			if !errors.Is(j.timing.Err, errSpeechChanged) || j.pressPossible || len(r.keys.log) != 0 || d.recoveryPending {
				t.Fatalf("stale click: %v, possible press %v, input %v, recovery %v", j.timing.Err, j.pressPossible, r.keys.log, d.recoveryPending)
			}
		})
	}
}
