package stream

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// fastRig answers every look from a script, one step at a time.
type fastRig struct {
	*testing.T
	s         *openAISession
	looks     chan decision
	replies   chan func(decision) responseOutput
	decisions chan DecisionTiming
}

func newFastRig(t *testing.T) *fastRig {
	shorten(t, &fastLookInterval, 10*time.Millisecond)
	shorten(t, &fastRecoveryDelay, 30*time.Millisecond)
	r := &fastRig{T: t, looks: make(chan decision, 16), replies: make(chan func(decision) responseOutput, 16), decisions: make(chan DecisionTiming, 32)}
	r.s = newFastTestSession(t, SessionConfig{SystemPrompt: "rules", OnDecision: func(m DecisionTiming) { r.decisions <- m }})
	r.s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		r.looks <- d
		select {
		case reply := <-r.replies:
			return reply(d), nil
		case <-ctx.Done():
			return responseOutput{}, ctx.Err()
		}
	}
	r.frame("notes")
	return r
}

func (r *fastRig) frame(name string) {
	r.Helper()
	if err := r.s.SendFrame(r.s.ctx, []byte(name)); err != nil {
		r.Fatal(err)
	}
}

// look answers the next look and returns its input.
func (r *fastRig) look(reply func(decision) responseOutput) decision {
	r.Helper()
	select {
	case d := <-r.looks:
		r.replies <- reply
		return d
	case <-time.After(2 * time.Second):
		r.Fatal("no further look")
		panic("unreachable")
	}
}

func (r *fastRig) noLook(why string) {
	r.Helper()
	select {
	case d := <-r.looks:
		r.Fatalf("%s, but looked again: %s", why, lastMessage(r.T, d.request.Input))
	case <-time.After(120 * time.Millisecond):
	}
}

func (r *fastRig) effort(want string) {
	r.Helper()
	select {
	case m := <-r.decisions:
		if m.Effort != want {
			r.Fatalf("effort %q, want %q", m.Effort, want)
		}
	case <-time.After(2 * time.Second):
		r.Fatal("no decision reported")
	}
}

func (r *fastRig) speak(id string) {
	r.Helper()
	fastSpeakStart(r.T, r.s, id)
	fastWaitEvent(r.T, r.s, EventSpeechStart)
}

func (r *fastRig) live(id string, revision uint64, text string) {
	r.Helper()
	r.s.heardLive(id, text)
	if err := r.s.RespondLive(r.s.ctx, LiveRequest{ID: id, Revision: revision, Text: text, JPEG: []byte("notes")}); err != nil {
		r.Fatal(err)
	}
}

func (r *fastRig) stopTalking(id string) {
	r.Helper()
	fastSpeakCommit(r.T, r.s, id)
	fastWaitEvent(r.T, r.s, EventSpeechEnd)
}

func (r *fastRig) handOff(id, progress, done string) {
	r.Helper()
	if err := r.s.FinalizeSpeech(r.s.ctx, id, progress, done); err != nil {
		r.Fatal(err)
	}
}

// ran waits for the next call and acknowledges it.
func (r *fastRig) ran(name, result string) {
	r.Helper()
	e := fastWaitEvent(r.T, r.s, EventToolCall)
	if e.Name != name {
		r.Fatalf("call %q, want %q", e.Name, name)
	}
	r.ack(e, result)
}

func (r *fastRig) ack(e Event, result string) {
	r.Helper()
	if err := r.s.SendToolResult(r.s.ctx, e.ID, e.Name, result, true); err != nil {
		r.Fatal(err)
	}
}

func (r *fastRig) finished() bool {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	return r.s.turn.finished
}

func waits(decision) responseOutput {
	return responseOutput{calls: []Event{{Kind: EventToolCall, Name: "yield"}}}
}

// does streams the given command lines, and leaves a response to continue
// from if link is set.
func does(link string, lines ...string) func(decision) responseOutput {
	return func(d decision) (out responseOutput) {
		for _, line := range lines {
			e, err := testFastParser(line)
			if err != nil {
				panic(err)
			}
			e.ID = newCommandCallID()
			if text, ok := strings.CutPrefix(line, plainTypePrefix); ok {
				if e.Typing = d.sink.typing(e.ID); e.Typing != nil {
					e.Typing.Append(text)
					e.Typing.Finish(TextEnd{})
				}
			} else {
				d.sink.call(e)
			}
			out.begun = append(out.begun, e)
			e.Typing = nil
			out.calls = append(out.calls, e)
		}
		if link != "" {
			out.link = responseLink{id: link, depth: 1, words: d.words, jpeg: d.jpeg, final: d.final}
		}
		return out
	}
}

func messageText(t *testing.T, item any) string {
	t.Helper()
	b, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	var m struct{ Content json.RawMessage }
	_ = json.Unmarshal(b, &m)
	var text string
	if json.Unmarshal(m.Content, &text) == nil {
		return text
	}
	var parts []struct{ Text string }
	_ = json.Unmarshal(m.Content, &parts)
	for _, p := range parts {
		text += p.Text
	}
	return text
}

func lastMessage(t *testing.T, items []any) string {
	t.Helper()
	if len(items) == 0 {
		t.Fatal("no input")
	}
	return messageText(t, items[len(items)-1])
}

func wantAll(t *testing.T, where, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("%s lacks %q:\n%s", where, p, text)
		}
	}
}

func wantNone(t *testing.T, where, text string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if strings.Contains(text, p) {
			t.Errorf("%s has %q:\n%s", where, p, text)
		}
	}
}

const nudged = "You answered wait"

