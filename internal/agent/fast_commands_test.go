package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/stream"
)

func TestParseFastCommandNoise(t *testing.T) {
	for _, line := range []string{"", "   ", "\t", "\r\n", "  \t  "} {
		ev, err := ParseFastCommand(line)
		if err != nil || ev.Kind != 0 || ev.Name != "" || ev.Args != nil {
			t.Errorf("%q = (%+v, %v), want zero event", line, ev, err)
		}
	}
}

func TestParseFastCommandRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		line  string
		name  string
		check func(t *testing.T, a Action)
	}{
		{
			line: "wait",
			name: "yield",
			check: func(t *testing.T, a Action) {
				if a.Op != "yield" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "escalate",
			name: "escalate",
			check: func(t *testing.T, a Action) {
				if a.Op != "escalate" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "done",
			name: "done",
			check: func(t *testing.T, a Action) {
				if a.Op != "done" || a.Text != "" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "done All set.",
			name: "done",
			check: func(t *testing.T, a Action) {
				if a.Op != "done" || a.Text != "All set." {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "say Which account?",
			name: "reply",
			check: func(t *testing.T, a Action) {
				if a.Op != "reply" || a.Text != "Which account?" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "click 500 300",
			name: "click",
			check: func(t *testing.T, a Action) {
				if a.Op != "click" || !a.Normalized || a.Label != "" || a.Icon != "" ||
					a.X == nil || *a.X != 500 || a.Y == nil || *a.Y != 300 ||
					a.GuessX != nil || a.GuessY != nil || a.Button != input.Left || a.Count != 1 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "click 500, 300 Save, and close",
			name: "click",
			check: func(t *testing.T, a Action) {
				if a.Op != "click" || !a.Normalized || a.Label != "Save, and close" ||
					a.X != nil || a.Y != nil || a.GuessX == nil || *a.GuessX != 500 || a.GuessY == nil || *a.GuessY != 300 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "click_icon 920.5 45.25 settings gear icon",
			name: "click_icon",
			check: func(t *testing.T, a Action) {
				if a.Op != "click" || !a.Normalized || a.Icon != "settings gear icon" || a.Label != "" ||
					a.X == nil || *a.X != 920.5 || a.Y == nil || *a.Y != 45.25 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "double_click 100 200",
			name: "click",
			check: func(t *testing.T, a Action) {
				if a.Op != "click" || !a.Normalized || a.Count != 2 || a.Button != input.Left || *a.X != 100 || *a.Y != 200 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "right_click 100,200 Inbox",
			name: "click",
			check: func(t *testing.T, a Action) {
				if a.Op != "click" || !a.Normalized || a.Button != input.Right || a.Count != 1 || a.Label != "Inbox" || *a.GuessX != 100 || *a.GuessY != 200 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "middle_click 10 20",
			name: "click",
			check: func(t *testing.T, a Action) {
				if a.Op != "click" || !a.Normalized || a.Button != input.Middle || a.Count != 1 || *a.X != 10 || *a.Y != 20 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "move 0 1000",
			name: "move",
			check: func(t *testing.T, a Action) {
				if a.Op != "move" || !a.Normalized || *a.X != 0 || *a.Y != 1000 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "drag 10 20 800 900",
			name: "drag",
			check: func(t *testing.T, a Action) {
				if a.Op != "drag" || !a.Normalized || *a.X != 10 || *a.Y != 20 || *a.EndX != 800 || *a.EndY != 900 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "scroll down",
			name: "scroll",
			check: func(t *testing.T, a Action) {
				if a.Op != "scroll" || !a.Normalized || a.DX != 0 || a.DY != 5 || a.X != nil || a.Y != nil {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "scroll up 8",
			name: "scroll",
			check: func(t *testing.T, a Action) {
				if a.Op != "scroll" || a.DX != 0 || a.DY != -8 || a.X != nil {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "scroll left 500 300",
			name: "scroll",
			check: func(t *testing.T, a Action) {
				if a.Op != "scroll" || a.DX != -5 || a.DY != 0 || a.X == nil || *a.X != 500 || *a.Y != 300 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "scroll right 12 600, 400",
			name: "scroll",
			check: func(t *testing.T, a Action) {
				if a.Op != "scroll" || a.DX != 12 || a.DY != 0 || a.X == nil || *a.X != 600 || *a.Y != 400 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: `type -flag\tvalue\nC:\\tmp`,
			name: "type",
			check: func(t *testing.T, a Action) {
				if a.Op != "type" || a.Text != "-flag\tvalue\nC:\\tmp" {
					t.Fatalf("got %q", a.Text)
				}
			},
		},
		{
			line: "type  leading and trailing ",
			name: "type",
			check: func(t *testing.T, a Action) {
				if a.Op != "type" || a.Text != " leading and trailing " {
					t.Fatalf("got %q", a.Text)
				}
			},
		},
		{
			line: "type  ",
			name: "type",
			check: func(t *testing.T, a Action) {
				if a.Op != "type" || a.Text != " " {
					t.Fatalf("got %q", a.Text)
				}
			},
		},
		{
			line: `type trailing\`,
			name: "type",
			check: func(t *testing.T, a Action) {
				if a.Op != "type" || a.Text != `trailing\` {
					t.Fatalf("got %q", a.Text)
				}
			},
		},
		{
			line: "key ctrl+shift+t",
			name: "key",
			check: func(t *testing.T, a Action) {
				if a.Op != "key" || a.Keys != "ctrl+shift+t" || a.Count != 0 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "copy line1\\nline2",
			name: "clipboard",
			check: func(t *testing.T, a Action) {
				if a.Op != "clipboard" || a.Text != "line1\nline2" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "copy  leading and trailing ",
			name: "clipboard",
			check: func(t *testing.T, a Action) {
				if a.Op != "clipboard" || a.Text != " leading and trailing " {
					t.Fatalf("got %q", a.Text)
				}
			},
		},
		{
			line: "clipboard  ",
			name: "clipboard",
			check: func(t *testing.T, a Action) {
				if a.Op != "clipboard" || a.Text != " " {
					t.Fatalf("got %q", a.Text)
				}
			},
		},
		{
			line: "launch Spotify",
			name: "launch",
			check: func(t *testing.T, a Action) {
				if a.Op != "launch" || a.App != "Spotify" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "open https://github.com/omacom/omarchy",
			name: "open_url",
			check: func(t *testing.T, a Action) {
				if a.Op != "open_url" || a.URL != "https://github.com/omacom/omarchy" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "new_window",
			name: "browser",
			check: func(t *testing.T, a Action) {
				if a.Op != "browser_new_window" || a.URL != "" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "new_window example.org",
			name: "browser",
			check: func(t *testing.T, a Action) {
				if a.Op != "browser_new_window" || a.URL != "example.org" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "nav https://mail.google.com",
			name: "browser",
			check: func(t *testing.T, a Action) {
				if a.Op != "browser_navigate" || a.URL != "https://mail.google.com" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "omarchy omarchy theme set tokyo-night",
			name: "omarchy",
			check: func(t *testing.T, a Action) {
				if a.Op != "omarchy" || a.Command != "theme set tokyo-night" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "shell ls -la",
			name: "shell",
			check: func(t *testing.T, a Action) {
				if a.Op != "shell" || a.Command != "ls -la" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "elements",
			name: "browser",
			check: func(t *testing.T, a Action) {
				if a.Op != "browser_elements" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "eval document.title",
			name: "browser",
			check: func(t *testing.T, a Action) {
				if a.Op != "browser_eval" || a.JS != "document.title" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "bclick 0",
			name: "browser",
			check: func(t *testing.T, a Action) {
				if a.Op != "browser_click" || a.Element == nil || *a.Element != 0 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: `btype 4 hello\nworld`,
			name: "browser",
			check: func(t *testing.T, a Action) {
				if a.Op != "browser_type" || a.Element == nil || *a.Element != 4 || a.Text != "hello\nworld" || a.Submit {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "btype 4  leading and trailing ",
			name: "browser",
			check: func(t *testing.T, a Action) {
				if a.Op != "browser_type" || a.Element == nil || *a.Element != 4 || a.Text != " leading and trailing " || a.Submit {
					t.Fatalf("got %+v %q", a, a.Text)
				}
			},
		},
		{
			line: "btype 4  ",
			name: "browser",
			check: func(t *testing.T, a Action) {
				if a.Op != "browser_type" || a.Element == nil || *a.Element != 4 || a.Text != " " || a.Submit {
					t.Fatalf("got %+v %q", a, a.Text)
				}
			},
		},
		{
			line: "bsubmit 7  search query ",
			name: "browser",
			check: func(t *testing.T, a Action) {
				if a.Op != "browser_type" || a.Element == nil || *a.Element != 7 || a.Text != " search query " || !a.Submit {
					t.Fatalf("got %+v %q", a, a.Text)
				}
			},
		},
		{
			line: "wait 290",
			name: "wait",
			check: func(t *testing.T, a Action) {
				if a.Op != "wait" || a.wait == nil || a.wait.mode != "time" || a.wait.max != 290*time.Millisecond {
					t.Fatalf("got %+v %+v", a, a.wait)
				}
			},
		},
		{
			line: "wait 15000ms",
			name: "wait",
			check: func(t *testing.T, a Action) {
				if a.Op != "wait" || a.wait == nil || a.wait.mode != "time" || a.wait.max != 15*time.Second {
					t.Fatalf("got %+v %+v", a, a.wait)
				}
			},
		},
		{
			line: "wait 3600000",
			name: "wait",
			check: func(t *testing.T, a Action) {
				if a.Op != "wait" || a.wait == nil || a.wait.mode != "time" || a.wait.max != time.Hour {
					t.Fatalf("got %+v %+v", a, a.wait)
				}
			},
		},
		{
			line: "hold key ctrl+shift 1500",
			name: "hold_key",
			check: func(t *testing.T, a Action) {
				if a.Op != "hold_key" || a.Keys != "ctrl+shift" || a.Ms != 1500 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "hold key w 30000ms",
			name: "hold_key",
			check: func(t *testing.T, a Action) {
				if a.Op != "hold_key" || a.Keys != "w" || a.Ms != 30000 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "hold button left 1",
			name: "hold_button",
			check: func(t *testing.T, a Action) {
				if a.Op != "hold_button" || a.Button != input.Left || a.Ms != 1 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "hold button RIGHT 250",
			name: "hold_button",
			check: func(t *testing.T, a Action) {
				if a.Op != "hold_button" || a.Button != input.Right || a.Ms != 250 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "hold button middle 30000",
			name: "hold_button",
			check: func(t *testing.T, a Action) {
				if a.Op != "hold_button" || a.Button != input.Middle || a.Ms != 30000 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "monitors",
			name: "monitors",
			check: func(t *testing.T, a Action) {
				if a.Op != "monitors" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "monitor DP-1",
			name: "monitor",
			check: func(t *testing.T, a Action) {
				if a.Op != "monitor" || a.Text != "DP-1" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "monitor left",
			name: "monitor",
			check: func(t *testing.T, a Action) {
				if a.Op != "monitor" || a.Text != "left" {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "draw line 0 0 1000 1000",
			name: "draw",
			check: func(t *testing.T, a Action) {
				if a.Op != "draw" || a.Text != "line" || !a.Normalized || *a.X != 0 || *a.Y != 0 || *a.EndX != 1000 || *a.EndY != 1000 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "draw arrow 10.5 20.5 300 400",
			name: "draw",
			check: func(t *testing.T, a Action) {
				if a.Op != "draw" || a.Text != "arrow" || !a.Normalized || *a.X != 10.5 || *a.Y != 20.5 || *a.EndX != 300 || *a.EndY != 400 {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "draw box 100 100 200 200",
			name: "draw",
			check: func(t *testing.T, a Action) {
				if a.Op != "draw" || a.Text != "box" || !a.Normalized {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "draw circle 250 250 500 500",
			name: "draw",
			check: func(t *testing.T, a Action) {
				if a.Op != "draw" || a.Text != "circle" || !a.Normalized {
					t.Fatalf("got %+v", a)
				}
			},
		},
		{
			line: "draw clear",
			name: "draw",
			check: func(t *testing.T, a Action) {
				if a.Op != "draw" || a.Text != "clear" || a.X != nil || a.EndX != nil {
					t.Fatalf("got %+v", a)
				}
			},
		},
	} {
		t.Run(tc.line, func(t *testing.T) {
			ev, err := ParseFastCommand(tc.line)
			if err != nil {
				t.Fatalf("ParseFastCommand(%q): %v", tc.line, err)
			}
			if ev.Kind != stream.EventToolCall || ev.Name != tc.name || ev.ID != "" {
				t.Fatalf("unexpected event: %+v", ev)
			}
			a, err := ParseStreamTool(ev.Name, ev.Args)
			if err != nil {
				t.Fatalf("ParseStreamTool(%q, %s): %v", ev.Name, ev.Args, err)
			}
			tc.check(t, a)
		})
	}
}

func TestParseFastCommandRejectsMalformed(t *testing.T) {
	bad := []string{
		"I will click the button.",
		"```",
		"```text",
		"# comment",
		"## heading",
		"---",
		"- ",
		"* ",
		"• ",
		"- click 500 300",
		"* key Return",
		"• done",
		"`click 500 300`",
		"click: 500 300",
		"click",
		"click 500",
		"click -1 500",
		"click 500 1000.01",
		"click NaN 500",
		"click Inf 500",
		"click 1e2 500",
		"click 1_00 500",
		"click 0x10 500",
		"click (500, 300)",
		"click 500 300.",
		"click .5 300",
		"click 500 300 " + strings.Repeat("a", 200),
		"click_icon 500 300",
		"click_icon -1 300 icon",
		"move 500 300 extra",
		"move 500 1001",
		"drag 1 2 3",
		"drag 1 2 3 4 5",
		"drag 1 2 3 1001",
		"scroll",
		"scroll sideways",
		"scroll down 0",
		"scroll down -5",
		"scroll down 51",
		"scroll down 3.5",
		"scroll down 3.5 500 300",
		"scroll down 5 500 1001",
		"scroll down 5 500 300 1",
		"type",
		"type ",
		"type hello\nworld",
		"key",
		"keys",
		"press",
		"key   ",
		"key bogus 5",
		"key ctrl+bogus 5",
		"key +ctrl 5",
		"key ++ 5",
		"key ctrl + bogus",
		"key ctrl + a 0",
		"key ctrl + a 101",
		"key ctrl + a 2 3",
		"key Right 0",
		"key Right -1",
		"key Right +0",
		"key Right +5",
		"key Shift+Left +5",
		"key Ctrl+a +5",
		"key Ctrl +12",
		"key Right 101",
		"key Right 99999999999999999999999",
		"key Right 1.5",
		"key Right 1.0",
		"key Right 1e2",
		"key Right 0x10",
		"key Right 1_0",
		"key Right 5x",
		"key Right extra",
		"key Right 2 3",
		"key Right 2 extra",
		"key Right 1 1",
		"keys Right 0",
		"press Right 101",
		"key + 0",
		"key ctrl++ 101",
		"key + 2 3",
		"copy",
		"copy ",
		"clipboard",
		"clipboard ",
		"say",
		"escalate now",
		"elements extra",
		"bclick",
		"bclick -1",
		"bclick 1.5",
		"bclick 1 2",
		"btype 1",
		"btype 1 ",
		"bsubmit 1",
		"bsubmit 1 ",
		"btype -1 hi",
		"btype 1.5 hi",
		"wait 0",
		"wait -100",
		"wait 1.5",
		"wait 5s",
		"wait 1m",
		"wait settled",
		"wait change",
		"wait text Done",
		"wait 3600001",
		"wait 500 600",
		"wait NaN",
		"hold",
		"hold key",
		"hold key w",
		"hold key w 0",
		"hold key w 30001",
		"hold key w -10",
		"hold key w 1.5",
		"hold key w 5s",
		"hold key w 500 extra",
		"hold button",
		"hold button side 500",
		"hold button left 0",
		"hold button left 30001",
		"hold button left 500 extra",
		"hold_key w 500",
		"hold_button left 500",
		"monitors extra",
		"monitor",
		"monitor DP-1 extra",
		"draw",
		"draw clear 1 2 3 4",
		"draw triangle 1 2 3 4",
		"draw line 1 2 3",
		"draw line 1 2 3 4 5",
		"draw line -1 2 3 4",
		"draw box 1 2 3 1001",
		"open javascript:alert(1)",
		"open file:///etc/passwd",
		"nav file:///etc/passwd",
		"new_window file:///etc/passwd",
		"omarchy theme set a; rm -rf /",
		"click 10 20\nclick 30 40",
		"type hello\x00world",
	}
	for _, line := range bad {
		if ev, err := ParseFastCommand(line); err == nil {
			t.Errorf("accepted malformed %q as %+v (%s)", line, ev, ev.Args)
		}
	}
}

func TestParseFastCommandKeyWireShape(t *testing.T) {
	for _, tc := range []struct {
		line      string
		wantArgs  string
		wantCombo string
		wantCount int
	}{
		{"key Right", `{"combo":"Right"}`, "Right", 0},
		{"keys super+space", `{"combo":"super+space"}`, "super+space", 0},
		{"keys ctrl+shift+t", `{"combo":"ctrl+shift+t"}`, "ctrl+shift+t", 0},
		{"press Escape", `{"combo":"Escape"}`, "Escape", 0},
		{"press Return", `{"combo":"Return"}`, "Return", 0},
		{"key +", `{"combo":"+"}`, "+", 0},
		{"key ctrl++", `{"combo":"ctrl++"}`, "ctrl++", 0},
		{"key ctrl + a", `{"combo":"ctrl + a"}`, "ctrl + a", 0},
		{"key ctrl+ a", `{"combo":"ctrl+ a"}`, "ctrl+ a", 0},
		{"key ctrl +a", `{"combo":"ctrl +a"}`, "ctrl +a", 0},
		{"key ctrl+ 1", `{"combo":"ctrl+ 1"}`, "ctrl+ 1", 0},
		{"key Ctrl +1", `{"combo":"Ctrl +1"}`, "Ctrl +1", 0},
		{"key Control +1", `{"combo":"Control +1"}`, "Control +1", 0},
		{"keys Ctrl +1", `{"combo":"Ctrl +1"}`, "Ctrl +1", 0},
		{"press Ctrl +1", `{"combo":"Ctrl +1"}`, "Ctrl +1", 0},
		{"key Super +2", `{"combo":"Super +2"}`, "Super +2", 0},
		{"key Alt +3", `{"combo":"Alt +3"}`, "Alt +3", 0},
		{"key Cmd +0", `{"combo":"Cmd +0"}`, "Cmd +0", 0},
		{"key Ctrl+Shift +1", `{"combo":"Ctrl+Shift +1"}`, "Ctrl+Shift +1", 0},
		{"key ctrl + shift + t", `{"combo":"ctrl + shift + t"}`, "ctrl + shift + t", 0},
		{"key Right 1", `{"combo":"Right"}`, "Right", 0},
		{"key Right 64", `{"combo":"Right","count":64}`, "Right", 64},
		{"key Shift+Left 12", `{"combo":"Shift+Left","count":12}`, "Shift+Left", 12},
		{"key BackSpace 100", `{"combo":"BackSpace","count":100}`, "BackSpace", 100},
		{"key + 5", `{"combo":"+","count":5}`, "+", 5},
		{"key ctrl++ 5", `{"combo":"ctrl++","count":5}`, "ctrl++", 5},
		{"keys Tab 4", `{"combo":"Tab","count":4}`, "Tab", 4},
		{"press Down 20", `{"combo":"Down","count":20}`, "Down", 20},
		{"key 5 3", `{"combo":"5","count":3}`, "5", 3},
		{"key super+code:10 2", `{"combo":"super+code:10","count":2}`, "super+code:10", 2},
		{"key ctrl + a 12", `{"combo":"ctrl + a","count":12}`, "ctrl + a", 12},
	} {
		ev, err := ParseFastCommand(tc.line)
		if err != nil {
			t.Fatalf("ParseFastCommand(%q): %v", tc.line, err)
		}
		if ev.Kind != stream.EventToolCall || ev.Name != "key" || ev.ID != "" {
			t.Fatalf("%q: unexpected event %+v", tc.line, ev)
		}
		if string(ev.Args) != tc.wantArgs {
			t.Fatalf("%q: wire args = %s, want %s", tc.line, ev.Args, tc.wantArgs)
		}
		a, err := ParseStreamTool(ev.Name, ev.Args)
		if err != nil {
			t.Fatalf("%q: ParseStreamTool(%s): %v", tc.line, ev.Args, err)
		}
		if a.Op != "key" || a.Keys != tc.wantCombo || a.Count != tc.wantCount {
			t.Fatalf("%q: decoded %+v, want combo=%q count=%d", tc.line, a, tc.wantCombo, tc.wantCount)
		}
	}
}

func TestParseStreamToolNewFastOpsRejectMalformed(t *testing.T) {
	for _, tc := range []struct{ name, args string }{
		{"yield", `{"last":true}`},
		{"yield", `{"extra":1}`},
		{"escalate", `{"last":true}`},
		{"monitors", `{"last":true}`},
		{"monitors", `{"name":"DP-1"}`},
		{"monitor", `{}`},
		{"monitor", `{"target":"a b"}`},
		{"move", `{"x":500}`},
		{"move", `{"x":-1,"y":500}`},
		{"clipboard", `{}`},
		{"clipboard", `{"text":""}`},
		{"hold_key", `{"combo":"w"}`},
		{"hold_key", `{"combo":"w","ms":0}`},
		{"hold_key", `{"combo":"w","ms":30001}`},
		{"hold_key", `{"combo":"w","ms":1.5}`},
		{"hold_key", `{"combo":"a b","ms":100}`},
		{"hold_button", `{"button":"side","ms":100}`},
		{"hold_button", `{"button":"left","ms":0}`},
		{"hold_button", `{"button":"left","ms":30001}`},
		{"draw", `{"shape":"clear","x1":0}`},
		{"draw", `{"shape":"polygon","x1":0,"y1":0,"x2":10,"y2":10}`},
		{"draw", `{"shape":"line","x1":0,"y1":0,"x2":10}`},
		{"draw", `{"shape":"box","x1":-1,"y1":0,"x2":10,"y2":10}`},
	} {
		if a, err := ParseStreamTool(tc.name, json.RawMessage(tc.args)); err == nil {
			t.Errorf("accepted %s(%s) as %+v", tc.name, tc.args, a)
		}
	}
}

func TestLocalFastCommand(t *testing.T) {
	apps := []App{
		{ID: "spotify.desktop", Name: "Spotify", WMClass: "spotify"},
		{ID: "chromium.desktop", Name: "Chromium", Exec: "chromium %U"},
	}
	for _, tc := range []struct {
		text    string
		ok      bool
		name    string
		wantOp  string
		wantArg string
	}{
		{"open spotify", true, "launch", "launch", "Spotify"},
		{"Launch Chromium.", true, "launch", "launch", "Chromium"},
		{"go to github.com", true, "open_url", "open_url", "github.com"},
		{"open example.com/Foo?code=AbC", true, "open_url", "open_url", "example.com/Foo?code=AbC"},
		{"go to GitHub.COM/Org/Repo/Pull/42?Tab=Files#Diff-AbC", true, "open_url", "open_url", "github.com/Org/Repo/Pull/42?Tab=Files#Diff-AbC"},
		{"open youtube dot com/Watch?v=dQw4w9WgXcQ", true, "open_url", "open_url", "youtube.com/Watch?v=dQw4w9WgXcQ"},
		{"open Example.COM", true, "open_url", "open_url", "example.com"},
		{"open youtube dot com", true, "open_url", "open_url", "youtube.com"},
		{"open YouTube", true, "open_url", "open_url", "youtube.com"},
		{"stop", false, "", "", ""},
		{"open spot", false, "", "", ""},
		{"open spotify and play jazz", false, "", "", ""},
		{"open zoom", false, "", "", ""},
		{"", false, "", "", ""},
	} {
		ev, ok := LocalFastCommand(tc.text, apps)
		if ok != tc.ok {
			t.Errorf("%q: ok=%t want %t (%+v)", tc.text, ok, tc.ok, ev)
			continue
		}
		if !ok {
			if ev.Kind != 0 {
				t.Errorf("%q: non-zero event on miss: %+v", tc.text, ev)
			}
			continue
		}
		if ev.Kind != stream.EventToolCall || ev.Name != tc.name || ev.ID != "" {
			t.Fatalf("%q: unexpected event %+v", tc.text, ev)
		}
		a, err := ParseStreamTool(ev.Name, ev.Args)
		if err != nil {
			t.Fatalf("%q: ParseStreamTool failed: %v", tc.text, err)
		}
		if a.Op != tc.wantOp || !a.last || a.App+a.URL != tc.wantArg {
			t.Errorf("%q: parsed %+v (last=%t), want op=%s arg=%s last=true", tc.text, a, a.last, tc.wantOp, tc.wantArg)
		}
	}
}

func TestCatalogFastPrompt(t *testing.T) {
	var nilCat *Catalog
	if nilCat.FastPrompt() != "" || nilCat.Prompt() != "" {
		t.Fatal("nil catalog should return empty prompt")
	}

	c, err := ParseCatalog([]byte(`{"commands":[
		{"route":"omarchy theme set","routes":["omarchy theme set","omarchy theme-set"],"group":"theme","summary":"Apply a theme. Long description.","args":"<name>"},
		{"route":"omarchy theme list","group":"theme","summary":"List installed themes"},
		{"route":"omarchy screenshot","group":"capture","summary":"Capture screen","args":"[region|window|output]\nextra line ignored"},
		{"route":"omarchy verbose","group":"misc","summary":"Huge args","args":"` + strings.Repeat("<arg> ", 15) + `"},
		{"route":"omarchy region set","group":"region","requires_sudo":true,"summary":"Sudo only"},
		{"route":"omarchy region private","group":"region","hidden":true,"summary":"Hidden"},
		{"route":"omarchy setup reset","group":"setup","routes":["omarchy setup reset","omarchy region wipe"],"summary":"Blocked"},
		{"route":"omarchy region wipe","group":"region","summary":"Colliding with blocked alias"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	got := c.FastPrompt()
	want := strings.Join([]string{
		"screenshot [region|window|output]",
		"theme list",
		"theme set <name>",
		"verbose",
	}, "\n")
	if got != want {
		t.Fatalf("FastPrompt() =\n%s\nwant:\n%s", got, want)
	}
	if len(got) >= len(c.Prompt()) {
		t.Errorf("FastPrompt (%d) should be more compact than Prompt (%d)", len(got), len(c.Prompt()))
	}
	for _, forbidden := range []string{"Apply a theme", "theme-set", "region set", "region private", "setup reset", "region wipe", "extra line ignored"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("FastPrompt leaked %q:\n%s", forbidden, got)
		}
	}
}

func TestFastLoopHistoryValidatesWithParseFastCommand(t *testing.T) {
	batch1 := []string{
		"click 10 20 Save",
		"double_click 30 40",
		"right_click 50 60 Menu",
		"middle_click 70 80",
		"click_icon 90 100 back arrow",
		"move 110 120",
		"drag 1 2.5 300 400",
		"scroll down 10 500 500",
		"key Right 66",
		"keys ctrl+shift+t",
		"press Return",
		"hold key w 500",
		"hold button left 250",
		"launch Firefox",
		"open https://example.com",
		"goto github.com",
		"elements",
		"bclick 5",
		`btype 5 hi\nthere   `,
		"bsubmit 6 search",
		"new_window https://example.com/new",
		"nav https://example.com/next",
		"navigate https://example.com/alias",
		"eval document.title",
		"omarchy theme list",
		"shell ls -la",
		`copy one\ntwo\tthree \\ four  `,
		"clipboard clip alias",
		"monitors",
		"draw line 1 2 3 4",
		"draw clear",
		`type hello\n\tworld \\ end`,
	}
	batch2 := []string{
		"wait 1500",
		"draw arrow 10 20 30 40",
		"draw box 5 6 7 8",
		"draw circle 50 60 70 80",
		"monitor DP-1",
	}
	batch3 := []string{
		"say All commands verified.",
	}
	batch4 := []string{
		"done Finished follow-up",
	}
	responses := [][]string{batch1, batch2, batch3, batch4}

	var mu sync.Mutex
	var capturedAssistant [][]string
	reqIdx := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var env struct {
			Input []json.RawMessage `json:"input"`
		}
		if err := json.Unmarshal(body, &env); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var assistant []string
		for _, raw := range env.Input {
			var m struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			}
			if json.Unmarshal(raw, &m) == nil && m.Role == "assistant" {
				assistant = append(assistant, m.Content)
			}
		}

		mu.Lock()
		capturedAssistant = append(capturedAssistant, assistant)
		idx := reqIdx
		reqIdx++
		mu.Unlock()

		var lines []string
		if idx < len(responses) {
			lines = responses[idx]
		} else {
			lines = []string{"done"}
		}
		text := strings.Join(lines, "\n") + "\n"
		id := fmt.Sprintf("resp_%d", idx+1)
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		writeEvt := func(v any) {
			b, _ := json.Marshal(v)
			fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		}
		writeEvt(map[string]any{
			"type":     "response.created",
			"response": map[string]any{"id": id},
		})
		writeEvt(map[string]any{
			"type":          "response.output_text.delta",
			"item_id":       "msg_" + id,
			"output_index":  0,
			"content_index": 0,
			"delta":         text,
		})
		writeEvt(map[string]any{
			"type": "response.completed",
			"response": map[string]any{
				"id":     id,
				"status": "completed",
				"output": []any{map[string]any{
					"id":     "msg_" + id,
					"type":   "message",
					"role":   "assistant",
					"status": "completed",
					"content": []any{map[string]any{
						"type": "output_text",
						"text": text,
					}},
				}},
			},
		})
	}))
	defer srv.Close()

	apps := []App{{ID: "spotify.desktop", Name: "Spotify", WMClass: "spotify"}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	mem := stream.NewMemory()
	sess, err := (stream.OpenAI{ResponsesURL: srv.URL}).Connect(ctx, stream.SessionConfig{
		APIKey:       "test-key",
		Model:        "gpt-5.4",
		SystemPrompt: "rules",
		Memory:       mem,
		ParseCommand: ParseFastCommand,
		LocalCommand: func(text string) (stream.Event, bool) {
			return LocalFastCommand(text, apps)
		},
	})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer sess.Close()

	waitNext := func() stream.Event {
		t.Helper()
		select {
		case ev, ok := <-sess.Events():
			if !ok {
				t.Fatal("session closed early")
			}
			return ev
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for session event")
			return stream.Event{}
		}
	}

	// Local commands (no original model line) archived into memory before model turns.
	for i, localTask := range []string{"open Spotify", "go to github.com/org/Repo"} {
		if err := sess.SendFrame(ctx, []byte(fmt.Sprintf("local-frame-%d", i))); err != nil {
			t.Fatal(err)
		}
		if err := sess.SendText(ctx, localTask); err != nil {
			t.Fatal(err)
		}
		for {
			ev := waitNext()
			switch ev.Kind {
			case stream.EventToolCall:
				if err := sess.SendToolResult(ctx, ev.ID, ev.Name, "ok", false); err != nil {
					t.Fatal(err)
				}
			case stream.EventTurnEnd:
				if ev.Final {
					goto nextLocal
				}
			case stream.EventError:
				t.Fatalf("local turn error: %v", ev.Err)
			}
		}
	nextLocal:
	}

	// Multi-step model turn exercising every command family, followed by a follow-up request.
	runTurn := func(task string, frameIdx int) {
		t.Helper()
		if err := sess.SendFrame(ctx, []byte(fmt.Sprintf("frame-%d", frameIdx))); err != nil {
			t.Fatal(err)
		}
		if err := sess.SendText(ctx, task); err != nil {
			t.Fatal(err)
		}
		n := frameIdx
		terminalAcked := false
		for {
			ev := waitNext()
			switch ev.Kind {
			case stream.EventToolCall:
				if ev.Typing != nil {
					for {
						_, end, err := ev.Typing.Next(ctx)
						if err != nil {
							t.Fatalf("typing Next: %v", err)
						}
						if end != nil {
							break
						}
					}
				}
				n++
				_ = sess.SendFrame(ctx, []byte(fmt.Sprintf("frame-%d", n)))
				if err := sess.SendToolResult(ctx, ev.ID, ev.Name, "ok", false); err != nil {
					t.Fatal(err)
				}
				if ev.Name == "reply" || ev.Name == "done" {
					terminalAcked = true
				}
			case stream.EventTurnEnd:
				if ev.Final || terminalAcked {
					return
				}
			case stream.EventError:
				t.Fatalf("turn %q error: %v", task, ev.Err)
			}
		}
	}

	runTurn("exercise all command families", 10)
	runTurn("follow up after archived history", 100)

	mu.Lock()
	defer mu.Unlock()
	if len(capturedAssistant) != 4 {
		t.Fatalf("captured %d requests, want 4", len(capturedAssistant))
	}

	// Final follow-up request must contain both archived local commands AND all 3 batches from the prior turn.
	finalAssistant := capturedAssistant[3]
	wantMessages := []string{
		"launch Spotify",
		"open github.com/org/Repo",
		strings.Join(batch1, "\n"),
		strings.Join(batch2, "\n"),
		strings.Join(batch3, "\n"),
	}
	if len(finalAssistant) != len(wantMessages) {
		t.Fatalf("final request assistant history count = %d, want %d:\n%#v", len(finalAssistant), len(wantMessages), finalAssistant)
	}
	for i, want := range wantMessages {
		if finalAssistant[i] != want {
			t.Errorf("assistant[%d] =\n%q\nwant:\n%q", i, finalAssistant[i], want)
		}
	}

	// Every single assistant history line across every request must parse cleanly with ParseFastCommand and never contain JSON.
	for rIdx, msgs := range capturedAssistant {
		for mIdx, msg := range msgs {
			for lIdx, line := range strings.Split(msg, "\n") {
				if strings.Contains(line, `{"`) {
					t.Errorf("req %d msg %d line %d contains JSON: %q", rIdx, mIdx, lIdx, line)
				}
				ev, err := ParseFastCommand(line)
				if err != nil || ev.Kind != stream.EventToolCall {
					t.Errorf("req %d msg %d line %d failed ParseFastCommand(%q): ev=%+v err=%v", rIdx, mIdx, lIdx, line, ev, err)
				}
			}
		}
	}
}
