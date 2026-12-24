package stream

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// wantMarks checks the bytes sent: explicit-only caching, with breakpoints on
// exactly the messages that contain the given texts, in order.
func wantMarks(t *testing.T, raw string, texts ...string) {
	t.Helper()
	var v struct {
		Options map[string]string `json:"prompt_cache_options"`
		Input   []json.RawMessage
	}
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatal(err)
	}
	if v.Options["mode"] != "explicit" {
		t.Fatalf("automatic cache writes are on: %s", raw)
	}
	var marked []string
	for _, item := range v.Input {
		if strings.Contains(string(item), `"prompt_cache_breakpoint":{"mode":"explicit"}`) {
			marked = append(marked, string(item))
		}
	}
	if len(marked) != len(texts) {
		t.Fatalf("%d breakpoints, want %q: %s", len(marked), texts, raw)
	}
	for i, text := range texts {
		if !strings.Contains(marked[i], text) || strings.Contains(marked[i], "input_image") {
			t.Fatalf("breakpoint on %s, want %q", marked[i], text)
		}
	}
}

func TestFastCacheFullInput(t *testing.T) {
	s := newFastTestSession(t, SessionConfig{SystemPrompt: "rules"})
	for _, name := range []string{"one", "two", "three"} {
		s.memory.add(pastRequest{at: time.Now(), text: name, items: []any{
			userMessage(name+" step", ""), userMessage(name+" result", ""), map[string]string{"role": "assistant", "content": "ok"},
		}})
	}
	turn := &desktopTurn{id: "a", started: time.Now(), lastActionAt: time.Now()}
	turn.history = remember(nil, []any{map[string]string{"role": "assistant", "content": "key Tab"}, userMessage("current result", "")})
	marshal := func(revision uint64) string {
		d, _ := s.fastDecision(turn, &fastRound{asked: "click", revision: revision}, fastEffortLow, "nudge", []byte("new"))
		raw, err := json.Marshal(d.request)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	wantMarks(t, marshal(0), "rules", "two result", "three result", "current result")
	// The opening of a live caption holds the elapsed time.
	wantMarks(t, marshal(2), "rules", "two result", "three result")

	past, _ := s.memory.items()
	raw, _ := json.Marshal([]any{past, turn.history[0].items})
	if strings.Contains(string(raw), "prompt_cache_breakpoint") {
		t.Fatal("marked messages shared with other looks")
	}
	for _, req := range []responseRequest{
		newResponsesClient("", SessionConfig{}).request("legacy", "low", nil),
		func() responseRequest {
			req := newResponsesClient("", SessionConfig{Model: "other"}).request("", "none", nil)
			req.addFastPrefix("rules", s.memory)
			return req
		}(),
	} {
		if raw, _ := json.Marshal(req); strings.Contains(string(raw), "prompt_cache_options") {
			t.Fatalf("changed the caching of another request: %s", raw)
		}
	}
}

func TestFastCacheHTTPFallback(t *testing.T) {
	s := newFastTestSession(t, SessionConfig{SystemPrompt: "rules"})
	sent := make(chan string, 1)
	s.client = sseServer(t, func(send func(string), req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		sent <- string(b)
		send(completedWith("http", textMessageItem("key Tab")))
	})
	s.live = &liveResponses{ctx: s.ctx, ready: make(chan struct{})} // still connecting
	s.memory.add(pastRequest{at: time.Now(), text: "past"})
	turn := &desktopTurn{started: time.Now()}
	d, _ := s.fastDecision(turn, &fastRound{asked: "press tab"}, fastEffortNone, "", []byte("new"))
	d.sink = newCommandSink(wireCommandParser)
	if out, err := s.infer(s.ctx, turn, 0, d); err != nil || out.timing.Transport != "http-fallback" {
		t.Fatal(out.timing, err)
	}
	wantMarks(t, <-sent, "rules", "past")
}

func TestFastCacheLinkedInput(t *testing.T) {
	for _, mode := range []string{"lanes", "single"} {
		t.Run(mode, func(t *testing.T) {
			r := newLaneRig(t)
			r.w.lanes.unsupported.Store(mode == "single")
			req := r.s.client.request("", fastEffortNone, nil)
			req.addFastPrefix("rules", NewMemory())
			req.Input = append(req.Input, userMessage("first", imageURL([]byte("old"))))
			d := decision{request: req, sink: newCommandSink(wireCommandParser)}
			first := wireDecision(t, r.w, d)
			a := r.nextLook()
			wantMarks(t, a.raw, "rules")
			r.say(a.Stream, completedWith("parent", textMessageItem("key Tab")))
			got := <-first
			r.must(got.err)

			d.parent, d.sink = got.out.link, newCommandSink(wireCommandParser)
			d.parent.results = []any{userMessage("pressed Tab", "")}
			d.delta = []any{userMessage("status", imageURL([]byte("new")))}
			next := wireDecision(t, r.w, d)
			b := r.nextLook()
			if b.Previous != "parent" || !strings.Contains(b.raw, "status") {
				t.Fatalf("not linked: %s", b.raw)
			}
			wantMarks(t, b.raw, "pressed Tab")
			r.say(b.Stream, completedWith("child", textMessageItem("key Tab")))
			r.must((<-next).err)
			if raw, _ := json.Marshal(d.parent.results); strings.Contains(string(raw), "prompt_cache_breakpoint") {
				t.Fatal("marked results shared with other looks")
			}
		})
	}
}
