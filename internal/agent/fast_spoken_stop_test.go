package agent

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/stream"
)

func waitVoiceStop(t *testing.T, done <-chan error) {
	t.Helper()
	err := streamRead(t, done)
	if !errors.Is(err, ErrVoiceStop) {
		t.Fatalf("expected ErrVoiceStop, got %v", err)
	}
}

func TestFastSpeechSpokenStopHoldsAndCancelsAtSpeechEnd(t *testing.T) {
	t.Run("hold before speech end then cancel at speech end without final transcript", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)
		tabEntered, releaseTab := h.keys.gate("Tab")

		l1, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, l1, "u1", "Press Tab then Return", "Press Tab then Return")
		// Take the live look before speech ends. A look that only starts afterwards
		// answers the finished request, and "Stop" cancels it.
		req := h.nextSSEReq(t)
		h.stopTalking(t, "u1")

		s := req.openStream()
		defer s.release()
		s.delta("key Tab\nkey Return\n")
		streamRead(t, tabEntered)
		h.waitStreamEvent(t, "queued Return", func(e stream.Event) bool {
			return e.Kind == stream.EventToolCall && e.Name == "key" && strings.Contains(string(e.Args), `"Return"`)
		})
		h.sendFinal(t, "u1", "Press Tab then Return")

		l2, start2 := h.startSpeech(t, "u2")
		if !start2.Continues {
			t.Fatalf("expected continued speech for u2, got %+v", start2)
		}
		h.speakPartial(t, l2, "u2", "Stop.", "Stop.")

		// Release Tab while "Stop." is still being spoken (before EventSpeechEnd).
		// Tab finishes, while queued Return and newly streamed lines stay held.
		close(releaseTab)
		h.waitKey(t, "Tab")
		if tm := h.waitTiming(t, "key"); tm.Err != nil {
			t.Fatalf("unexpected Tab timing: %+v", tm)
		}

		s.delta("key Down\n")
		h.waitStreamEvent(t, "streamed Down while held", func(e stream.Event) bool {
			return e.Kind == stream.EventToolCall && e.Name == "key" && strings.Contains(string(e.Args), `"Down"`)
		})

		select {
		case got := <-h.keys.events:
			t.Fatalf("held command executed before speech end: %q", got)
		case err := <-h.runDone:
			t.Fatalf("session exited before speech end: %v", err)
		case r := <-h.requests:
			t.Fatalf("unexpected model request while held on stop: %s", r.inputText())
		case <-time.After(120 * time.Millisecond):
		}

		// Server speech end commits u2 while the final transcript stays withheld.
		h.primary.send(t, map[string]any{
			"type":    "input_audio_buffer.committed",
			"item_id": "u2",
		})
		waitVoiceStop(t, h.runDone)

		// Any further line streamed by the model after stop must never execute.
		s.delta("key Left\n")
		s.release()
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab"}) {
			t.Fatalf("expected only [combo Tab], got %v", got)
		}
		if got := h.reqCount.Load(); got != 1 {
			t.Fatalf("expected 1 model request, got %d", got)
		}
		if got := h.doneCount.Load(); got != 0 {
			t.Fatalf("expected 0 done events after stop, got %d", got)
		}
	})

	t.Run("speech end while first action still gated cancels queued and streamed lines", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)
		tabEntered, releaseTab := h.keys.gate("Tab")

		l1, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, l1, "u1", "Press Tab then Return", "Press Tab then Return")
		h.stopTalking(t, "u1")

		req := h.nextSSEReq(t)
		s := req.openStream()
		defer s.release()
		s.delta("key Tab\nkey Return\n")
		streamRead(t, tabEntered)
		h.waitStreamEvent(t, "queued Return", func(e stream.Event) bool {
			return e.Kind == stream.EventToolCall && e.Name == "key" && strings.Contains(string(e.Args), `"Return"`)
		})
		h.sendFinal(t, "u1", "Press Tab then Return")

		l2, _ := h.startSpeech(t, "u2")
		h.speakPartial(t, l2, "u2", "Stop.", "Stop.")

		// Commit u2 while Tab is still gated and final transcript is withheld.
		h.primary.send(t, map[string]any{
			"type":    "input_audio_buffer.committed",
			"item_id": "u2",
		})
		// Give dispatch a chance to process EventSpeechEnd before Tab returns,
		// then emit a new line from the still-open model stream and release Tab.
		time.Sleep(50 * time.Millisecond)
		s.delta("key Down\n")
		close(releaseTab)

		waitVoiceStop(t, h.runDone)
		s.release()
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab"}) {
			t.Fatalf("expected only [combo Tab], got %v", got)
		}
		if got := h.reqCount.Load(); got != 1 {
			t.Fatalf("expected 1 model request, got %d", got)
		}
		if got := h.doneCount.Load(); got != 0 {
			t.Fatalf("expected 0 done events after stop, got %d", got)
		}
	})

	t.Run("in-flight response streaming lines during stop hold executes nothing", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)

		l1, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, l1, "u1", "Press Tab then Return", "Press Tab then Return")
		// Take the live look before speech ends. A look that only starts afterwards
		// answers the finished request, and "Stop" cancels it.
		req := h.nextSSEReq(t)
		h.stopTalking(t, "u1")
		s := req.openStream()
		defer s.release()
		h.sendFinal(t, "u1", "Press Tab then Return")

		l2, _ := h.startSpeech(t, "u2")
		h.speakPartial(t, l2, "u2", "Stop", "Stop")
		h.speakPartial(t, l2, "u2", ".", "Stop.")

		// Model begins streaming lines while "Stop." hold is already active.
		s.delta("key Tab\nkey Return\n")
		h.waitStreamEvent(t, "streamed Return while held", func(e stream.Event) bool {
			return e.Kind == stream.EventToolCall && e.Name == "key" && strings.Contains(string(e.Args), `"Return"`)
		})
		select {
		case got := <-h.keys.events:
			t.Fatalf("in-flight command executed during stop hold: %q", got)
		case <-time.After(100 * time.Millisecond):
		}

		h.primary.send(t, map[string]any{
			"type":    "input_audio_buffer.committed",
			"item_id": "u2",
		})
		waitVoiceStop(t, h.runDone)
		s.delta("key Down\n")
		s.release()
		h.stop()

		if got := h.keys.snapshot(); len(got) != 0 {
			t.Fatalf("expected zero keys executed after stop, got %v", got)
		}
		if got := h.reqCount.Load(); got != 1 {
			t.Fatalf("expected 1 model request, got %d", got)
		}
	})

	t.Run("stop cancels the look at the finished request", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)

		// Without a live caption, the only look starts on the final transcript.
		h.startSpeech(t, "u1")
		h.stopTalking(t, "u1")
		h.sendFinal(t, "u1", "Press Tab then Return")
		req := h.nextSSEReq(t)
		s := req.openStream()
		defer s.release()

		l2, start2 := h.startSpeech(t, "u2")
		if !start2.Continues {
			t.Fatalf("expected continued speech for u2, got %+v", start2)
		}
		h.speakPartial(t, l2, "u2", "Stop.", "Stop.")
		streamRead(t, req.cancelled())
		s.delta("key Tab\nkey Return\n")

		h.primary.send(t, map[string]any{
			"type":    "input_audio_buffer.committed",
			"item_id": "u2",
		})
		waitVoiceStop(t, h.runDone)
		h.stop()

		if got := h.keys.snapshot(); len(got) != 0 {
			t.Fatalf("expected zero keys executed after stop, got %v", got)
		}
		if got := h.reqCount.Load(); got != 1 {
			t.Fatalf("expected 1 model request, got %d", got)
		}
	})

	t.Run("all stop phrase variants hold then cancel deterministically", func(t *testing.T) {
		for _, phrase := range []string{"Stop.", "Cancel!", "Never mind", "nevermind", "Abort.", "Forget it?"} {
			t.Run(phrase, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := newFastLiveRig()
					entered, release := make(chan struct{}), make(chan struct{})
					r.s.Hands.TypeText = func(_ context.Context, _ string) error {
						close(entered)
						<-release
						return nil
					}
					_, done := r.run(t, false)

					r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u1"}
					r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u1", Text: "Type hi then Return"}
					req := streamRead(t, r.requests)
					r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u1"}
					r.events <- stream.Event{Kind: stream.EventTurnEnd, Live: req.Revision}
					r.expect(t, `final u1 [] ""`)
					r.events <- stream.Event{Kind: stream.EventTranscript, ID: "u1", Text: "Type hi then Return", Words: "Type hi then Return", Final: true}

					t1 := fastCall("t1", "type", `{"text":"hi"}`, nil, nil)
					k1 := fastCall("k1", "key", `{"combo":"Return"}`, nil, nil)
					t1.Asked, k1.Asked = "Type hi then Return", "Type hi then Return"
					r.events <- t1
					r.events <- k1
					streamRead(t, entered)

					r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u2", Continues: true, Words: "Type hi then Return"}
					r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u2", Text: phrase}
					synctest.Wait()

					close(release)
					r.expect(t, "t1 true ok")
					time.Sleep(500 * time.Millisecond)
					synctest.Wait()
					if got := r.skeys.snapshot(); len(got) != 0 {
						t.Fatalf("Return executed while held on %q: %v", phrase, got)
					}
					if len(r.requests) != 0 {
						t.Fatalf("live request dispatched while held on %q", phrase)
					}

					r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u2"}
					waitVoiceStop(t, done)
					if got := r.skeys.snapshot(); len(got) != 0 {
						t.Fatalf("Return executed after %q speech end: %v", phrase, got)
					}
				})
			})
		}
	})
}

