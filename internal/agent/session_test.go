package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/llm"
	"github.com/ribeck18/omadive/internal/screen"
)

func TestParseLine(t *testing.T) {
	cases := []struct {
		in   string
		kind lineKind
		line string // Action.Line() for actions
	}{
		{"click 640 312", lineAction, "click 640 312"},
		{"click 640, 312", lineAction, "click 640 312"},
		{"- double_click 1 2", lineAction, "double_click 1 2"},
		{"drag 1 2 3 4", lineAction, "drag 1 2 3 4"},
		{"type hello world", lineAction, "type hello world"},
		{`type line one\nline two`, lineAction, `type line one\nline two`},
		{"key ctrl+l", lineAction, "key ctrl+l"},
		{"open mail.google.com", lineAction, "open mail.google.com"},
		{"nav https://x.com/home", lineAction, "nav https://x.com/home"},
		{"launch Spotify", lineAction, "launch Spotify"},
		{"bsubmit 3 cats", lineAction, "bsubmit 3 cats"},
		{"elements", lineAction, "elements"},
		{"wait 400", lineAction, "wait 400"},
		{"scroll down 3 640 400", lineAction, "scroll down"},
		{"wait", lineWait, ""},
		{"done", lineDone, ""},
		{"say Which John?", lineSay, ""},
		{"escalate", lineEscalate, ""},
		{"```", lineNone, ""},
		{"", lineNone, ""},
		{"I'll open Gmail first.", lineBad, ""},
		{"click here", lineBad, ""},
	}
	for _, c := range cases {
		p := parseLine(c.in)
		if p.kind != c.kind {
			t.Errorf("%q: kind %v want %v (%s)", c.in, p.kind, c.kind, p.text)
			continue
		}
		if c.kind == lineAction && p.act.Line() != c.line {
			t.Errorf("%q: line %q want %q", c.in, p.act.Line(), c.line)
		}
	}
	if p := parseLine(`type a\nb`); p.act.Text != "a\nb" {
		t.Errorf("newline escape: %q", p.act.Text)
	}
	if p := parseLine("scroll down 3 640 400"); p.act.Amount != 3 || *p.act.X != 640 {
		t.Errorf("scroll %+v", p.act)
	}
}

func TestHeldWhileSpeaking(t *testing.T) {
	held := []string{"key Return", "key ctrl+Return", "key Ctrl+Enter", "key alt+F4", "key Shift+Ctrl+W", "key super+w",
		"key ctrl+s", "shell ls", "omarchy theme set x", `type hi\n`, "bsubmit 2 hi", "eval 1"}
	free := []string{"key ctrl+l", "key ctrl+shift+t", "key super+space", "type hi", "click 1 2", "open x.com", "btype 2 hi", "launch Spotify"}
	for _, l := range held {
		if !heldWhileSpeaking(parseLine(l).act) {
			t.Errorf("%q should wait for the final transcript", l)
		}
	}
	for _, l := range free {
		if heldWhileSpeaking(parseLine(l).act) {
			t.Errorf("%q should run while speaking", l)
		}
	}
}

func TestMatchLocalClause(t *testing.T) {
	apps := []App{{ID: "spotify.desktop", Name: "Spotify"}}
	cases := []struct {
		in    string
		final bool
		kind  LocalKind
		url   string
		whole bool
	}{
		{"Open up Gmail in Google Chrome and draft", false, LocalAction, "mail.google.com", false},
		{"Open up Gmail in Google Chrome", false, LocalNone, "", false}, // clause not finished yet
		{"Open up Gmail in Google Chrome.", true, LocalAction, "mail.google.com", true},
		{"go to github.com, then open the issues", false, LocalAction, "github.com", false},
		{"draft an email and send it", false, LocalNone, "", false},
		{"stop and then go", false, LocalNone, "", false},
	}
	for _, c := range cases {
		k, a, whole := matchLocalClause(c.in, c.final, apps)
		if k != c.kind || a.URL != c.url || (k == LocalAction && whole != c.whole) {
			t.Errorf("%q final=%v: %v %+v whole=%v", c.in, c.final, k, a, whole)
		}
	}
}