// The model writes a long text and finishes while the user is still adding to
// the request. Typing outlasts two more speech items. The final look has to
// tell what is new, a bare wait must not strand it, and one more look must be
// enough to get the rest done.
func TestFastLoopDetailsAddedDuringLongTyping(t *testing.T) {
	const (
		asked  = "Open a new note. Then write a packing list for a trip"
		more   = "Open a new note. Then write a packing list for a trip to Norway in March."
		detail = "And please put the camera first and leave out the tent."
		whole  = more + " " + detail
	)
	text := strings.Repeat("warm socks, gloves and a hat. ", 120) + "THE END"
	for _, link := range []string{"", "ws-1"} {
		t.Run("link="+link, func(t *testing.T) {
			r := newFastRig(t)
			r.speak("u1")
			r.live("u1", 1, asked)
			r.look(does(link, "click New", "type "+text, "done"))
			click := fastWaitEvent(t, r.s, EventToolCall)
			typing := fastWaitEvent(t, r.s, EventToolCall)
			done := fastWaitEvent(t, r.s, EventToolCall)
			fastWaitEvent(t, r.s, EventTurnEnd)
			r.ack(click, "ok")

			// Partial captions, a pause and more speech, all during the typing.
			for _, words := range []string{asked + " to", asked + " to Norway in", more} {
				r.s.heardLive("u1", words)
				r.s.UpdateLive(r.s.ctx, LiveRequest{ID: "u1", Revision: 1, Text: words, JPEG: []byte("notes")})
			}
			r.stopTalking("u1")
			fastSpeakFinal(t, r.s, "u1", more)
			r.speak("u2")
			r.s.heardLive("u2", "And please put the")
			r.stopTalking("u2")
			fastSpeakFinal(t, r.s, "u2", detail)
			r.noLook("still typing")
			r.ack(typing, "ok")
			r.ack(done, "ok")
			r.noLook("not handed over yet")
			if r.finished() {
				t.Fatal("a done for fewer words ended the request")
			}
			r.effort("low")

			r.handOff("u2", "2 live actions succeeded, 0 failed.", "")
			d := r.look(waits)
			r.effort("low")
			if d.words != whole || !d.final {
				t.Fatalf("final look at %q", d.words)
			}
			full := d.request.Input
			latest := lastMessage(t, full)
			outstanding := []string{"The user has stopped speaking.", `"to Norway in March. ` + detail + `"`, `Whole request: "` + whole + `"`,
				"The done above did not cover this", "2 live actions succeeded"}
			wantAll(t, "standalone input", latest, outstanding...)
			wantNone(t, "first final look", latest, nudged)
			var opening, actions, results string
			for _, item := range full {
				switch text := messageText(t, item); {
				case strings.HasPrefix(text, "Spoken request"):
					opening = text
				case strings.HasPrefix(text, "click "):
					actions = text
				case strings.HasPrefix(text, "Action results"):
					results = text
				}
			}
			wantAll(t, "opening", opening, asked)
			wantNone(t, "opening", opening, "Norway", "camera")
			wantAll(t, "actions", actions, "\ntype "+text+"\ndone")
			wantAll(t, "results", results, "- done: ok, but only for the words heard by then")
			if d.parent.id != link {
				t.Fatalf("parent %q, want %q", d.parent.id, link)
			}
			if link != "" {
				wantAll(t, "linked results", messageText(t, d.parent.results[len(d.parent.results)-1]), "only for the words heard by then")
				wantAll(t, "linked input", lastMessage(t, d.delta), outstanding...)
			}

			// Nothing moves after the wait. Exactly one more look.
			d = r.look(does("", "key ctrl+Home", "type camera, ", "done"))
			r.effort("low")
			wantAll(t, "extra look", lastMessage(t, d.request.Input), append(outstanding, nudged)...)
			if link != "" {
				wantAll(t, "linked extra look", lastMessage(t, d.delta), append(outstanding, nudged)...)
			}
			r.ran("key", "ok")
			r.ran("type", "ok")
			r.ran("done", "ok")
			fastWaitEvent(t, r.s, EventTurnEnd)
			r.noLook("finished")
			if !r.finished() {
				t.Fatal("not finished after everything was done")
			}
		})
	}
}

func TestFastLoopWaitAfterEarlyDoneIsAskedAboutOnce(t *testing.T) {
	r := newFastRig(t)
	r.speak("u1")
	r.live("u1", 1, "Arm the round")
	r.look(does("", "click Arm", "done"))
	r.ran("click", "ok")
	r.ran("done", "ok")
	fastWaitEvent(t, r.s, EventTurnEnd)
	r.effort("low")

	// The live caption alone already counts as the end of speech.
	const whole = "Arm the round and click Ready once it shows up"
	r.s.heardLive("u1", whole)
	r.stopTalking("u1")
	r.handOff("u1", "", "")
	wantAll(t, "final look", lastMessage(t, r.look(waits).request.Input), "The user has stopped speaking.", `"and click Ready once it shows up"`)
	r.effort("low")
	wantAll(t, "extra look", lastMessage(t, r.look(waits).request.Input), nudged)
	r.effort("low")
	r.noLook("waiting for the button")

	// The same words as a final transcript are no reason to ask again, and
	// neither is the same picture.
	fastSpeakFinal(t, r.s, "u1", whole+".")
	r.frame("notes")
	r.noLook("nothing changed")
	if r.finished() {
		t.Fatal("waiting for the rest of the request ended it")
	}

	// From here only the screen changes, so use instant.
	r.frame("countdown")
	wantNone(t, "ordinary look", lastMessage(t, r.look(waits).request.Input), nudged)
	r.effort("none")
	r.noLook("still waiting for the button")
	r.frame("ready")
	r.look(does("", "click Ready", "done"))
	r.ran("click", "ok")
	r.ran("done", "ok")
	fastWaitEvent(t, r.s, EventTurnEnd)
	if !r.finished() {
		t.Fatal("not finished")
	}
}

