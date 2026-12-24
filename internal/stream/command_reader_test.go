package stream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// fakeCommandSink records sink.call and sink.typing events in strict arrival
// order without touching any desktop or transport state.
type fakeCommandSink struct {
	mu      sync.Mutex
	events  []sinkRecord
	calls   []Event
	streams []*TextStream
	decline bool
	onType  func(id string, ts *TextStream)
}

type sinkRecord struct {
	kind   string // "call" or "typing"
	id     string
	event  Event
	stream *TextStream
}

func (s *fakeCommandSink) call(e Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, e)
	s.events = append(s.events, sinkRecord{kind: "call", id: e.ID, event: e})
}

func (s *fakeCommandSink) typing(id string) *TextStream {
	s.mu.Lock()
	if s.decline {
		s.mu.Unlock()
		return nil
	}
	ts := NewTextStream()
	s.streams = append(s.streams, ts)
	s.events = append(s.events, sinkRecord{kind: "typing", id: id, stream: ts})
	hook := s.onType
	s.mu.Unlock()
	if hook != nil {
		hook(id, ts)
	}
	return ts
}

func (s *fakeCommandSink) snapshotCalls() []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Event, len(s.calls))
	copy(out, s.calls)
	return out
}

func (s *fakeCommandSink) snapshotEvents() []sinkRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]sinkRecord, len(s.events))
	copy(out, s.events)
	return out
}

func fakeUnescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			switch s[i+1] {
			case 'n':
				b.WriteByte('\n')
				i++
				continue
			case 't':
				b.WriteByte('\t')
				i++
				continue
			case '\\':
				b.WriteByte('\\')
				i++
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// fakeParseCommand is a strict plaintext command parser used in tests. It
// preserves literal leading/trailing spaces for plain "type ", decodes \\, \n,
// \t, maps bare "wait" to Name:"yield", "escalate" to Name:"escalate", returns
// zero Event for blank/fence/comment noise, and rejects unknown or malformed lines.
func fakeParseCommand(line string) (Event, error) {
	if strings.ContainsAny(line, "\r\n\x00") {
		return Event{}, errors.New("command must be a single line without CR or NUL")
	}
	// Plain "type " preserves all leading and trailing spaces of its literal.
	if rest, ok := strings.CutPrefix(line, "type "); ok {
		if rest == "" {
			return Event{}, errors.New("type needs text")
		}
		return Event{
			Kind: EventToolCall,
			Name: "type",
			Args: marshalTypeArgs(fakeUnescape(rest)),
		}, nil
	}
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "#") {
		return Event{}, nil
	}
	cmd, rest, _ := strings.Cut(trimmed, " ")
	rest = strings.TrimSpace(rest)
	switch cmd {
	case "wait":
		if rest == "" {
			return Event{Name: "yield"}, nil
		}
		ms, err := strconv.Atoi(rest)
		if err != nil || ms <= 0 {
			return Event{}, fmt.Errorf("bad wait %q", rest)
		}
		return Event{
			Kind: EventToolCall,
			Name: "wait",
			Args: json.RawMessage(fmt.Sprintf(`{"mode":"time","max_seconds":%g}`, float64(ms)/1000)),
		}, nil
	case "escalate":
		if rest != "" {
			return Event{}, errors.New("escalate takes no arguments")
		}
		return Event{Name: "escalate"}, nil
	case "click":
		fields := strings.Fields(rest)
		if len(fields) != 2 {
			return Event{}, errors.New("click needs x y")
		}
		x, err1 := strconv.Atoi(fields[0])
		y, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil {
			return Event{}, errors.New("click needs integer coordinates")
		}
		return Event{
			Kind: EventToolCall,
			Name: "click",
			Args: json.RawMessage(fmt.Sprintf(`{"x":%d,"y":%d}`, x, y)),
		}, nil
	case "key":
		if rest == "" {
			return Event{}, errors.New("key needs combo")
		}
		b, _ := json.Marshal(struct {
			Combo string `json:"combo"`
		}{Combo: rest})
		return Event{Kind: EventToolCall, Name: "key", Args: b}, nil
	case "done":
		if rest == "" {
			return Event{Kind: EventToolCall, Name: "done", Args: json.RawMessage(`{}`)}, nil
		}
		b, _ := json.Marshal(struct {
			Say string `json:"say"`
		}{Say: rest})
		return Event{Kind: EventToolCall, Name: "done", Args: b}, nil
	case "reply":
		if rest == "" {
			return Event{}, errors.New("reply needs text")
		}
		b, _ := json.Marshal(struct {
			Text string `json:"text"`
		}{Text: rest})
		return Event{Kind: EventToolCall, Name: "reply", Args: b}, nil
	case "monitor":
		b, _ := json.Marshal(struct {
			Watch string `json:"watch,omitempty"`
		}{Watch: rest})
		return Event{Kind: EventToolCall, Name: "monitor", Args: b}, nil
	case "type_submit":
		if rest == "" {
			return Event{}, errors.New("type_submit needs text")
		}
		b, _ := json.Marshal(struct {
			Text   string `json:"text"`
			Submit bool   `json:"submit"`
		}{Text: fakeUnescape(rest), Submit: true})
		return Event{Kind: EventToolCall, Name: "type", Args: b}, nil
	default:
		return Event{}, fmt.Errorf("unknown command %q", cmd)
	}
}

func drainTextStream(t *testing.T, ts *TextStream) (chunks []string, end TextEnd) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for {
		chunk, last, err := ts.Next(ctx)
		if err != nil {
			t.Fatalf("TextStream.Next error: %v", err)
		}
		if last != nil {
			return chunks, *last
		}
		chunks = append(chunks, chunk)
	}
}

