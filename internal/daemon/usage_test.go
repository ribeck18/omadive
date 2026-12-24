package daemon

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/stream"
)

const terra = "gpt-6.1-terra"

func billed(outcome, tier string, in, read, write, out int) stream.DecisionTiming {
	return stream.DecisionTiming{Outcome: outcome, Transport: "websocket", ServiceTier: tier, Effort: "low",
		InputTokens: &in, CachedTokens: &read, CacheWriteTokens: &write, OutputTokens: &out}
}

func nearUSD(t *testing.T, got, want float64) {
	t.Helper()
	if math.IsNaN(got) || math.Abs(got-want) > 1e-11 {
		t.Fatalf("got %.12f, want %.12f", got, want)
	}
}

func TestUsagePrices(t *testing.T) {
	for _, tc := range []struct {
		tier string
		in   int
		want float64
	}{
		{"default", 272000, .1 + .005 + .09 + .05},
		{"auto", 272000, .1 + .005 + .09 + .05},
		{"fast", 272000, 2 * (.1 + .005 + .09 + .05)},
		{"flex", 272000, .5 * (.1 + .005 + .09 + .05)},
		{"default", 272001, 2*(.100001+.005+.09) + 1.5*.05},
	} {
		now := time.Now()
		u := newUsageMeter(terra, now)
		u.decision(billed("completed", tc.tier, tc.in, 100000, 72000, 10000))
		s := u.report(now)
		if s.Incomplete || s.Tier != tc.tier || s.Effort != "low" || s.InputTokens != int64(tc.in) ||
			s.CachedTokens != 100000 || s.CacheWriteTokens != 72000 {
			t.Fatalf("%s: %+v", tc.tier, s)
		}
		nearUSD(t, s.SessionUSD, tc.want)
	}
}

func TestUsageCountsEveryChargeOnce(t *testing.T) {
	now := time.Now()
	u := newUsageMeter(terra, now)
	for _, transport := range []string{"local", "skipped"} {
		u.decision(stream.DecisionTiming{Outcome: "completed", Transport: transport})
	}
	preview := billed("completed", "default", 1000, 0, 0, 0)
	preview.Transport = "preview"
	late := func(cause string) stream.DecisionTiming {
		d := billed("drained", "default", 1000, 0, 0, 0)
		d.DrainCause = cause
		return d
	}
	waiting := func(outcome, cause string) stream.DecisionTiming {
		return stream.DecisionTiming{Outcome: outcome, Transport: "websocket", DrainCause: cause}
	}
	u.decision(billed("completed", "default", 1000, 0, 0, 0))
	u.decision(billed("prefill", "default", 1000, 0, 0, 0))
	u.decision(preview)
	u.decision(billed("cancelled", "default", 1000, 0, 0, 0))
	u.decision(billed("failed", "default", 1000, 0, 0, 0))
	u.decision(waiting("cancelled", "cancelled"))
	if s := u.report(now); !s.Incomplete || s.Missing != 1 {
		t.Fatalf("awaited charge not flagged: %+v", s)
	}
	u.decision(late("cancelled"))
	// The late charge can overtake the look it belongs to.
	u.decision(late("failed"))
	u.decision(waiting("retry", "failed"))
	s := u.report(now)
	if s.Incomplete || s.Missing != 0 || s.Decisions != 4 || s.InputTokens != 7000 {
		t.Fatalf("wrong accounting: %+v", s)
	}
	nearUSD(t, s.SessionUSD, .007)
	nearUSD(t, s.CanceledUSD, .002)
}

func TestUsageLabelsGaps(t *testing.T) {
	now := time.Now()
	u := newUsageMeter(terra, now)
	u.decision(billed("completed", "private", 100, 0, 0, 10))                  // unknown price
	u.decision(billed("completed", "default", 100, 90, 20, 0))                 // impossible parts
	u.decision(stream.DecisionTiming{Outcome: "cancelled", Transport: "http"}) // no usage will follow
	u.speech("gpt-transcribe", -1)
	u.speech("private", time.Minute)
	u.speech("gpt-live-transcribe", time.Minute)
	u.speech("gpt-transcribe", time.Minute)
	s := u.report(now)
	if s.Missing != 5 || !s.Incomplete || s.CachedTokens != 0 {
		t.Fatalf("gaps: %+v", s)
	}
	nearUSD(t, s.SpeechUSD, .0215)
	nearUSD(t, s.SessionUSD, .0215+.0001)

	other := newUsageMeter("other", now)
	if !other.report(now).Incomplete {
		t.Fatal("a model without prices must never look free")
	}
	other.decision(billed("completed", "default", 100, 0, 0, 0))
	if s := other.report(now); s.SessionUSD != 0 || s.InputTokens != 100 || s.Missing != 1 {
		t.Fatalf("unpriced model: %+v", s)
	}
}

func TestUsageFollowsTasks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.Default()
		cfg.Provider = "openai"
		d, p, _, _ := setupFastDirect(t, cfg)
		d.usage = newUsageMeter(cfg.ProviderModel(), time.Now())
		d.watchFastPointers = func(context.Context) (<-chan struct{}, int, int) { return make(chan struct{}), 1, 0 }
		if rep := d.handle(ipc.Request{Cmd: "live"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		s := p.list()[0]
		active := func(want float64) *ipc.Usage {
			t.Helper()
			u := d.snapshot().Usage
			if u.ActiveSeconds != want {
				t.Fatalf("active for %vs, want %v", u.ActiveSeconds, want)
			}
			return u
		}
		s.cfg.OnDecision(billed("prefill", "default", 1000, 0, 0, 0))
		time.Sleep(20 * time.Second)
		if u := active(0); u.ActivePerMin != 0 || u.SessionUSD == 0 {
			t.Fatalf("rate without a task: %+v", u)
		}
		if rep := d.handle(ipc.Request{Cmd: "ask", Text: "never-publish-this"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		look := billed("completed", "default", 1000, 0, 0, 0)
		look.Words = "never-publish-this"
		s.cfg.OnDecision(look)
		time.Sleep(5 * time.Second)
		u := active(5)
		nearUSD(t, u.ActivePerMin, .002*12)
		if b, err := json.Marshal(u); err != nil || strings.Contains(string(b), "never-publish") || u.SessionSeconds != 25 {
			t.Fatalf("report: %s, %v", b, err)
		}

		loop := &d.direct.current.loop
		loop.OnPause(true)
		time.Sleep(3 * time.Second)
		active(5)
		loop.OnPause(false)
		time.Sleep(5 * time.Second)
		loop.OnEvent(agent.Event{Kind: "done"})
		time.Sleep(time.Minute)
		// The final transcript of a task often arrives after its last action.
		s.cfg.OnSpeechUsage("gpt-transcribe", time.Minute)
		nearUSD(t, active(10).ActivePerMin, (.002+.0045)*6)

		loop.OnStream(stream.Event{Kind: stream.EventSpeechStart, ID: "a"})
		time.Sleep(2 * time.Second)
		d.handle(ipc.Request{Cmd: "stop"})
		synctest.Wait()
		time.Sleep(time.Minute)
		active(12)
	})
}

func TestStatusOmitsUsageWithoutAMeter(t *testing.T) {
	b, err := json.Marshal((&Daemon{}).snapshot())
	if err != nil || strings.Contains(string(b), `"usage"`) {
		t.Fatalf("unexpected usage: %s, %v", b, err)
	}
}