// A slow look at an older picture can be the last one to answer.
func TestFastLoopReconcilesAfterTheLastWait(t *testing.T) {
	r := newFastRig(t)
	r.speak("u1")
	r.live("u1", 1, "Arm the round")
	r.look(does("", "click Arm", "done"))
	r.ran("click", "ok")
	r.ran("done", "ok")
	fastSpeakCommit(t, r.s, "u1")
	fastSpeakFinal(t, r.s, "u1", "Arm the round and mute the sound")
	r.handOff("u1", "", "")
	<-r.looks
	time.Sleep(2 * fastLookInterval)
	r.frame("armed")
	<-r.looks
	r.replies <- waits
	r.noLook("another look is still open")
	r.replies <- waits
	wantAll(t, "extra look", lastMessage(t, r.look(waits).request.Input), nudged, "mute the sound")
	r.noLook("asked once")
}

// continueAfterDone ends a spoken request early and then lets it ask for more.
func (p *lookScript) continueAfterDone() {
	p.t.Helper()
	fastSpeakStart(p.t, p.openAISession, "u1")
	p.heardLive("u1", "Arm the round")
	p.must(p.RespondLive(p.ctx, LiveRequest{ID: "u1", Revision: 1, Text: "Arm the round", JPEG: []byte("A")}))
	l := receive(p.t, p.looks)
	p.end(l, does("", "click Arm", "done")(l.decision), nil)
	for range 2 {
		e := fastWaitEvent(p.t, p.openAISession, EventToolCall)
		p.must(p.SendToolResult(p.ctx, e.ID, e.Name, "ok", true))
	}
	fastSpeakCommit(p.t, p.openAISession, "u1")
	fastSpeakFinal(p.t, p.openAISession, "u1", "Arm the round and mute the sound")
	p.must(p.FinalizeSpeech(p.ctx, "u1", "", ""))
}

// The screen can be back at a picture that an earlier look has covered. No new
// look is due then, so the extra one must not count on it.
func TestFastLoopReconcilesOnCoveredScreen(t *testing.T) {
	for _, c := range []struct {
		name        string
		outstanding bool
		lastIsA     bool
	}{
		{"older look ends first", true, false},
		{"older look ends last", true, true},
		{"ordinary wait", false, false},
		{"ordinary wait, older look ends last", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := scriptLooks(t)
			show := func(jpeg string) {
				t.Helper()
				p.must(p.SendFrame(p.ctx, []byte(jpeg)))
			}
			still := func(why string) {
				t.Helper()
				select {
				case l := <-p.looks:
					t.Fatalf("%s, but looked at %q", why, l.jpeg)
				case <-time.After(30 * time.Millisecond):
				}
			}
			show("A")
			if c.outstanding {
				p.continueAfterDone()
			} else {
				p.must(p.SendText(p.ctx, "mute the sound when it starts"))
			}
			first := receive(t, p.looks)
			time.Sleep(2 * fastLookInterval)
			show("B")
			last := receive(t, p.looks)
			if string(first.jpeg) != "A" || string(last.jpeg) != "B" {
				t.Fatalf("looked at %q and %q", first.jpeg, last.jpeg)
			}
			show("A")
			if c.lastIsA {
				first, last = last, first
			}
			p.yield(first)
			still("another look is still open")
			p.yield(last)
			if c.outstanding {
				extra := receive(t, p.looks)
				if string(extra.jpeg) != "A" || lookEffort(extra) != fastEffortLow {
					t.Fatalf("extra look at %q, effort %q", extra.jpeg, lookEffort(extra))
				}
				wantAll(t, "extra look", lastMessage(t, extra.request.Input), nudged, "mute the sound")
				p.yield(extra)
			}
			for _, jpeg := range []string{"A", "B", "A"} {
				show(jpeg)
				still("nothing new")
			}
			show("C")
			fresh := receive(t, p.looks)
			if string(fresh.jpeg) != "C" || lookEffort(fresh) != fastEffortNone {
				t.Fatalf("fresh look at %q, effort %q", fresh.jpeg, lookEffort(fresh))
			}
			wantNone(t, "fresh look", lastMessage(t, fresh.request.Input), nudged)
		})
	}
}