func decodeTypeArg(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var p struct {
		Text *string `json:"text"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.Text == nil {
		t.Fatalf("bad type args %s: %v", raw, err)
	}
	return *p.Text
}

func TestCommandReaderImmediateCompleteLinesAndNoDuplicateExec(t *testing.T) {
	sink := &fakeCommandSink{}
	r := newCommandReader(fakeParseCommand, sink)

	if err := r.feed("click 100 "); err != nil {
		t.Fatal(err)
	}
	if got := sink.snapshotCalls(); len(got) != 0 {
		t.Fatalf("incomplete line ran early: %+v", got)
	}
	if r.first() != 0 {
		t.Fatalf("first set before actionable command: %v", r.first())
	}

	if err := r.feed("200\nkey Re"); err != nil {
		t.Fatal(err)
	}
	calls := sink.snapshotCalls()
	if len(calls) != 1 {
		t.Fatalf("want 1 immediate call, got %d", len(calls))
	}
	if calls[0].Kind != EventToolCall || calls[0].Name != "click" || calls[0].ID == "" || !calls[0].MoreInBatch || string(calls[0].Args) != `{"x":100,"y":200}` {
		t.Fatalf("unexpected first call: %+v", calls[0])
	}
	firstDur := r.first()
	if firstDur <= 0 {
		t.Fatalf("want positive first duration, got %v", firstDur)
	}

	if err := r.feed("turn\nwait 500"); err != nil {
		t.Fatal(err)
	}
	calls = sink.snapshotCalls()
	if len(calls) != 2 || calls[1].Name != "key" || !calls[1].MoreInBatch || calls[1].ID == calls[0].ID {
		t.Fatalf("unexpected second call: %+v", calls)
	}
	if r.first() != firstDur {
		t.Fatalf("first changed from %v to %v", firstDur, r.first())
	}

	full := "click 100 200\nkey Return\nwait 500"
	got, err := r.complete(full)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("want 3 completed calls, got %+v", got)
	}
	if got[0].ID != calls[0].ID || got[1].ID != calls[1].ID || got[2].ID == "" || got[2].ID == got[1].ID {
		t.Fatalf("ID mismatch between sink and complete: sink=%+v complete=%+v", calls, got)
	}
	if got[2].Name != "wait" {
		t.Fatalf("want trailing wait call, got %+v", got[2])
	}
	// Trailing unterminated line returned via complete only, not duplicated on sink.
	if len(sink.snapshotCalls()) != 2 {
		t.Fatalf("sink should still have 2 calls, got %d", len(sink.snapshotCalls()))
	}
	begun := r.begun()
	if len(begun) != 2 || begun[0].ID != got[0].ID || begun[1].ID != got[1].ID {
		t.Fatalf("unexpected begun: %+v", begun)
	}

	// Repeated complete with exact same text is idempotent and never re-executes.
	got2, err := r.complete(full)
	if err != nil {
		t.Fatal(err)
	}
	if len(got2) != 3 || got2[0].ID != got[0].ID || got2[1].ID != got[1].ID || got2[2].ID != got[2].ID {
		t.Fatalf("second complete diverged: %+v vs %+v", got2, got)
	}
	if len(sink.snapshotCalls()) != 2 {
		t.Fatalf("duplicate execution after second complete: %d", len(sink.snapshotCalls()))
	}
	// Repeated complete with different text fails.
	if _, err := r.complete(full + "\nclick 1 2"); !errors.Is(err, errInvalidOutput) {
		t.Fatalf("want errInvalidOutput on mismatched second complete, got %v", err)
	}
	// Feeding after completion fails without executing.
	if err := r.feed("click 1 2\n"); !errors.Is(err, errInvalidOutput) {
		t.Fatalf("want errInvalidOutput on feed after complete, got %v", err)
	}
	if len(sink.snapshotCalls()) != 2 {
		t.Fatalf("execution occurred after complete")
	}
}

func TestCommandReaderUniqueIDsAcrossTurns(t *testing.T) {
	seen := make(map[string]bool)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			sink := &fakeCommandSink{}
			r := newCommandReader(fakeParseCommand, sink)
			if err := r.feed("click 1 2\ntype hel"); err != nil {
				t.Errorf("feed: %v", err)
				return
			}
			if err := r.feed("lo\n"); err != nil {
				t.Errorf("feed2: %v", err)
				return
			}
			calls, err := r.complete("click 1 2\ntype hello\nkey Tab")
			if err != nil {
				t.Errorf("complete: %v", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, c := range calls {
				if c.ID == "" {
					t.Errorf("empty call ID: %+v", c)
				}
				if seen[c.ID] {
					t.Errorf("duplicate ID across turns: %q", c.ID)
				}
				seen[c.ID] = true
			}
		})
	}
	wg.Wait()
	if len(seen) != 24 {
		t.Fatalf("want 24 unique IDs, got %d", len(seen))
	}
}

func TestCommandReaderNonStreamedAndUnseenSuffix(t *testing.T) {
	t.Run("non-streamed with sink", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		calls, err := r.complete("click 10 20\ntype  hi there \nkey Return")
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 3 || calls[0].Name != "click" || calls[1].Name != "type" || calls[2].Name != "key" {
			t.Fatalf("unexpected calls: %+v", calls)
		}
		if got := decodeTypeArg(t, calls[1].Args); got != " hi there " {
			t.Fatalf("spaces not preserved: %q", got)
		}
		if len(sink.snapshotEvents()) != 0 || len(r.begun()) != 0 {
			t.Fatalf("non-streamed complete should not call sink or populate begun")
		}
		if r.first() <= 0 {
			t.Fatalf("want positive first duration on non-streamed complete")
		}
	})

	t.Run("non-streamed with nil sink", func(t *testing.T) {
		r := newCommandReader(fakeParseCommand, nil)
		calls, err := r.complete("click 1 2\ndone all set")
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 2 || calls[0].Name != "click" || calls[1].Name != "done" {
			t.Fatalf("unexpected calls: %+v", calls)
		}
	})

	t.Run("streamed with nil sink", func(t *testing.T) {
		r := newCommandReader(fakeParseCommand, nil)
		if err := r.feed("click 1 2\ntype hel"); err != nil {
			t.Fatal(err)
		}
		if r.first() <= 0 {
			t.Fatalf("expected first duration after streamed click with nil sink")
		}
		if err := r.feed("lo\n"); err != nil {
			t.Fatal(err)
		}
		calls, err := r.complete("click 1 2\ntype hello\nkey Tab")
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 3 || len(r.begun()) != 0 {
			t.Fatalf("calls=%+v begun=%+v", calls, r.begun())
		}
	})

	t.Run("exact match unseen suffix accepted", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("click 5 6\n"); err != nil {
			t.Fatal(err)
		}
		calls, err := r.complete("click 5 6\nkey Enter\ndone")
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 3 || calls[1].Name != "key" || calls[2].Name != "done" {
			t.Fatalf("unexpected calls: %+v", calls)
		}
		if len(sink.snapshotCalls()) != 1 || calls[0].ID != sink.snapshotCalls()[0].ID {
			t.Fatalf("first call must not execute twice")
		}
	})

	t.Run("mismatch rejected", func(t *testing.T) {
		for name, finalText := range map[string]string{
			"changed": "click 9 9\n",
			"shorter": "click 5",
			"empty":   "",
		} {
			t.Run(name, func(t *testing.T) {
				sink := &fakeCommandSink{}
				r := newCommandReader(fakeParseCommand, sink)
				if err := r.feed("click 5 6\n"); err != nil {
					t.Fatal(err)
				}
				calls, err := r.complete(finalText)
				if !errors.Is(err, errInvalidOutput) || calls != nil {
					t.Fatalf("want (nil, errInvalidOutput), got (%+v, %v)", calls, err)
				}
				if len(r.begun()) != 1 {
					t.Fatalf("begun should keep prior call: %+v", r.begun())
				}
			})
		}
	})

	t.Run("arbitrary refusal never parsed as commands", func(t *testing.T) {
		var parsed []string
		parse := func(line string) (Event, error) {
			parsed = append(parsed, line)
			return fakeParseCommand(line)
		}
		sink := &fakeCommandSink{}
		r := newCommandReader(parse, sink)
		refusal := "I'm sorry, I cannot assist with that.\nclick 100 200\ndone"
		calls, err := r.complete(refusal)
		if !errors.Is(err, errInvalidOutput) || calls != nil {
			t.Fatalf("want refusal rejected with errInvalidOutput, got (%+v, %v)", calls, err)
		}
		if len(parsed) != 1 || parsed[0] != "I'm sorry, I cannot assist with that." {
			t.Fatalf("should have stopped on refusal line, parsed: %q", parsed)
		}
		if len(sink.snapshotEvents()) != 0 || len(r.begun()) != 0 || r.first() != 0 {
			t.Fatalf("refusal must not execute anything or set first")
		}
	})
}

func TestCommandReaderOrderedPlainTypeStreaming(t *testing.T) {
	sink := &fakeCommandSink{}
	opened := make(chan *TextStream, 2)
	sink.onType = func(_ string, ts *TextStream) { opened <- ts }

	r := newCommandReader(fakeParseCommand, sink)

	// Preceding command runs first, then type opens BEFORE newline arrives.
	if err := r.feed("click 10 20\ntype Once upon "); err != nil {
		t.Fatal(err)
	}
	var ts *TextStream
	select {
	case ts = <-opened:
	default:
		t.Fatal("expected sink.typing to open before newline")
	}

	// Concurrent reader receives streamed text while deltas are still arriving.
	readDone := make(chan struct{})
	var gotChunks []string
	var gotEnd TextEnd
	go func() {
		defer close(readDone)
		gotChunks, gotEnd = drainTextStream(t, ts)
	}()

	// Mid-stream begun() already exposes the typing call with reconstructed Args.
	if b := r.begun(); len(b) != 2 || b[1].Name != "type" || b[1].Typing != ts || decodeTypeArg(t, b[1].Args) != "Once upon " {
		t.Fatalf("unexpected mid-stream begun: %+v", b)
	}

	// Stream more text, then finish the line AND include a subsequent command in the same delta.
	if err := r.feed("a time\\nin a land\\t\\\\far away \nkey Return\n"); err != nil {
		t.Fatal(err)
	}
	<-readDone

	wantText := "Once upon a time\nin a land\t\\far away "
	if joined := strings.Join(gotChunks, ""); joined != wantText {
		t.Fatalf("streamed text = %q, want %q", joined, wantText)
	}
	if !gotEnd.More || gotEnd.Err != nil {
		t.Fatalf("want TextEnd{More:true}, got %+v", gotEnd)
	}

	// Verify strict ordering: click -> typing -> key, and key was NOT streamed into type.
	recs := sink.snapshotEvents()
	if len(recs) != 3 || recs[0].kind != "call" || recs[0].event.Name != "click" ||
		recs[1].kind != "typing" || recs[1].stream != ts ||
		recs[2].kind != "call" || recs[2].event.Name != "key" {
		t.Fatalf("unexpected sink event order: %+v", recs)
	}

	full := "click 10 20\ntype Once upon a time\\nin a land\\t\\\\far away \nkey Return\n"
	calls, err := r.complete(full)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 {
		t.Fatalf("want 3 calls, got %+v", calls)
	}
	if calls[0].ID != recs[0].id || calls[1].ID != recs[1].id || calls[2].ID != recs[2].id {
		t.Fatalf("ID mismatch between sink and complete")
	}
	if calls[1].Typing != nil || decodeTypeArg(t, calls[1].Args) != wantText {
		t.Fatalf("completed type call malformed: %+v", calls[1])
	}
	if b := r.begun(); len(b) != 3 || decodeTypeArg(t, b[1].Args) != wantText {
		t.Fatalf("begun type args not reconstructed: %+v", b)
	}
}

func TestCommandReaderPlainTypeEscapesUnicodeAndSpacesAcrossAllSplits(t *testing.T) {
	cases := []struct {
		name string
		raw  string // without trailing newline
		want string
	}{
		{"leading and trailing spaces", "type   hello world   ", "  hello world   "},
		{"spaces only literal", "type    ", "   "},
		{"escapes newline tab backslash", `type a\\b\nc\td\\n\\t\x\`, "a\\b\nc\td\\n\\t\\x\\"},
		{"unicode and emoji", "type  café 日本語 😀 \\😀 \\n😀 ", " café 日本語 😀 \\😀 \n😀 "},
		{"crlf with escapes", `type line1\nline2\t\\end`, "line1\nline2\t\\end"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, lineEnd := range []string{"\n", "\r\n"} {
				full := tc.raw + lineEnd

				// 1) Byte-by-byte streaming.
				t.Run("byte-by-byte/"+strconv.Quote(lineEnd), func(t *testing.T) {
					sink := &fakeCommandSink{}
					r := newCommandReader(fakeParseCommand, sink)
					for i := range len(full) {
						if err := r.feed(full[i : i+1]); err != nil {
							t.Fatalf("feed byte %d (%q): %v", i, full[i:i+1], err)
						}
					}
					calls, err := r.complete(full)
					if err != nil {
						t.Fatal(err)
					}
					if len(calls) != 1 || calls[0].Name != "type" {
						t.Fatalf("unexpected calls: %+v", calls)
					}
					if got := decodeTypeArg(t, calls[0].Args); got != tc.want {
						t.Fatalf("complete Args = %q, want %q", got, tc.want)
					}
					if len(sink.streams) != 1 {
						t.Fatalf("expected 1 streamed typing call for byte-by-byte input, got %d", len(sink.streams))
					}
					chunks, end := drainTextStream(t, sink.streams[0])
					for _, ch := range chunks {
						if !utf8.ValidString(ch) {
							t.Fatalf("emitted invalid UTF-8 chunk %q", ch)
						}
					}
					if strings.Join(chunks, "") != tc.want {
						t.Fatalf("streamed = %q, want %q", strings.Join(chunks, ""), tc.want)
					}
					if !end.More || end.Err != nil {
						t.Fatalf("unexpected end: %+v", end)
					}
					if b := r.begun(); len(b) != 1 || decodeTypeArg(t, b[0].Args) != tc.want {
						t.Fatalf("begun = %+v", b)
					}
				})

				// 2) Every two-part split boundary (including inside escapes, UTF-8, and \r\n).
				for split := 0; split <= len(full); split++ {
					sink := &fakeCommandSink{}
					r := newCommandReader(fakeParseCommand, sink)
					if err := r.feed(full[:split]); err != nil {
						t.Fatalf("split %d part 1: %v", split, err)
					}
					if err := r.feed(full[split:]); err != nil {
						t.Fatalf("split %d part 2: %v", split, err)
					}
					calls, err := r.complete(full)
					if err != nil {
						t.Fatalf("split %d complete: %v", split, err)
					}
					if len(calls) != 1 || decodeTypeArg(t, calls[0].Args) != tc.want {
						t.Fatalf("split %d got %+v, want %q", split, calls, tc.want)
					}
					if len(sink.streams) == 1 {
						chunks, end := drainTextStream(t, sink.streams[0])
						for _, ch := range chunks {
							if !utf8.ValidString(ch) {
								t.Fatalf("split %d invalid UTF-8 chunk %q", split, ch)
							}
						}
						if strings.Join(chunks, "") != tc.want || !end.More || end.Err != nil {
							t.Fatalf("split %d streamed=%q end=%+v", split, strings.Join(chunks, ""), end)
						}
					}
				}
			}
		})
	}
}

func TestCommandReaderOpenTypeFinishedByComplete(t *testing.T) {
	t.Run("final open type with unseen suffix sets More=false", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("type hello \\"); err != nil {
			t.Fatal(err)
		}
		if len(sink.streams) != 1 {
			t.Fatalf("expected open stream, got %d", len(sink.streams))
		}
		calls, err := r.complete("type hello \\nworld")
		if err != nil {
			t.Fatal(err)
		}
		chunks, end := drainTextStream(t, sink.streams[0])
		if strings.Join(chunks, "") != "hello \nworld" {
			t.Fatalf("got %q", strings.Join(chunks, ""))
		}
		if end.More || end.Err != nil {
			t.Fatalf("want TextEnd{More:false}, got %+v", end)
		}
		if len(calls) != 1 || decodeTypeArg(t, calls[0].Args) != "hello \nworld" {
			t.Fatalf("unexpected calls: %+v", calls)
		}
		if b := r.begun(); len(b) != 1 || b[0].ID != calls[0].ID || decodeTypeArg(t, b[0].Args) != "hello \nworld" {
			t.Fatalf("unexpected begun: %+v", b)
		}
	})

	t.Run("open type followed by unseen command sets More=true", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("type hello"); err != nil {
			t.Fatal(err)
		}
		calls, err := r.complete("type hello world\nkey Return")
		if err != nil {
			t.Fatal(err)
		}
		chunks, end := drainTextStream(t, sink.streams[0])
		if strings.Join(chunks, "") != "hello world" || !end.More || end.Err != nil {
			t.Fatalf("streamed=%q end=%+v", strings.Join(chunks, ""), end)
		}
		if len(calls) != 2 || calls[0].Name != "type" || calls[1].Name != "key" {
			t.Fatalf("unexpected calls: %+v", calls)
		}
		if len(sink.snapshotCalls()) != 0 {
			t.Fatalf("unseen key should return via complete only, not sink.call")
		}
	})

	t.Run("open type with CRLF split across feed and complete", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("type hello\r"); err != nil {
			t.Fatal(err)
		}
		calls, err := r.complete("type hello\r\n")
		if err != nil {
			t.Fatal(err)
		}
		chunks, end := drainTextStream(t, sink.streams[0])
		if strings.Join(chunks, "") != "hello" || end.More || end.Err != nil {
			t.Fatalf("streamed=%q end=%+v", strings.Join(chunks, ""), end)
		}
		if len(calls) != 1 || decodeTypeArg(t, calls[0].Args) != "hello" {
			t.Fatalf("calls=%+v", calls)
		}
	})

	t.Run("non-plain type prefixes do not open typing stream", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("type_submit hello"); err != nil {
			t.Fatal(err)
		}
		if len(sink.streams) != 0 {
			t.Fatalf("type_submit must not stream as plain type")
		}
		if err := r.feed("\n"); err != nil {
			t.Fatal(err)
		}
		if len(sink.snapshotCalls()) != 1 || sink.snapshotCalls()[0].Name != "type" {
			t.Fatalf("expected single sink.call for type_submit, got %+v", sink.snapshotCalls())
		}
	})

	t.Run("declined typing falls back cleanly in order", func(t *testing.T) {
		sink := &fakeCommandSink{decline: true}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("type hello"); err != nil {
			t.Fatal(err)
		}
		if len(r.begun()) != 0 || r.first() != 0 {
			t.Fatalf("declined typing before newline should not record begun/first")
		}
		if err := r.feed(" world\nkey Return\n"); err != nil {
			t.Fatal(err)
		}
		calls, err := r.complete("type hello world\nkey Return\n")
		if err != nil {
			t.Fatal(err)
		}
		sc := sink.snapshotCalls()
		if len(sc) != 2 || sc[0].Name != "type" || sc[1].Name != "key" {
			t.Fatalf("expected ordered fallback via sink.call: %+v", sc)
		}
		if len(calls) != 2 || decodeTypeArg(t, calls[0].Args) != "hello world" {
			t.Fatalf("unexpected completed calls: %+v", calls)
		}
	})

	t.Run("back-to-back type commands open distinct streams", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("type first"); err != nil {
			t.Fatal(err)
		}
		if err := r.feed(" line\ntype second"); err != nil {
			t.Fatal(err)
		}
		if err := r.feed(" line\n"); err != nil {
			t.Fatal(err)
		}
		calls, err := r.complete("type first line\ntype second line\n")
		if err != nil {
			t.Fatal(err)
		}
		if len(sink.streams) != 2 || len(calls) != 2 || calls[0].ID == calls[1].ID {
			t.Fatalf("streams=%d calls=%+v", len(sink.streams), calls)
		}
		c1, e1 := drainTextStream(t, sink.streams[0])
		c2, e2 := drainTextStream(t, sink.streams[1])
		if strings.Join(c1, "") != "first line" || !e1.More || strings.Join(c2, "") != "second line" || !e2.More {
			t.Fatalf("got (%q,%+v) (%q,%+v)", strings.Join(c1, ""), e1, strings.Join(c2, ""), e2)
		}
	})
}

func TestCommandReaderYieldEscalateAndNoise(t *testing.T) {
	t.Run("noise only", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		text := "\n```\n# comment\n   \n```\n"
		if err := r.feed(text); err != nil {
			t.Fatal(err)
		}
		calls, err := r.complete(text)
		if err != nil || len(calls) != 0 || len(sink.snapshotEvents()) != 0 || len(r.begun()) != 0 || r.first() != 0 {
			t.Fatalf("calls=%+v err=%v sink=%+v begun=%+v first=%v", calls, err, sink.snapshotEvents(), r.begun(), r.first())
		}
	})

	t.Run("yield alone via complete only", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("wait\nwait\n"); err != nil {
			t.Fatal(err)
		}
		if len(sink.snapshotEvents()) != 0 || len(r.begun()) != 0 || r.first() != 0 {
			t.Fatalf("yield must never hit sink or set first")
		}
		calls, err := r.complete("wait\nwait\n")
		if err != nil || len(calls) != 1 || calls[0].Name != "yield" {
			t.Fatalf("want single yield, got (%+v, %v)", calls, err)
		}
		if len(sink.snapshotEvents()) != 0 || r.first() != 0 {
			t.Fatalf("yield must not touch sink or set first on complete")
		}
	})

	t.Run("escalate alone and beating yield", func(t *testing.T) {
		for _, text := range []string{"escalate\n", "wait\nescalate\n", "escalate\nwait\n"} {
			sink := &fakeCommandSink{}
			r := newCommandReader(fakeParseCommand, sink)
			if err := r.feed(text); err != nil {
				t.Fatal(err)
			}
			calls, err := r.complete(text)
			if err != nil || len(calls) != 1 || calls[0].Name != "escalate" {
				t.Fatalf("%q: want single escalate, got (%+v, %v)", text, calls, err)
			}
			if len(sink.snapshotEvents()) != 0 || len(r.begun()) != 0 || r.first() != 0 {
				t.Fatalf("%q: escalate must not hit sink or set first", text)
			}
		}
	})

	t.Run("cannot co-win with real actions", func(t *testing.T) {
		for _, text := range []string{
			"wait\nclick 1 2\n",
			"click 1 2\nwait\n",
			"escalate\nclick 1 2\n",
			"click 1 2\nescalate\n",
			"wait\nescalate\nclick 1 2\nwait\n",
		} {
			sink := &fakeCommandSink{}
			r := newCommandReader(fakeParseCommand, sink)
			if err := r.feed(text); err != nil {
				t.Fatal(err)
			}
			calls, err := r.complete(text)
			if err != nil || len(calls) != 1 || calls[0].Name != "click" {
				t.Fatalf("%q: want only click, got (%+v, %v)", text, calls, err)
			}
			if len(sink.snapshotCalls()) != 1 || sink.snapshotCalls()[0].Name != "click" {
				t.Fatalf("%q: sink got %+v", text, sink.snapshotCalls())
			}
		}
	})

	t.Run("yield before streamed type is discarded", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("wait\ntype hi"); err != nil {
			t.Fatal(err)
		}
		calls, err := r.complete("wait\ntype hi")
		if err != nil || len(calls) != 1 || calls[0].Name != "type" {
			t.Fatalf("got (%+v, %v)", calls, err)
		}
	})
}

