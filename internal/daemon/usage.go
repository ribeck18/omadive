package daemon

import (
	"sync"
	"time"

	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/stream"
)

// usageMeter estimates what one daemon process has spent on OpenAI. It only
// adds numbers in memory and keeps no user content. Providers report with
// their session locked, so mu is a leaf. A nil meter ignores everything.
type usageMeter struct {
	mu     sync.Mutex
	terra  bool // the only model with known prices
	start  time.Time
	active bool // a task is running, as opposed to idle listening
	since  time.Time
	busy   time.Duration

	// Looks given up before the server billed them. Each is settled by one
	// "drained" report. The two can race, so this may briefly be negative.
	pending int
	totals  ipc.Usage
}

func newUsageMeter(model string, now time.Time) *usageMeter {
	return &usageMeter{terra: model == "gpt-6.1-terra", start: now}
}

func (u *usageMeter) setActive(active bool, now time.Time) {
	if u == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.active && !active {
		u.busy += now.Sub(u.since)
	} else if active && !u.active {
		u.since = now
	}
	u.active = active
}

// decision takes any report for OnDecision.
func (u *usageMeter) decision(d stream.DecisionTiming) {
	if u == nil || d.Transport == "skipped" || d.Transport == "local" {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	t := &u.totals
	drained := d.Outcome == "drained"
	if !drained && d.Outcome != "prefill" && d.Outcome != "retry" && d.Transport != "preview" {
		t.Decisions++
		if d.Outcome == "completed" {
			t.Effort, t.Tier = knownEffort(d.Effort), ""
			if tierRate(d.ServiceTier) > 0 {
				t.Tier = d.ServiceTier
			}
		}
	}
	if drained {
		u.pending--
	} else if d.DrainCause != "" && !d.HasUsage() {
		u.pending++
		return
	}

	in, inOK := tokens(d.InputTokens)
	out, outOK := tokens(d.OutputTokens)
	read, readOK := tokens(d.CachedTokens)
	write, writeOK := tokens(d.CacheWriteTokens)
	known := inOK && outOK && (in == 0 || readOK && writeOK)
	if read+write > in {
		read, write, known = 0, 0, false // they are part of the input
	}
	t.InputTokens += in
	t.CachedTokens += read
	t.CacheWriteTokens += write
	rate := tierRate(d.ServiceTier)
	if !u.terra {
		rate = 0
	}
	if !known || rate == 0 {
		t.Missing++
	}
	usd := rate * terraUSD(in, out, read, write)
	t.SessionUSD += usd
	if (drained || d.Outcome == "cancelled") && d.DrainCause != "failed" {
		t.CanceledUSD += usd
	}
}

// speech takes any report for OnSpeechUsage. A negative duration is unknown.
func (u *usageMeter) speech(model string, d time.Duration) {
	if u == nil {
		return
	}
	// https://developers.openai.com/api/docs/models/gpt-transcribe
	// https://developers.openai.com/api/docs/models/gpt-live-transcribe
	perMinute := map[string]float64{"gpt-transcribe": 0.0045, "gpt-live-transcribe": 0.017}[model]
	u.mu.Lock()
	defer u.mu.Unlock()
	if d < 0 || perMinute == 0 {
		u.totals.Missing++
		return
	}
	usd := d.Minutes() * perMinute
	u.totals.SpeechUSD += usd
	u.totals.SessionUSD += usd
}

// report spreads every charge over the time tasks were running. That includes
// warmups and usage that arrives after a task, since tasks are what caused
// them. There is no rate before the first task.
func (u *usageMeter) report(now time.Time) *ipc.Usage {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	s, busy := u.totals, u.busy
	if u.active {
		busy += now.Sub(u.since)
	}
	s.Missing += max(0, u.pending)
	s.Incomplete = s.Missing > 0 || !u.terra
	s.SessionSeconds, s.ActiveSeconds = now.Sub(u.start).Seconds(), busy.Seconds()
	if busy > 0 {
		s.ActivePerMin = s.SessionUSD / busy.Minutes()
	}
	return &s
}

func tokens(n *int) (int64, bool) {
	if n == nil || *n < 0 {
		return 0, false
	}
	return int64(*n), true
}

func knownEffort(s string) string {
	switch s {
	case "none", "minimal", "low", "medium", "high", "xhigh":
		return s
	}
	return ""
}

// tierRate is the price relative to standard processing, zero if unknown.
func tierRate(tier string) float64 {
	switch tier {
	case "auto", "default":
		return 1
	case "fast":
		return 2
	case "flex":
		return 0.5
	}
	return 0
}

// https://developers.openai.com/api/docs/models/gpt-6.1-terra
// Standard price per million tokens. Output includes reasoning. Cached reads
// and writes are part of the input. Long requests cost more throughout.
func terraUSD(in, out, read, write int64) float64 {
	input := float64(in-read-write) + 0.05*float64(read) + 1.25*float64(write)
	output := 5 * float64(out)
	if in > 272_000 {
		input, output = 2*input, 1.5*output
	}
	return (input + output) / 1e6
}
