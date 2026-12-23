package agent

import (
	"encoding/json"
	"testing"
	"testing/synctest"

	"github.com/ribeck18/omadive/internal/stream"
)

func TestParseLastStep(t *testing.T) {
	for _, c := range []struct {
		name, args string
		last, ok   bool
	}{
		{"key", `{"combo":"Tab","last":true}`, true, true},
		{"key", `{"combo":"Tab","last":false}`, false, true},
		{"browser", `{"op":"navigate","url":"example.test","last":true}`, true, true},
		{"browser", `{"op":"elements","last":true}`, false, true},
		{"key", `{"combo":"Tab","last":"yes"}`, false, false},
		{"key", `{"combo":"Tab","other":true,"last":true}`, false, false},
		{"shell", `{"command":"ls","last":true}`, false, false},
	} {
		a, err := ParseStreamTool(c.name, json.RawMessage(c.args))
		if a.last != c.last || (err == nil) != c.ok {
			t.Errorf("%s %s: last=%t err=%v", c.name, c.args, a.last, err)
		}
	}
}

func TestLastStepEndsOnlyWhenConfirmed(t *testing.T) {
	job := func(edit func(*streamJob)) bool {
		j := &streamJob{ctx: t.Context(), request: newDesktopRequest(t.Context()), action: Action{Op: "click", last: true}}
		edit(j)
		return j.ends()
	}
	if !job(func(j *streamJob) { j.timing.Targeting = "ocr" }) {
		t.Fatal("located click should end the request")
	}
	for name, edit := range map[string]func(*streamJob){
		"not last":       func(j *streamJob) { j.action.last = false },
		"more calls":     func(j *streamJob) { j.more = true },
		"failed":         func(j *streamJob) { j.timing.Err = errTargetChanged },
		"unchecked":      func(j *streamJob) { j.timing.Targeting = "point" },
		"did not scroll": func(j *streamJob) { j.timing.Targeting = "unmoved" },
		"recovering":     func(j *streamJob) { j.request.recoveryPending = true },
		"live text":      func(j *streamJob) { j.early, j.action.Op = true, "type" },
	} {
		if job(edit) {
			t.Error("ended the request:", name)
		}
	}
}

func TestLiveLastStepNeedsNoFurtherDecision(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		var done int
		r.s.OnEvent = func(e Event) {
			if e.Kind == "done" {
				done++
			}
		}
		r.run(t, false)
		r.start("voice")
		r.partial("press tab")
		r.respond(r.expectRequest(t, "press tab"), call("tab", "key", `{"combo":"Tab","last":true}`))
		r.expect(t, "tab true ok")
		synctest.Wait()
		if len(r.requests) != 0 {
			t.Fatal("asked again without new words")
		}
		r.commit()
		r.events <- stream.Event{Kind: stream.EventTranscript, ID: "voice", Text: "Press Tab.", Final: true}
		r.expect(t, `final voice done with "press tab"`)
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		synctest.Wait()
		if done != 1 {
			t.Fatal("request did not finish", done)
		}
	})
}

func TestLiveLastStepYieldsToMoreWords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		r.run(t, false)
		r.start("voice")
		r.partial("press tab")
		r.respond(r.expectRequest(t, "press tab"), call("tab", "key", `{"combo":"Tab","last":true}`))
		r.expect(t, "tab true ok")
		r.partial("press tab and then escape")
		r.respond(r.expectRequest(t, "press tab and then escape"), call("esc", "key", `{"combo":"Escape"}`))
		r.expect(t, "esc true ok")
		r.commit()
		r.expect(t, "final voice [2 live actions succeeded, 0 failed. See preceding calls and results.]")
	})
}