func TestCommandReaderStopsAfterTerminalCommands(t *testing.T) {
	for _, term := range []struct {
		name string
		line string
	}{
		{"done", "done finished"},
		{"reply", "reply All set."},
		{"monitor", "monitor loading"},
	} {
		t.Run("streamed/"+term.name, func(t *testing.T) {
			var parsed []string
			parse := func(line string) (Event, error) {
				parsed = append(parsed, line)
				return fakeParseCommand(line)
			}
			sink := &fakeCommandSink{}
			r := newCommandReader(parse, sink)

			part1 := "click 1 2\n" + term.line + "\nclick 3 4\ntype should not stream"
			part2 := " more\nnot even valid syntax\n"
			if err := r.feed(part1); err != nil {
				t.Fatal(err)
			}
			if err := r.feed(part2); err != nil {
				t.Fatal(err)
			}
			calls, err := r.complete(part1 + part2 + "click 5 6\n")
			if err != nil {
				t.Fatal(err)
			}
			if len(calls) != 2 || calls[0].Name != "click" || calls[1].Name != term.name {
				t.Fatalf("unexpected calls: %+v", calls)
			}
			if len(parsed) != 2 {
				t.Fatalf("lines after terminal %s should not be parsed: %q", term.name, parsed)
			}
			if len(sink.snapshotCalls()) != 2 || len(sink.streams) != 0 {
				t.Fatalf("unexpected sink activity: calls=%d streams=%d", len(sink.snapshotCalls()), len(sink.streams))
			}
		})

		t.Run("non-streamed/"+term.name, func(t *testing.T) {
			var parsed []string
			parse := func(line string) (Event, error) {
				parsed = append(parsed, line)
				return fakeParseCommand(line)
			}
			r := newCommandReader(parse, nil)
			calls, err := r.complete(term.line + "\ninvalid trailing prose\nclick 9 9")
			if err != nil {
				t.Fatal(err)
			}
			if len(calls) != 1 || calls[0].Name != term.name || len(parsed) != 1 {
				t.Fatalf("calls=%+v parsed=%q", calls, parsed)
			}
		})
	}
}