func TestFastSpeechLateStopCaptionAfterSpeechEnd(t *testing.T) {
	t.Run("with pending queued command behind gated action", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)
		tabEntered, releaseTab := h.keys.gate("Tab")

		l1, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, l1, "u1", "Press Tab then Return", "Press Tab then Return")
		h.stopTalking(t, "u1")

		req := h.nextSSEReq(t)
		s := req.openStream()
		defer s.release()
		s.delta("key Tab\nkey Return\n")
		streamRead(t, tabEntered)
		h.waitStreamEvent(t, "queued Return", func(e stream.Event) bool {
			return e.Kind == stream.EventToolCall && e.Name == "key" && strings.Contains(string(e.Args), `"Return"`)
		})
		h.sendFinal(t, "u1", "Press Tab then Return")

		// u2 ends before gpt-live-transcribe emits any caption; openAISession
		// keeps live2 open awaiting the late caption.
		l2, _ := h.startSpeech(t, "u2")
		h.stopTalking(t, "u2")

		// Late stop caption arrives after EventSpeechEnd while final is withheld.
		l2.send(t, map[string]any{
			"type":       "conversation.item.input_audio_transcription.completed",
			"item_id":    "asr_u2",
			"transcript": "Stop.",
		})
		time.Sleep(50 * time.Millisecond)
		s.delta("key Down\n")
		close(releaseTab)

		waitVoiceStop(t, h.runDone)
		s.release()
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab"}) {
			t.Fatalf("expected only [combo Tab], got %v", got)
		}
		if got := h.reqCount.Load(); got != 1 {
			t.Fatalf("expected 1 model request, got %d", got)
		}
	})

	t.Run("after handoff already cleared r.speech with open model stream", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)

		l1, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, l1, "u1", "Press Tab then Return", "Press Tab then Return")
		h.stopTalking(t, "u1")

		req := h.nextSSEReq(t)
		s := req.openStream()
		defer s.release()
		s.delta("key Tab\n")
		h.waitKey(t, "Tab")
		if tm := h.waitTiming(t, "key"); tm.Err != nil {
			t.Fatalf("unexpected Tab timing: %+v", tm)
		}
		h.sendFinal(t, "u1", "Press Tab then Return")

		// No pending jobs, so EventSpeechEnd hands off FinalizeSpeech and clears r.speech.
		l2, _ := h.startSpeech(t, "u2")
		h.stopTalking(t, "u2")

		l2.send(t, map[string]any{
			"type":       "conversation.item.input_audio_transcription.completed",
			"item_id":    "asr_u2",
			"transcript": "Stop.",
		})
		waitVoiceStop(t, h.runDone)

		// Late model line after stop must never reach the desktop.
		s.delta("key Down\n")
		s.release()
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab"}) {
			t.Fatalf("expected only [combo Tab], got %v", got)
		}
		if got := h.reqCount.Load(); got != 1 {
			t.Fatalf("expected 1 model request, got %d", got)
		}
	})

	t.Run("deterministic late stop after finalize ignores stale utterance IDs", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newFastLiveRig()
			_, done := r.run(t, false)

			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u1"}
			r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u1"}
			r.expect(t, `final u1 [] ""`)

			// A stale stop caption for a different ID must be ignored.
			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "other", Text: "Stop.", Words: "Stop."}
			synctest.Wait()
			select {
			case err := <-done:
				t.Fatalf("stale utterance stop cancelled session: %v", err)
			default:
			}

			// Late stop caption for the current utterance cancels immediately.
			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u1", Text: "Stop.", Words: "Stop."}
			waitVoiceStop(t, done)
		})
	})
}

