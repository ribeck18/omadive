package stream

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func keyLines(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "key k%d\n", i)
	}
	return b.String()
}

// comboIn is how a key of keyLines appears in an encoded request.
func comboIn(i int) string { return fmt.Sprintf(`\"k%d\"`, i) }

// However the text arrives, a response runs its first maxCommandBatch commands
// once each, and nothing after them can run or fail.
func TestCommandReaderAtTheLimit(t *testing.T) {
	below, all := keyLines(maxCommandBatch-1), keyLines(maxCommandBatch)
	for _, c := range []struct {
		name, text string
		last       string
		cut        bool
	}{
		{"exactly full", all, "key", false},
		{"full without newline", strings.TrimSuffix(all, "\n"), "key", false},
		{"blank lines after", all + "\n \r\n", "key", false},
		{"terminal in the last place", below + "done\n", "done", false},
		{"text after a terminal", below + "done\nkey Tab\n", "done", true},
		{"text after a monitor", below + "monitor right\ntype more\ndone\n", "monitor", true},
		{"key after", all + "key Tab\n", "key", true},
		{"type after", all + "type more\n", "key", true},
		{"done after", all + "done\n", "key", true},
		{"malformed after", all + "no such command\n", "key", true},
		{"NUL and long line after", all + "\x00" + strings.Repeat("x", maxCommandLineBytes+1), "key", true},
		{"many lines after", all + strings.Repeat("key Tab\n", maxCommandLines), "key", true},
		{"type in the last place", below + "type héllo", "type", false},
		{"key after a type", below + "type héllo\r\nkey Tab\n", "type", true},
		{"type after a type", below + "type héllo\ntype more", "type", true},
	} {
		// How much has been streamed when the response completes, and in what
		// pieces. A step of 0 streams nothing.
		for _, step := range []int{0, 1, 7, len(c.text)} {
			for _, streamed := range []int{len(below) + 7, len(all), len(c.text)} {
				streamed = min(streamed, len(c.text))
				t.Run(fmt.Sprintf("%s/%d of %d", c.name, step, streamed), func(t *testing.T) {
					sink := &fakeCommandSink{}
					r := newCommandReader(fakeParseCommand, sink)
					for i := 0; step > 0 && i < streamed; i += step {
						if err := r.feed(c.text[i:min(i+step, streamed)]); err != nil {
							t.Fatal(err)
						}
					}
					got, err := r.complete(c.text)
					if err != nil {
						t.Fatal(err)
					}
					if len(got) != maxCommandBatch || got[len(got)-1].Name != c.last || r.wasCut() != c.cut {
						t.Fatalf("%d calls, last %q, cut %v", len(got), got[len(got)-1].Name, r.wasCut())
					}
					begun := sink.snapshotEvents()
					if len(begun) > len(got) {
						t.Fatalf("started %d calls", len(begun))
					}
					for i, e := range begun {
						if e.id != got[i].ID {
							t.Fatalf("call %d started out of order", i)
						}
					}
					for _, ts := range sink.streams {
						if chunks, end := drainTextStream(t, ts); strings.Join(chunks, "") != "héllo" || end.Err != nil {
							t.Fatalf("typed %q, %+v", chunks, end)
						}
					}
				})
			}
		}
	}
}

func TestCommandReaderStillFailsWithinTheLimit(t *testing.T) {
	text := keyLines(maxCommandBatch-1) + "no such command\nkey Tab\n"
	sink := &fakeCommandSink{}
	if err := newCommandReader(fakeParseCommand, sink).feed(text); !errors.Is(err, errInvalidOutput) {
		t.Fatalf("streamed: %v", err)
	}
	if n := len(sink.snapshotCalls()); n != maxCommandBatch-1 {
		t.Fatalf("ran %d", n)
	}
	if _, err := newCommandReader(fakeParseCommand, nil).complete(text); !errors.Is(err, errInvalidOutput) {
		t.Fatalf("complete: %v", err)
	}
	// Nor may the end change what was streamed, even if it was dropped.
	r := newCommandReader(fakeParseCommand, nil)
	if err := r.feed(keyLines(maxCommandBatch) + "key a\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.complete(keyLines(maxCommandBatch) + "key b\n"); !errors.Is(err, errInvalidOutput) {
		t.Fatalf("changed text: %v", err)
	}
}

// limitReply reads text like a transport would, ending in a linkable response.
func limitReply(t *testing.T, text string, streamed bool) func(decision) responseOutput {
	return func(d decision) responseOutput {
		r := newCallReader(d.sink)
		if streamed {
			var e responseEvent
			if err := json.Unmarshal([]byte(outputTextDelta(text)), &e); err != nil {
				t.Error(err)
			}
			if err := r.event(e); err != nil {
				t.Error(err)
			}
		}
		out, err := r.complete(responseData{ID: "full", Status: "completed", Output: []json.RawMessage{json.RawMessage(textMessageItem(text))}})
		if err != nil {
			t.Error(err)
		}
		r.report(&out)
		out.link = responseLink{id: "full", depth: 1, words: d.words, memory: d.memory, jpeg: d.jpeg, final: d.final}
		return out
	}
}

