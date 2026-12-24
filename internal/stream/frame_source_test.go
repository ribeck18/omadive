package stream

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

type display string

func (d display) SameDisplay(o FrameSource) bool { return o == FrameSource(d) }

type frameNumber struct {
	display
	n int
}

func (f frameNumber) SameDisplay(o FrameSource) bool {
	g, ok := o.(frameNumber)
	return ok && f.display == g.display
}

// sourceLook is one look of a session, answered by the test.
type sourceLook struct {
	ctx    context.Context
	d      decision
	answer chan []Event
}

func newSourceSession(t *testing.T) (*openAISession, chan sourceLook) {
	s := newFastTestSession(t, SessionConfig{SystemPrompt: "rules"})
	looks := make(chan sourceLook, 8)
	s.inferFn = func(ctx context.Context, _ *desktopTurn, _ uint64, d decision) (responseOutput, error) {
		l := sourceLook{ctx, d, make(chan []Event, 1)}
		looks <- l
		select {
		case calls := <-l.answer:
			for _, c := range calls {
				d.sink.call(c)
			}
			return responseOutput{calls: calls, begun: calls}, nil
		case <-ctx.Done():
			return responseOutput{}, ctx.Err()
		}
	}
	return s, looks
}

func (s *openAISession) mustSend(t *testing.T, jpeg string, source FrameSource) {
	t.Helper()
	if err := s.SendFrameFrom(s.ctx, []byte(jpeg), source); err != nil {
		t.Fatal(err)
	}
}

func nextLook(t *testing.T, looks <-chan sourceLook) sourceLook {
	t.Helper()
	select {
	case l := <-looks:
		return l
	case <-time.After(2 * time.Second):
		t.Fatal("no look")
	}
	panic("unreachable")
}

func noLook(t *testing.T, looks <-chan sourceLook, wait time.Duration) {
	t.Helper()
	select {
	case l := <-looks:
		t.Fatalf("unexpected look at %q", l.d.jpeg)
	case <-time.After(wait):
	}
}

func toolCall(id, name, args string) Event {
	return Event{Kind: EventToolCall, ID: id, Name: name, Args: json.RawMessage(args)}
}

func TestFastLoopCallsCarryTheSourceOfTheirLook(t *testing.T) {
	shorten(t, &fastLookInterval, 20*time.Millisecond)
	s, looks := newSourceSession(t)
	s.mustSend(t, "same", frameNumber{"one", 1})
	if err := s.SendText(s.ctx, "move there"); err != nil {
		t.Fatal(err)
	}
	slow := nextLook(t, looks)

	// A repeated picture isn't worth another look, unless on another display.
	s.mustSend(t, "same", frameNumber{"one", 2})
	noLook(t, looks, 60*time.Millisecond)
	s.mustSend(t, "same", frameNumber{"two", 3})
	nextLook(t, looks)
	s.mustSend(t, "newer", frameNumber{"two", 4})
	nextLook(t, looks)

	slow.answer <- []Event{toolCall("a", "move", `{"x":1,"y":1}`), toolCall("b", "drag", `{}`)}
	for range 2 {
		if e := fastWaitEvent(t, s, EventToolCall); string(e.Frame) != "same" || e.Source != FrameSource(frameNumber{"one", 1}) {
			t.Fatalf("%s came with %q from %v", e.ID, e.Frame, e.Source)
		}
	}
}

func TestFastLoopIdenticalDisplayAfterActionIsNew(t *testing.T) {
	shorten(t, &fastRecoveryDelay, 50*time.Millisecond)
	for _, tc := range []struct {
		name  string
		after display
		fresh bool
	}{{"same display", "one", false}, {"another display", "two", true}} {
		t.Run(tc.name, func(t *testing.T) {
			s, looks := newSourceSession(t)
			s.mustSend(t, "same", display("one"))
			if err := s.SendText(s.ctx, "use the other screen"); err != nil {
				t.Fatal(err)
			}
			nextLook(t, looks).answer <- []Event{toolCall("m", "monitor", `{"target":"two"}`)}
			fastWaitEvent(t, s, EventTurnEnd)
			s.mustSend(t, "same", tc.after)
			if err := s.SendToolResult(s.ctx, "m", "monitor", "focused monitor two", true); err != nil {
				t.Fatal(err)
			}
			l := nextLook(t, looks)
			body, err := json.Marshal(l.d.request)
			if err != nil {
				t.Fatal(err)
			}
			// Only the look after waiting in vain for a change has more effort.
			if waited := strings.Contains(string(body), "configuration_update"); waited == tc.fresh {
				t.Errorf("waited for a screen change: %v", waited)
			}
			if unchanged := strings.Contains(string(body), "Screen unchanged"); unchanged == tc.fresh {
				t.Errorf("request says unchanged: %v", unchanged)
			}
			l.answer <- []Event{toolCall("c", "click", `{}`)}
			if e := fastWaitEvent(t, s, EventToolCall); e.Source != FrameSource(tc.after) {
				t.Fatalf("source %v, want %v", e.Source, tc.after)
			}
		})
	}
}

func TestFastLoopSpeechLookKeepsRequestSource(t *testing.T) {
	s, looks := newSourceSession(t)
	s.mustSend(t, "same", display("two"))
	fastSpeakStart(t, s, "v")
	fastWaitEvent(t, s, EventSpeechStart)
	// The plan was made just before the display changed.
	req := LiveRequest{Revision: 1, ID: "v", Text: "press the blue button", JPEG: []byte("same"), Source: display("one")}
	if err := s.RespondLive(s.ctx, req); err != nil {
		t.Fatal(err)
	}
	nextLook(t, looks).answer <- []Event{toolCall("c", "click", `{}`)}
	if e := fastWaitEvent(t, s, EventToolCall); e.Source != FrameSource(display("one")) || e.Live != 1 {
		t.Fatalf("source %v on revision %d", e.Source, e.Live)
	}
}

// The provider sees the same request wherever a frame came from.
func TestFrameSourceStaysLocal(t *testing.T) {
	body := func(source FrameSource) string {
		s, looks := newSourceSession(t)
		s.mustSend(t, "same", source)
		if err := s.SendText(s.ctx, "press it"); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(nextLook(t, looks).d.request)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	plain, sourced := body(nil), body(display("secret-output"))
	if plain != sourced || strings.Contains(sourced, "secret-output") {
		t.Fatalf("the source changes the request:\n%s\n%s", plain, sourced)
	}
}