// The last wait leaves a changed screen to the look scheduled for it. If the
// screen changes back first, that look never starts.
func TestFastLoopReconcilesWhenScheduledLookIsDropped(t *testing.T) {
	for _, outstanding := range []bool{true, false} {
		t.Run(fmt.Sprint("outstanding=", outstanding), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := scriptLooks(t)
				fastLookInterval = 300 * time.Millisecond // restored by scriptLooks
				show := func(jpeg string) {
					t.Helper()
					p.must(p.SendFrame(p.ctx, []byte(jpeg)))
				}
				still := func(why string, wait time.Duration) {
					t.Helper()
					time.Sleep(wait)
					synctest.Wait()
					if len(p.looks) > 0 {
						t.Fatalf("%s, but looked at %q", why, (<-p.looks).jpeg)
					}
				}
				show("A")
				if outstanding {
					p.continueAfterDone()
				} else {
					p.must(p.SendText(p.ctx, "mute the sound when it starts"))
				}
				first := receive(t, p.looks)
				show("C")
				p.yield(first)
				still("the look at C is not due", fastLookInterval/2)
				show("A")
				if outstanding {
					extra := receive(t, p.looks)
					if string(extra.jpeg) != "A" || lookEffort(extra) != fastEffortLow {
						t.Fatalf("extra look at %q, effort %q", extra.jpeg, lookEffort(extra))
					}
					wantAll(t, "extra look", lastMessage(t, extra.request.Input), nudged, "mute the sound")
					show("A")
					still("the extra look is still open", 2*fastLookInterval)
					p.yield(extra)
				}
				for range 3 { // the same flicker again
					still("nothing new", 2*fastLookInterval)
					show("A")
				}
				show("C")
				fresh := receive(t, p.looks)
				if string(fresh.jpeg) != "C" || lookEffort(fresh) != fastEffortNone {
					t.Fatalf("fresh look at %q, effort %q", fresh.jpeg, lookEffort(fresh))
				}
				wantNone(t, "fresh look", lastMessage(t, fresh.request.Input), nudged)
			})
		})
	}
}

// Before the first look after an action, a still screen is no reason to ask
// again. The recovery timer decides when to look.
func TestFastLoopStillScreenAfterActionKeepsTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := scriptLooks(t)
		p.must(p.SendFrame(p.ctx, []byte("A")))
		p.must(p.SendText(p.ctx, "save it"))
		l := receive(t, p.looks)
		p.end(l, does("", "click Save")(l.decision), nil)
		e := fastWaitEvent(t, p.openAISession, EventToolCall)
		p.must(p.SendToolResult(p.ctx, e.ID, e.Name, "ok", true))
		synctest.Wait()
		p.mu.Lock()
		if r := p.turn.round; r == nil || r.looked || r.recoveryTimer == nil {
			t.Error("not waiting for the action to show")
		}
		p.turn.work.futile = true // the most that could call for an extra look
		p.mu.Unlock()
		for range 4 {
			time.Sleep(fastRecoveryDelay / 5)
			p.must(p.SendFrame(p.ctx, []byte("A")))
			synctest.Wait()
			if len(p.looks) > 0 {
				t.Fatal("looked before the timer")
			}
		}
		time.Sleep(fastRecoveryDelay / 5)
		wantNone(t, "timed look", lastMessage(t, receive(t, p.looks).request.Input), nudged)
	})
}

func TestFastLoopOrdinaryWaitIsNotQuestioned(t *testing.T) {
	r := newFastRig(t)
	r.speak("u1")
	r.live("u1", 1, "Click Arm")
	r.look(does("", "click Arm")) // no done
	r.ran("click", "ok")
	fastWaitEvent(t, r.s, EventTurnEnd)
	fastSpeakCommit(t, r.s, "u1")
	fastSpeakFinal(t, r.s, "u1", "Click Arm, then Ready when it appears.")
	r.handOff("u1", "", "")
	latest := lastMessage(t, r.look(waits).request.Input)
	wantAll(t, "final look", latest, `"then Ready when it appears."`)
	wantNone(t, "final look", latest, "The done above")
	r.noLook("a plain wait")
}

func TestFastLoopWaitAfterActionWithoutEffect(t *testing.T) {
	for _, c := range []struct{ name, line, result, why string }{
		{"scroll", "scroll down", "Scrolled, but nothing on screen moved.", "no effect"},
		{"click", "click Save", "ERROR: Save not found", "failed"},
	} {
		why, result := c.why, c.result
		t.Run(why, func(t *testing.T) {
			r := newFastRig(t)
			if err := r.s.SendText(r.s.ctx, "save it"); err != nil {
				t.Fatal(err)
			}
			r.look(does("", c.line))
			r.effort("low")
			r.ran(c.name, result)
			wantNone(t, "recovery", lastMessage(t, r.look(waits).request.Input), nudged)
			r.effort("low")
			wantAll(t, "extra look", lastMessage(t, r.look(waits).request.Input), nudged, "failed or had no effect")
			r.effort("low")
			r.noLook("asked once")
			if r.finished() {
				t.Fatal("gave up silently")
			}
		})
	}
}

func TestFastLoopCorrectionAfterEarlyDone(t *testing.T) {
	r := newFastRig(t)
	r.speak("u1")
	r.live("u1", 1, "Write hi Jane")
	r.look(does("ws-1", "type hi Jane", "done"))
	r.ran("type", "ok")
	r.ran("done", "ok")
	fastWaitEvent(t, r.s, EventTurnEnd)
	fastSpeakCommit(t, r.s, "u1")
	fastSpeakFinal(t, r.s, "u1", "Write hi Jake")
	r.handOff("u1", "", "")
	d := r.look(does("", "key BackSpace", "done"))
	if d.parent.id != "" {
		t.Fatal("continued from the old wording")
	}
	latest := lastMessage(t, d.request.Input)
	wantAll(t, "correction", latest, "The user has stopped speaking.", "wording changed", `replacing it: "Write hi Jake"`, "The done above")
	wantNone(t, "correction", latest, "Added after", "Jane")
}

// Words that arrive during a race reach the executor before the winning look.
// Its record of what was done then claims more than the model has seen.
func TestFastLoopIgnoresDoneForUnseenWords(t *testing.T) {
	r := newFastRig(t)
	r.speak("u1")
	r.live("u1", 1, "Open the inbox")
	r.look(does("", "click Inbox", "done"))
	r.ran("click", "ok")
	r.ran("done", "ok")
	fastWaitEvent(t, r.s, EventTurnEnd)
	const whole = "Open the inbox and star the first message"
	fastSpeakCommit(t, r.s, "u1")
	fastSpeakFinal(t, r.s, "u1", whole)
	r.handOff("u1", "", whole)
	wantAll(t, "final look", lastMessage(t, r.look(does("", "click Star", "done")).request.Input), "star the first message")
	r.ran("click", "ok")
	r.ran("done", "ok")
}

