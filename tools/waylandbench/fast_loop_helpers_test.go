//go:build linux

package waylandbench

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/stream"
)

const (
	fastLoopTerraMinDelayMS     = 400
	fastLoopTerraMaxDelayMS     = 1600
	fastLoopTerraDefaultDelayMS = 900
	fastLoopTerraWarmup         = 1500 * time.Millisecond
	fastLoopTelemetryGrace      = 1500 * time.Millisecond
	fastLoopSessionDrain        = time.Second
	fastLoopMinPrefixTokens     = 1024
)

// Synthetic Omarchy cheatsheet, command catalog, and generic user preferences
// shared across fast-loop trials via stream.FastPrompt. Never reads host
// shortcuts or config and avoids fixture-specific hints while exceeding 1024
// tokens so explicit prompt caching can engage realistically.
const fastLoopSyntheticCheatsheet = `ALT+F4 — Close active window
ALT+TAB — Cycle recent windows in current workspace
PRINT — Capture full output screenshot
SHIFT+PRINT — Capture active window screenshot
SUPER+0 — Switch to workspace 10
SUPER+1 — Switch to workspace 1
SUPER+2 — Switch to workspace 2
SUPER+3 — Switch to workspace 3
SUPER+4 — Switch to workspace 4
SUPER+5 — Switch to workspace 5
SUPER+6 — Switch to workspace 6
SUPER+7 — Switch to workspace 7
SUPER+8 — Switch to workspace 8
SUPER+9 — Switch to workspace 9
SUPER+ALT+L — Lock desktop session
SUPER+ALT+N — Toggle notification center
SUPER+ALT+P — Open power menu
SUPER+B — Focus or launch primary web browser
SUPER+CTRL+H — Shrink active window horizontally
SUPER+CTRL+J — Grow active window vertically
SUPER+CTRL+K — Shrink active window vertically
SUPER+CTRL+L — Grow active window horizontally
SUPER+DOWN — Move window focus downward
SUPER+E — Open primary code editor
SUPER+F — Toggle fullscreen mode
SUPER+GRAVE — Toggle scratchpad workspace
SUPER+H — Move window focus left
SUPER+J — Move window focus down
SUPER+K — Move window focus up
SUPER+L — Move window focus right
SUPER+LEFT — Move window focus leftward
SUPER+P — Toggle pseudo-tiled layout
SUPER+RETURN — Launch terminal emulator
SUPER+RIGHT — Move window focus rightward
SUPER+S — Toggle split orientation
SUPER+SHIFT+0 — Move active window to workspace 10
SUPER+SHIFT+1 — Move active window to workspace 1
SUPER+SHIFT+2 — Move active window to workspace 2
SUPER+SHIFT+3 — Move active window to workspace 3
SUPER+SHIFT+4 — Move active window to workspace 4
SUPER+SHIFT+5 — Move active window to workspace 5
SUPER+SHIFT+6 — Move active window to workspace 6
SUPER+SHIFT+7 — Move active window to workspace 7
SUPER+SHIFT+8 — Move active window to workspace 8
SUPER+SHIFT+9 — Move active window to workspace 9
SUPER+SHIFT+B — Launch private web browser window
SUPER+SHIFT+C — Launch screen color picker
SUPER+SHIFT+E — Launch desktop mail client
SUPER+SHIFT+F — Launch graphical file manager
SUPER+SHIFT+GRAVE — Move active window to scratchpad
SUPER+SHIFT+H — Swap active window left
SUPER+SHIFT+J — Swap active window down
SUPER+SHIFT+K — Swap active window up
SUPER+SHIFT+L — Swap active window right
SUPER+SHIFT+M — Launch desktop music player
SUPER+SHIFT+N — Launch notes application
SUPER+SHIFT+R — Toggle screen recording
SUPER+SHIFT+S — Capture region screenshot
SUPER+SHIFT+V — Open clipboard history picker
SUPER+SPACE — Open application launcher
SUPER+T — Toggle tabbed window group
SUPER+TAB — Switch to next workspace
SUPER+UP — Move window focus upward
SUPER+V — Toggle floating window state
SUPER+W — Close active window
XF86AudioLowerVolume — Decrease volume by 5 percent
XF86AudioMicMute — Toggle microphone mute
XF86AudioMute — Toggle speaker mute
XF86AudioNext — Next media track
XF86AudioPlay — Play or pause media
XF86AudioPrev — Previous media track
XF86AudioRaiseVolume — Increase volume by 5 percent
XF86MonBrightnessDown — Decrease display brightness
XF86MonBrightnessUp — Increase display brightness`

