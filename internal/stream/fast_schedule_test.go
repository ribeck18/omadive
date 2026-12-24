package stream

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

type thumbFrame struct {
	display
	thumb []byte
}

func (f thumbFrame) SameDisplay(o FrameSource) bool {
	g, ok := o.(thumbFrame)
	return ok && f.display == g.display
}
func (f thumbFrame) LookThumbnail() []byte { return f.thumb }

// box is a screen with w x h cells at x, y set to a brightness.
func box(x, y, w, h int, value byte) thumbFrame {
	thumb := make([]byte, thumbW*thumbH)
	for j := y; j < y+h; j++ {
		for i := x; i < x+w; i++ {
			thumb[j*thumbW+i] = value
		}
	}
	return thumbFrame{"a", thumb}
}

func yieldNow() []Event { return []Event{{Kind: EventToolCall, Name: "yield"}} }

// scheduled runs a test on a fake clock, with a look at a blank screen going on.
func scheduled(t *testing.T, test func(*testing.T, *openAISession, chan sourceLook, sourceLook)) {
	synctest.Test(t, func(t *testing.T) {
		s, looks := newSourceSession(t)
		s.mustSend(t, "blank", box(0, 0, 0, 0, 0))
		if err := s.SendText(s.ctx, "do it"); err != nil {
			t.Fatal(err)
		}
		test(t, s, looks, nextLook(t, looks))
	})
}

func wantLook(t *testing.T, looks chan sourceLook, jpeg string) sourceLook {
	t.Helper()
	synctest.Wait()
	select {
	case l := <-looks:
		if string(l.d.jpeg) != jpeg {
			t.Fatalf("looked at %q, want %q", l.d.jpeg, jpeg)
		}
		return l
	default:
		t.Fatalf("no look at %q", jpeg)
	}
	panic("unreachable")
}

func TestScheduleCaret(t *testing.T) {
	scheduled(t, func(t *testing.T, s *openAISession, looks chan sourceLook, first sourceLook) {
		time.Sleep(fastLookInterval)
		s.mustSend(t, "caret", box(20, 20, 1, 2, 20))
		second := wantLook(t, looks, "caret") // could be a target
		for i := range 6 {                    // while both are in flight, and after they yield
			if i == 3 {
				first.answer <- yieldNow()
				second.answer <- yieldNow()
				synctest.Wait()
			}
			s.mustSend(t, "blank", box(0, 0, 0, 0, 0))
			noLook(t, looks, fastLookInterval)
			s.mustSend(t, "caret", box(20, 20, 1, 2, 20))
			noLook(t, looks, fastLookInterval)
		}
		s.mustSend(t, "checkbox", box(60, 60, 1, 1, 200))
		wantLook(t, looks, "checkbox")
	})
}

func TestScheduleFirstTinySignal(t *testing.T) {
	for _, value := range []byte{16, 200} {
		scheduled(t, func(t *testing.T, s *openAISession, looks chan sourceLook, _ sourceLook) {
			time.Sleep(fastLookInterval)
			s.mustSend(t, "dot", box(60, 60, 2, 1, value))
			wantLook(t, looks, "dot")
		})
	}
}

// A small animation waits for the look in flight, but not forever.
func TestScheduleRepeatedMotionIsBounded(t *testing.T) {
	scheduled(t, func(t *testing.T, s *openAISession, looks chan sourceLook, _ sourceLook) {
		for i, value := range []byte{100, 0, 100, 0} {
			s.mustSend(t, fmt.Sprint(i), box(60, 60, 2, 2, value))
		}
		s.mustSend(t, "last", box(60, 60, 2, 2, 60))
		time.Sleep(4*fastLookInterval - time.Millisecond)
		noLook(t, looks, 0)
		time.Sleep(time.Millisecond)
		wantLook(t, looks, "last")
	})
}