// While the user goes on, a standalone look also ends with the newest words.
func TestFastLoopLiveLookPutsNewWordsLast(t *testing.T) {
	r := newFastRig(t)
	r.speak("u1")
	r.live("u1", 1, "Open a new note.")
	r.look(does("", "click New", "done"))
	r.ran("click", "ok")
	r.ran("done", "ok")
	fastWaitEvent(t, r.s, EventTurnEnd)
	r.live("u1", 2, "Open a new note. Then write")
	latest := lastMessage(t, r.look(waits).request.Input)
	wantAll(t, "live look", latest, "The user is still speaking", `"Then write"`, "The done above", "Yield with wait")
	wantNone(t, "live look", latest, "stopped speaking", "outstanding")
	r.noLook("the user is still talking")
}

func TestFormatFastActionKeepsTypedText(t *testing.T) {
	streamed := NewTextStream()
	streamed.Append("one\n\ttwo \\ three")
	long := strings.Repeat("a", maxFastActionRunes) + "END"
	for _, tc := range []struct {
		name string
		e    Event
		want string
	}{
		{"streamed", Event{Name: "type", Typing: streamed}, `type one\n\ttwo \\ three`},
		{"complete", Event{Name: "type", Args: json.RawMessage(`{"text":"one\ntwo"}`)}, `type one\ntwo`},
		{"submitted", Event{Name: "type", Args: json.RawMessage(`{"text":"hi","submit":true}`)}, `type hi\n`},
		{"key", Event{Name: "key", Args: json.RawMessage(`{"combo":"Return"}`)}, "key Return"},
		{"key repeat", Event{Name: "key", Args: json.RawMessage(`{"combo":"Right","count":66}`)}, "key Right 66"},
		{"click", Event{Name: "click", Args: json.RawMessage(`{"x":10,"y":20}`)}, "click 10 20"},
		{"click label", Event{Name: "click", Args: json.RawMessage(`{"x":10.5,"y":20.25,"label":"Save"}`)}, "click 10.5 20.25 Save"},
		{"double click", Event{Name: "click", Args: json.RawMessage(`{"x":10,"y":20,"count":2}`)}, "double_click 10 20"},
		{"right click", Event{Name: "click", Args: json.RawMessage(`{"x":10,"y":20,"button":"right","label":"Menu"}`)}, "right_click 10 20 Menu"},
		{"middle click", Event{Name: "click", Args: json.RawMessage(`{"x":10,"y":20,"button":"middle"}`)}, "middle_click 10 20"},
		{"click icon", Event{Name: "click_icon", Args: json.RawMessage(`{"x":12,"y":34,"target":"back arrow"}`)}, "click_icon 12 34 back arrow"},
		{"move", Event{Name: "move", Args: json.RawMessage(`{"x":0,"y":1000}`)}, "move 0 1000"},
		{"drag", Event{Name: "drag", Args: json.RawMessage(`{"x1":1,"y1":2.5,"x2":300,"y2":400}`)}, "drag 1 2.5 300 400"},
		{"scroll down", Event{Name: "scroll", Args: json.RawMessage(`{"dx":0,"dy":10}`)}, "scroll down 10"},
		{"scroll up at point", Event{Name: "scroll", Args: json.RawMessage(`{"dx":0,"dy":-5,"x":500,"y":500}`)}, "scroll up 5 500 500"},
		{"scroll left", Event{Name: "scroll", Args: json.RawMessage(`{"dx":-3,"dy":0}`)}, "scroll left 3"},
		{"scroll right at point", Event{Name: "scroll", Args: json.RawMessage(`{"dx":7,"dy":0,"x":100,"y":200}`)}, "scroll right 7 100 200"},
		{"hold key", Event{Name: "hold_key", Args: json.RawMessage(`{"combo":"w","ms":500}`)}, "hold key w 500"},
		{"hold button", Event{Name: "hold_button", Args: json.RawMessage(`{"button":"left","ms":250}`)}, "hold button left 250"},
		{"clipboard escapes", Event{Name: "clipboard", Args: json.RawMessage(`{"text":"a\nb\tc \\ d"}`)}, `copy a\nb\tc \\ d`},
		{"launch local", Event{Name: "launch", Args: json.RawMessage(`{"app":"Spotify","last":true}`)}, "launch Spotify"},
		{"open url local", Event{Name: "open_url", Args: json.RawMessage(`{"url":"github.com/org/Repo","last":true}`)}, "open github.com/org/Repo"},
		{"browser elements", Event{Name: "browser", Args: json.RawMessage(`{"op":"elements"}`)}, "elements"},
		{"browser click", Event{Name: "browser", Args: json.RawMessage(`{"op":"click","element":5}`)}, "bclick 5"},
		{"browser type", Event{Name: "browser", Args: json.RawMessage(`{"op":"type","element":5,"text":"hi\nthere"}`)}, `btype 5 hi\nthere`},
		{"browser submit", Event{Name: "browser", Args: json.RawMessage(`{"op":"type","element":5,"text":"query","submit":true}`)}, "bsubmit 5 query"},
		{"browser new window", Event{Name: "browser", Args: json.RawMessage(`{"op":"new_window"}`)}, "new_window"},
		{"browser new window url", Event{Name: "browser", Args: json.RawMessage(`{"op":"new_window","url":"https://example.com"}`)}, "new_window https://example.com"},
		{"browser nav", Event{Name: "browser", Args: json.RawMessage(`{"op":"navigate","url":"https://example.com"}`)}, "nav https://example.com"},
		{"browser eval", Event{Name: "browser", Args: json.RawMessage(`{"op":"eval","js":"document.title"}`)}, "eval document.title"},
		{"omarchy", Event{Name: "omarchy", Args: json.RawMessage(`{"command":"theme list"}`)}, "omarchy theme list"},
		{"shell", Event{Name: "shell", Args: json.RawMessage(`{"command":"ls -la"}`)}, "shell ls -la"},
		{"monitors", Event{Name: "monitors", Args: json.RawMessage(`{}`)}, "monitors"},
		{"monitor", Event{Name: "monitor", Args: json.RawMessage(`{"target":"DP-1"}`)}, "monitor DP-1"},
		{"draw clear", Event{Name: "draw", Args: json.RawMessage(`{"shape":"clear"}`)}, "draw clear"},
		{"draw line", Event{Name: "draw", Args: json.RawMessage(`{"shape":"line","x1":1,"y1":2,"x2":3,"y2":4}`)}, "draw line 1 2 3 4"},
		{"draw arrow", Event{Name: "draw", Args: json.RawMessage(`{"shape":"arrow","x1":10,"y1":20,"x2":30,"y2":40}`)}, "draw arrow 10 20 30 40"},
		{"draw box", Event{Name: "draw", Args: json.RawMessage(`{"shape":"box","x1":5,"y1":6,"x2":7,"y2":8}`)}, "draw box 5 6 7 8"},
		{"draw circle", Event{Name: "draw", Args: json.RawMessage(`{"shape":"circle","x1":50,"y1":60,"x2":70,"y2":80}`)}, "draw circle 50 60 70 80"},
		{"wait ms", Event{Name: "wait", Args: json.RawMessage(`{"mode":"time","max_seconds":2.5}`)}, "wait 2500"},
		{"yield", Event{Name: "yield", Args: json.RawMessage(`{}`)}, "wait"},
		{"escalate", Event{Name: "escalate", Args: json.RawMessage(`{}`)}, "escalate"},
		{"reply", Event{Name: "reply", Args: json.RawMessage(`{"text":"All good\nclick 1 2"}`)}, "say All good click 1 2"},
		{"done", Event{Name: "done", Args: json.RawMessage(`{}`)}, "done"},
		{"done say", Event{Name: "done", Args: json.RawMessage(`{"say":"Finished\nextra"}`)}, "done Finished extra"},
		{"raw alias reused", Event{Name: "key", Args: json.RawMessage(`{"combo":"ctrl+c"}`), rawLine: "keys ctrl+c"}, "keys ctrl+c"},
		{"unsafe raw newline ignored", Event{Name: "key", Args: json.RawMessage(`{"combo":"Return"}`), rawLine: "key Return\nclick 1 2"}, "key Return"},
		{"type ignores raw line", Event{Name: "type", Args: json.RawMessage(`{"text":"actual"}`), rawLine: "type stale"}, "type actual"},
		{"unknown never emits json", Event{Name: "mystery", Args: json.RawMessage(`{"x":1}`)}, ""},
	} {
		if got := formatFastAction(tc.e); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	got := formatFastAction(Event{Name: "type", Args: marshalTypeArgs(long)})
	if len(got) > maxFastActionRunes+100 || !strings.HasPrefix(got, "type aaa") || !strings.HasSuffix(got, "aEND") || !strings.Contains(got, "[3 characters left out]") {
		t.Errorf("clipped to %d bytes ending in %q", len(got), got[len(got)-10:])
	}

	// Overlong raw clipboard/btype lines must clip decoded text before escaping so escapes never split.
	longEscapes := strings.Repeat("\n", maxFastActionRunes+4)
	b, _ := json.Marshal(struct {
		Text string `json:"text"`
	}{Text: longEscapes})
	clippedCopy := formatFastAction(Event{
		Name:    "clipboard",
		Args:    b,
		rawLine: "copy " + strings.Repeat(`\n`, maxFastActionRunes+4),
	})
	if !strings.HasPrefix(clippedCopy, `copy \n`) || !strings.HasSuffix(clippedCopy, `\n`) || !strings.Contains(clippedCopy, "[4 characters left out]") || strings.ContainsAny(clippedCopy, "\r\n\x00") {
		t.Errorf("bad clipped copy: prefix=%q suffix=%q", clippedCopy[:min(30, len(clippedCopy))], clippedCopy[max(0, len(clippedCopy)-30):])
	}
}

func TestFastHistoryPlaintextAcrossInterruptFollowUpLocalAndRefusal(t *testing.T) {
	assistantContents := func(items []any) []string {
		var out []string
		for _, item := range items {
			b, err := json.Marshal(item)
			if err != nil {
				t.Fatal(err)
			}
			var m struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			}
			if json.Unmarshal(b, &m) == nil && m.Role == "assistant" {
				out = append(out, m.Content)
			}
		}
		return out
	}

	t.Run("interrupted streamed typing and follow-up request replay plaintext lines", func(t *testing.T) {
		r := newFastRig(t)
		r.s.parseCommand = func(line string) (Event, error) {
			line = strings.TrimSpace(line)
			switch {
			case line == "":
				return Event{}, nil
			case strings.HasPrefix(line, "click "):
				return Event{Kind: EventToolCall, Name: "click", Args: json.RawMessage(`{"x":10,"y":20,"label":"Note"}`)}, nil
			case strings.HasPrefix(line, "drag "):
				return Event{Kind: EventToolCall, Name: "drag", Args: json.RawMessage(`{"x1":1,"y1":2,"x2":3,"y2":4}`)}, nil
			case strings.HasPrefix(line, "keys "):
				return Event{Kind: EventToolCall, Name: "key", Args: json.RawMessage(`{"combo":"ctrl+a"}`)}, nil
			case strings.HasPrefix(line, "type "):
				return Event{Kind: EventToolCall, Name: "type", Args: marshalTypeArgs(strings.TrimPrefix(line, "type "))}, nil
			default:
				return testFastParser(line)
			}
		}

		if err := r.s.SendText(r.s.ctx, "draft note"); err != nil {
			t.Fatal(err)
		}
		hold := make(chan struct{})
		streamed := make(chan struct{})
		r.look(func(d decision) responseOutput {
			cr := newCommandReader(r.s.parseCommand, d.sink)
			if err := cr.feed("  click 10 20 Note  \ndrag 1 2 3 4\nkeys ctrl+a\ntype partial"); err != nil {
				t.Errorf("feed: %v", err)
			}
			close(streamed)
			<-hold
			cr.abort(context.Canceled)
			return responseOutput{begun: cr.begun()}
		})
		<-streamed
		clickEv := fastWaitEvent(t, r.s, EventToolCall)
		dragEv := fastWaitEvent(t, r.s, EventToolCall)
		keyEv := fastWaitEvent(t, r.s, EventToolCall)
		_ = fastWaitEvent(t, r.s, EventToolCall) // partial streamed type left pending on interrupt
		r.ack(clickEv, "ok")
		r.ack(dragEv, "ok")
		r.ack(keyEv, "ok")

		// Start a follow-up request while the first turn is mid-stream, archiving the interrupted batch.
		if err := r.s.SendText(r.s.ctx, "actually open settings"); err != nil {
			t.Fatal(err)
		}
		close(hold)
		d2 := r.look(does("", "done"))
		r.ran("done", "ok")
		fastWaitEvent(t, r.s, EventTurnEnd)

		got := assistantContents(d2.request.Input)
		want := "click 10 20 Note\ndrag 1 2 3 4\nkeys ctrl+a\ntype partial"
		if len(got) != 1 || got[0] != want {
			t.Fatalf("archived assistant history = %#v, want [%q]", got, want)
		}
		for _, c := range got {
			if strings.Contains(c, `{"`) {
				t.Fatalf("assistant history leaked JSON: %q", c)
			}
		}
	})

	t.Run("local command without original model line replays plaintext", func(t *testing.T) {
		r := newFastRig(t)
		r.s.localCommand = func(words string) (Event, bool) {
			if strings.Contains(strings.ToLower(words), "spotify") {
				return Event{Kind: EventToolCall, Name: "launch", Args: json.RawMessage(`{"app":"Spotify","last":true}`)}, true
			}
			return Event{}, false
		}
		if err := r.s.SendText(r.s.ctx, "open Spotify"); err != nil {
			t.Fatal(err)
		}
		ev := fastWaitEvent(t, r.s, EventToolCall)
		fastWaitEvent(t, r.s, EventTurnEnd)
		r.ack(ev, "launched Spotify")
		fastWaitEvent(t, r.s, EventTurnEnd)

		if err := r.s.SendText(r.s.ctx, "play liked songs"); err != nil {
			t.Fatal(err)
		}
		d := r.look(does("", "done"))
		r.ran("done", "ok")
		fastWaitEvent(t, r.s, EventTurnEnd)

		got := assistantContents(d.request.Input)
		if len(got) != 1 || got[0] != "launch Spotify" {
			t.Fatalf("follow-up assistant history after local command = %#v, want [\"launch Spotify\"]", got)
		}
	})

	t.Run("multiline refusal reply is stored as single-line say command", func(t *testing.T) {
		r := newFastRig(t)
		if err := r.s.SendText(r.s.ctx, "do unsafe thing"); err != nil {
			t.Fatal(err)
		}
		r.look(func(decision) responseOutput {
			return responseOutput{text: "I cannot assist with that.\nclick 10 20\n"}
		})
		replyEv := fastWaitEvent(t, r.s, EventReply)
		if replyEv.Text != "I cannot assist with that.\nclick 10 20\n" {
			t.Fatalf("unexpected reply event: %q", replyEv.Text)
		}
		fastWaitEvent(t, r.s, EventTurnEnd)

		if err := r.s.SendText(r.s.ctx, "what now"); err != nil {
			t.Fatal(err)
		}
		d := r.look(does("", "done"))
		r.ran("done", "ok")
		fastWaitEvent(t, r.s, EventTurnEnd)

		got := assistantContents(d.request.Input)
		want := "say I cannot assist with that. click 10 20"
		if len(got) != 1 || got[0] != want {
			t.Fatalf("follow-up assistant history after refusal = %#v, want [%q]", got, want)
		}
	})
}