func TestCommandReaderCutsOffOnInvalidLine(t *testing.T) {
	t.Run("streamed invalid after valid line", func(t *testing.T) {
		var parsed []string
		parse := func(line string) (Event, error) {
			parsed = append(parsed, line)
			return fakeParseCommand(line)
		}
		sink := &fakeCommandSink{}
		r := newCommandReader(parse, sink)

		if err := r.feed("click 1 2\n"); err != nil {
			t.Fatal(err)
		}
		err := r.feed("not a command\nclick 3 4\n")
		if !errors.Is(err, errInvalidOutput) {
			t.Fatalf("want errInvalidOutput, got %v", err)
		}
		// Subsequent feed and complete stay cut off and never parse or execute click 3 4.
		if err2 := r.feed("click 5 6\n"); !errors.Is(err2, errInvalidOutput) {
			t.Fatalf("subsequent feed should keep returning error, got %v", err2)
		}
		if calls, err3 := r.complete("click 1 2\nnot a command\nclick 3 4\n"); calls != nil || !errors.Is(err3, errInvalidOutput) {
			t.Fatalf("complete after invalid line: (%+v, %v)", calls, err3)
		}
		if len(parsed) != 2 || len(sink.snapshotCalls()) != 1 || len(r.begun()) != 1 {
			t.Fatalf("parsed=%q sink=%+v begun=%+v", parsed, sink.snapshotCalls(), r.begun())
		}
	})

	t.Run("streamed type rejected by parser releases reader", func(t *testing.T) {
		parse := func(line string) (Event, error) {
			if strings.HasPrefix(line, "type ") {
				return Event{}, errors.New("policy rejected type")
			}
			return fakeParseCommand(line)
		}
		sink := &fakeCommandSink{}
		r := newCommandReader(parse, sink)
		if err := r.feed("type secret"); err != nil {
			t.Fatal(err)
		}
		ts := sink.streams[0]
		err := r.feed(" text\nclick 1 2\n")
		if !errors.Is(err, errInvalidOutput) {
			t.Fatalf("want errInvalidOutput, got %v", err)
		}
		chunks, end := drainTextStream(t, ts)
		if strings.Join(chunks, "") != "secret text" || !errors.Is(end.Err, errInvalidOutput) {
			t.Fatalf("chunks=%q end=%+v", strings.Join(chunks, ""), end)
		}
		if len(sink.snapshotCalls()) != 0 {
			t.Fatalf("click after invalid type should not run")
		}
	})

	t.Run("streamed type parser text mismatch releases reader", func(t *testing.T) {
		parse := func(line string) (Event, error) {
			return Event{Kind: EventToolCall, Name: "type", Args: json.RawMessage(`{"text":"different"}`)}, nil
		}
		sink := &fakeCommandSink{}
		r := newCommandReader(parse, sink)
		if err := r.feed("type hello"); err != nil {
			t.Fatal(err)
		}
		ts := sink.streams[0]
		if err := r.feed("\n"); !errors.Is(err, errInvalidOutput) {
			t.Fatalf("want errInvalidOutput on parser text mismatch, got %v", err)
		}
		_, end := drainTextStream(t, ts)
		if !errors.Is(end.Err, errInvalidOutput) {
			t.Fatalf("want end.Err=errInvalidOutput, got %+v", end)
		}
	})
}