// The request goes on from the commands that ran and the current screen, at
// instant, and the model never sees the ones that were dropped.
func TestFastLoopContinuesAfterTheLimit(t *testing.T) {
	for _, streamed := range []bool{true, false} {
		for _, c := range []struct {
			name, tail string
			linked     bool
		}{
			{"cut", "type dropped\ndone\n", false},
			{"exactly full", "", true},
		} {
			t.Run(fmt.Sprintf("%s streamed=%v", c.name, streamed), func(t *testing.T) {
				r := newFastRig(t)
				if err := r.s.SendText(r.s.ctx, "draw it"); err != nil {
					t.Fatal(err)
				}
				r.look(limitReply(t, keyLines(maxCommandBatch)+c.tail, streamed))
				r.effort("none")
				var ran []Event
				for i := range maxCommandBatch {
					e := fastWaitEvent(t, r.s, EventToolCall)
					if want := fmt.Sprintf(`{"combo":"k%d"}`, i); string(e.Args) != want {
						t.Fatalf("call %d is %s %s", i, e.Name, e.Args)
					}
					ran = append(ran, e)
				}
				if e := fastWaitEvent(t, r.s, EventTurnEnd); e.Final || e.Decision.Dropped != "" {
					t.Fatalf("%+v", e)
				}
				r.frame("drawn")
				for _, e := range ran {
					r.ack(e, "ok")
				}

				d := r.look(does("", "done"))
				r.effort("none")
				if string(d.jpeg) != "drawn" {
					t.Fatalf("looked at %q", d.jpeg)
				}
				if linked := d.parent.id != ""; linked != c.linked {
					t.Fatalf("linked = %v", linked)
				}
				b, _ := json.Marshal([]any{d.request.Input, d.delta, d.parent.results})
				wantAll(t, "next look", string(b), comboIn(0), comboIn(maxCommandBatch-1))
				wantNone(t, "next look", string(b), "dropped", "ERROR")
				if e := fastWaitEvent(t, r.s, EventToolCall); e.Name != "done" {
					t.Fatalf("replayed %s %s", e.Name, e.Args)
				}
			})
		}
	}
}

// Switching monitors ends the response but not the request. What the model
// wrote after it was dropped, so the server's copy can't be continued.
func TestFastLoopDropsTextAfterMonitor(t *testing.T) {
	for _, before := range []int{0, maxCommandBatch - 1} {
		for _, tail := range []string{"", "type dropped\ndone\n"} {
			t.Run(fmt.Sprintf("after %d, tail %q", before, tail), func(t *testing.T) {
				r := newFastRig(t)
				r.s.parseCommand = fakeParseCommand
				if err := r.s.SendText(r.s.ctx, "draw it on the right"); err != nil {
					t.Fatal(err)
				}
				r.look(limitReply(t, keyLines(before)+"monitor right\n"+tail, true))
				r.effort("none")
				var ran []Event
				for range before + 1 {
					ran = append(ran, fastWaitEvent(t, r.s, EventToolCall))
				}
				if e := ran[before]; e.Name != "monitor" {
					t.Fatalf("last call is %s", e.Name)
				}
				r.frame("right")
				for _, e := range ran {
					r.ack(e, "ok")
				}
				d := r.look(waits)
				r.effort("none")
				if linked := d.parent.id != ""; linked != (tail == "") {
					t.Fatalf("linked = %v", linked)
				}
				b, _ := json.Marshal([]any{d.request.Input, d.delta, d.parent.results})
				wantNone(t, "next look", string(b), "dropped")
			})
		}
	}
}

// A real failure among the accepted commands still counts as one.
func TestFastLoopFailureAtTheLimit(t *testing.T) {
	r := newFastRig(t)
	if err := r.s.SendText(r.s.ctx, "draw it"); err != nil {
		t.Fatal(err)
	}
	r.look(limitReply(t, keyLines(maxCommandBatch+1), true))
	r.effort("none")
	for i := range maxCommandBatch {
		result := "ok"
		if i == maxCommandBatch-1 {
			result = stepRejected
		}
		r.ran("key", result)
	}
	r.look(waits)
	r.effort("low")
}

func TestFastLoopPauseAtTheLimit(t *testing.T) {
	r := newFastRig(t)
	if err := r.s.SendText(r.s.ctx, "draw it"); err != nil {
		t.Fatal(err)
	}
	r.look(limitReply(t, keyLines(maxCommandBatch+1), true))
	r.effort("none")
	var ran []Event
	for range maxCommandBatch {
		ran = append(ran, fastWaitEvent(t, r.s, EventToolCall))
	}
	r.s.mu.Lock()
	r.s.setPausedLocked(true)
	r.s.mu.Unlock()
	for _, e := range ran {
		r.ack(e, "ok")
	}
	r.noLook("paused")
	r.s.mu.Lock()
	r.s.setPausedLocked(false)
	r.s.mu.Unlock()
	d := r.look(waits)
	b, _ := json.Marshal(d.request.Input)
	wantAll(t, "after the pause", string(b), comboIn(0), comboIn(maxCommandBatch-1))
	wantNone(t, "after the pause", string(b), comboIn(maxCommandBatch))
}

// The same over the real transport, where the limit used to end the response.
func TestHTTPStreamContinuesAfterTheLimit(t *testing.T) {
	text := keyLines(maxCommandBatch) + "key Tab\nno such command\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", outputTextDelta(text[:len(text)-9]))
		fmt.Fprintf(w, "data: %s\n\n", outputTextDelta(text[len(text)-9:]))
		fmt.Fprintf(w, "data: %s\n\n", completedWith("r1", textMessageItem(text)))
	}))
	defer server.Close()
	sink := newCommandSink(fakeParseCommand)
	sink.calls = make(chan Event, maxCommandBatch+1)
	out, err := newResponsesClient(server.URL, SessionConfig{APIKey: "k"}).stream(t.Context(), responseRequest{}, sink)
	if err != nil || !out.cut || len(out.calls) != maxCommandBatch || len(out.begun) != maxCommandBatch {
		t.Fatalf("calls=%d begun=%d cut=%v err=%v", len(out.calls), len(out.begun), out.cut, err)
	}
	if len(sink.calls) != maxCommandBatch || len(sink.typed) != 0 {
		t.Fatalf("started %d calls and %d texts", len(sink.calls), len(sink.typed))
	}
}