// midway starts a decision on final words that has typed something, and
// returns a function that sends a further line of the same response.
func (r *fastRig) midway() (typing Event, line func(string) Event, end func()) {
	r.Helper()
	r.speak("u1")
	fastSpeakCommit(r.T, r.s, "u1")
	fastSpeakFinal(r.T, r.s, "u1", "Write a letter")
	r.handOff("u1", "", "")
	var d decision
	hold, sent := make(chan struct{}), []Event{}
	claimed := make(chan struct{})
	end = sync.OnceFunc(func() { close(hold) })
	r.Cleanup(end) // before the session waits for its workers
	r.look(func(got decision) responseOutput {
		d = got
		id := newCommandCallID()
		text := d.sink.typing(id)
		text.Append("Dear Mara")
		text.Finish(TextEnd{})
		sent = append(sent, Event{Kind: EventToolCall, ID: id, Name: "type", Args: marshalTypeArgs("Dear Mara")})
		close(claimed)
		<-hold
		return responseOutput{calls: sent, begun: sent}
	})
	<-claimed
	typing = fastWaitEvent(r.T, r.s, EventToolCall)
	line = func(command string) Event {
		e, err := testFastParser(command)
		if err != nil {
			r.Fatal(err)
		}
		e.ID = newCommandCallID()
		sent = append(sent, e)
		d.sink.call(e)
		return fastWaitEvent(r.T, r.s, EventToolCall)
	}
	return typing, line, end
}