func TestCommandReaderSizeAndBatchLimits(t *testing.T) {
	t.Run("line byte limit releases open type reader", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("type " + strings.Repeat("a", 100)); err != nil {
			t.Fatal(err)
		}
		ts := sink.streams[0]
		err := r.feed(strings.Repeat("b", maxCommandLineBytes))
		if !errors.Is(err, errInvalidOutput) {
			t.Fatalf("want errInvalidOutput on oversized line, got %v", err)
		}
		chunks, end := drainTextStream(t, ts)
		if strings.Join(chunks, "") != strings.Repeat("a", 100) || !errors.Is(end.Err, errInvalidOutput) {
			t.Fatalf("chunks len=%d end=%+v", len(strings.Join(chunks, "")), end)
		}
		if b := r.begun(); len(b) != 1 || decodeTypeArg(t, b[0].Args) != strings.Repeat("a", 100) {
			t.Fatalf("begun should retain written prefix: %+v", b)
		}
	})

	t.Run("total text byte limit", func(t *testing.T) {
		r := newCommandReader(fakeParseCommand, nil)
		// Oversized non-streamed text rejected.
		if _, err := r.complete(strings.Repeat("\n", maxCommandTextBytes+1)); !errors.Is(err, errInvalidOutput) {
			t.Fatalf("want errInvalidOutput, got %v", err)
		}
		// Oversized streamed text rejected.
		r2 := newCommandReader(fakeParseCommand, nil)
		if err := r2.feed("done\n"); err != nil {
			t.Fatal(err)
		}
		if err := r2.feed(strings.Repeat("x", maxCommandTextBytes)); !errors.Is(err, errInvalidOutput) {
			t.Fatalf("want errInvalidOutput on oversized streamed text, got %v", err)
		}
	})

	t.Run("batch limit stops before executing extra command", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		for i := range maxCommandBatch {
			if err := r.feed(fmt.Sprintf("click %d %d\n", i, i)); err != nil {
				t.Fatalf("command %d failed: %v", i, err)
			}
		}
		// Trailing noise is still fine.
		if err := r.feed("\n"); err != nil {
			t.Fatalf("trailing noise should not trip batch limit: %v", err)
		}
		if r.wasCut() {
			t.Fatal("trailing noise counts as cut")
		}
		// An extra streamed type must not open sink.typing.
		if err := r.feed("type overflow"); err != nil {
			t.Fatal(err)
		}
		if !r.wasCut() {
			t.Fatal("dropped type not reported as cut")
		}
		if len(sink.snapshotCalls()) != maxCommandBatch || len(sink.streams) != 0 {
			t.Fatalf("calls=%d streams=%d", len(sink.snapshotCalls()), len(sink.streams))
		}
	})

	t.Run("batch limit on normal line", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		var sb strings.Builder
		for i := range maxCommandBatch + 1 {
			fmt.Fprintf(&sb, "click %d %d\n", i, i)
		}
		if err := r.feed(sb.String()); err != nil || !r.wasCut() {
			t.Fatalf("err=%v cut=%v", err, r.wasCut())
		}
		if len(sink.snapshotCalls()) != maxCommandBatch {
			t.Fatalf("want %d executed calls, got %d", maxCommandBatch, len(sink.snapshotCalls()))
		}
	})

	t.Run("line count limit bounds noise", func(t *testing.T) {
		r := newCommandReader(fakeParseCommand, nil)
		if err := r.feed(strings.Repeat("\n", maxCommandLines+1)); !errors.Is(err, errInvalidOutput) {
			t.Fatalf("want errInvalidOutput on excessive blank lines, got %v", err)
		}
	})
}