const fastLoopSyntheticCatalog = `audio default <sink>
audio list
audio mute [toggle|on|off]
audio volume <percent|+N|-N>
bar hide
bar reload
bar show
battery status
bluetooth connect <device>
bluetooth disconnect <device>
bluetooth list
bluetooth toggle
clipboard clear
clipboard history
display arrangement
display list
display scale <output> <factor>
dock reload
dock toggle
font current
font list
font set <family>
idle status
idle toggle
keyboard layout list
keyboard layout set <layout>
launch browser [--new-window|--private] [url]
launch editor [path]
launch files [path]
launch terminal [dir]
lock
media next
media play-pause
media prev
media status
nightlight status
nightlight temp <kelvin>
nightlight toggle
notify clear
notify dnd [on|off|toggle]
notify history
power profile get
power profile set <performance|balanced|power-saver>
record start [region|output]
record status
record stop
region formats [locale]
screenshot [region|window|output]
theme current
theme list
theme set <name>
wallpaper list
wallpaper next
wallpaper set <name>
wifi list
wifi status
wifi toggle
workspace list`

const fastLoopSyntheticPrefs = `Default web browser is Chromium on the current workspace; keep existing tabs unless asked for a new window.
Primary webmail is Gmail, calendar is Google Calendar, and git repositories live on GitHub.
Use the terminal emulator for shell builds and the code editor for editing local project files.
Keep power profile on balanced and leave notification Do Not Disturb unchanged unless asked.`

func fastLoopSystemPrompt() string {
	return stream.FastPrompt(fastLoopSyntheticCheatsheet, fastLoopSyntheticCatalog, fastLoopSyntheticPrefs)
}

func estimateFastLoopTokens(s string) int {
	if s == "" {
		return 0
	}
	return max(len(strings.Fields(s)), (len(s)+3)/4)
}

type fastLoopTerraOptions struct {
	delay       time.Duration
	delaySource string
	fastMode    bool
	tierName    string
	tierSource  string
	warm        bool
	warmup      time.Duration
}

func tierLabel(fastMode bool) string {
	if fastMode {
		return "fast"
	}
	return "standard"
}