func (r *fastRig) closes(e Event, result string) bool {
	r.Helper()
	closed, err := r.s.CloseRequest(r.s.ctx, e.ID, e.Name, result)
	if err != nil {
		r.Fatal(err)
	}
	return closed
}

func TestFastLoopEachLineKnowsWhetherTheUserWentOn(t *testing.T) {
	r := newFastRig(t)
	typing, line, end := r.midway()
	before := line("key Tab")
	r.speak("u2")
	started := line("key End")
	fastSpeakCommit(t, r.s, "u2")
	fastSpeakFinal(t, r.s, "u2", "and sign it")
	done := line("done")
	if typing.Stale || before.Stale || !started.Stale || !done.Stale {
		t.Fatalf("stale: type %t, key %t, after speech started %t, done %t", typing.Stale, before.Stale, started.Stale, done.Stale)
	}
	for _, e := range []Event{typing, before, started, done} {
		select {
		case <-e.Invalidated:
			t.Fatalf("added words cancelled %s", e.Name)
		default:
		}
		r.ack(e, "ok")
	}
	end()
	fastWaitEvent(t, r.s, EventTurnEnd)
	d := r.look(does("", "type Love", "done"))
	wantAll(t, "next look", lastMessage(t, d.request.Input), `"and sign it"`, "The done above did not cover this.")
	r.ran("type", "ok")
	if e := fastWaitEvent(t, r.s, EventToolCall); e.Stale || !r.closes(e, "ok") {
		t.Fatal("a done for all the words did not close the request")
	}
	fastWaitEvent(t, r.s, EventTurnEnd)
	if !r.finished() {
		t.Fatal("not finished")
	}
}