func TestCommandReaderAbortCancellationReleasesReadersAndPreventsReplay(t *testing.T) {
	sink := &fakeCommandSink{}
	r := newCommandReader(fakeParseCommand, sink)

	if err := r.feed("click 10 20\ntype partial\\ntext"); err != nil {
		t.Fatal(err)
	}
	if len(sink.streams) != 1 {
		t.Fatalf("expected 1 open typing stream")
	}
	ts := sink.streams[0]

	// Start a reader goroutine that consumes partial text and then blocks waiting for more.
	firstChunk := make(chan string, 1)
	ended := make(chan TextEnd, 1)
	go func() {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		chunk, end, err := ts.Next(ctx)
		if err != nil || end != nil {
			t.Errorf("unexpected first Next: chunk=%q end=%+v err=%v", chunk, end, err)
			return
		}
		firstChunk <- chunk
		chunk, end, err = ts.Next(ctx)
		if err != nil || chunk != "" || end == nil {
			t.Errorf("unexpected end Next: chunk=%q end=%+v err=%v", chunk, end, err)
			return
		}
		ended <- *end
	}()

	if got := <-firstChunk; got != "partial\ntext" {
		t.Fatalf("first chunk = %q", got)
	}

	// Abort from another goroutine to exercise concurrency under -race.
	cancelErr := errors.New("stream cancelled")
	var wg sync.WaitGroup
	wg.Go(func() { r.abort(cancelErr) })
	wg.Go(func() { _ = r.begun(); _ = r.first() })
	wg.Wait()

	select {
	case end := <-ended:
		if !errors.Is(end.Err, cancelErr) {
			t.Fatalf("want cancelErr in TextEnd, got %+v", end)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked TextStream reader was not released on abort")
	}

	// History in begun() preserves prior click and reconstructs partial typed Args.
	begun := r.begun()
	if len(begun) != 2 || begun[0].Name != "click" || begun[1].Name != "type" || decodeTypeArg(t, begun[1].Args) != "partial\ntext" {
		t.Fatalf("unexpected begun after abort: %+v", begun)
	}

	// No further parsing or execution after abort.
	if err := r.feed(" more\nclick 30 40\n"); !errors.Is(err, cancelErr) {
		t.Fatalf("feed after abort: %v", err)
	}
	if calls, err := r.complete("click 10 20\ntype partial\\ntext more\nclick 30 40\n"); calls != nil || !errors.Is(err, cancelErr) {
		t.Fatalf("complete after abort: (%+v, %v)", calls, err)
	}
	if len(sink.snapshotCalls()) != 1 || len(sink.streams) != 1 {
		t.Fatalf("execution occurred after abort")
	}
}

func TestCommandReaderAbortNilDefaultsToCanceledAndCompleteMismatchReleasesReader(t *testing.T) {
	t.Run("abort(nil) uses context.Canceled", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("type hello"); err != nil {
			t.Fatal(err)
		}
		r.abort(nil)
		_, end := drainTextStream(t, sink.streams[0])
		if !errors.Is(end.Err, context.Canceled) {
			t.Fatalf("want context.Canceled, got %+v", end)
		}
	})

	t.Run("complete mismatch releases open type stream", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("type hello"); err != nil {
			t.Fatal(err)
		}
		if _, err := r.complete("type DIFFERENT"); !errors.Is(err, errInvalidOutput) {
			t.Fatalf("want errInvalidOutput, got %v", err)
		}
		chunks, end := drainTextStream(t, sink.streams[0])
		if strings.Join(chunks, "") != "hello" || !errors.Is(end.Err, errInvalidOutput) {
			t.Fatalf("chunks=%q end=%+v", strings.Join(chunks, ""), end)
		}
	})

	t.Run("abort after successful complete is a no-op", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		calls, err := r.complete("click 1 2")
		if err != nil || len(calls) != 1 {
			t.Fatalf("calls=%+v err=%v", calls, err)
		}
		r.abort(context.Canceled)
		calls2, err := r.complete("click 1 2")
		if err != nil || len(calls2) != 1 || calls2[0].ID != calls[0].ID {
			t.Fatalf("abort after complete broke history: (%+v, %v)", calls2, err)
		}
	})
}

