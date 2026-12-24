package agent

import (
	"strings"
	"testing"
	"time"
)

func TestBlindInputAfterContextSwitch(t *testing.T) {
	for _, tc := range []struct {
		name, lines string
		typed       string
		keys        int
		cut         bool
	}{
		{"next tab", "key Ctrl+Tab\ntype Danger\n", "", 1, true},
		{"other window", "key Alt+Tab\nkey Return\n", "", 1, true},
		{"workspace", "key Super+2\ntype Danger\n", "", 1, true},
		{"submit", "key Ctrl+Return\ntype Danger\n", "", 1, true},
		{"paste", "key Ctrl+Tab\nkey Ctrl+V\n", "", 1, true},
		{"moving focus is not enough", "key Ctrl+Tab\nkey Tab\ntype Danger\n", "", 2, true},

		{"switch only", "key Ctrl+Tab\nkey Ctrl+Tab\nkey Page_Down\n", "", 3, false},
		{"address bar", "key Ctrl+Tab\nkey Ctrl+L\ntype example.com\nkey Return\n", "example.com", 3, false},
		{"new tab", "key Ctrl+T\ntype example.com\nkey Return\n", "example.com", 2, false},
		{"launcher", "key Super+Space\ntype files\nkey Return\n", "files", 2, false},
		{"form", "key Tab\ntype Copper\nkey Tab\ntype Sky\nkey Return\n", "CopperSky", 3, false},
		{"plain return", "type one\nkey Return\ntype two\n", "onetwo", 1, false},
		{"multiline", "type one\\ntwo\\nthree\n", "one\ntwo\nthree", 0, false},
		{"long", strings.Repeat("key Right\n", 12), "", 12, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFastSpeechHarness(t, false)
			h.text <- "Use a predictable keyboard sequence"
			h.nextSSEReq(t).sendDeltas(tc.lines + "done\n")
			if tc.cut {
				// The skipped tail, done included, goes back for one more look.
				h.nextSSEReq(t).sendDeltas("type Safe\ndone\n")
				tc.typed += "Safe"
			}
			select {
			case <-h.doneCh:
			case <-h.requests:
				t.Fatal("asked for an extra look")
			case <-time.After(2 * time.Second):
				t.Fatal("stalled")
			}
			h.stop()
			if got := h.typedText(); got != tc.typed {
				t.Errorf("typed %q, want %q", got, tc.typed)
			}
			if got := h.keys.snapshot(); len(got) != tc.keys {
				t.Errorf("keys %v, want %d", got, tc.keys)
			}
		})
	}
}

func TestContextTracking(t *testing.T) {
	var b streamBatch
	b.trackContext(Action{Op: "browser_type", Submit: true})
	if !b.unseen || !blindInput(Action{Op: "browser_click"}) || !blindInput(Action{Op: "type"}) {
		t.Fatal("old elements or text allowed after a browser submit")
	}
	for _, a := range []Action{{Op: "click"}, {Op: "done"}, {Op: "open_url"}, {Op: "key", Keys: "ctrl+l"}} {
		if blindInput(a) {
			t.Errorf("%s %s blocked", a.Op, a.Keys)
		}
	}
	for _, a := range []Action{{Op: "open_url"}, {Op: "launch"}, {Op: "browser_navigate"}, {Op: "key", Keys: "Tab"}} {
		if b.trackContext(a); !b.unseen {
			t.Fatalf("%s made the focus predictable", a.Op)
		}
	}
	if got := failureReason(errContextChanged); got != "dependency-failed" {
		t.Errorf("reported as %s", got)
	}
	b.trackContext(Action{Op: "click"})
	if b.unseen {
		t.Fatal("still blocked after a checked click")
	}
}
