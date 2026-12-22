package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

type speechRig struct{ *streamRig }

func (r speechRig) FinalizeSpeech(_ context.Context, id, progress string) error {
	return r.write(fmt.Sprintf("final %s [%s]", id, progress))
}

func newSpeechRig() speechRig {
	r := speechRig{newStreamRig()}
	r.s.Session = r
	r.s.GroundClicks = true
	r.s.Hands.Start = func(name string, args ...string) error {
		return r.write(name + " " + strings.Join(args, " "))
	}
	return r
}
func (r speechRig) start(t *testing.T) {
	r.audio <- AudioChunk{Start: true, PCM: []byte("audio")}
	r.expect(t, "start", "pcm audio")
}
func (r speechRig) release(t *testing.T, id string, n uint64) {
	r.audio <- AudioChunk{End: true}
	r.expect(t, "end")
	r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: id, Turn: n}
}
func (r speechRig) partial(text string) {
	r.events <- stream.Event{Kind: stream.EventLiveTranscript, Text: text, Turn: 1}
}

func TestPTTActsOnLiveSpeechWithoutWaitingOrReplaying(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		r.run(t, false)
		r.start(t)
		r.partial("Open my Gmail")
		r.expect(t, "xdg-open https://mail.google.com")
		r.partial("Open my Gmail and")
		r.events <- call("unsafe", "click", `{"label":"Send"}`)
		r.events <- call("submit", "type", `{"text":"mail","submit":true}`)
		r.events <- call("bad", "shell", `{"command":"exit 0"}`)
		r.expect(t, "unsafe true ERROR", "submit true ERROR", "bad true ERROR")
		r.audio <- AudioChunk{PCM: []byte("still dictating")}
		r.expect(t, "pcm still dictating")
		r.release(t, "a", 1)
		r.expect(t, "final a [mail.google.com]")
		r.events <- call("replay", "open_url", `{"url":"https://mail.google.com/"}`)
		if got := streamRead(t, r.writes); !strings.HasPrefix(got, "replay false Already performed") {
			t.Fatal(got)
		}
		r.events <- call("next", "open_url", `{"url":"calendar.google.com"}`)
		r.expect(t, "xdg-open https://calendar.google.com", "next true opened")
		// After a user-requested switch, Gmail must be focused again
		// before the next action, not suppressed as an initial duplicate.
		r.events <- call("back", "open_url", `{"url":"mail.google.com"}`)
		r.expect(t, "xdg-open https://mail.google.com", "back true opened")
	})
}

func TestLiveVADInterruptAndStaleManualTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newSpeechRig()
		r.run(t, false)
		r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "voice"}
		r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "voice", Text: "Open GitHub"}
		r.expect(t, "xdg-open https://github.com")
		r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "voice"}
		r.expect(t, "final voice [github.com]")
		r.start(t)
		r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "voice", Text: "open YouTube"}
		r.events <- stream.Event{Kind: stream.EventToolCancel}
		r.partial("Open Gmail")
		r.expect(t, "xdg-open https://mail.google.com")
		r.audio <- AudioChunk{End: true}
		r.expect(t, "end")
		r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "voice"}
		r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "p1", Turn: 1}
		r.events <- stream.Event{Kind: stream.EventTurnEnd}
		r.expect(t, "final p1 [mail.google.com]")
		r.start(t)
		r.partial("Open Reddit")
		r.events <- stream.Event{Kind: stream.EventLiveTranscript, Turn: 2, Text: "Open Wikipedia"}
		r.expect(t, "xdg-open https://wikipedia.org")
		r.release(t, "p2", 2)
		r.expect(t, "final p2 [wikipedia.org]")
	})
}

func TestLiveLookupDoesNotBlockMicOrOverrideCorrection(t *testing.T) {
	for _, reason := range []string{"correction", "outage"} {
		t.Run(reason, func(t *testing.T) {
			r := newSpeechRig()
			r.s.CaptureLabel = func(ctx context.Context, mon hypr.Monitor) (*screen.Shot, error) {
				r.write("looking")
				<-ctx.Done()
				return nil, ctx.Err()
			}
			r.run(t, false)
			r.start(t)
			r.partial("Compose an email")
			r.expect(t, "looking")
			r.audio <- AudioChunk{PCM: []byte("correction")}
			r.expect(t, "pcm correction")
			if reason == "outage" {
				r.events <- stream.Event{Kind: stream.EventLiveUnavailable, Turn: 1, Err: errors.New("disconnected")}
			} else {
				r.partial("Compose an email, actually open Gmail")
			}
			r.release(t, "full", 1)
			r.expect(t, "final full []")
			r.events <- call("final", "open_url", `{"url":"mail.google.com"}`)
			r.expect(t, "xdg-open https://mail.google.com", "final true opened")
		})
	}
}