func TestCommandReaderFirstDurationAndDefensiveCases(t *testing.T) {
	t.Run("first measures time to first actionable command", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("\nwait\n"); err != nil {
			t.Fatal(err)
		}
		if r.first() != 0 {
			t.Fatalf("noise/yield should leave first=0, got %v", r.first())
		}
		time.Sleep(15 * time.Millisecond)
		if err := r.feed("click 1 2\n"); err != nil {
			t.Fatal(err)
		}
		got := r.first()
		if got < 10*time.Millisecond {
			t.Fatalf("first=%v, expected >= 10ms", got)
		}
		time.Sleep(15 * time.Millisecond)
		if err := r.feed("click 3 4\n"); err != nil {
			t.Fatal(err)
		}
		if r.first() != got {
			t.Fatalf("first changed after second command: %v -> %v", got, r.first())
		}
	})

	t.Run("nil parser returns error safely", func(t *testing.T) {
		r := newCommandReader(nil, nil)
		if err := r.feed("click 1 2\n"); !errors.Is(err, errInvalidOutput) {
			t.Fatalf("want errInvalidOutput, got %v", err)
		}
		r2 := newCommandReader(nil, nil)
		if _, err := r2.complete("click 1 2"); !errors.Is(err, errInvalidOutput) {
			t.Fatalf("want errInvalidOutput, got %v", err)
		}
	})

	t.Run("empty deltas and returned slice immutability", func(t *testing.T) {
		var parseCalls atomic.Int32
		parse := func(line string) (Event, error) {
			parseCalls.Add(1)
			return fakeParseCommand(line)
		}
		sink := &fakeCommandSink{}
		r := newCommandReader(parse, sink)
		if err := r.feed(""); err != nil {
			t.Fatal(err)
		}
		if err := r.feed("click 1 2\n"); err != nil {
			t.Fatal(err)
		}
		b := r.begun()
		b[0].Args[0] = 'X'
		calls, err := r.complete("click 1 2\n")
		if err != nil {
			t.Fatal(err)
		}
		if string(calls[0].Args) != `{"x":1,"y":2}` {
			t.Fatalf("mutating begun() corrupted internal args: %s", calls[0].Args)
		}
		calls[0].Args[0] = 'Y'
		calls2, err := r.complete("click 1 2\n")
		if err != nil || string(calls2[0].Args) != `{"x":1,"y":2}` {
			t.Fatalf("mutating complete() corrupted internal args: %s %v", calls2[0].Args, err)
		}
		if parseCalls.Load() != 1 {
			t.Fatalf("want 1 parse call, got %d", parseCalls.Load())
		}
	})
}

