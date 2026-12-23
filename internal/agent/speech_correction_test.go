package agent

import (
	"testing"
	"testing/synctest"

	"github.com/ribeck18/omadive/internal/stream"
)

func TestFinalTranscriptExtendsKeyNameDuringPreflight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		entered, release := make(chan struct{}), make(chan struct{})
		r.s.OnEvent = func(e Event) {
			if e.Kind == "action" && e.Op == "key" {
				close(entered)
				<-release
			}
		}
		r.run(t, false)
		r.start("voice")
		r.partial("Press F1")
		req := r.expectRequest(t, "Press F1")
		r.respond(req, call("old", "key", `{"combo":"F1"}`))
		streamRead(t, entered)
		r.commit()
		r.events <- stream.Event{Kind: stream.EventTranscript, ID: r.voiceID, Text: "Press F12", Final: true}
		synctest.Wait()
		close(release)
		r.expect(t, "old true ERROR")
		if len(r.keys.log) != 0 {
			t.Fatalf("dispatched a superseded key: %v", r.keys.log)
		}
	})
}

func TestFinalTranscriptPreservesNavigationFormatting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		r.run(t, false)
		r.start("voice")
		r.partial("open browser")
		req := r.expectRequest(t, "open browser")
		r.commit()
		r.events <- stream.Event{Kind: stream.EventTranscript, ID: r.voiceID, Text: "Open browser.", Final: true}
		// The provider releases a held proposal after comparing the final
		// wording. The executor must accept the same harmless formatting.
		r.respond(req, call("open", "browser", `{"op":"new_window"}`))
		r.expect(t, "omarchy-launch-browser --new-window about:blank", "open true requested new browser window")
	})
}