func TestFailedEarlyLaunchBlocksDependentInput(t *testing.T) {
	r := newSpeechRig()
	r.s.Hands.Start = func(string, ...string) error { return errors.New("failed to open") }
	r.s.CaptureLabel = func(context.Context, hypr.Monitor) (*screen.Shot, error) {
		t.Error("attempted to click previous window")
		return nil, errors.New("should not run")
	}
	r.run(t, false)
	r.start(t)
	r.partial("Open my Gmail and start composing an email")
	r.events <- call("probe", "done", `{}`)
	r.expect(t, "probe true ERROR")
	r.release(t, "full", 1)
	r.expect(t, "final full []")
}

func TestEarlySpeechCommands(t *testing.T) {
	for _, tc := range []struct {
		text string
		want []string
		stop bool
	}{
		{"Open my Gmail, start composing an email to John Doe and title the subject Hello World", []string{"mail.google.com", "click Compose"}, false},
		{"Can you please open G mail and write a new email to John saying do not reply", []string{"mail.google.com", "click Compose"}, false},
		{"Open Gmail start composing an email", []string{"mail.google.com", "click Compose"}, false},
		{"Click on the Compose button", []string{"click Compose"}, false},
		{"Open Gmail and click Inbox then click on Compose", []string{"mail.google.com", "click inbox", "click Compose"}, false},
		{"Go to example.org then click settings then click the preferences tab", []string{"example.org", "click settings", "click preferences"}, false},
		{"Launch Calculator", []string{"open Calculator"}, false},
		{"Open example.org", []string{"example.org"}, false},
		{"Open Gmail and open the email", []string{"mail.google.com"}, false},
		{"Open Gmail and then open YouTube and then compose an email", []string{"mail.google.com"}, false},
		{"Write an email saying never mind", []string{"click Compose"}, false},
		{"Open the email", nil, false},
		{"Open the draft for Bob", nil, false},
		{"Compose a song", nil, false},
		{"How do I open Gmail?", nil, false},
		{"Open example.org/dangerous", nil, false},
		{"Do not open Gmail", nil, false},
		{"If I open Gmail", nil, false},
		{"Type cancel that", nil, false},
		{"Press Send", nil, false},
		{"Open Gmail, cancel that", nil, true},
	} {
		t.Run(tc.text, func(t *testing.T) {
			r := newSpeechRig()
			r.s.Hands.Apps = []App{{Name: "Calculator", ID: "calc.desktop"}}
			run := &streamRun{StreamSession: &r.s, request: newDesktopRequest(t.Context()), jobs: make(chan *streamJob, 8)}
			defer run.request.cancel()
			run.beginSpeech("")
			if got := run.partial(tc.text); got != tc.stop {
				t.Errorf("stop=%t", got)
			}
			run.partial(tc.text)
			var actions []string
			for len(run.jobs) > 0 {
				actions = append(actions, (<-run.jobs).action.Summary())
			}
			if !slices.Equal(actions, tc.want) {
				t.Errorf("early actions %q, want %q", actions, tc.want)
			}
		})
	}
}

type conversationalRig struct{ speechRig }

func (r conversationalRig) Preview(ctx context.Context, p stream.PreviewRequest) (json.RawMessage, error) {
	return json.RawMessage(`{"op":"open","target":"GitHub"}`), nil
}

func TestOutOfBandSpeechProposalRequiresSpokenDestination(t *testing.T) {
	r := newSpeechRig()
	r.s.Session = conversationalRig{r}
	r.run(t, false)
	r.start(t)
	r.partial("Would you get GitHub ready for me")
	r.expect(t, "xdg-open https://github.com")
}

func TestRejectStaleOrUnspokenProposals(t *testing.T) {
	for _, tc := range []struct{ asked, now, op, target string }{
		{"Take me to Google", "Take me to Google Drive", "open", "Google"},
		{"Take me to Google Drive", "", "open", "Google"},
		{"Take me to Google", "", "open", "Google"},
		{"Get GitHub ready", "", "open", "Gmail"},
		{"How do I open Gmail?", "", "open", "Gmail"},
		{"Tell Bob to open Gmail", "", "open", "Gmail"},
		{"Can I write a voicemail?", "", "click", "Compose"},
		{"Do I have a draft in my email?", "", "click", "Compose"},
		{"Press Send now", "", "click", "Send"},
		{"Get GitHub ready", "", "shell", "GitHub"},
	} {
		r := newSpeechRig()
		run := &streamRun{StreamSession: &r.s, request: newDesktopRequest(t.Context()), jobs: make(chan *streamJob, 8)}
		run.beginSpeech("")
		run.speech.text = firstNonEmpty(tc.now, tc.asked)
		run.acceptProposal(planAnswer{planRequest{run.speech, tc.asked}, tc.op, tc.target})
		if len(run.jobs) != 0 {
			t.Errorf("untrusted command %q authorized %+v", tc.asked, (<-run.jobs).action)
		}
		run.request.cancel()
	}
}