// The done leaves in time, but its result crosses with the start of speech.
func TestFastLoopCloseRequestCrossesWithSpeech(t *testing.T) {
	for _, order := range []string{"response ends first", "result comes first"} {
		for _, added := range []string{"and sign it", ""} { // noise has no words
			t.Run(order+", added "+added, func(t *testing.T) {
				r := newFastRig(t)
				typing, line, end := r.midway()
				r.ack(typing, "ok")
				done := line("done")
				if done.Stale {
					t.Fatal("stale before the user went on")
				}
				ends := func() {
					end()
					fastWaitEvent(t, r.s, EventTurnEnd)
				}
				if order == "response ends first" {
					ends()
				}
				r.speak("u2")
				if r.closes(done, "ok") {
					t.Fatal("closed the request after the user went on")
				}
				if order != "response ends first" {
					ends()
				}
				if r.finished() {
					t.Fatal("finished after the user went on")
				}
				fastSpeakCommit(t, r.s, "u2")
				fastSpeakFinal(t, r.s, "u2", added)
				r.handOff("u2", "", "")
				if added == "" {
					// The executor was told no, so it needs to hear about it.
					if e := fastWaitEvent(t, r.s, EventTurnEnd); e.Decision.Transport != "skipped" || !r.finished() {
						t.Fatalf("not released after noise: %+v", e)
					}
					r.noLook("nothing was added")
					return
				}
				wantAll(t, "next look", lastMessage(t, r.look(waits).request.Input), `"and sign it"`)
			})
		}
	}
}

func TestFastLoopCloseRequestWithoutMoreSpeech(t *testing.T) {
	r := newFastRig(t)
	typing, line, end := r.midway()
	r.ack(typing, "ok")
	if done := line("done"); done.Stale || !r.closes(done, "ok") {
		t.Fatal("refused a current done") // the response is still open
	}
	end()
	fastWaitEvent(t, r.s, EventTurnEnd)
	r.noLook("finished")
	if !r.finished() {
		t.Fatal("not finished")
	}
}

// The step limit ends a request whatever the user has added. A stale call
// can't do that by itself, so the executor has to be told.
func TestFastLoopStepLimitOnStaleCall(t *testing.T) {
	const stopped = "ERROR: stopped after 12 actions"
	r := newFastRig(t)
	typing, line, end := r.midway()
	r.ack(typing, "ok")
	r.speak("u2")
	fastSpeakCommit(t, r.s, "u2")
	fastSpeakFinal(t, r.s, "u2", "and sign it")
	key := line("key Tab")
	if !key.Stale || !r.closes(key, stopped) {
		t.Fatal("the step limit did not hold")
	}
	end()
	fastWaitEvent(t, r.s, EventTurnEnd)
	if e := fastWaitEvent(t, r.s, EventTurnEnd); e.Decision.Transport != "skipped" {
		t.Fatalf("not released: %+v", e)
	}
	r.noLook("stopped")
}