func parseFastLoopTerraOptions(getenv func(string) string, cfgFastMode bool) (fastLoopTerraOptions, error) {
	opts := fastLoopTerraOptions{
		delay:       fastLoopTerraDefaultDelayMS * time.Millisecond,
		delaySource: "default",
		fastMode:    cfgFastMode,
		tierName:    tierLabel(cfgFastMode),
		tierSource:  "config",
	}
	if raw := strings.TrimSpace(getenv("OMADIVE_FAST_TERRA_DELAY_MS")); raw != "" {
		ms, err := strconv.Atoi(raw)
		if err != nil || ms < fastLoopTerraMinDelayMS || ms > fastLoopTerraMaxDelayMS {
			return fastLoopTerraOptions{}, fmt.Errorf("OMADIVE_FAST_TERRA_DELAY_MS must be in [%d, %d], got %q",
				fastLoopTerraMinDelayMS, fastLoopTerraMaxDelayMS, raw)
		}
		opts.delay, opts.delaySource = time.Duration(ms)*time.Millisecond, "env"
	}
	if raw := strings.TrimSpace(getenv("OMADIVE_FAST_TERRA_TIER")); raw != "" {
		switch strings.ToLower(raw) {
		case "standard":
			opts.fastMode, opts.tierName, opts.tierSource = false, "standard", "env"
		case "fast":
			opts.fastMode, opts.tierName, opts.tierSource = true, "fast", "env"
		default:
			return fastLoopTerraOptions{}, fmt.Errorf("OMADIVE_FAST_TERRA_TIER must be standard or fast, got %q", raw)
		}
	}
	if raw := strings.TrimSpace(getenv("OMADIVE_FAST_TERRA_WARM")); raw != "" {
		switch strings.ToLower(raw) {
		case "0", "false":
			opts.warm, opts.warmup = false, 0
		case "1", "true":
			opts.warm, opts.warmup = true, fastLoopTerraWarmup
		default:
			return fastLoopTerraOptions{}, fmt.Errorf("OMADIVE_FAST_TERRA_WARM must be 0 or 1, got %q", raw)
		}
	}
	return opts, nil
}

func isUsageOnlyOutcome(outcome string) bool { return outcome == "prefill" || outcome == "drained" }

func formatOptInt(n *int) string {
	if n == nil || *n < 0 {
		return "n/a"
	}
	return strconv.Itoa(*n)
}

func displayField(s string) string {
	if strings.TrimSpace(s) == "" {
		return "n/a"
	}
	return s
}

func formatRoundClicks(clicks []roundClick) string {
	parts := make([]string, len(clicks))
	for i, c := range clicks {
		rect := "nil"
		if c.Rect != nil {
			rect = fmt.Sprintf("[%.0f,%.0f %.0fx%.0f]", c.Rect.Left, c.Rect.Top, c.Rect.Width, c.Rect.Height)
		}
		parts[i] = fmt.Sprintf("{id=%q trusted=%t hit=%t phase=%q pt=(%.1f,%.1f) rect=%s}",
			c.ID, c.Trusted, c.Hit, c.Phase, c.X, c.Y, rect)
	}
	return "[" + strings.Join(parts, " ") + "]"
}

type tokenSum struct{ sum, n int }

func (a *tokenSum) add(v *int) {
	if v != nil && *v >= 0 {
		a.sum += *v
		a.n++
	}
}

func (a tokenSum) String() string {
	if a.n == 0 {
		return "n/a"
	}
	return strconv.Itoa(a.sum)
}

type fastLoopTelemetryStats struct {
	decisions, usageOnly, completed, cancelled, failed, yields, cacheHits int
	primaryTier                                                           string
	observedTiers, transports                                             []string
	decisionFirst                                                         time.Duration
	in, out, cached, cacheWrite, reasoning, total                         tokenSum
	hasClick, hasTerm                                                     bool
}

func (s fastLoopTelemetryStats) complete() bool { return s.hasClick && s.hasTerm }

// fastLoopTelemetry tracks per-decision outcomes, tiers, transports, latency,
// and token sums. Usage-only rows ("prefill", "drained") contribute only to
// token sums and are excluded from decision count, attribution, limits, and latency.
type fastLoopTelemetry struct {
	mu                     sync.Mutex
	ready                  chan struct{}
	once                   sync.Once
	s                      fastLoopTelemetryStats
	anyFst, clkFst         time.Duration
	clkTier, cmpTier, tier string
}

func newFastLoopTelemetry() *fastLoopTelemetry {
	return &fastLoopTelemetry{ready: make(chan struct{})}
}

func (ft *fastLoopTelemetry) readyCh() <-chan struct{} { return ft.ready }