func sseText(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fl := w.(http.Flusher)
	for i := 0; i < len(text); i += 7 {
		piece, _ := json.Marshal(text[i:min(i+7, len(text))])
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%s}}]}\n\n", piece)
		fl.Flush()
		time.Sleep(2 * time.Millisecond)
	}
	fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
}

func lastUserText(req llm.Request) string {
	m := req.Messages[len(req.Messages)-1]
	parts, _ := json.Marshal(m.Content)
	return string(parts)
}

func TestLiveSessionActsWhileSpeaking(t *testing.T) {
	var mu sync.Mutex
	var reqs []llm.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req llm.Request
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		if req.MaxTokens == 1 { // prewarm
			sseText(w, "ok")
			return
		}
		u := lastUserText(req)
		switch {
		case strings.Contains(u, "Final request"):
			sseText(w, "type john.doe@example.com\nkey Tab\ndone\n")
		case strings.Contains(u, "draft an email") && !strings.Contains(u, "Results"):
			// Compose is safe now; sending is not, and must be held.
			sseText(w, "click 100 50\nkey ctrl+Return\n")
		default:
			sseText(w, "wait\n")
		}
	}))
	defer srv.Close()

	keys := &fakeKeys{}
	var typed []string
	var opened []string
	var execMu sync.Mutex
	shots := 0
	hands := &Hands{Pointer: &fakePointer{}, Keys: keys,
		TypeText: func(ctx context.Context, s string) error {
			execMu.Lock()
			typed = append(typed, s)
			execMu.Unlock()
			return nil
		},
		Run: execRunner,
		Start: func(name string, args ...string) error {
			execMu.Lock()
			opened = append(opened, name+" "+strings.Join(args, " "))
			execMu.Unlock()
			return nil
		}}
	ag := &Agent{
		LLM:      llm.New(srv.URL, "k"),
		Settings: Settings{Model: "fast", Reasoning: "none", MaxSteps: 10, Live: true},
		Hands:    hands,
		Shoot: func(ctx context.Context) (*screen.Shot, error) {
			// The screen shows how many things Omadive has done so far.
			keys.mu.Lock()
			n := len(keys.log)
			keys.mu.Unlock()
			execMu.Lock()
			n += len(typed) + len(opened)
			shots++
			execMu.Unlock()
			thumb := make([]byte, screen.ThumbW*screen.ThumbH)
			for i := 0; i < 40*(n+1) && i < len(thumb); i++ {
				thumb[screen.ThumbW+1+i%120+(i/120)*screen.ThumbW] = 200
			}
			return &screen.Shot{JPEG: []byte{0xff, 0xd8}, Width: 1280, Height: 720, Thumb: thumb,
				Monitor: hypr.Monitor{Width: 2560, Height: 1440, Scale: 1}, StartedAt: time.Now(), TakenAt: time.Now()}, nil
		},
	}
	ag.SetPrompts("", "")
	var evMu sync.Mutex
	var actions []string
	ag.OnEvent = func(e Event) {
		if e.Kind == "action" {
			evMu.Lock()
			actions = append(actions, e.Op+" "+e.Summary)
			evMu.Unlock()
		}
	}

	s := ag.StartLive(context.Background(), LiveOptions{Prewarm: true})
	partials := []string{
		"Open up Gmail",
		"Open up Gmail in Google Chrome",
		"Open up Gmail in Google Chrome and draft",
		"Open up Gmail in Google Chrome and draft an email",
		"Open up Gmail in Google Chrome and draft an email to John",
		"Open up Gmail in Google Chrome and draft an email to John Doe.",
	}
	var actedBeforeFinal []string
	for _, p := range partials {
		s.Hear(p, false)
		time.Sleep(250 * time.Millisecond)
	}
	evMu.Lock()
	actedBeforeFinal = append(actedBeforeFinal, actions...)
	evMu.Unlock()
	s.Hear(partials[len(partials)-1], true)
	res, err := s.Wait()
	if err != nil {
		t.Fatal(err)
	}
	tm := s.Timing()
	t.Logf("acted before final: %v", actedBeforeFinal)
	t.Logf("all actions: %v; timing: %s", actions, tm)
	if !res.Done {
		t.Fatalf("not done: %+v", res)
	}
	if len(actedBeforeFinal) < 2 || !strings.Contains(actedBeforeFinal[0], "mail.google.com") {
		t.Fatalf("expected Gmail (local) and Compose before the final transcript, got %v", actedBeforeFinal)
	}
	for _, a := range actions {
		if strings.Contains(a, "ctrl+Return") {
			t.Fatalf("send ran while the user was speaking: %v", actions)
		}
	}
	if len(typed) == 0 || typed[len(typed)-1] != "john.doe@example.com" {
		t.Fatalf("typed %v", typed)
	}
	mu.Lock()
	defer mu.Unlock()
	var sawHeld, sawLocal, sawWarm bool
	for _, r := range reqs {
		if r.MaxTokens == 1 {
			sawWarm = true
			continue
		}
		u := lastUserText(r)
		sawHeld = sawHeld || strings.Contains(u, "HELD until the user finishes speaking")
		sawLocal = sawLocal || strings.Contains(u, "Already done for you")
		if len(r.Tools) != 0 {
			t.Errorf("live ticks send no tools")
		}
	}
	if !sawHeld || !sawLocal || !sawWarm {
		t.Errorf("held=%v local=%v prewarm=%v", sawHeld, sawLocal, sawWarm)
	}
	if tm.FirstAction.IsZero() || !tm.FirstAction.Before(tm.Final) {
		t.Errorf("first action should precede the final transcript: %s", tm)
	}
}

