package stream

import (
	"encoding/json"
	"strings"
	"testing"
)

// The Terra benchmark must reject what production rejects. A private parser
// once accepted bullets, fences, comments and "name:" prefixes that
// agent.ParseFastCommand refuses, which would have scored malformed model
// output as valid.
func TestTerraBenchUsesStrictProductionParser(t *testing.T) {
	parse := (&terraPlainSink{}).commandParser()
	for _, line := range []string{
		"- click 10 10", "* done", "• done", "```", "```text", "# note",
		"click: 10 10", "wait: 500", "done:", "bogus",
		"click 10", "click 1001 5", "click -1 5", "click NaN 5", "click_icon 5 5",
		"move 1 2 3", "escalate now", "say", "type", "wait 0", "wait 3600001",
		"click 1 1\ndone", "click 1 1\r\ndone", "done\x00",
	} {
		if ev, err := parse(line); err == nil || ev.Name != "" {
			t.Errorf("accepted %q as %q %s", line, ev.Name, ev.Args)
		}
	}
	for _, blank := range []string{"", "   ", "\t"} {
		if ev, err := parse(blank); err != nil || ev.Name != "" {
			t.Errorf("blank %q = %q, %v", blank, ev.Name, err)
		}
	}
}

// Text a model dictates must reach the call exactly, never trimmed or
// reformatted by the benchmark.
func TestTerraBenchParserKeepsText(t *testing.T) {
	parse := (&terraPlainSink{}).commandParser()
	for line, want := range map[string]string{
		`type hello  world\n`:      `{"text":"hello  world\n"}`,
		`type a\tb`:                `{"text":"a\tb"}`,
		`type wrong-99\n`:          `{"text":"wrong-99\n"}`,
		"say two  spaces":          `{"text":"two  spaces"}`,
		"done all   set":           `{"say":"all   set"}`,
		"click 10 20 Save  draft":  `{"x":10,"y":20,"label":"Save  draft"}`,
		"click_icon 5 6 gear icon": `{"x":5,"y":6,"target":"gear icon"}`,
	} {
		ev, err := parse(line)
		if err != nil || ev.Kind != EventToolCall {
			t.Fatalf("%q: %+v, %v", line, ev, err)
		}
		var a, b map[string]any
		if json.Unmarshal(ev.Args, &a) != nil || json.Unmarshal([]byte(want), &b) != nil {
			t.Fatalf("%q: bad JSON %s", line, ev.Args)
		}
		if len(a) != len(b) {
			t.Fatalf("%q: args %s, want %s", line, ev.Args, want)
		}
		for k, v := range b {
			if a[k] != v {
				t.Fatalf("%q: args %s, want %s", line, ev.Args, want)
			}
		}
	}
	// Syntax production accepts stays accepted, including units the old copy
	// did not know.
	for _, line := range []string{"wait 500ms", "wait 500", "wait", "click 10,10", "DONE"} {
		if ev, err := parse(line); err != nil || ev.Name == "" {
			t.Errorf("%q: %q, %v", line, ev.Name, err)
		}
	}
}

// The same strictness must hold through the production command reader, which
// is how the benchmark reads a complete response.
func TestTerraBenchReaderRejectsMalformedOutput(t *testing.T) {
	good := "click 400 300\ntype hi  there\\n\ndone"
	r := newCommandReader((&terraPlainSink{}).commandParser(), &terraPlainSink{})
	calls, err := r.complete(good)
	if err != nil || len(calls) != 3 || calls[0].Name != "click" || calls[1].Name != "type" || calls[2].Name != "done" {
		t.Fatalf("good output: %+v, %v", calls, err)
	}
	if !strings.Contains(string(calls[1].Args), "hi  there") {
		t.Fatalf("typed text was altered: %s", calls[1].Args)
	}
	for _, bad := range []string{
		"```\nclick 400 300\n```", "- click 400 300\ndone", "click 400 300\n# next\ndone",
		"click 400 300\nclick: 1 2\ndone", "click 400\ndone",
	} {
		r := newCommandReader((&terraPlainSink{}).commandParser(), &terraPlainSink{})
		if calls, err := r.complete(bad); err == nil {
			t.Errorf("accepted %q as %+v", bad, calls)
		}
	}
}
