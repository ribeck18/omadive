package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/stream"
)

type typist struct {
	run    *streamRun
	pieces []string
	window hypr.Window
	onType func()
}

func newTypist() *typist {
	p := &typist{window: hypr.Window{Address: "a", PID: 1, Size: [2]int{10, 10}}}
	p.run = &streamRun{StreamSession: &StreamSession{
		FocusedWindow: func() (*hypr.Window, error) { w := p.window; return &w, nil },
		Hands: &Hands{TypeText: func(_ context.Context, s string) error {
			p.pieces = append(p.pieces, s)
			if p.onType != nil {
				p.onType()
			}
			return nil
		}},
	}}
	return p
}

func (p *typist) text() string { return strings.Join(p.pieces, "") }

func TestTypeStreamTypesBeforeTheEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, s := newTypist(), stream.NewTextStream()
		done := make(chan error, 1)
		go func() {
			typed, end, err := p.run.typeStream(t.Context(), s, nil, nil)
			if typed != "Once upon\na time\n\nend\n" || !end.Submit || !end.Last {
				t.Errorf("%q %+v", typed, end)
			}
			done <- err
		}()
		s.Append("Once upon\r")
		synctest.Wait()
		if p.text() != "Once upon" {
			t.Fatalf("typed %q while the text was still arriving", p.text())
		}
		p.window.Title = "Once upon - Docs" // not a different window
		s.Append("\na time\r\r\nend")
		s.Finish(stream.TextEnd{Submit: true, Last: true})
		if err := <-done; err != nil || p.text() != "Once upon\na time\n\nend\n" {
			t.Fatalf("%q %v", p.text(), err)
		}
	})
}

func TestTypeStreamHoldsRepeats(t *testing.T) {
	for _, tc := range []struct {
		name   string
		chunks []string
		submit bool
		want   string
		err    error
	}{
		{"repeat", []string{"hel", "lo"}, true, "", errAlreadyTyped},
		{"longer", []string{"hel", "lo", " there"}, false, "hello there", nil},
		{"different", []string{"he", "y"}, false, "hey", nil},
		{"not submitted", []string{"hello"}, false, "hello", nil},
		{"second candidate", []string{"help"}, false, "", errAlreadyTyped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, s := newTypist(), stream.NewTextStream()
				go func() {
					for _, c := range tc.chunks {
						s.Append(c)
						time.Sleep(time.Second)
					}
					s.Finish(stream.TextEnd{Submit: tc.submit})
				}()
				typed, _, err := p.run.typeStream(t.Context(), s, []string{"hello\n", "help"}, nil)
				if !errors.Is(err, tc.err) || typed != tc.want || p.text() != tc.want {
					t.Fatalf("%q %q %v", typed, p.text(), err)
				}
			})
		})
	}
}

func TestTypeStreamStops(t *testing.T) {
	long := strings.Repeat("0123456789", 20)
	t.Run("focus", func(t *testing.T) {
		p, s := newTypist(), stream.NewTextStream()
		p.onType = func() { p.window.Address = "b" }
		s.Append(long)
		typed, _, err := p.run.typeStream(t.Context(), s, nil, nil)
		if typed != long[:typePiece] || len(p.pieces) != 1 || err == nil || !strings.Contains(err.Error(), "64 characters") {
			t.Fatal(typed, err)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		p, s := newTypist(), stream.NewTextStream()
		ctx, cancel := context.WithCancel(t.Context())
		p.onType = cancel
		s.Append(long)
		if typed, _, err := p.run.typeStream(ctx, s, nil, nil); len(typed) != typePiece || !errors.Is(err, context.Canceled) {
			t.Fatal(typed, err)
		}
	})
	t.Run("cancelled while waiting", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p, s := newTypist(), stream.NewTextStream()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			s.Append("half")
			if typed, _, err := p.run.typeStream(ctx, s, nil, nil); typed != "half" || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(typed, err)
			}
		})
	})
	t.Run("broken response", func(t *testing.T) {
		p, s := newTypist(), stream.NewTextStream()
		lost := errors.New("connection lost")
		s.Append(long)
		s.Finish(stream.TextEnd{Err: lost})
		typed, _, err := p.run.typeStream(t.Context(), s, nil, nil)
		if typed != long || !errors.Is(err, lost) || !strings.Contains(err.Error(), `200 characters, ending in "`+long[:40]+`"`) {
			t.Fatal(typed, err)
		}
	})
	t.Run("nothing written", func(t *testing.T) {
		p, s := newTypist(), stream.NewTextStream()
		s.Finish(stream.TextEnd{Err: context.Canceled})
		if typed, _, err := p.run.typeStream(t.Context(), s, nil, nil); typed != "" || err == nil || !slices.Equal(p.pieces, nil) {
			t.Fatal(typed, err)
		}
	})
}

func TestStopCaptionHoldsInFlightTyping(t *testing.T) {
	for _, cancelSpeech := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			p, s := newTypist(), stream.NewTextStream()
			var hold stopHold
			done := make(chan error, 1)
			go func() {
				_, _, err := p.run.typeStream(ctx, s, nil, &hold)
				done <- err
			}()
			s.Append("one")
			synctest.Wait()
			hold.hold()
			s.Append(" two")
			s.Finish(stream.TextEnd{Submit: true})
			synctest.Wait()
			if p.text() != "one" {
				t.Fatalf("typed through stop caption: %q", p.text())
			}
			if cancelSpeech {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) || p.text() != "one" {
					t.Fatalf("text after stop %q, err=%v", p.text(), err)
				}
			} else {
				hold.release()
				if err := <-done; err != nil || p.text() != "one two\n" {
					t.Fatalf("text after resuming %q, err=%v", p.text(), err)
				}
			}
		})
	}
}