// TestLiveSessionLocalOnly: a request that is one local action never calls
// the model (beyond the prewarm).
func TestLiveSessionLocalOnly(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		sseText(w, "done\n")
	}))
	defer srv.Close()
	ag := &Agent{
		LLM:      llm.New(srv.URL, "k"),
		Settings: Settings{Model: "fast", Live: true},
		Hands: &Hands{Pointer: &fakePointer{}, Keys: &fakeKeys{}, Run: execRunner,
			Start: func(string, ...string) error { return nil }},
		Shoot: func(ctx context.Context) (*screen.Shot, error) {
			return &screen.Shot{Width: 10, Height: 10, StartedAt: time.Now()}, nil
		},
	}
	ag.SetPrompts("", "")
	s := ag.StartLive(context.Background(), LiveOptions{})
	s.Hear("go to github.com", false)
	s.Hear("go to github.com", true)
	res, err := s.Wait()
	if err != nil || !res.Done || calls != 0 || !s.Timing().Local {
		t.Fatalf("res %+v err %v calls %d timing %s", res, err, calls, s.Timing())
	}
}

// TestLiveSessionTyped: a typed (already final) request.
func TestLiveSessionTyped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req llm.Request
		_ = json.NewDecoder(r.Body).Decode(&req)
		if strings.Contains(lastUserText(req), "Results") {
			sseText(w, "done\n")
			return
		}
		sseText(w, "key super+space\ntype spot\n")
	}))
	defer srv.Close()
	keys := &fakeKeys{}
	n := 0
	ag := &Agent{
		LLM:      llm.New(srv.URL, "k"),
		Settings: Settings{Model: "fast", Live: true},
		Hands: &Hands{Pointer: &fakePointer{}, Keys: keys, Run: execRunner,
			TypeText: func(context.Context, string) error { return nil },
			Start:    func(string, ...string) error { return nil }},
		Shoot: func(ctx context.Context) (*screen.Shot, error) {
			n++
			return &screen.Shot{Width: 10, Height: 10, Hash: uint64(n) * 0xFF00FF, StartedAt: time.Now()}, nil
		},
	}
	ag.SetPrompts("", "")
	s := ag.StartLive(context.Background(), LiveOptions{})
	s.Hear("find spotify in the launcher", true)
	res, err := s.Wait()
	if err != nil || !res.Done || strings.Join(keys.log, ",") != "combo super+space" {
		t.Fatalf("res %+v err %v keys %v", res, err, keys.log)
	}
	t.Logf("timing: %s", s.Timing())
}