func (ft *fastLoopTelemetry) record(m stream.DecisionTiming) (decisions int, usageOnly bool, line string) {
	ft.mu.Lock()
	defer ft.mu.Unlock()

	ft.s.in.add(m.InputTokens)
	ft.s.out.add(m.OutputTokens)
	ft.s.cached.add(m.CachedTokens)
	ft.s.cacheWrite.add(m.CacheWriteTokens)
	ft.s.reasoning.add(m.ReasoningTokens)
	ft.s.total.add(m.TotalTokens)

	if isUsageOnlyOutcome(m.Outcome) {
		ft.s.usageOnly++
		line = fmt.Sprintf(
			"usage outcome=%s transport=%s depth=%d tier=%s effort=%s elapsed=%s in=%s out=%s cached=%s cache_write=%s reasoning=%s total=%s",
			m.Outcome, displayField(m.Transport), m.Depth, displayField(m.ServiceTier), displayField(m.Effort),
			m.Elapsed.Round(time.Millisecond), formatOptInt(m.InputTokens), formatOptInt(m.OutputTokens),
			formatOptInt(m.CachedTokens), formatOptInt(m.CacheWriteTokens), formatOptInt(m.ReasoningTokens), formatOptInt(m.TotalTokens),
		)
		return ft.s.decisions, true, line
	}

	ft.s.decisions++
	switch m.Outcome {
	case "completed":
		ft.s.completed++
	case "cancelled":
		ft.s.cancelled++
	case "failed":
		ft.s.failed++
	}
	if m.Dropped == "yield" || slices.Contains(m.Calls, "yield") {
		ft.s.yields++
	}
	if m.CachedTokens != nil && *m.CachedTokens > 0 {
		ft.s.cacheHits++
	}
	if m.Transport != "" && !slices.Contains(ft.s.transports, m.Transport) {
		ft.s.transports = append(ft.s.transports, m.Transport)
	}
	hasClick := slices.Contains(m.Calls, "click")
	if m.ServiceTier != "" {
		if !slices.Contains(ft.s.observedTiers, m.ServiceTier) {
			ft.s.observedTiers = append(ft.s.observedTiers, m.ServiceTier)
		}
		if ft.tier == "" || m.ServiceTier != "unspecified" {
			ft.tier = m.ServiceTier
		}
		if m.Outcome == "completed" && m.ServiceTier != "unspecified" {
			ft.cmpTier = m.ServiceTier
		}
		if hasClick && m.ServiceTier != "unspecified" {
			ft.clkTier = m.ServiceTier
		}
	}
	if m.Outcome == "completed" && m.First > 0 {
		if ft.anyFst == 0 {
			ft.anyFst = m.First
		}
		if hasClick && ft.clkFst == 0 {
			ft.clkFst = m.First
		}
	}
	if hasClick {
		ft.s.hasClick = true
	}
	if slices.Contains(m.Calls, "done") || slices.Contains(m.Calls, "reply") ||
		(m.Outcome == "completed" && len(m.Calls) == 0 && m.Dropped == "") {
		ft.s.hasTerm = true
	}
	if ft.s.complete() {
		ft.once.Do(func() { close(ft.ready) })
	}

	reason := m.Reason
	if reason == "" {
		reason = m.Dropped
	}
	line = fmt.Sprintf(
		"decision #%d outcome=%s reason=%q transport=%s depth=%d steered=%t tier=%s effort=%s elapsed=%s first=%s in=%s out=%s cached=%s cache_write=%s reasoning=%s total=%s calls=%v",
		ft.s.decisions, displayField(m.Outcome), reason, displayField(m.Transport),
		m.Depth, m.Steered, displayField(m.ServiceTier), displayField(m.Effort),
		m.Elapsed.Round(time.Millisecond), m.First.Round(time.Millisecond),
		formatOptInt(m.InputTokens), formatOptInt(m.OutputTokens), formatOptInt(m.CachedTokens),
		formatOptInt(m.CacheWriteTokens), formatOptInt(m.ReasoningTokens), formatOptInt(m.TotalTokens), m.Calls,
	)
	return ft.s.decisions, false, line
}