func TestFastSpeechStopPrefixGrowsBeforeSpeechEnd(t *testing.T) {
	t.Run("continuing utterance releases held Return and resumes latest words", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)
		tabEntered, releaseTab := h.keys.gate("Tab")

		l1, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, l1, "u1", "Press Tab then Return", "Press Tab then Return")
		h.stopTalking(t, "u1")

		req1 := h.nextSSEReq(t)
		s1 := req1.openStream()
		defer s1.release()
		s1.delta("key Tab\nkey Return\n")
		streamRead(t, tabEntered)
		h.waitStreamEvent(t, "queued Return", func(e stream.Event) bool {
			return e.Kind == stream.EventToolCall && e.Name == "key" && strings.Contains(string(e.Args), `"Return"`)
		})
		h.sendFinal(t, "u1", "Press Tab then Return")

		l2, _ := h.startSpeech(t, "u2")
		h.speakPartial(t, l2, "u2", "Stop", "Stop")

		// Release Tab: Tab finishes while Return stays held on the "Stop" prefix.
		close(releaseTab)
		h.waitKey(t, "Tab")
		if tm := h.waitTiming(t, "key"); tm.Err != nil {
			t.Fatalf("unexpected Tab timing: %+v", tm)
		}
		select {
		case got := <-h.keys.events:
			t.Fatalf("Return executed while caption was still Stop: %q", got)
		case <-time.After(100 * time.Millisecond):
		}

		// Caption grows to "Stop the music" before EventSpeechEnd.
		h.speakPartial(t, l2, "u2", " the music", "Stop the music")

		// Hold releases immediately: Return runs and completes req1.
		h.waitKey(t, "Return")
		if tm := h.waitTiming(t, "key"); tm.Err != nil {
			t.Fatalf("unexpected Return timing after release: %+v", tm)
		}
		s1.complete()

		// Next decision receives the combined latest words including "Stop the music".
		req2 := h.nextSSEReq(t)
		req2.assertFastRequest(t, h.prompt, "Press Tab then Return", "Stop the music")
		req2.sendDeltas("key space\n", "done\n")
		h.waitKey(t, "space")
		if tm := h.waitTiming(t, "key"); tm.Err != nil {
			t.Fatalf("unexpected space timing: %+v", tm)
		}

		h.stopTalking(t, "u2")
		h.sendFinal(t, "u2", "Stop the music")
		h.waitDone(t)
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab", "combo Return", "combo space"}) {
			t.Fatalf("expected [combo Tab, combo Return, combo space], got %v", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected 1 done event, got %d", got)
		}
	})

	t.Run("fresh utterance stop grows into stop the music", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)

		l1, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, l1, "u1", "Stop", "Stop")

		select {
		case r := <-h.requests:
			t.Fatalf("dispatched model request for isolated Stop prefix: %s", r.inputText())
		case err := <-h.runDone:
			t.Fatalf("session cancelled on incomplete Stop prefix: %v", err)
		case <-time.After(100 * time.Millisecond):
		}

		h.speakPartial(t, l1, "u1", " the music", "Stop the music")
		req := h.nextSSEReq(t)
		req.assertFastRequest(t, h.prompt, "Stop the music")
		req.sendDeltas("key space\n", "done\n")
		h.waitKey(t, "space")

		h.stopTalking(t, "u1")
		h.sendFinal(t, "u1", "Stop the music")
		h.waitDone(t)
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo space"}) {
			t.Fatalf("expected [combo space], got %v", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected 1 done event, got %d", got)
		}
	})

	t.Run("held command dropped when stop grows into a retraction", func(t *testing.T) {
		h := newFastSpeechHarness(t, true)
		tabEntered, releaseTab := h.keys.gate("Tab")

		l1, _ := h.startSpeech(t, "u1")
		h.speakPartial(t, l1, "u1", "Press Tab then Return", "Press Tab then Return")
		h.stopTalking(t, "u1")

		req1 := h.nextSSEReq(t)
		s1 := req1.openStream()
		defer s1.release()
		s1.delta("key Tab\nkey Return\n")
		streamRead(t, tabEntered)
		h.waitStreamEvent(t, "queued Return", func(e stream.Event) bool {
			return e.Kind == stream.EventToolCall && e.Name == "key" && strings.Contains(string(e.Args), `"Return"`)
		})
		h.sendFinal(t, "u1", "Press Tab then Return")

		l2, _ := h.startSpeech(t, "u2")
		h.speakPartial(t, l2, "u2", "Stop", "Stop")

		close(releaseTab)
		h.waitKey(t, "Tab")
		if tm := h.waitTiming(t, "key"); tm.Err != nil {
			t.Fatalf("unexpected Tab timing: %+v", tm)
		}

		// Grow into a retraction before speech end: Return must be invalidated
		// before the hold releases so it never executes.
		h.speakPartial(t, l2, "u2", ", scratch that, press Down", "Stop, scratch that, press Down")
		if tm := h.waitTiming(t, "key"); tm.Err == nil {
			t.Fatalf("expected held Return to be dropped on retraction, got %+v", tm)
		}
		s1.complete()

		req2 := h.nextSSEReq(t)
		req2.assertFastRequest(t, h.prompt, "scratch that, press Down")
		req2.sendDeltas("key Down\n", "done\n")
		h.waitKey(t, "Down")

		h.stopTalking(t, "u2")
		h.sendFinal(t, "u2", "Stop, scratch that, press Down")
		h.waitDone(t)
		h.stop()

		if got := h.keys.snapshot(); !slices.Equal(got, []string{"combo Tab", "combo Down"}) {
			t.Fatalf("expected [combo Tab, combo Down] without Return, got %v", got)
		}
		if got := h.doneCount.Load(); got != 1 {
			t.Fatalf("expected 1 done event, got %d", got)
		}
	})
}

