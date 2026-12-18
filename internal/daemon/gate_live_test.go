package daemon

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/llm"
)

func TestWorthJudging(t *testing.T) {
	for text, want := range map[string]bool{
		"": false, "Yeah.": false, "Thank you.": false, "um": false, "Okay!": false,
		"stop": true, "open youtube": true, "go": false, "close this window": true,
	} {
		if got := worthJudging(text); got != want {
			t.Errorf("worthJudging(%q) = %v, want %v", text, got, want)
		}
	}
}

// TestGateLive asks the real decision model about phrases (costs ~$0.0001).
func TestGateLive(t *testing.T) {
	if os.Getenv("OMADIVE_LIVE_GATE") != "1" {
		t.Skip("set OMADIVE_LIVE_GATE=1 to call the OpenRouter decision model")
	}
	cfg := config.Default()
	key := cfg.ResolveAPIKey()
	if key == "" {
		t.Skip("no OpenRouter key")
	}
	h, _ := hypr.New()
	d := &Daemon{cfg: cfg, hypr: h, llm: llm.New(cfg.BaseURL, key), status: ipc.Status{State: "idle"}}
	cases := []struct {
		text string
		cmd  bool
	}{
		{"open youtube and play some lofi music", true},
		{"can you close this window", true},
		{"stop", true},
		{"make the volume a little louder", true},
		{"yeah I told him we'd be there by six", false},
		{"um so anyway the thing about the", false},
		{"and that's why you should always subscribe to the channel", false},
		{"did you eat already", false},
	}
	for _, c := range cases {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		res, err := d.llm.Decide(ctx, d.gateRequest(c.text, nil))
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		p, ok := res.Prob(gateQuestion)
		got := ok && p >= cfg.GateThreshold
		t.Logf("%.2f %4dms %-60q", p, res.Elapsed.Milliseconds(), c.text)
		if got != c.cmd {
			t.Errorf("%q: command=%v (p=%.2f), want %v", c.text, got, p, c.cmd)
		}
	}
}
