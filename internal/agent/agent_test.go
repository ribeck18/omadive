package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/llm"
	"github.com/ribeck18/omadive/internal/screen"
)

func TestSplitArgs(t *testing.T) {
	got, err := splitArgs(`theme set "tokyo night" a\ b`)
	if err != nil || strings.Join(got, "|") != "theme|set|tokyo night|a b" {
		t.Fatalf("%v %q", err, got)
	}
	for _, bad := range []string{"theme set x; rm -rf ~", "a | b", "$(id)", "`id`", "a && b"} {
		if _, err := splitArgs(bad); err == nil {
			t.Fatalf("%q should be rejected", bad)
		}
	}
}

func TestCatalog(t *testing.T) {
	js := `{"commands":[
	 {"route":"omarchy theme set","group":"theme","summary":"Apply a theme. Long.","args":"<name>"},
	 {"route":"omarchy theme","group":"theme","summary":"Theme stuff"},
	 {"route":"omarchy update","group":"update","summary":"Update"},
	 {"route":"omarchy secret","group":"x","summary":"s","hidden":true},
	 {"route":"omarchy sudo thing","group":"x","summary":"s","requires_sudo":true}]}`
	c, err := ParseCatalog([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	if c.Len() != 2 {
		t.Fatalf("len %d", c.Len())
	}
	if argv, err := c.Resolve("theme set tokyo-night"); err != nil || len(argv) != 4 || argv[0] != "omarchy" {
		t.Fatalf("%v %v", argv, err)
	}
	if _, err := c.Resolve("omarchy update"); err == nil {
		t.Fatal("update should be refused")
	}
	if !strings.Contains(c.Prompt(), "theme set <name> — Apply a theme") {
		t.Fatalf("prompt: %s", c.Prompt())
	}
}

func TestLiveCatalogAndCheatsheet(t *testing.T) {
	if _, err := exec.LookPath("omarchy"); err != nil {
		t.Skip("not on Omarchy")
	}
	c, err := LoadCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if c.Len() < 50 {
		t.Fatalf("only %d commands", c.Len())
	}
	if _, err := c.Resolve("theme list"); err != nil {
		t.Fatal(err)
	}
	h, err := hypr.New()
	if err != nil {
		t.Skip("not in Hyprland")
	}
	binds, err := h.Binds()
	if err != nil {
		t.Fatal(err)
	}
	cs := Cheatsheet(binds)
	if !strings.Contains(cs, "SUPER") {
		t.Fatalf("cheatsheet: %s", cs)
	}
	sys := BuildSystem(cs, c.Prompt())
	t.Logf("catalog %d cmds, cheatsheet %d lines, system prompt %d chars (~%d tokens)",
		c.Len(), strings.Count(cs, "\n")+1, len(sys), len(sys)/4)
}

func TestFindAppAndLocal(t *testing.T) {
	apps := []App{
		{ID: "chromium.desktop", Name: "Chromium", Exec: "chromium %U"},
		{ID: "spotify.desktop", Name: "Spotify", WMClass: "spotify"},
		{ID: "org.gnome.Nautilus.desktop", Name: "Files", Generic: "File Manager"},
		{ID: "Alacritty.desktop", Name: "Alacritty", Keywords: []string{"terminal"}},
	}
	if a, s := FindApp(apps, "spotify"); a.Name != "Spotify" || s < 1 {
		t.Fatalf("%v %v", a, s)
	}
	if a, s := FindApp(apps, "file manager"); a.Name != "Files" || s < 0.6 {
		t.Fatalf("%v %v", a, s)
	}
	cases := []struct {
		in   string
		kind LocalKind
		op   string
		arg  string
	}{
		{"open spotify", LocalAction, "launch", "Spotify"},
		{"Launch Chromium.", LocalAction, "launch", "Chromium"},
		{"go to github.com", LocalAction, "open_url", "github.com"},
		{"open youtube dot com", LocalAction, "open_url", "youtube.com"},
		{"open YouTube", LocalAction, "open_url", "youtube.com"},
		{"stop", LocalStop, "", ""},
		{"open the settings for my wifi and connect", LocalNone, "", ""},
		{"open zoom", LocalNone, "", ""},
	}
	for _, c := range cases {
		k, a := MatchLocal(c.in, apps)
		if k != c.kind || a.Op != c.op || (a.App+a.URL) != c.arg {
			t.Errorf("%q: got %v %+v", c.in, k, a)
		}
	}
}

func TestLoadAppsLive(t *testing.T) {
	apps := LoadApps()
	if len(apps) == 0 {
		t.Skip("no desktop entries")
	}
	t.Logf("%d apps indexed", len(apps))
}

// ---- loop test with a fake OpenRouter and fake desktop ----

type fakePointer struct {
	mu   sync.Mutex
	x, y float64
}

func (f *fakePointer) MoveCursor(x, y float64) error {
	f.mu.Lock()
	f.x, f.y = x, y
	f.mu.Unlock()
	return nil
}
func (f *fakePointer) CursorPos() (float64, float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.x, f.y, nil
}

type fakeKeys struct {
	mu  sync.Mutex
	log []string
}

func (f *fakeKeys) rec(s string) error {
	f.mu.Lock()
	f.log = append(f.log, s)
	f.mu.Unlock()
	return nil
}
func (f *fakeKeys) Click(b input.Button, n int) error { return f.rec(fmt.Sprintf("click%d", n)) }
func (f *fakeKeys) Press(b input.Button) error        { return f.rec("press") }
func (f *fakeKeys) Release(b input.Button) error      { return f.rec("release") }
func (f *fakeKeys) Scroll(dx, dy int) error           { return f.rec(fmt.Sprintf("scroll%d", dy)) }
func (f *fakeKeys) Combo(c string) error              { return f.rec("combo " + c) }

func sse(w http.ResponseWriter, args string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fl := w.(http.Flusher)
	b, _ := json.Marshal(args)
	// stream the arguments in small pieces like a real model
	fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"act\",\"arguments\":\"\"}}]}}]}\n\n")
	s := string(b[1 : len(b)-1]) // JSON-escaped body without quotes
	for i := 0; i < len(s); i += 9 {
		end := i + 9
		if end > len(s) {
			end = len(s)
		}
		piece := s[i:end]
		for strings.HasSuffix(piece, `\`) && end < len(s) { // don't split escapes
			end++
			piece = s[i:end]
		}
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"%s\"}}]}}]}\n\n", piece)
		fl.Flush()
		i = end - 9
	}
	fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
}

func TestRunLoop(t *testing.T) {
	var mu sync.Mutex
	var reqs []llm.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req llm.Request
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		reqs = append(reqs, req)
		n := len(reqs)
		mu.Unlock()
		if req.Reasoning != nil && (req.Reasoning.Effort == "none" || (req.Reasoning.Enabled != nil && !*req.Reasoning.Enabled)) {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"message":"reasoning cannot be disabled for this model"}}`)
			return
		}
		switch n {
		case 3: // first accepted call (after "none" and enabled:false are rejected)
			sse(w, `{"actions":[{"op":"key","keys":"super+space"},{"op":"type","text":"spot"},{"op":"click","x":640,"y":360}],"done":false}`)
		default:
			sse(w, `{"actions":[],"say":"Done.","done":true}`)
		}
	}))
	defer srv.Close()

	ptr := &fakePointer{}
	keys := &fakeKeys{}
	var typed []string
	shots := 0
	ag := &Agent{
		LLM:      llm.New(srv.URL, "k"),
		Settings: Settings{Model: "fast", DeepModel: "deep", Reasoning: "none", MaxSteps: 5},
		Hands: &Hands{Pointer: ptr, Keys: keys,
			TypeText: func(ctx context.Context, s string) error { typed = append(typed, s); return nil },
			Run:      RunCommand, Start: func(string, ...string) error { return nil }},
		Shoot: func(ctx context.Context) (*screen.Shot, error) {
			shots++
			return &screen.Shot{JPEG: []byte{0xff, 0xd8}, Width: 1280, Height: 720, Hash: uint64(shots) * 0xF0F0F0,
				Monitor: hypr.Monitor{Width: 5120, Height: 2880, Scale: 2}, TakenAt: time.Now()}, nil
		},
	}
	ag.SetSystem("sys")
	var evMu sync.Mutex
	var events []Event
	ag.OnEvent = func(e Event) { evMu.Lock(); events = append(events, e); evMu.Unlock() }

	res, err := ag.Run(context.Background(), "open spotify", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Done || res.Say != "Done." || res.Steps != 2 {
		t.Fatalf("result %+v", res)
	}
	if strings.Join(keys.log, ",") != "combo super+space,click1" || len(typed) != 1 || typed[0] != "spot" {
		t.Fatalf("keys %v typed %v", keys.log, typed)
	}
	if x, y, _ := ptr.CursorPos(); x != 1280 || y != 720 { // 640,360 in a 1280px shot of a 2560-wide logical screen
		t.Fatalf("cursor %v,%v", x, y)
	}
	// reasoning fallback: first variant rejected, second remembered
	if len(reqs) != 4 || reqs[2].Reasoning == nil || reqs[2].Reasoning.Effort != "low" || reqs[3].Reasoning.Effort != "low" {
		t.Fatalf("requests: %d", len(reqs))
	}
	// second turn carries the tool result and a fresh screenshot; one image breakpoint
	last := reqs[3].Messages
	if last[len(last)-2].Role != "tool" || !strings.Contains(last[len(last)-2].Content.(string), "1. key: ok") {
		t.Fatalf("tool msg %+v", last[len(last)-2])
	}
	if reqs[3].Messages[0].Role != "system" {
		t.Fatal("system first")
	}
}

func TestCheatsheetIncludesPhysicalAndUndescribedKeysWithoutArguments(t *testing.T) {
	got := Cheatsheet([]hypr.Bind{
		{Keycode: 10, Modmask: 64, Description: "Workspace 1"},
		{Key: "X", Modmask: 65, Arg: "do-not-send"},
		{Key: "Y", Description: "Omadive stop"},
		{Key: "Z", Release: true},
		{Key: "switch:on:Lid Switch"},
	})
	if got != "SUPER+SHIFT+X — Reserved shortcut (no description)\nSUPER+code:10 — Workspace 1" {
		t.Fatal(got)
	}
}