func TestFastLoopSpokenStopEdgeCasesSynctest(t *testing.T) {
	t.Run("hold blocks Return deterministically then releases on Stop the music", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newFastLiveRig()
			entered, release := make(chan struct{}), make(chan struct{})
			r.s.Hands.TypeText = func(_ context.Context, _ string) error {
				close(entered)
				<-release
				return nil
			}
			r.run(t, false)

			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u1"}
			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u1", Text: "Type hi then Return"}
			req := streamRead(t, r.requests)
			r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u1"}
			r.events <- stream.Event{Kind: stream.EventTurnEnd, Live: req.Revision}
			r.expect(t, `final u1 [] ""`)
			r.events <- stream.Event{Kind: stream.EventTranscript, ID: "u1", Text: "Type hi then Return", Words: "Type hi then Return", Final: true}

			t1 := fastCall("t1", "type", `{"text":"hi"}`, nil, nil)
			k1 := fastCall("k1", "key", `{"combo":"Return"}`, nil, nil)
			t1.Asked, k1.Asked = "Type hi then Return", "Type hi then Return"
			r.events <- t1
			r.events <- k1
			streamRead(t, entered)

			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u2", Continues: true, Words: "Type hi then Return"}
			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u2", Text: "Stop"}
			synctest.Wait()

			close(release)
			r.expect(t, "t1 true ok")
			time.Sleep(time.Second)
			synctest.Wait()
			if got := r.skeys.snapshot(); len(got) != 0 {
				t.Fatalf("Return executed while held: %v", got)
			}

			// A whitespace-only delta must keep the stop hold engaged.
			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u2", Text: "   "}
			synctest.Wait()
			if got := r.skeys.snapshot(); len(got) != 0 {
				t.Fatalf("whitespace delta released stop hold: %v", got)
			}

			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u2", Text: "Stop the music"}
			r.expect(t, "k1 true ok")
			if got := r.skeys.snapshot(); !slices.Equal(got, []string{"combo Return"}) {
				t.Fatalf("expected Return after release, got %v", got)
			}
			next := streamRead(t, r.requests)
			if next.Text != "Type hi then Return Stop the music" {
				t.Fatalf("unexpected resumed live request text %q", next.Text)
			}
		})
	})

	t.Run("stop during preflight holds before desktop input", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newFastLiveRig()
			preflightEntered, releasePreflight := make(chan struct{}), make(chan struct{})
			r.s.OnEvent = func(e Event) {
				if e.Kind == "action" && e.Op == "key" {
					close(preflightEntered)
					<-releasePreflight
				}
			}
			_, done := r.run(t, false)

			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u1"}
			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u1", Text: "Press Return"}
			req := streamRead(t, r.requests)
			r.events <- stream.Event{Kind: stream.EventToolCall, ID: "k1", Name: "key", Args: json.RawMessage(`{"combo":"Return"}`), Live: req.Revision, MoreInBatch: true}
			streamRead(t, preflightEntered)

			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u1", Text: "Stop."}
			synctest.Wait()
			close(releasePreflight)
			time.Sleep(500 * time.Millisecond)
			synctest.Wait()
			if got := r.skeys.snapshot(); len(got) != 0 {
				t.Fatalf("Return executed despite stop during preflight: %v", got)
			}

			r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u1"}
			waitVoiceStop(t, done)
			if got := r.skeys.snapshot(); len(got) != 0 {
				t.Fatalf("Return executed after stop: %v", got)
			}
		})
	})

	t.Run("live unavailable during stop hold releases hold without deadlocking handoff", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newFastLiveRig()
			entered, release := make(chan struct{}), make(chan struct{})
			r.s.Hands.TypeText = func(_ context.Context, _ string) error {
				close(entered)
				<-release
				return nil
			}
			r.run(t, false)

			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u1"}
			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u1", Text: "Type hi then Return"}
			req := streamRead(t, r.requests)
			r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u1"}
			r.events <- stream.Event{Kind: stream.EventTurnEnd, Live: req.Revision}
			r.expect(t, `final u1 [] ""`)
			r.events <- stream.Event{Kind: stream.EventTranscript, ID: "u1", Text: "Type hi then Return", Words: "Type hi then Return", Final: true}

			t1 := fastCall("t1", "type", `{"text":"hi"}`, nil, nil)
			k1 := fastCall("k1", "key", `{"combo":"Return"}`, nil, nil)
			t1.Asked, k1.Asked = "Type hi then Return", "Type hi then Return"
			r.events <- t1
			r.events <- k1
			streamRead(t, entered)

			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u2", Continues: true, Words: "Type hi then Return"}
			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u2", Text: "Stop"}
			synctest.Wait()

			close(release)
			r.expect(t, "t1 true ok")
			synctest.Wait()
			if got := r.skeys.snapshot(); len(got) != 0 {
				t.Fatalf("Return ran while held: %v", got)
			}

			// Live transcription fails mid-utterance: must release hold so handoff completes.
			r.events <- stream.Event{Kind: stream.EventLiveUnavailable, ID: "u2", Err: errors.New("disconnected")}
			r.expect(t, "k1 true ok")
			r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u2"}
			r.expect(t, `final u2 [] ""`)
		})
	})

	t.Run("earlier segment final arriving during u2 stop keeps hold until u2 ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newFastLiveRig()
			entered, release := make(chan struct{}), make(chan struct{})
			r.s.Hands.TypeText = func(_ context.Context, _ string) error {
				close(entered)
				<-release
				return nil
			}
			_, done := r.run(t, false)

			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u1"}
			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u1", Text: "Type hi then Return"}
			req := streamRead(t, r.requests)
			r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u1"}
			r.events <- stream.Event{Kind: stream.EventTurnEnd, Live: req.Revision}
			r.expect(t, `final u1 [] ""`)

			t1 := fastCall("t1", "type", `{"text":"hi"}`, nil, nil)
			k1 := fastCall("k1", "key", `{"combo":"Return"}`, nil, nil)
			t1.Asked, t1.Stale, k1.Asked, k1.Stale = "Type hi then Return", true, "Type hi then Return", true
			r.events <- t1
			r.events <- k1
			streamRead(t, entered)

			// u2 starts with "Stop." BEFORE u1's final transcript arrives.
			r.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "u2", Continues: true, Words: "Type hi then Return"}
			r.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "u2", Text: "Stop."}
			synctest.Wait()

			close(release)
			r.expect(t, "t1 true ok")

			// Delayed final for u1 arrives while u2 is still holding on "Stop.".
			r.events <- stream.Event{Kind: stream.EventTranscript, ID: "u1", Text: "Type hi then Return", Words: "Type hi then Return", Final: true}
			time.Sleep(500 * time.Millisecond)
			synctest.Wait()
			if got := r.skeys.snapshot(); len(got) != 0 {
				t.Fatalf("u1 final released u2 stop hold: %v", got)
			}

			r.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "u2"}
			waitVoiceStop(t, done)
			if got := r.skeys.snapshot(); len(got) != 0 {
				t.Fatalf("Return executed after u2 stop: %v", got)
			}
		})
	})
}