func (ft *fastLoopTelemetry) snapshot() fastLoopTelemetryStats {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	out := ft.s
	out.observedTiers = slices.Clone(ft.s.observedTiers)
	out.transports = slices.Clone(ft.s.transports)
	switch {
	case ft.clkTier != "":
		out.primaryTier = ft.clkTier
	case ft.cmpTier != "":
		out.primaryTier = ft.cmpTier
	default:
		out.primaryTier = ft.tier
	}
	if ft.clkFst > 0 {
		out.decisionFirst = ft.clkFst
	} else {
		out.decisionFirst = ft.anyFst
	}
	return out
}

func drainSessionEvents(events <-chan stream.Event, timeout time.Duration) {
	if events == nil || timeout <= 0 {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case _, ok := <-events:
			if !ok {
				return
			}
		case <-timer.C:
			return
		}
	}
}

func TestFastLoopTerraOptions(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	for _, cfgFast := range []bool{false, true} {
		opts, err := parseFastLoopTerraOptions(env(nil), cfgFast)
		if err != nil || opts.delay != 900*time.Millisecond || opts.fastMode != cfgFast || opts.tierSource != "config" || opts.warm || opts.warmup != 0 {
			t.Fatalf("defaults(cfgFast=%t) = %+v, %v", cfgFast, opts, err)
		}
	}
	opts, err := parseFastLoopTerraOptions(env(map[string]string{
		"OMADIVE_FAST_TERRA_DELAY_MS": "400",
		"OMADIVE_FAST_TERRA_TIER":     "fast",
		"OMADIVE_FAST_TERRA_WARM":     "1",
	}), false)
	if err != nil || opts.delay != 400*time.Millisecond || !opts.fastMode || opts.tierName != "fast" || opts.tierSource != "env" || !opts.warm || opts.warmup != fastLoopTerraWarmup {
		t.Fatalf("overrides = %+v, %v", opts, err)
	}
	opts, err = parseFastLoopTerraOptions(env(map[string]string{
		"OMADIVE_FAST_TERRA_DELAY_MS": "1600",
		"OMADIVE_FAST_TERRA_TIER":     "STANDARD",
		"OMADIVE_FAST_TERRA_WARM":     "0",
	}), true)
	if err != nil || opts.delay != 1600*time.Millisecond || opts.fastMode || opts.tierName != "standard" || opts.warm {
		t.Fatalf("upper bound = %+v, %v", opts, err)
	}
	for _, bad := range []map[string]string{
		{"OMADIVE_FAST_TERRA_DELAY_MS": "399"},
		{"OMADIVE_FAST_TERRA_DELAY_MS": "1601"},
		{"OMADIVE_FAST_TERRA_DELAY_MS": "900ms"},
		{"OMADIVE_FAST_TERRA_TIER": "priority"},
		{"OMADIVE_FAST_TERRA_WARM": "yes"},
	} {
		if got, err := parseFastLoopTerraOptions(env(bad), false); err == nil {
			t.Errorf("env %v: expected error, got %+v", bad, got)
		}
	}
}

func TestFastLoopSyntheticPrompt(t *testing.T) {
	p := fastLoopSystemPrompt()
	if p != fastLoopSystemPrompt() || !strings.HasPrefix(p, stream.FastPrompt("", "", "")) {
		t.Fatal("fastLoopSystemPrompt must be deterministic and extend stream.FastPrompt")
	}
	words, est := len(strings.Fields(p)), estimateFastLoopTokens(p)
	if words <= fastLoopMinPrefixTokens || est <= fastLoopMinPrefixTokens || len(p) < 5600 {
		t.Fatalf("prefix too small for >1024 tokens: chars=%d words=%d est=%d", len(p), words, est)
	}
	low := strings.ToLower(p)
	for _, forbidden := range []string{"strike", "arena round", "bright green", "opponent", "turn-bar", "fast_loop", "#target"} {
		if strings.Contains(low, forbidden) {
			t.Errorf("prefix must not tune to fixture: found %q", forbidden)
		}
	}
}

