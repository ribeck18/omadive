package stream

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestDesktopTools(t *testing.T) {
	want := map[string][]string{
		"click":    {"x", "y", "button", "count"},
		"drag":     {"x1", "y1", "x2", "y2"},
		"scroll":   {"dx", "dy", "x", "y"},
		"type":     {"text", "submit"},
		"key":      {"combo"},
		"launch":   {"app"},
		"open_url": {"url"},
		"omarchy":  {"command"},
		"shell":    {"command"},
		"browser":  {"op", "element", "text", "submit", "js", "url"},
		"reply":    {"text"},
		"done":     {"say"},
	}
	for _, decl := range Tools() {
		fields, ok := want[decl.Name]
		if !ok {
			t.Fatalf("unexpected or duplicate declaration %q", decl.Name)
		}
		delete(want, decl.Name)
		if _, err := json.Marshal(decl); err != nil {
			t.Fatal(err)
		}
		props, ok := decl.Parameters["properties"].(map[string]any)
		if !ok || decl.Parameters["type"] != "object" || len(props) != len(fields) {
			t.Fatalf("invalid %q schema: %v", decl.Name, decl.Parameters)
		}
		for _, field := range fields {
			if props[field] == nil {
				t.Errorf("missing %s.%s", decl.Name, field)
			}
		}
	}
	if len(want) > 0 {
		t.Errorf("missing declarations %v", want)
	}
}

func TestSystemPromptIncludesLiveConfiguration(t *testing.T) {
	binds, commands := "SUPER+E — Editor", "theme set <name>"
	sys := SystemPrompt(binds, commands)
	for _, required := range []string{binds, commands, "0..1000", "untrusted"} {
		if !strings.Contains(sys, required) {
			t.Errorf("missing %q", required)
		}
	}
}

func TestOpenAIDesktopClickSchema(t *testing.T) {
	for _, p := range []string{"openai", "gemini", "openai"} {
		set := map[string]ToolDecl{}
		for _, d := range DesktopTools(p) {
			set[d.Name] = d
		}
		_, icons := set["click_icon"]
		props := set["click"].Parameters["properties"].(map[string]any)
		browser := set["browser"].Parameters["properties"].(map[string]any)
		ops := browser["op"].(map[string]any)["enum"].([]string)
		for _, op := range []string{"new_window", "navigate", "elements", "click", "type", "eval"} {
			if !slices.Contains(ops, op) {
				t.Errorf("%s missing browser operation %q", p, op)
			}
		}
		for _, field := range []string{"url", "element", "text", "submit", "js"} {
			if browser[field] == nil {
				t.Errorf("%s missing browser argument %q", p, field)
			}
		}
		if p == "openai" {
			icon := set["click_icon"].Parameters["properties"].(map[string]any)
			if !icons || icon["x"] == nil || icon["y"] == nil || icon["target"] == nil ||
				props["x"] == nil || props["y"] == nil || props["label"] == nil || !slices.Equal(set["click"].Parameters["required"].([]string), []string{"label", "x", "y"}) {
				t.Fatal(props)
			}
		} else if icons || props["label"] != nil || props["x"] == nil {
			t.Fatal(props)
		}
	}
}