func TestPostActionChanged(t *testing.T) {
	pic := func(jpeg string, f FrameSource) picture { return picture{[]byte(jpeg), f} }
	blank := pic("blank", box(0, 0, 0, 0, 0))
	other := box(0, 0, 0, 0, 0)
	other.display = "b"
	for name, c := range map[string]struct {
		after picture
		want  bool
	}{
		"same":          {blank, false},
		"noise":         {pic("noise", box(1, 1, 90, 60, 5)), false},
		"caret":         {pic("caret", box(20, 20, 1, 3, 24)), false},
		"typed":         {pic("typed", box(20, 20, 2, 1, 60)), true},
		"dim but large": {pic("large", box(20, 20, 4, 1, 12)), true},
		"other display": {pic("blank", other), true},
		"opaque":        {pic("opaque", nil), true},
	} {
		if got := postActionChanged(blank, c.after); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestScheduleSpinnerAndNewButton(t *testing.T) {
	scheduled(t, func(t *testing.T, s *openAISession, looks chan sourceLook, first sourceLook) {
		var spinner thumbFrame
		n := 0
		spin := func() string {
			n++
			spinner = box(30+n%4, 30, 2, 4, 200)
			return fmt.Sprint("spin", n)
		}
		for range 12 {
			time.Sleep(33 * time.Millisecond)
			s.mustSend(t, spin(), spinner)
		}
		synctest.Wait()
		for len(looks) > 0 { // before it was known to repeat
			<-looks
		}
		for range 9 {
			time.Sleep(33 * time.Millisecond)
			s.mustSend(t, spin(), spinner)
		}
		noLook(t, looks, 0)
		time.Sleep(fastLookInterval)
		for i := range 8 {
			spinner.thumb[50*thumbW+80+i] = 180
		}
		s.mustSend(t, "button", spinner)
		wantLook(t, looks, "button")
	})
}

func TestScheduleLoopingMotion(t *testing.T) {
	for _, c := range []struct {
		name   string
		effort string
		w, h   int
		racing int
	}{
		{"progress bar", fastEffortNone, 40, 1, 2},
		{"video", fastEffortNone, 60, 40, fastMaxConcurrency},
		{"video at low effort", fastEffortLow, 60, 40, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			scheduled(t, func(t *testing.T, s *openAISession, looks chan sourceLook, _ sourceLook) {
				s.mu.Lock()
				s.turn.effort = c.effort
				s.mu.Unlock()
				for i := range 43 { // shorter than the wait for repeated motion
					time.Sleep(33 * time.Millisecond)
					s.mustSend(t, fmt.Sprint("m", i), box(20, 20, c.w, c.h, byte(80+i*50%160)))
				}
				synctest.Wait()
				if got := len(looks) + 1; got != c.racing {
					t.Fatalf("%d looks, want %d", got, c.racing)
				}
				time.Sleep(fastLookInterval)
				for len(looks) > 0 {
					<-looks
				}
				if c.racing == 2 {
					thumb := box(20, 20, c.w, c.h, 130)
					thumb.thumb[70*thumbW+100] = 200
					s.mustSend(t, "fresh", thumb)
					time.Sleep(fastLookInterval) // at most
					wantLook(t, looks, "fresh")
				}
			})
		})
	}
}

func BenchmarkScheduleMotion(b *testing.B) {
	from, to := picture{source: box(0, 0, 0, 0, 0)}, picture{source: box(20, 20, 60, 40, 90)}
	var m frameMotion
	for b.Loop() {
		m.observe(to)
		m.repeats(from, to, loopArea)
	}
}

func TestScheduleGameKeepsOverlapping(t *testing.T) {
	scheduled(t, func(t *testing.T, s *openAISession, looks chan sourceLook, _ sourceLook) {
		// A small sprite crosses the same cells again and again.
		for i := 1; i < fastMaxConcurrency; i++ {
			time.Sleep(fastLookInterval)
			name := fmt.Sprint("game", i)
			s.mustSend(t, name, box(10+i*37%90, 40, 3, 3, 200))
			wantLook(t, looks, name)
		}
		time.Sleep(fastLookInterval)
		s.mustSend(t, "full", box(5, 40, 3, 3, 200))
		noLook(t, looks, fastLookInterval)
	})
}

func TestScheduleMediumNeverRaces(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r := &fastRound{candidates: map[*fastCandidate]struct{}{{ctx: ctx, effort: "medium"}: {}}}
	if r.hasRoom() {
		t.Fatal("a look would race the medium one")
	}
	cancel()
	if !r.hasRoom() {
		t.Fatal("a cancelled look blocks its replacement")
	}
}

func speakLive(t *testing.T, s *openAISession, text string) {
	t.Helper()
	s.heardLive("u", text)
	s.UpdateLive(s.ctx, LiveRequest{ID: "u", Revision: 1, Text: text})
}

func scheduledSpeech(t *testing.T, acted int, test func(*testing.T, *openAISession, chan sourceLook, sourceLook)) {
	synctest.Test(t, func(t *testing.T) {
		s, looks := newSourceSession(t)
		s.mustSend(t, "blank", box(0, 0, 0, 0, 0))
		fastSpeakStart(t, s, "u")
		s.mu.Lock()
		s.turn.actionRounds = acted
		s.mu.Unlock()
		s.heardLive("u", "click inbox")
		if err := s.RespondLive(s.ctx, LiveRequest{ID: "u", Revision: 1, Text: "click inbox"}); err != nil {
			t.Fatal(err)
		}
		test(t, s, looks, nextLook(t, looks))
	})
}

func wantWords(t *testing.T, looks chan sourceLook, words string) sourceLook {
	t.Helper()
	l := wantLook(t, looks, "blank")
	if l.d.words != words {
		t.Fatalf("asked %q, want %q", l.d.words, words)
	}
	return l
}

func TestScheduleGrowingSpeech(t *testing.T) {
	for acted, racing := range map[int]int{0: 3, 1: 2} {
		scheduledSpeech(t, acted, func(t *testing.T, s *openAISession, looks chan sourceLook, first sourceLook) {
			text := "click inbox"
			for i := 1; i < racing; i++ {
				time.Sleep(fastLookInterval)
				text += fmt.Sprint(" then", i)
				speakLive(t, s, text)
				wantWords(t, looks, text)
			}
			for i := range 4 { // goes on without a pause
				time.Sleep(fastLookInterval - 50*time.Millisecond)
				text += fmt.Sprint(" more", i)
				speakLive(t, s, text)
				noLook(t, looks, 0)
			}
			first.answer <- yieldNow() // the newest words take its place
			wantWords(t, looks, text)

			time.Sleep(fastLookInterval)
			text += " and archive"
			speakLive(t, s, text)
			noLook(t, looks, fastLookInterval-time.Millisecond)
			time.Sleep(time.Millisecond) // a pause means the words may be complete
			wantWords(t, looks, text)

			time.Sleep(fastLookInterval)
			speakLive(t, s, "click outbox")
			wantWords(t, looks, "click outbox") // a correction never waits
		})
	}
}

func TestScheduleMotionDoesNotHoldBackSpeech(t *testing.T) {
	scheduledSpeech(t, 1, func(t *testing.T, s *openAISession, looks chan sourceLook, _ sourceLook) {
		for i := range 2 {
			time.Sleep(4 * fastLookInterval)
			name := fmt.Sprint("dot", i)
			s.mustSend(t, name, box(60, 60, 1, 1, byte(100*(i+1))))
			wantLook(t, looks, name)
		}
		time.Sleep(fastLookInterval)
		speakLive(t, s, "click inbox and archive")
		if l := wantLook(t, looks, "dot1"); l.d.words != "click inbox and archive" {
			t.Fatalf("asked %q", l.d.words)
		}
	})
}
