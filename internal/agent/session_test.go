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
		{"new_window", lineAction, "new_window"},
		{"new_window example.org", lineAction, "new_window example.org"},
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

func TestMatchLocalClause(t *testing.T) {
	apps := []App{{ID: "spotify.desktop", Name: "Spotify"}, {ID: "gmail.desktop", Name: "Gmail"}}
	cases := []struct {
		in    string
		final bool
		kind  LocalKind
		url   string
		whole bool
	}{
		{"Open Spot", true, LocalNone, "", false}, // don't guess by app-name prefix
		{"Open up Gmail in Firefox and draft", false, LocalNone, "", false},
		{"Open up Gmail in Google Chrome.", true, LocalNone, "", false},
		{"Open up Gmail in the browser and draft", false, LocalAction, "mail.google.com", false},
		{"Open up Gmail in the browser", false, LocalNone, "", false}, // clause not finished yet
		{"Open up Gmail in the browser.", true, LocalAction, "mail.google.com", true},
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
			sseText(w, "click 100 50\n")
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
		Run: RunCommand,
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
		"Open up Gmail in the browser",
		"Open up Gmail in the browser and draft",
		"Open up Gmail in the browser and draft an email",
		"Open up Gmail in the browser and draft an email to John",
		"Open up Gmail in the browser and draft an email to John Doe.",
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
	if len(typed) == 0 || typed[len(typed)-1] != "john.doe@example.com" {
		t.Fatalf("typed %v", typed)
	}
	mu.Lock()
	defer mu.Unlock()
	var sawLocal, sawWarm bool
	for _, r := range reqs {
		if r.MaxTokens == 1 {
			sawWarm = true
			continue
		}
		u := lastUserText(r)
		sawLocal = sawLocal || strings.Contains(u, "Already done for you")
		if len(r.Tools) != 0 {
			t.Errorf("live ticks send no tools")
		}
	}
	if !sawLocal || !sawWarm {
		t.Errorf("local=%v prewarm=%v", sawLocal, sawWarm)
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
		Hands: &Hands{Pointer: &fakePointer{}, Keys: &fakeKeys{}, Run: RunCommand,
			Start: func(string, ...string) error { return nil }},
		Shoot: func(ctx context.Context) (*screen.Shot, error) {
			return &screen.Shot{Width: 10, Height: 10, StartedAt: time.Now()}, nil
		},
	}
	ag.SetPrompts("", "")
	s := ag.StartLive(context.Background(), LiveOptions{})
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
		Hands: &Hands{Pointer: &fakePointer{}, Keys: keys, Run: RunCommand,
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

// slowServer answers like a model with a fixed time to first token and
// tracks how many calls overlap.
type slowServer struct {
	mu       sync.Mutex
	reqs     []llm.Request
	inFlight int
	maxIn    int
}

func (s *slowServer) handler(delay time.Duration, answer func(user string) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req llm.Request
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		s.reqs = append(s.reqs, req)
		s.inFlight++
		s.maxIn = max(s.maxIn, s.inFlight)
		s.mu.Unlock()
		defer func() { s.mu.Lock(); s.inFlight--; s.mu.Unlock() }()
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
		sseText(w, answer(lastUserText(req)))
	})
}

func liveTestAgent(url string, keys *fakeKeys) *Agent {
	n := 0
	var mu sync.Mutex
	ag := &Agent{
		LLM:      llm.New(url, "k"),
		Settings: Settings{Model: "fast", Live: true, MaxSteps: 10},
		Hands: &Hands{Pointer: &fakePointer{}, Keys: keys, Run: RunCommand,
			TypeText: func(context.Context, string) error { return nil },
			Start:    func(string, ...string) error { return nil }},
		Shoot: func(ctx context.Context) (*screen.Shot, error) {
			keys.mu.Lock()
			acted := len(keys.log)
			keys.mu.Unlock()
			mu.Lock()
			n++
			mu.Unlock()
			thumb := make([]byte, screen.ThumbW*screen.ThumbH)
			for i := 0; i < acted*20; i++ {
				thumb[screen.ThumbW*3+3+i] = 255
			}
			return &screen.Shot{Width: 1280, Height: 720, Thumb: thumb,
				Monitor: hypr.Monitor{Width: 2560, Height: 1440, Scale: 1}, StartedAt: time.Now()}, nil
		},
	}
	ag.SetPrompts("", "")
	return ag
}

// TestLiveTicksOverlap: new words don't wait for a call in flight, and
// "wait" answers never enter the conversation.
func TestLiveTicksOverlap(t *testing.T) {
	ss := &slowServer{}
	srv := httptest.NewServer(ss.handler(600*time.Millisecond, func(u string) string {
		switch {
		case strings.Contains(u, "Results"):
			return "done\n"
		case strings.Contains(u, "first email"):
			return "click 100 200\ndone\n"
		}
		return "wait\n"
	}))
	defer srv.Close()
	keys := &fakeKeys{}
	ag := liveTestAgent(srv.URL, keys)
	s := ag.StartLive(context.Background(), LiveOptions{})
	t0 := time.Now()
	for _, p := range []string{"open the", "open the first", "open the first email", "open the first email please"} {
		s.Hear(p, false)
		time.Sleep(250 * time.Millisecond)
	}
	keys.mu.Lock()
	clickedBeforeFinal := len(keys.log) > 0
	keys.mu.Unlock()
	s.Hear("open the first email please", true)
	res, err := s.Wait()
	if err != nil || !res.Done {
		t.Fatalf("res %+v err %v", res, err)
	}
	tm := s.Timing()
	t.Logf("%s; max overlapping calls %d; clicked before final: %v; total %v", tm, ss.maxIn, clickedBeforeFinal, time.Since(t0).Round(time.Millisecond))
	if ss.maxIn < 2 {
		t.Errorf("calls never overlapped")
	}
	if ss.maxIn > 2 {
		t.Errorf("%d calls in flight at once", ss.maxIn)
	}
	if strings.Join(keys.log, ",") != "click1" {
		t.Fatalf("keys %v", keys.log)
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	for _, r := range ss.reqs {
		for _, m := range r.Messages {
			if m.Role == "assistant" && m.Content == "wait" {
				t.Fatalf("a wait answer entered the history")
			}
		}
	}
}

// TestLiveClaimIsExclusive: two calls in flight that both want to act; only
// the first one's commands run.
func TestLiveClaimIsExclusive(t *testing.T) {
	ss := &slowServer{}
	srv := httptest.NewServer(ss.handler(500*time.Millisecond, func(u string) string {
		if strings.Contains(u, "Results") || strings.Contains(u, "Final request") {
			return "done\n"
		}
		return "click 10 10\n"
	}))
	defer srv.Close()
	keys := &fakeKeys{}
	ag := liveTestAgent(srv.URL, keys)
	s := ag.StartLive(context.Background(), LiveOptions{})
	for _, p := range []string{"click on", "click on the", "click on the button", "click on the button now"} {
		s.Hear(p, false)
		time.Sleep(150 * time.Millisecond)
	}
	time.Sleep(900 * time.Millisecond)
	s.Hear("click on the button now", true)
	res, err := s.Wait()
	if err != nil || !res.Done {
		t.Fatalf("res %+v err %v", res, err)
	}
	t.Logf("%s; max overlapping %d", s.Timing(), ss.maxIn)
	if ss.maxIn < 2 {
		t.Errorf("calls never overlapped")
	}
	if len(keys.log) != 1 {
		t.Fatalf("expected one click, got %v", keys.log)
	}
}

// TestLiveWaitOnlyBetweenCommands: a reply's leading or trailing "wait MS"
// doesn't sleep; one between commands is capped.
func TestLiveWaitOnlyBetweenCommands(t *testing.T) {
	ss := &slowServer{}
	srv := httptest.NewServer(ss.handler(50*time.Millisecond, func(u string) string {
		if strings.Contains(u, "Results") {
			return "done\n"
		}
		return "wait 3000\nclick 10 10\nwait 5000\nclick 20 20\nwait 4000\n"
	}))
	defer srv.Close()
	keys := &fakeKeys{}
	ag := liveTestAgent(srv.URL, keys)
	s := ag.StartLive(context.Background(), LiveOptions{})
	t0 := time.Now()
	s.Hear("click the two buttons", true)
	res, err := s.Wait()
	if err != nil || !res.Done {
		t.Fatalf("res %+v err %v", res, err)
	}
	el := time.Since(t0)
	t.Logf("%s in %v", s.Timing(), el.Round(time.Millisecond))
	if len(keys.log) != 2 {
		t.Fatalf("keys %v", keys.log)
	}
	if el > 3*time.Second {
		t.Fatalf("took %v: waits not capped", el)
	}
}

func TestLiveFirstPartialAndSameLengthCorrection(t *testing.T) {
	// The first word alone must reach the model. A corrected word must
	// also reach it before the transcript grows or becomes final.
	first := make(chan struct{}, 1)
	srv := httptest.NewServer((&slowServer{}).handler(0, func(u string) string {
		if strings.Contains(u, "Wait") {
			first <- struct{}{}
			return "wait\n"
		}
		return "key ctrl+Return\ndone\n"
	}))
	defer srv.Close()
	keys := &fakeKeys{}
	ag := liveTestAgent(srv.URL, keys)
	acted := make(chan struct{}, 2)
	ag.OnEvent = func(e Event) {
		if e.Kind == "action" {
			acted <- struct{}{}
		}
	}
	s := ag.StartLive(t.Context(), LiveOptions{})
	s.Hear("Wait", false)
	select {
	case <-first:
	case <-time.After(2 * time.Second):
		t.Fatal("first partial did not reach the model")
	}
	s.Hear("Send", false)
	select {
	case <-acted:
	case <-time.After(2 * time.Second):
		t.Fatal("submission did not run on the corrected partial")
	}
	s.Hear("Send", true)
	res, err := s.Wait()
	if err != nil || !res.Done || strings.Join(keys.log, ",") != "combo ctrl+Return" {
		t.Fatalf("res %+v err %v keys %v", res, err, keys.log)
	}
}

func TestLiveFailedNavigationRecoversDespiteDone(t *testing.T) {
	srv := httptest.NewServer((&slowServer{}).handler(0, func(u string) string {
		if strings.Contains(u, "ERROR") {
			return "key ctrl+tab\nopen mail.google.com\ndone\n"
		}
		return "launch MissingApp\nkey Return\ndone\n"
	}))
	defer srv.Close()
	keys := &fakeKeys{}
	ag := liveTestAgent(srv.URL, keys)
	var opened []string
	ag.Hands.Start = func(name string, args ...string) error {
		opened = append(opened, name+" "+strings.Join(args, " "))
		return nil
	}
	s := ag.StartLive(t.Context(), LiveOptions{})
	s.Hear("show the inbox", true)
	res, err := s.Wait()
	if err != nil || !res.Done || strings.Join(keys.log, ",") != "combo ctrl+tab" ||
		strings.Join(opened, ",") != "xdg-open https://mail.google.com" {
		t.Fatalf("res %+v err %v keys %v launches %v", res, err, keys.log, opened)
	}
}

func TestClassicBrowserRecoveryAndDuplicate(t *testing.T) {
	var opened []string
	keys := &fakeKeys{}
	ag := liveTestAgent("", keys)
	var records []StreamTiming
	ag.OnTiming = func(tm StreamTiming) { records = append(records, tm) }
	ag.Hands.Start = func(name string, args ...string) error {
		opened = append(opened, name+" "+strings.Join(args, " "))
		return nil
	}
	d := newDesktopRequest(t.Context())
	defer d.cancel()
	for i, line := range []string{
		"omarchy launch browser app https://mail.google.com",
		"open mail.google.com",
		"nav https://mail.google.com/",
	} {
		if _, err := d.execClassic(t.Context(), ag, parseLine(line).act, nil, "open Gmail", uint64(2-i)); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(opened, ",") != "xdg-open https://mail.google.com" {
		t.Fatalf("expected one real destination, got %v", opened)
	}
	if len(records) != 3 || records[0].Replayed || !records[1].Replayed || !records[2].Replayed ||
		!records[0].Early || records[2].Early || records[0].Operation != "open_url" ||
		records[0].Arguments != records[2].Arguments || strings.Contains(records[0].Arguments, "google") {
		t.Fatalf("expected redacted destination and duplicate status, got %+v", records)
	}
}

func TestClassicUnlimitedRecoversPastOldLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req llm.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if strings.Contains(lastUserText(req), "Step 1.") {
			sse(w, `{"actions":[{"op":"click","x":"bad"},{"op":"key","keys":"Return"}],"done":true}`)
			return
		}
		if strings.Contains(lastUserText(req), "Step 26.") {
			sse(w, `{"actions":[{"op":"key","keys":"ctrl+tab"}],"done":true}`)
			return
		}
		sse(w, `{"actions":[{"op":"launch","app":"MissingApp"},{"op":"key","keys":"Return"}],"done":true}`)
	}))
	defer srv.Close()
	keys := &fakeKeys{}
	ag := liveTestAgent(srv.URL, keys)
	ag.Settings.MaxSteps = 0
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res, err := ag.Run(ctx, "switch tabs", nil)
	if err != nil || !res.Done || res.Steps != 26 || strings.Join(keys.log, ",") != "combo ctrl+tab" {
		t.Fatalf("res %+v err %v keys %v", res, err, keys.log)
	}
}