func TestCommandReaderRejectsRawCRAndNULBeforeTyping(t *testing.T) {
	t.Run("embedded CR in incomplete type delta never opens typing stream", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		err := r.feed("type abc\rdef")
		if !errors.Is(err, errInvalidOutput) {
			t.Fatalf("want errInvalidOutput, got %v", err)
		}
		if len(sink.streams) != 0 || len(sink.snapshotCalls()) != 0 || len(r.begun()) != 0 || r.first() != 0 {
			t.Fatalf("raw CR must be rejected before opening sink: streams=%d calls=%d begun=%d first=%v",
				len(sink.streams), len(sink.snapshotCalls()), len(r.begun()), r.first())
		}
	})

	t.Run("embedded CR in subsequent delta of open type stream is not appended", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("type abc"); err != nil {
			t.Fatal(err)
		}
		if len(sink.streams) != 1 {
			t.Fatalf("expected open stream")
		}
		ts := sink.streams[0]
		if err := r.feed("def\rghi"); !errors.Is(err, errInvalidOutput) {
			t.Fatalf("want errInvalidOutput, got %v", err)
		}
		chunks, end := drainTextStream(t, ts)
		if strings.Join(chunks, "") != "abc" || !errors.Is(end.Err, errInvalidOutput) {
			t.Fatalf("streamed=%q end=%+v (must not contain CR or def)", strings.Join(chunks, ""), end)
		}
		if b := r.begun(); len(b) != 1 || decodeTypeArg(t, b[0].Args) != "abc" {
			t.Fatalf("unexpected begun: %+v", b)
		}
	})

	t.Run("CR split across deltas rejected without forwarding CR", func(t *testing.T) {
		for name, next := range map[string]func(*commandReader) error{
			"non-LF delta":    func(r *commandReader) error { return r.feed("def") },
			"double CR + LF":  func(r *commandReader) error { return r.feed("\r\n") },
			"EOF in complete": func(r *commandReader) error { _, err := r.complete("type abc\r"); return err },
			"suffix non-LF":   func(r *commandReader) error { _, err := r.complete("type abc\rdef"); return err },
		} {
			t.Run(name, func(t *testing.T) {
				sink := &fakeCommandSink{}
				r := newCommandReader(fakeParseCommand, sink)
				if err := r.feed("type abc\r"); err != nil {
					t.Fatal(err)
				}
				if len(sink.streams) != 1 {
					t.Fatalf("expected open stream")
				}
				ts := sink.streams[0]
				if err := next(r); !errors.Is(err, errInvalidOutput) {
					t.Fatalf("want errInvalidOutput, got %v", err)
				}
				chunks, end := drainTextStream(t, ts)
				if strings.Join(chunks, "") != "abc" || !errors.Is(end.Err, errInvalidOutput) {
					t.Fatalf("streamed=%q end=%+v", strings.Join(chunks, ""), end)
				}
			})
		}
	})

	t.Run("double CR in one delta rejected before sink", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("type abc\r\r\n"); !errors.Is(err, errInvalidOutput) {
			t.Fatalf("want errInvalidOutput, got %v", err)
		}
		if len(sink.streams) != 0 || len(sink.snapshotCalls()) != 0 {
			t.Fatalf("double CR must not reach sink")
		}
	})

	t.Run("raw NUL rejected before opening or appending type stream", func(t *testing.T) {
		// Incomplete delta with NUL never opens typing stream.
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("type abc\x00def"); !errors.Is(err, errInvalidOutput) {
			t.Fatalf("want errInvalidOutput, got %v", err)
		}
		if len(sink.streams) != 0 || len(sink.snapshotCalls()) != 0 {
			t.Fatalf("NUL must not open sink")
		}

		// Subsequent delta with NUL on already-open stream closes it without appending NUL.
		sink2 := &fakeCommandSink{}
		r2 := newCommandReader(fakeParseCommand, sink2)
		if err := r2.feed("type abc"); err != nil {
			t.Fatal(err)
		}
		ts := sink2.streams[0]
		if err := r2.feed("\x00def"); !errors.Is(err, errInvalidOutput) {
			t.Fatalf("want errInvalidOutput, got %v", err)
		}
		chunks, end := drainTextStream(t, ts)
		if strings.Join(chunks, "") != "abc" || !errors.Is(end.Err, errInvalidOutput) {
			t.Fatalf("streamed=%q end=%+v", strings.Join(chunks, ""), end)
		}

		// Non-streamed complete with raw NUL or trailing bare CR is rejected.
		for _, bad := range []string{"type abc\x00def", "click 1 2\x00\n", "type abc\r"} {
			r3 := newCommandReader(fakeParseCommand, nil)
			if calls, err := r3.complete(bad); calls != nil || !errors.Is(err, errInvalidOutput) {
				t.Fatalf("%q: want (nil, errInvalidOutput), got (%+v, %v)", bad, calls, err)
			}
		}
	})

	t.Run("legitimate escaped newline and CRLF still preserved", func(t *testing.T) {
		sink := &fakeCommandSink{}
		r := newCommandReader(fakeParseCommand, sink)
		if err := r.feed("type abc\\"); err != nil {
			t.Fatal(err)
		}
		if err := r.feed("ndef\r"); err != nil {
			t.Fatal(err)
		}
		if err := r.feed("\n"); err != nil {
			t.Fatal(err)
		}
		calls, err := r.complete("type abc\\ndef\r\n")
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 || decodeTypeArg(t, calls[0].Args) != "abc\ndef" {
			t.Fatalf("calls=%+v", calls)
		}
		chunks, end := drainTextStream(t, sink.streams[0])
		if strings.Join(chunks, "") != "abc\ndef" || !end.More || end.Err != nil {
			t.Fatalf("streamed=%q end=%+v", strings.Join(chunks, ""), end)
		}
	})
}