func TestFastLoopTelemetryUsageOnlyAndPostClick(t *testing.T) {
	ip := func(v int) *int { return &v }
	ft := newFastLoopTelemetry()

	// Usage-only prefill rows: tokens counted, excluded from count/limits/attribution/latency/ready.
	for i := range 2 {
		n, usageOnly, line := ft.record(stream.DecisionTiming{
			Outcome: "prefill", Transport: "websocket", ServiceTier: "fast", First: 50 * time.Millisecond,
			InputTokens: ip(750), OutputTokens: ip(0), CachedTokens: ip(0), CacheWriteTokens: ip(750), TotalTokens: ip(750),
			Calls: []string{"click", "done"},
		})
		if n != 0 || !usageOnly || !strings.HasPrefix(line, "usage outcome=prefill") {
			t.Fatalf("prefill #%d = (%d, %t, %q)", i, n, usageOnly, line)
		}
	}
	select {
	case <-ft.readyCh():
		t.Fatal("prefill must not close readyCh")
	default:
	}

	// Winning click+done decision.
	if n, usageOnly, line := ft.record(stream.DecisionTiming{
		Outcome: "completed", Transport: "websocket", ServiceTier: "default", Effort: "none",
		Elapsed: 200 * time.Millisecond, First: 140 * time.Millisecond,
		InputTokens: ip(1800), OutputTokens: ip(8), CachedTokens: ip(1500), CacheWriteTokens: ip(0), ReasoningTokens: ip(0), TotalTokens: ip(1808),
		Calls: []string{"click", "done"},
	}); n != 1 || usageOnly || !strings.Contains(line, "cached=1500") {
		t.Fatalf("click = (%d, %t, %q)", n, usageOnly, line)
	}
	select {
	case <-ft.readyCh():
	default:
		t.Fatal("readyCh should close after click+done decision")
	}

	// Late drained usage-only row + cancelled sibling must not affect count, tier, transport, or latency.
	if n, usageOnly, _ := ft.record(stream.DecisionTiming{
		Outcome: "drained", Transport: "http-fallback", ServiceTier: "fast", First: 30 * time.Millisecond,
		InputTokens: ip(1800), OutputTokens: ip(2), CachedTokens: ip(1500), TotalTokens: ip(1802),
	}); n != 1 || !usageOnly {
		t.Fatalf("drained = (%d, %t), want (1, true)", n, usageOnly)
	}
	ft.record(stream.DecisionTiming{Outcome: "cancelled", Reason: "another look won", ServiceTier: "unspecified"})

	snap := ft.snapshot()
	if snap.decisions != 2 || snap.usageOnly != 3 || snap.completed != 1 || snap.cancelled != 1 {
		t.Fatalf("counts = %+v", snap)
	}
	if snap.primaryTier != "default" || snap.decisionFirst != 140*time.Millisecond || snap.cacheHits != 1 {
		t.Fatalf("attribution/latency polluted: %+v", snap)
	}
	if !slices.Equal(snap.transports, []string{"websocket"}) || !slices.Equal(snap.observedTiers, []string{"default", "unspecified"}) {
		t.Fatalf("transports=%v observedTiers=%v", snap.transports, snap.observedTiers)
	}
	if snap.in.String() != "5100" || snap.out.String() != "10" || snap.cached.String() != "3000" || snap.cacheWrite.String() != "1500" || snap.total.String() != "5110" {
		t.Fatalf("token sums = %+v", snap)
	}

	ch := make(chan stream.Event)
	close(ch)
	drainSessionEvents(ch, time.Second)
	stalled := make(chan stream.Event)
	begin := time.Now()
	drainSessionEvents(stalled, 20*time.Millisecond)
	if time.Since(begin) > 250*time.Millisecond {
		t.Fatal("drainSessionEvents exceeded timeout")
	}
}