func TestSpokenStopPreservesTypedAndOtherProviders(t *testing.T) {
	t.Run("typed stop still cancels with context.Canceled on fast loop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newFastRig(true)
			_, done := r.run(t, false)
			r.text <- "stop"
			err := streamRead(t, done)
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrVoiceStop) {
				t.Fatalf("typed stop returned %v, want plain context.Canceled", err)
			}
		})
	})

	t.Run("non-fast OpenAI leaves stop confirmation to final transcript", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := newSpeechRig()
			_, done := r.run(t, false)
			r.start("u1")
			r.partial("Stop.")
			r.commit()
			r.expect(t, "final u1 []")
			select {
			case err := <-done:
				t.Fatalf("non-fast provider cancelled on live stop before final transcript: %v", err)
			default:
			}
			r.events <- stream.Event{Kind: stream.EventTranscript, ID: "u1", Text: "Stop.", Final: true}
			waitVoiceStop(t, done)
		})
	})

	t.Run("untagged Gemini stop behavior preserved", func(t *testing.T) {
		r := newStreamRig()
		_, done := r.run(t, false)
		r.events <- stream.Event{Kind: stream.EventSpeechStart}
		r.events <- stream.Event{Kind: stream.EventTranscript, Text: "Stop"}
		r.events <- stream.Event{Kind: stream.EventTranscript, Text: " the music"}
		r.events <- stream.Event{Kind: stream.EventSpeechEnd}
		r.events <- call("m1", "key", `{"combo":"space"}`)
		r.expect(t, "m1 true ok")

		r.events <- stream.Event{Kind: stream.EventSpeechStart}
		r.events <- stream.Event{Kind: stream.EventTranscript, Text: "Stop."}
		r.events <- stream.Event{Kind: stream.EventSpeechEnd}
		waitVoiceStop(t, done)
	})
}
