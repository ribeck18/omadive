package stream

import (
	"context"
	"strings"
	"testing"
)

func TestOpenAIPreviewIsolated(t *testing.T) {
	p := newOpenAIPeer(t, SessionConfig{SystemPrompt: "desktop instructions", Tools: DesktopTools("openai", true)})
	p.must(p.SendText(p.ctx, "my task"))
	primary := p.next()
	v := p.Session.(Previewer)
	for _, tc := range []struct {
		tool   string
		cancel bool
	}{{"verify", false}, {"key", false}, {"verify", true}} {
		ctx, cancel := context.WithCancel(p.ctx)
		result := make(chan error, 1)
		go func() {
			args, err := v.Preview(ctx, PreviewRequest{Text: "target", Instructions: "check", JPEG: []byte("crop"), Tool: ToolDecl{Name: "verify"}})
			if err == nil && string(args) != `{"match":true}` {
				t.Error("bad match")
			}
			result <- err
		}()
		check := p.next()
		if !strings.Contains(check.body, "verify") || !strings.Contains(check.body, imageURL([]byte("crop"))) || strings.Contains(check.body, "my task") || strings.Contains(check.body, "desktop instructions") || !strings.Contains(check.body, `"tool_choice":"required"`) {
			t.Error("invalid preview")
		}
		if tc.cancel {
			cancel()
		}
		check.respond <- completedCall("v", tc.tool, `{"match":true}`)
		err := <-result
		cancel()
		if (err != nil) != (tc.tool != "verify" || tc.cancel) {
			t.Fatalf("preview error %v", err)
		}
	}
	if _, err := v.Preview(p.ctx, PreviewRequest{JPEG: make([]byte, 161<<10)}); err == nil {
		t.Fatal("oversized preview")
	}
	primary.respond <- emptyResponse
	p.event(EventTurnEnd)
}
