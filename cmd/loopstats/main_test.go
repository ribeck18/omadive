package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJournalPrefixesAndFullSummary(t *testing.T) {
	logData := strings.Join([]string{
		// Ignored lines (non-OpenAI, heard, listening, stopped, spoofed inside heard)
		`May 01 12:00:00 host omadive[123]: 2026/05/01 12:00:00 stream openai listening microphone=true devtools=true`,
		`May 01 12:00:01 host omadive[123]: stream openai heard id=h1 continues=false typed=false text="stream openai decision revision=0 outcome=completed elapsed=1ms calls=\"click\" in=9999"`,
		`May 01 12:00:01 host omadive[123]: stream gemini decision revision=0 outcome=completed elapsed=1ms calls="click"`,
		`2026/05/01 12:00:01 stream openai stopped reason=user`,
		`2026/05/01 12:00:01 note: stream openai decision revision=0 outcome=completed elapsed=1ms`,
		`May 01 12:00:01 host other[99]: error: stream openai tool="click" op=click success=true`,

		// Valid decision lines with varied journal / Go log prefixes
		`stream openai decision revision=1 outcome=completed reason="" transport=websocket elapsed=200ms first=120ms depth=1 steered=false tier=default effort=low planning=none calls="done" in=1000 out=20 cached=800 reasoning=0 total=1020 words="open"`,
		`2026/05/01 12:00:02 stream openai decision revision=2 outcome=completed reason="" transport=websocket elapsed=400ms first=250ms depth=1 steered=true tier=fast effort=low planning=none calls="" in=2000 out=40 cached=1000 cache_write=500 reasoning=16 total=2040 words="open docs"`,
		`May 01 12:00:03 host omadive[123]: 2026/05/01 12:00:03 stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=1s first=500ms depth=2 steered=false tier=fast effort=medium planning=used calls="click,wait" in=3000 out=60 cached=1500 cache-write=250 reasoning=32 total=3060 words="open docs now"`,
		`2026-05-01T12:00:04.123456-0700 host omadive[123]: stream openai decision revision=0 outcome=cancelled reason="typed" transport=websocket elapsed=300ms first=0s depth=2 steered=false tier=default effort=low planning=cancelled calls="" words="stop"`,
		`[  123.456789] host omadive[123]: 2026/05/01 12:00:05.654321 directlog.go:61: stream openai decision revision=0 outcome=canceled reason="stop" transport=websocket elapsed=100ms first=0s depth=0 steered=false tier= planning=none calls="" words=""`,
		`    MESSAGE=2026/05/01 12:00:06 stream openai decision revision=0 outcome=failed reason="http 500 secret" transport=http elapsed=1.5s first=0s depth=0 steered=false tier=unspecified effort=none planning=none calls="" words="retry"`,
		`Wed 2026-05-01 12:00:07 MDT host omadive[123]: stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=600ms first=300ms depth=1 steered=false tier=priority planning=none calls="done" words="all set"`,
		`1746122408.123456 host omadive[123]: stream openai decision revision=0 outcome=completed reason="yield" transport=websocket elapsed=500ms first=0s depth=1 steered=false tier=default effort=high planning=none calls="done" words="hmm"`,

		// Valid tool lines with varied prefixes and empty unquoted fields (method=, failure=)
		`May 01 12:00:03 host omadive[123]: 2026/05/01 12:00:03 stream openai tool="click" op=click args="label=deadbeef" capture-to-send=10ms frame-to-call=300ms exec=15.5ms success=true early=false method=ocr failure= duplicate=false speech-to-action=900ms during-speech=false after-speech=400ms`,
		`2026-05-01T12:00:04-0700 host omadive[123]: stream openai tool="click_icon" op=click args="icon" capture-to-send=20ms frame-to-call=500ms exec=25ms success=true early=true method=icon failure= duplicate=false speech-to-action=350ms during-speech=true wait=settled max=5s waited=1.2s ended=settled`,
		`2026/05/01 12:00:05 stream openai tool="wait" op=wait args="" capture-to-send=5ms frame-to-call=200ms exec=800ms success=true early=false method= failure= duplicate=false wait=change max=5s waited=800ms ended=changed`,
		`stream openai tool="shell" op=wait args="words=2" capture-to-send=8ms frame-to-call=250ms exec=500ms success=true early=false method= failure= duplicate=false wait=settled max=5s waited=500ms ended=settled`,
		`May 01 12:00:06 host omadive[123]: stream openai tool="click" op=click args="label=cafebabe" capture-to-send=12ms frame-to-call=400ms exec=40ms success=false early=false method=ocr failure=target-not-found duplicate=false after-speech=600ms`,
		`May 01 12:00:07 host omadive[123]: stream openai tool="click" op=click args="label=deadbeef" capture-to-send=15ms frame-to-call=350ms exec=500µs success=true early=false method= failure= duplicate=true`,
		`May 01 12:00:08 host omadive[123]: stream openai tool="browser" op=browser_click args="" capture-to-send=6ms frame-to-call=280ms exec=10ms success=true early=false method=cdp failure= duplicate=false`,
		`May 01 12:00:09 host omadive[123]: stream openai tool="key" op=key args="key" capture-to-send=4ms frame-to-call=180ms exec=2ms success=false early=true method= failure=cancelled duplicate=false`,
	}, "\n")

	s, err := summarize(strings.NewReader(logData))
	if err != nil {
		t.Fatalf("summarize failed: %v", err)
	}

	if s.decisions.total != 8 || s.decisions.terra != 8 || s.usageOnly.total != 0 {
		t.Fatalf("decisions.total=%d terra=%d usageOnly=%d, want 8/8/0", s.decisions.total, s.decisions.terra, s.usageOnly.total)
	}
	if s.decisions.completed != 5 || s.decisions.canceled != 2 || s.decisions.failed != 1 || s.decisions.otherOut != 0 {
		t.Fatalf("outcomes = completed:%d canceled:%d failed:%d other:%d, want 5/2/1/0",
			s.decisions.completed, s.decisions.canceled, s.decisions.failed, s.decisions.otherOut)
	}
	// Completed Terra: 1 actionable (click,wait), 3 yielded (rev=1 done, rev=2 empty, rev=0 reason=yield), 1 finalDone (rev=0 done).
	if s.decisions.terraActionable != 1 || s.decisions.yieldedLooks != 3 || s.decisions.finalDone != 1 {
		t.Fatalf("looks: actionable=%d yielded=%d finalDone=%d, want 1/3/1",
			s.decisions.terraActionable, s.decisions.yieldedLooks, s.decisions.finalDone)
	}
	// Only the completed actionable decision (click,wait) contributes to firstTerraActionable (500ms);
	// yields and final_done with non-zero first are excluded.
	if len(s.decisions.firstTerraActionable) != 1 || s.decisions.firstTerraActionable[0] != 500*time.Millisecond {
		t.Fatalf("firstTerraActionable = %v, want [500ms]", s.decisions.firstTerraActionable)
	}
	if s.decisions.tiers["default"] != 3 || s.decisions.tiers["fast"] != 2 || s.decisions.tiers["priority"] != 1 || s.decisions.tiers["unspecified"] != 1 || s.decisions.missingTier != 1 {
		t.Fatalf("tiers = %v, missing=%d", s.decisions.tiers, s.decisions.missingTier)
	}
	if s.decisions.efforts["low"] != 3 || s.decisions.efforts["medium"] != 1 || s.decisions.efforts["high"] != 1 || s.decisions.efforts["none"] != 1 || s.decisions.missingEffort != 2 {
		t.Fatalf("efforts = %v, missing=%d", s.decisions.efforts, s.decisions.missingEffort)
	}
	if s.decisions.transports["websocket"] != 7 || s.decisions.transports["http"] != 1 {
		t.Fatalf("transports = %v", s.decisions.transports)
	}
	if s.decisions.planning["none"] != 6 || s.decisions.planning["used"] != 1 || s.decisions.planning["cancelled"] != 1 || s.decisions.steered != 1 {
		t.Fatalf("planning = %v steered=%d", s.decisions.planning, s.decisions.steered)
	}
	if len(s.decisions.inTokens.values) != 3 || s.decisions.inTokens.sum != 6000 {
		t.Fatalf("inTokens = %+v, want n=3 sum=6000", s.decisions.inTokens)
	}
	if len(s.decisions.cacheWriteTokens.values) != 2 || s.decisions.cacheWriteTokens.sum != 750 {
		t.Fatalf("cacheWriteTokens = %+v, want n=2 sum=750", s.decisions.cacheWriteTokens)
	}
	if len(s.decisions.reasoningTokens.values) != 3 || s.decisions.reasoningTokens.sum != 48 {
		t.Fatalf("reasoningTokens = %+v, want n=3 sum=48", s.decisions.reasoningTokens)
	}

	if s.tools.total != 8 {
		t.Fatalf("tools.total = %d, want 8", s.tools.total)
	}
	if s.tools.succeeded != 6 || s.tools.failed != 2 || s.tools.duplicate != 1 || s.tools.early != 2 || s.tools.duringSpeech != 1 {
		t.Fatalf("tool outcomes = succ:%d fail:%d dup:%d early:%d during:%d, want 6/2/1/2/1",
			s.tools.succeeded, s.tools.failed, s.tools.duplicate, s.tools.early, s.tools.duringSpeech)
	}
	if s.tools.standaloneWaits != 2 || s.tools.clickWithWait != 1 || s.tools.timedWaits != 0 {
		t.Fatalf("waits: standalone=%d clickWithWait=%d timed=%d, want 2/1/0",
			s.tools.standaloneWaits, s.tools.clickWithWait, s.tools.timedWaits)
	}
	if s.tools.totalClicks != 5 || s.tools.actualClicks != 3 || s.tools.failedClicks != 1 || s.tools.duplicateClicks != 1 {
		t.Fatalf("clicks: total=%d actual=%d failed=%d dup=%d, want 5/3/1/1",
			s.tools.totalClicks, s.tools.actualClicks, s.tools.failedClicks, s.tools.duplicateClicks)
	}
	if s.tools.failures["target-not-found"] != 1 || s.tools.failures["cancelled"] != 1 {
		t.Fatalf("tool failures = %v", s.tools.failures)
	}

	var out bytes.Buffer
	if err := s.writeReport(&out); err != nil {
		t.Fatalf("writeReport failed: %v", err)
	}
	report := out.String()
	for _, want := range []string{
		"Lines: total=22 matched=16 (decisions=8 usage_only=0 tools=8)",
		"Decisions: total=8 (terra=8 local=0 preview=0)",
		"outcomes: completed=5 canceled=2 failed=1",
		"looks (terra completed): actionable=1 (wait_calls=1 wait_only=0) yielded=3 (bare_wait=0 dropped_yield=0) escalated=0 final_done=1",
		"usage-only (excluded from decisions): total=0 (drained=0 prefill=0)",
		"transport: http=1 websocket=7",
		"first (actionable >0ms):     n=1  p50=500.0ms  p95=500.0ms",
		"cache_write: n=2 (missing=6)  sum=750",
		"55.0% of paired in, n=3",
		"waits vs actual clicks: waits=3 (standalone=2, click_with_wait=1; timed=0) actual_clicks=3 (total_click_calls=5, failed=1, duplicate=1)",
		"wait_modes: change=1 settled=2",
		"wait_ended: changed=1 settled=2",
		"frame-to-call:",
		"capture-to-send:",
		"speech-to-action:",
		"after-speech:",
		"p50=",
		"p95=",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("report missing %q:\n%s", want, report)
		}
	}
	if strings.Contains(strings.ToLower(report), "appearance-to-click") {
		t.Fatalf("report must never mislabel frame-to-call as appearance-to-click:\n%s", report)
	}
	if strings.Contains(report, "http 500 secret") || strings.Contains(report, "open docs") || strings.Contains(report, "deadbeef") {
		t.Fatalf("report leaked free text/args/reason:\n%s", report)
	}
}

func TestDrainedAndPrefillUsageOnlyRows(t *testing.T) {
	t.Run("one cancelled plus drained and two completed equals 3 decisions", func(t *testing.T) {
		logData := strings.Join([]string{
			// Completed decision 1
			`stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=240ms first=170ms depth=1 steered=false tier=default effort=none planning=none in=1000 out=15 cached=800 total=1015 calls="click" words="click Save"`,
			// Cancelled WS sibling (no inline usage)
			`stream openai decision revision=0 outcome=cancelled reason="another look won" transport=websocket elapsed=150ms first=0s depth=1 steered=false tier= effort=none planning=none calls="" words="click Save"`,
			// Drained WS sibling completion (usage-only row from fast_socket.go)
			`stream openai decision revision=0 outcome=drained reason="" transport=websocket elapsed=410ms first=0s depth=1 steered=false tier=fast effort=low planning=none in=1000 out=12 cached=900 total=1012 calls="" words=""`,
			// Completed decision 2
			`stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=300ms first=210ms depth=2 steered=false tier=default effort=none planning=none in=1200 out=20 cached=1000 total=1220 calls="type" words="type hi"`,
		}, "\n")

		s, err := summarize(strings.NewReader(logData))
		if err != nil {
			t.Fatal(err)
		}

		// Must be 3 decisions, NOT 4.
		if s.decisions.total != 3 || s.decisions.terra != 3 {
			t.Fatalf("decisions.total=%d terra=%d, want 3/3", s.decisions.total, s.decisions.terra)
		}
		if s.decisions.completed != 2 || s.decisions.canceled != 1 || s.decisions.failed != 0 || s.decisions.otherOut != 0 {
			t.Fatalf("outcomes = %d/%d/%d/%d, want 2/1/0/0",
				s.decisions.completed, s.decisions.canceled, s.decisions.failed, s.decisions.otherOut)
		}
		if s.usageOnly.total != 1 || s.usageOnly.drained != 1 || s.usageOnly.prefill != 0 || s.usageOnly.drainedWithUsage != 1 {
			t.Fatalf("usageOnly = %+v, want total=1 drained=1 prefill=0 drainedWithUsage=1", s.usageOnly)
		}
		// Drained row must NOT pollute tier, effort, transport, or latency.
		if s.decisions.tiers["default"] != 2 || s.decisions.tiers["fast"] != 0 || s.decisions.missingTier != 1 {
			t.Fatalf("tiers polluted by drained row: %v missing=%d", s.decisions.tiers, s.decisions.missingTier)
		}
		if s.decisions.efforts["none"] != 3 || s.decisions.efforts["low"] != 0 {
			t.Fatalf("efforts polluted by drained row: %v", s.decisions.efforts)
		}
		if s.decisions.transports["websocket"] != 3 {
			t.Fatalf("transports polluted by drained row: %v", s.decisions.transports)
		}
		if len(s.decisions.elapsedTerraAll) != 3 || len(s.decisions.elapsedTerraCompleted) != 2 || len(s.decisions.firstTerraActionable) != 2 {
			t.Fatalf("timing counts polluted: all=%d completed=%d first=%d",
				len(s.decisions.elapsedTerraAll), len(s.decisions.elapsedTerraCompleted), len(s.decisions.firstTerraActionable))
		}
		// Token sums MUST retain drained row tokens (1000+1000+1200=3200, 15+12+20=47, 800+900+1000=2700, 1015+1012+1220=3247).
		if s.decisions.inTokens.sum != 3200 || s.decisions.inTokens.missing() != 0 {
			t.Fatalf("inTokens = sum:%d missing:%d, want 3200/0", s.decisions.inTokens.sum, s.decisions.inTokens.missing())
		}
		if s.decisions.outTokens.sum != 47 || s.decisions.cachedTokens.sum != 2700 || s.decisions.totalTokens.sum != 3247 {
			t.Fatalf("token sums = out:%d cached:%d total:%d, want 47/2700/3247",
				s.decisions.outTokens.sum, s.decisions.cachedTokens.sum, s.decisions.totalTokens.sum)
		}
		// Unreported optional token field (cache_write) still counts 3 missing decisions, not 4.
		if s.decisions.cacheWriteTokens.missing() != 3 {
			t.Fatalf("cacheWrite missing = %d, want 3", s.decisions.cacheWriteTokens.missing())
		}

		var out bytes.Buffer
		if err := s.writeReport(&out); err != nil {
			t.Fatal(err)
		}
		report := out.String()
		for _, want := range []string{
			"Lines: total=4 matched=4 (decisions=3 usage_only=1 tools=0)",
			"Decisions: total=3 (terra=3 local=0 preview=0)",
			"outcomes: completed=2 canceled=1 failed=0",
			"usage-only (excluded from decisions): total=1 (drained=1 prefill=0)",
			"tier (terra): default=2 missing=1",
			"effort (terra): none=3",
			"elapsed (terra all):         n=3  p50=240.0ms  p95=300.0ms",
			"elapsed (terra completed):   n=2  p50=240.0ms  p95=300.0ms",
			"first (actionable >0ms):     n=2  p50=170.0ms  p95=210.0ms",
			"in:          n=3 (missing=0)  sum=3200  p50=1000  p95=1200",
			"out:         n=3 (missing=0)  sum=47  p50=15  p95=20",
			"cached:      n=3 (missing=0)  sum=2700  p50=900  p95=1000  (84.4% of paired in, n=3)",
			"cache_write: n=0 (missing=3)  not present",
			"total:       n=3 (missing=0)  sum=3247  p50=1015  p95=1220",
			"sources (rows with usage): terra=2 preview=0 drained=1 prefill=0",
			"usage-only token sums: in=1000 out=12 cached=900 total=1012",
			"caveat: 1 canceled decision(s) without inline usage matched by 1 drained WS row(s);",
		} {
			if !strings.Contains(report, want) {
				t.Errorf("report missing %q:\n%s", want, report)
			}
		}
		if strings.Contains(report, "click Save") || strings.Contains(report, "type hi") || strings.Contains(report, "another look won") {
			t.Fatalf("report leaked transcript or reason:\n%s", report)
		}
	})

	t.Run("prefill outcome and dedicated prefill transport are usage-only", func(t *testing.T) {
		logData := strings.Join([]string{
			// Prefill via outcome=prefill on websocket (omits total, matching partial usage responses)
			`stream openai decision revision=0 outcome=prefill reason="" transport=websocket elapsed=180ms first=0s depth=1 steered=false tier=default effort=none planning=none in=1500 out=0 cached=1400 calls="" words=""`,
			// Prefill via dedicated transport=prefill (even if outcome=completed)
			`stream openai decision revision=0 outcome=completed reason="" transport=prefill elapsed=190ms first=0s depth=1 steered=false tier=fast effort=low planning=none in=1600 out=0 cached=1500 cache_write=100 calls="" words=""`,
			// Real decision
			`stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=250ms first=180ms depth=2 steered=false tier=default effort=none planning=none in=1700 out=25 cached=1600 total=1725 calls="click" words="click OK"`,
		}, "\n")

		s, err := summarize(strings.NewReader(logData))
		if err != nil {
			t.Fatal(err)
		}
		if s.decisions.total != 1 || s.usageOnly.total != 2 || s.usageOnly.prefill != 2 || s.usageOnly.drained != 0 {
			t.Fatalf("counts: decisions=%d usageOnly=%+v, want 1 / prefill=2", s.decisions.total, s.usageOnly)
		}
		if s.decisions.tiers["default"] != 1 || s.decisions.tiers["fast"] != 0 {
			t.Fatalf("tiers polluted by prefill: %v", s.decisions.tiers)
		}
		if s.decisions.inTokens.sum != 4800 || s.decisions.inTokens.missing() != 0 {
			t.Fatalf("inTokens = sum:%d missing:%d, want 4800/0", s.decisions.inTokens.sum, s.decisions.inTokens.missing())
		}
		// Total was omitted on both prefill rows -> missing=2 (never negative!).
		if s.decisions.totalTokens.sum != 1725 || s.decisions.totalTokens.missing() != 2 {
			t.Fatalf("totalTokens = sum:%d missing:%d, want 1725/2", s.decisions.totalTokens.sum, s.decisions.totalTokens.missing())
		}

		var out bytes.Buffer
		if err := s.writeReport(&out); err != nil {
			t.Fatal(err)
		}
		report := out.String()
		for _, want := range []string{
			"Decisions: total=1 (terra=1 local=0 preview=0)",
			"usage-only (excluded from decisions): total=2 (drained=0 prefill=2)",
			"in:          n=3 (missing=0)  sum=4800",
			"total:       n=1 (missing=2)  sum=1725",
			"usage-only token sums: in=3100 out=0 cached=2900 cache_write=100\n",
		} {
			if !strings.Contains(report, want) {
				t.Errorf("report missing %q:\n%s", want, report)
			}
		}
	})

	t.Run("unrecovered HTTP and WS cancellations and orphan drained row never go negative", func(t *testing.T) {
		logData := strings.Join([]string{
			// Canceled HTTP request (can never drain on WS)
			`stream openai decision revision=0 outcome=cancelled reason="typed" transport=http elapsed=120ms first=0s depth=1 steered=false tier= effort=none planning=none calls="" words="secret"`,
			// Two drained WS rows with zero canceled WS decisions in window (log truncated mid-turn)
			`stream openai decision revision=0 outcome=drained reason="cancelled look finished" transport=websocket elapsed=300ms first=0s depth=1 steered=false tier=default effort=none planning=none in=500 out=5 cached=400 calls="" words=""`,
			`stream openai decision revision=0 outcome=drained reason="" transport=websocket elapsed=310ms first=0s depth=1 steered=false tier=default effort=none planning=none in=600 out=6 cached=500 calls="" words=""`,
			// Completed decision
			`stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=200ms first=140ms depth=1 steered=false tier=default effort=none planning=none in=700 out=10 cached=600 total=710 calls="key" words="press tab"`,
		}, "\n")

		s, err := summarize(strings.NewReader(logData))
		if err != nil {
			t.Fatal(err)
		}
		if s.decisions.total != 2 || s.usageOnly.drained != 2 {
			t.Fatalf("decisions=%d drained=%d, want 2/2", s.decisions.total, s.usageOnly.drained)
		}
		// HTTP cancel is NOT offset by WS drained rows -> missing=1 for in/out/cached/total!
		if s.decisions.inTokens.missing() != 1 || s.decisions.inTokens.sum != 1800 {
			t.Fatalf("inTokens = sum:%d missing:%d, want 1800/1", s.decisions.inTokens.sum, s.decisions.inTokens.missing())
		}

		var out bytes.Buffer
		if err := s.writeReport(&out); err != nil {
			t.Fatal(err)
		}
		report := out.String()
		for _, want := range []string{
			"in:          n=3 (missing=1)  sum=1800",
			"caveat: 1 canceled decision(s) have unknown usage (canceled_without_usage=1, drained_with_usage=2, non_drainable_http_or_preview=1)",
			"caveat: 2 drained usage-only row(s) had no matching canceled decision in this log window",
		} {
			if !strings.Contains(report, want) {
				t.Errorf("report missing %q:\n%s", want, report)
			}
		}
	})

	t.Run("cancelled WS decision with inline usage is retained without false caveat", func(t *testing.T) {
		logData := strings.Join([]string{
			// Cancelled WS look whose server response finished right as it was abandoned (inline usage, omits total)
			`stream openai decision revision=0 outcome=cancelled reason="another look won" transport=websocket elapsed=210ms first=0s depth=1 steered=false tier=default effort=none planning=none in=1000 out=11 cached=900 calls="" words="click OK"`,
			// Completed decision
			`stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=230ms first=160ms depth=1 steered=false tier=default effort=none planning=none in=1100 out=14 cached=950 total=1114 calls="click" words="click OK"`,
		}, "\n")

		s, err := summarize(strings.NewReader(logData))
		if err != nil {
			t.Fatal(err)
		}
		if s.decisions.total != 2 || s.decisions.completed != 1 || s.decisions.canceled != 1 || s.decisions.canceledNoUsage != 0 {
			t.Fatalf("counts wrong: total=%d comp=%d canc=%d cancNoUse=%d",
				s.decisions.total, s.decisions.completed, s.decisions.canceled, s.decisions.canceledNoUsage)
		}
		if s.decisions.inTokens.sum != 2100 || s.decisions.inTokens.missing() != 0 {
			t.Fatalf("inTokens = sum:%d missing:%d, want 2100/0", s.decisions.inTokens.sum, s.decisions.inTokens.missing())
		}
		if s.decisions.totalTokens.sum != 1114 || s.decisions.totalTokens.missing() != 1 {
			t.Fatalf("totalTokens = sum:%d missing:%d, want 1114/1", s.decisions.totalTokens.sum, s.decisions.totalTokens.missing())
		}
		if len(s.decisions.firstTerraActionable) != 1 || s.decisions.firstTerraActionable[0] != 160*time.Millisecond {
			t.Fatalf("firstTerraActionable = %v, want [160ms]", s.decisions.firstTerraActionable)
		}
		var out bytes.Buffer
		if err := s.writeReport(&out); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "caveat:") {
			t.Fatalf("unexpected caveat when canceled decision carried inline usage:\n%s", out.String())
		}
	})
}

func TestExcludesLocalPreviewCanceledAndUsageOnlyFromTerraFirstCommand(t *testing.T) {
	logData := strings.Join([]string{
		// Local $0 fast-path (elapsed=0s, first=0s, no tier, no tokens)
		`stream openai decision revision=0 outcome=completed reason="" transport=local elapsed=0s first=0s depth=0 steered=false tier= effort=none planning=none calls="open_url" words="open github"`,
		// Preview completed (close-up verification, billable, effort=low)
		`stream openai decision revision=0 outcome=completed reason="" transport=preview elapsed=240ms first=0s depth=0 steered=false tier=default effort=low planning=none in=800 out=10 cached=0 reasoning=0 total=810 calls="verify" words=""`,
		// Preview cancelled (HTTP, unknown usage)
		`stream openai decision revision=0 outcome=cancelled reason="session ended" transport=preview elapsed=90ms first=0s depth=0 steered=false tier=unspecified effort=low planning=none calls="" words=""`,
		// Terra cancelled mid-stream WITH non-zero first (must NOT enter first actionable!)
		`stream openai decision revision=0 outcome=cancelled reason="step failed" transport=websocket elapsed=220ms first=95ms depth=1 steered=false tier=default effort=none planning=none calls="type" words="type draft"`,
		// Terra failed mid-stream WITH non-zero first (must NOT enter first actionable!)
		`stream openai decision revision=0 outcome=failed reason="stream error" transport=http-fallback elapsed=310ms first=60ms depth=1 steered=false tier=default effort=none planning=none calls="click" words="click send"`,
		// Usage-only drained row WITH elapsed and non-zero first/calls (must be completely excluded from decisions/latency!)
		`stream openai decision revision=0 outcome=drained reason="" transport=websocket elapsed=500ms first=50ms depth=1 steered=false tier=fast effort=low planning=none in=900 out=8 cached=700 total=908 calls="click" words=""`,
		// Usage-only prefill row (must be excluded from decisions/latency!)
		`stream openai decision revision=0 outcome=prefill reason="" transport=websocket elapsed=130ms first=30ms depth=1 steered=false tier=fast effort=low planning=none in=1100 out=0 cached=1000 total=1100 calls="" words=""`,
		// Terra completed bare-wait yield (non-actionable, even if first>0)
		`stream openai decision revision=0 outcome=completed reason="yield" transport=websocket elapsed=160ms first=70ms depth=1 steered=false tier=default effort=none planning=none in=1000 out=4 cached=800 total=1004 calls="yield" words="wait for ready"`,
		// Terra completed escalate (non-actionable, even if first>0)
		`stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=175ms first=85ms depth=1 steered=false tier=default effort=none planning=none in=1000 out=4 cached=800 total=1004 calls="escalate" words="hard step"`,
		// Terra completed final_done (non-actionable, even if first>0)
		`stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=190ms first=110ms depth=2 steered=false tier=default effort=low planning=none in=1000 out=4 cached=900 total=1004 calls="done" words="finish"`,
		// Terra completed actionable #1 (click)
		`stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=260ms first=180ms depth=2 steered=false tier=default effort=none planning=none in=1200 out=16 cached=1000 total=1216 calls="click" words="click ready"`,
		// Terra completed actionable #2 (timed wait)
		`stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=340ms first=220ms depth=2 steered=false tier=default effort=none planning=none in=1200 out=12 cached=1000 total=1212 calls="wait" words="wait 5 seconds"`,
	}, "\n")

	s, err := summarize(strings.NewReader(logData))
	if err != nil {
		t.Fatal(err)
	}

	if s.decisions.total != 10 || s.decisions.terra != 7 || s.decisions.local != 1 || s.decisions.preview != 2 || s.usageOnly.total != 2 {
		t.Fatalf("breakdown = total:%d terra:%d local:%d preview:%d usageOnly:%d, want 10/7/1/2/2",
			s.decisions.total, s.decisions.terra, s.decisions.local, s.decisions.preview, s.usageOnly.total)
	}
	if s.decisions.terraActionable != 2 || s.decisions.terraWaitCalls != 1 || s.decisions.yieldedLooks != 1 || s.decisions.bareWaitYields != 1 || s.decisions.escalatedLooks != 1 || s.decisions.finalDone != 1 {
		t.Fatalf("terra completed breakdown = actionable:%d waitCalls:%d yielded:%d bareWait:%d escalated:%d finalDone:%d, want 2/1/1/1/1/1",
			s.decisions.terraActionable, s.decisions.terraWaitCalls, s.decisions.yieldedLooks, s.decisions.bareWaitYields, s.decisions.escalatedLooks, s.decisions.finalDone)
	}
	if len(s.decisions.elapsedTerraAll) != 7 {
		t.Fatalf("elapsedTerraAll len = %d, want 7 (excluding local=0, preview, usage-only)", len(s.decisions.elapsedTerraAll))
	}
	if len(s.decisions.elapsedTerraCompleted) != 5 {
		t.Fatalf("elapsedTerraCompleted len = %d, want 5", len(s.decisions.elapsedTerraCompleted))
	}
	if len(s.decisions.elapsedTerraActionable) != 2 || len(s.decisions.firstTerraActionable) != 2 {
		t.Fatalf("actionable timing = elapsed:%v first:%v, want 2/2", s.decisions.elapsedTerraActionable, s.decisions.firstTerraActionable)
	}
	if len(s.decisions.elapsedPreviewCompleted) != 1 || s.decisions.elapsedPreviewCompleted[0] != 240*time.Millisecond {
		t.Fatalf("elapsedPreviewCompleted = %v, want [240ms]", s.decisions.elapsedPreviewCompleted)
	}
	// Terra effort only has 6 none + 1 low (preview's 2 low and drained/prefill's low and local's none are excluded).
	if s.decisions.efforts["none"] != 6 || s.decisions.efforts["low"] != 1 {
		t.Fatalf("terra efforts = %v, want none=6 low=1", s.decisions.efforts)
	}
	// Terra tiers only have 7 default (local's missing, preview's default/unspecified, drained/prefill's fast excluded).
	if s.decisions.tiers["default"] != 7 || s.decisions.tiers["fast"] != 0 || s.decisions.missingTier != 0 {
		t.Fatalf("terra tiers = %v missing=%d, want default=7 missing=0", s.decisions.tiers, s.decisions.missingTier)
	}
	// Token sums: preview(800) + drained(900) + prefill(1100) + 5 completed terra(1000+1000+1000+1200+1200=5400) = 8200.
	// Missing `in`: terra canceled(1, matched by drained=1 -> 0) + terra failed(1) + preview canceled(1) = 2 (local $0 excluded!).
	if s.decisions.inTokens.sum != 8200 || s.decisions.inTokens.missing() != 2 {
		t.Fatalf("inTokens = sum:%d missing:%d, want 8200/2", s.decisions.inTokens.sum, s.decisions.inTokens.missing())
	}

	var out bytes.Buffer
	if err := s.writeReport(&out); err != nil {
		t.Fatal(err)
	}
	report := out.String()
	for _, want := range []string{
		"Decisions: total=10 (terra=7 local=1 preview=2)",
		"terra outcomes: completed=5 canceled=1 failed=1",
		"preview outcomes: completed=1 canceled=1 failed=0",
		"looks (terra completed): actionable=2 (wait_calls=1 wait_only=1) yielded=1 (bare_wait=1 dropped_yield=0) escalated=1 final_done=1",
		"usage-only (excluded from decisions): total=2 (drained=1 prefill=1)",
		"transport: http-fallback=1 local=1 preview=2 websocket=6",
		"elapsed (terra actionable):  n=2  p50=260.0ms  p95=340.0ms",
		"first (actionable >0ms):     n=2  p50=180.0ms  p95=220.0ms",
		"elapsed (preview completed): n=1  p50=240.0ms  p95=240.0ms",
		"in:          n=8 (missing=2)  sum=8200",
		"sources (rows with usage): terra=5 preview=1 drained=1 prefill=1 (excluded $0: local=1)",
		"caveat: 1 canceled decision(s) have unknown usage (canceled_without_usage=2, drained_with_usage=1, non_drainable_http_or_preview=1)",
		"caveat: 1 failed decision(s) omitted usage",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("report missing %q:\n%s", want, report)
		}
	}
}

func TestAllKnownCommandsOpsWaitModesAndTransports(t *testing.T) {
	allCalls := []string{
		"click", "click_icon", "double_click", "right_click", "middle_click",
		"move", "drag", "scroll",
		"type", "key", "hold_key", "hold_button",
		"launch", "open_url", "omarchy", "shell", "clipboard",
		"browser", "browser_click", "browser_type", "browser_navigate",
		"browser_new_window", "browser_elements", "browser_eval",
		"monitor", "monitors", "draw",
		"wait", "yield", "escalate", "reply", "done",
	}
	var lines []string
	// Every known command in calls=
	for _, c := range allCalls {
		lines = append(lines, `stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=200ms first=100ms depth=1 steered=false tier=default effort=none planning=none calls="`+c+`" words="private cmd"`)
	}
	// Preview verify call + all transports + effort=unspecified + planning=miss
	lines = append(lines,
		`stream openai decision revision=0 outcome=completed reason="" transport=preview elapsed=150ms first=0s depth=0 steered=false tier=default effort=low planning=none calls="verify" words=""`,
		`stream openai decision revision=0 outcome=completed reason="" transport=prepared elapsed=180ms first=90ms depth=1 steered=false tier=scale effort=unspecified planning=miss calls="key" words=""`,
		`stream openai decision revision=0 outcome=completed reason="" transport=http elapsed=210ms first=110ms depth=1 steered=false tier=flex effort=minimal planning=none calls="draw" words=""`,
		`stream openai decision revision=0 outcome=completed reason="" transport=http-fallback elapsed=220ms first=120ms depth=1 steered=false tier=auto effort=xhigh planning=none calls="move" words=""`,
		`stream openai decision revision=0 outcome=completed reason="" transport=local elapsed=0s first=0s depth=0 steered=false tier= effort=none planning=none calls="launch" words="open spotify"`,
		`stream openai decision revision=0 outcome=completed reason="" transport=skipped elapsed=0s first=0s depth=0 steered=false tier= planning=none calls="" words=""`,
	)

	// Every known tool op=
	allOps := []string{
		"click", "click_icon", "double_click", "right_click", "middle_click",
		"move", "drag", "scroll",
		"type", "key", "hold_key", "hold_button",
		"launch", "open_url", "omarchy", "shell", "clipboard",
		"browser", "browser_click", "browser_type", "browser_navigate",
		"browser_new_window", "browser_elements", "browser_eval",
		"monitor", "monitors", "draw",
		"yield", "escalate", "reply", "done", "invalid",
	}
	for _, op := range allOps {
		lines = append(lines, `stream openai tool="`+op+`" op=`+op+` args="" capture-to-send=5ms frame-to-call=100ms exec=10ms success=true early=false method= failure= duplicate=false`)
	}
	// Timed wait, screen waits (settled/change/text), rejected wait, and all wait ended statuses
	lines = append(lines,
		`stream openai tool="wait" op=wait args="" capture-to-send=5ms frame-to-call=100ms exec=5s success=true early=false method= failure= duplicate=false wait=time max=5s waited=5s ended=elapsed`,
		`stream openai tool="wait" op=wait args="" capture-to-send=5ms frame-to-call=100ms exec=500ms success=true early=false method= failure= duplicate=false wait=settled max=5s waited=500ms ended=settled`,
		`stream openai tool="wait" op=wait args="" capture-to-send=5ms frame-to-call=100ms exec=300ms success=true early=false method= failure= duplicate=false wait=change max=5s waited=300ms ended=changed`,
		`stream openai tool="wait" op=wait args="" capture-to-send=5ms frame-to-call=100ms exec=400ms success=true early=false method= failure= duplicate=false wait=text max=5s waited=400ms ended=found`,
		`stream openai tool="wait" op=wait args="" capture-to-send=5ms frame-to-call=100ms exec=5s success=true early=false method= failure= duplicate=false wait=change max=5s waited=5s ended=unchanged`,
		`stream openai tool="wait" op=wait args="" capture-to-send=5ms frame-to-call=100ms exec=5s success=true early=false method= failure= duplicate=false wait=settled max=5s waited=5s ended=moving`,
		`stream openai tool="wait" op=wait args="" capture-to-send=5ms frame-to-call=100ms exec=5s success=true early=false method= failure= duplicate=false wait=text max=5s waited=5s ended=missing`,
		`stream openai tool="wait" op=wait args="" capture-to-send=5ms frame-to-call=100ms exec=1ms success=true early=false method= failure= duplicate=false wait=text max=5s waited=1ms ended=unavailable`,
		`stream openai tool="wait" op=wait args="" capture-to-send=5ms frame-to-call=100ms exec=200ms success=true early=false method= failure= duplicate=false wait=settled max=5s waited=200ms ended=speech`,
		`stream openai tool="wait" op=wait args="" capture-to-send=5ms frame-to-call=100ms exec=200ms success=true early=false method= failure= duplicate=false wait=time max=5s waited=200ms ended=cancelled`,
		// Rejected unrequested wait (no wait= / waited= fields)
		`stream openai tool="wait" op=wait args="" capture-to-send=5ms frame-to-call=100ms exec=1ms success=false early=false method= failure=execution-failed duplicate=false`,
	)
	// All methods
	for _, m := range []string{"cdp", "atspi", "ocr", "point-check", "point", "icon", "moved", "unmoved"} {
		lines = append(lines, `stream openai tool="click" op=click args="" capture-to-send=5ms frame-to-call=100ms exec=10ms success=true early=false method=`+m+` failure= duplicate=false`)
	}
	// All failures
	for _, f := range []string{
		"cancelled", "timeout", "browser-focus", "missing-tab", "cursor-miss",
		"close-up-rejected", "close-up-unavailable", "outside-window",
		"target-changed", "target-not-found", "ambiguous-target",
		"blocked-target", "lookup-unavailable", "activation-uncertain",
		"recheck", "previous-window",
		"invalid-call", "execution-failed",
	} {
		lines = append(lines, `stream openai tool="click" op=click args="" capture-to-send=5ms frame-to-call=100ms exec=10ms success=false early=false method= failure=`+f+` duplicate=false`)
	}

	s, err := summarize(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatal(err)
	}

	if s.decisions.calls["other"] != 0 {
		t.Fatalf("unexpected other calls: %v", s.decisions.calls)
	}
	for _, wantCall := range append(allCalls, "verify") {
		if s.decisions.calls[wantCall] == 0 {
			t.Errorf("missing call %q in %v", wantCall, s.decisions.calls)
		}
	}
	if s.decisions.transports["other"] != 0 {
		t.Fatalf("unexpected other transport: %v", s.decisions.transports)
	}
	if s.decisions.efforts["other"] != 0 || s.decisions.efforts["unspecified"] != 1 {
		t.Fatalf("unexpected efforts: %v", s.decisions.efforts)
	}
	if s.decisions.planning["other"] != 0 || s.decisions.planning["miss"] != 1 {
		t.Fatalf("unexpected planning: %v", s.decisions.planning)
	}
	if s.decisions.bareWaitYields != 1 || s.decisions.terraWaitCalls != 1 || s.decisions.escalatedLooks != 1 || s.decisions.finalDone != 1 {
		t.Fatalf("control/wait breakdown wrong: bareWait=%d waitCalls=%d escalated=%d finalDone=%d",
			s.decisions.bareWaitYields, s.decisions.terraWaitCalls, s.decisions.escalatedLooks, s.decisions.finalDone)
	}
	if s.tools.ops["other"] != 0 {
		t.Fatalf("unexpected other ops: %v", s.tools.ops)
	}
	for _, wantOp := range append(allOps, "wait") {
		if s.tools.ops[wantOp] == 0 {
			t.Errorf("missing op %q in %v", wantOp, s.tools.ops)
		}
	}
	// op=yield must NOT count in standaloneWaits; rejected op=wait counted in rejectedWaits; 10 executed waits (2 timed).
	if s.tools.standaloneWaits != 10 || s.tools.timedWaits != 2 || s.tools.rejectedWaits != 1 {
		t.Fatalf("wait counts = standalone:%d timed:%d rejected:%d, want 10/2/1",
			s.tools.standaloneWaits, s.tools.timedWaits, s.tools.rejectedWaits)
	}
	if s.tools.waitModes["other"] != 0 || s.tools.waitEnded["other"] != 0 {
		t.Fatalf("unexpected other wait mode/ended: modes=%v ended=%v", s.tools.waitModes, s.tools.waitEnded)
	}
	if s.tools.methods["other"] != 0 || s.tools.failures["other"] != 0 {
		t.Fatalf("unexpected other method/failure: methods=%v failures=%v", s.tools.methods, s.tools.failures)
	}

	var out bytes.Buffer
	if err := s.writeReport(&out); err != nil {
		t.Fatal(err)
	}
	report := out.String()
	for _, want := range []string{
		"yield=1", "wait=1", "escalate=1", "draw=", "hold_key=", "hold_button=",
		"move=", "monitor=1", "monitors=1", "browser=1", "verify=1",
		"skipped=1",
		"timed=2, rejected=1",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("report missing %q:\n%s", want, report)
		}
	}
}

func TestHistoricalLogsStillParse(t *testing.T) {
	logData := strings.Join([]string{
		// v0.2.0 format (EventTurnEnd: stream openai revision=... decision=...)
		`2026/05/01 12:00:00 stream openai revision=0 transport=websocket decision=450ms depth=1 steered=false tier=default planning=none`,
		`May 01 12:00:01 host omadive[123]: stream openai revision=0 transport=skipped decision=0s depth=0 steered=false tier= planning=none`,
		// v0.2.1 format (no effort=, no token fields)
		`May 01 12:00:02 host omadive[123]: 2026/05/01 12:00:02 stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=520ms first=210ms depth=2 steered=false tier=default planning=none calls="click" words="click submit"`,
		// Older drainedLook format with reason="cancelled look finished"
		`2026/05/01 12:00:03 stream openai decision revision=0 outcome=cancelled reason="another look won" transport=websocket elapsed=100ms first=0s depth=1 steered=false tier= planning=none calls="" words="click submit"`,
		`2026/05/01 12:00:04 stream openai decision revision=0 outcome=drained reason="cancelled look finished" transport=websocket elapsed=350ms first=0s depth=1 steered=false tier=default effort=none planning=none in=900 out=10 cached=800 calls="" words=""`,
		// Pre-wait tool line (no after-speech, no wait/max/waited/ended)
		`2026/05/01 12:00:02 stream openai tool="click" op=click args="label=deadbeef" capture-to-send=12ms frame-to-call=310ms exec=18ms success=true early=false method=ocr failure= duplicate=false speech-to-action=800ms during-speech=false`,
	}, "\n")

	s, err := summarize(strings.NewReader(logData))
	if err != nil {
		t.Fatal(err)
	}
	// 4 real decisions (1 v0.2.0 websocket + 1 v0.2.0 skipped + 1 v0.2.1 completed + 1 v0.2.1 cancelled), 1 drained usage-only, 1 tool.
	if s.decisions.total != 4 || s.decisions.terra != 3 || s.decisions.skipped != 1 || s.usageOnly.drained != 1 || s.tools.total != 1 {
		t.Fatalf("historical counts = total:%d terra:%d skipped:%d drained:%d tools:%d, want 4/3/1/1/1",
			s.decisions.total, s.decisions.terra, s.decisions.skipped, s.usageOnly.drained, s.tools.total)
	}
	if s.decisions.terraLegacyNoCalls != 1 || s.decisions.terraActionable != 1 {
		t.Fatalf("legacy breakdown = legacyNoCalls:%d actionable:%d, want 1/1", s.decisions.terraLegacyNoCalls, s.decisions.terraActionable)
	}
	if len(s.decisions.elapsedTerraAll) != 3 || len(s.decisions.elapsedTerraCompleted) != 2 || len(s.decisions.firstTerraActionable) != 1 {
		t.Fatalf("historical timing = all:%v comp:%v first:%v",
			s.decisions.elapsedTerraAll, s.decisions.elapsedTerraCompleted, s.decisions.firstTerraActionable)
	}
	// Token sums: drained row supplied in=900 (matches the 1 cancelled WS); the 2 earlier completed Terra rows lacked tokens -> missing=2 (skipped excluded).
	if s.decisions.inTokens.sum != 900 || s.decisions.inTokens.missing() != 2 {
		t.Fatalf("historical inTokens = sum:%d missing:%d, want 900/2", s.decisions.inTokens.sum, s.decisions.inTokens.missing())
	}

	var out bytes.Buffer
	if err := s.writeReport(&out); err != nil {
		t.Fatal(err)
	}
	report := out.String()
	for _, want := range []string{
		"Decisions: total=4 (terra=3 local=0 preview=0 skipped=1)",
		"legacy_no_calls=1",
		"usage-only (excluded from decisions): total=1 (drained=1 prefill=0)",
		"excluded $0: skipped=1",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("report missing %q:\n%s", want, report)
		}
	}
	if strings.Contains(report, "click submit") || strings.Contains(report, "cancelled look finished") {
		t.Fatalf("historical report leaked transcript or reason:\n%s", report)
	}
}

func TestMissingUsageDistinctFromMeasuredZero(t *testing.T) {
	logData := strings.Join([]string{
		// Decision 1: explicit measured zeros
		`stream openai decision revision=0 outcome=completed reason="" elapsed=100ms first=50ms tier=default effort=none calls="click" in=0 out=0 cached=0 reasoning=0 total=0 words=""`,
		// Decision 2: non-zero usage (no cache_write)
		`stream openai decision revision=0 outcome=completed reason="" elapsed=200ms first=100ms tier=default effort=low calls="click" in=1000 out=50 cached=500 reasoning=0 total=1050 words=""`,
		// Decision 3: completely missing usage & effort, plus non-integer reasoning value
		`stream openai decision revision=0 outcome=cancelled reason="stop" elapsed=50ms first=0s tier=default reasoning=low calls="" words=""`,
		// Decision 4: in present, cached missing (must not dilute paired cache ratio or cached p50); calls="done" excluded from actionable first
		`stream openai decision revision=0 outcome=completed reason="" elapsed=300ms first=150ms tier=default effort=low calls="done" in=2000 out=10 total=2010 words=""`,
	}, "\n")

	s, err := summarize(strings.NewReader(logData))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := s.writeReport(&out); err != nil {
		t.Fatal(err)
	}
	report := out.String()

	for _, want := range []string{
		"effort (terra): low=2 none=1 missing=1",
		"first (actionable >0ms):     n=2  p50=50.0ms  p95=100.0ms",
		"in:          n=3 (missing=1)  sum=3000  p50=1000  p95=2000",
		"out:         n=3 (missing=1)  sum=60  p50=10  p95=50",
		"cached:      n=2 (missing=2)  sum=500  p50=0  p95=500  (50.0% of paired in, n=2)",
		"cache_write: n=0 (missing=4)  not present",
		"reasoning:   n=2 (missing=2)  sum=0  p50=0  p95=0",
		"total:       n=3 (missing=1)  sum=3060  p50=1050  p95=2010",
		"caveat: 1 canceled decision(s) have unknown usage (canceled_without_usage=1, drained_with_usage=0)",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("missing expected line %q in:\n%s", want, report)
		}
	}
}

func TestIgnoreSpoofedFieldsAndNeverLeakSecrets(t *testing.T) {
	secrets := []string{
		"sk-proj-WORDSSECRET123",
		"sk-proj-REASONSECRET456",
		"sk-proj-ARGSSECRET789",
		"sk-proj-TIERSECRET",
		"sk-proj-EFFORTSECRET",
		"sk-proj-TRANSPORTSECRET",
		"sk-proj-PLANSECRET",
		"sk-proj-CALLSECRET",
		"sk-proj-OPSECRET",
		"sk-proj-METHODSECRET",
		"sk-proj-FAILSECRET",
		"sk-proj-WAITMODESECRET",
		"sk-proj-WAITENDEDSECRET",
		"sk-proj-TRUNCATEDSECRET",
		"hunter2-private-password",
	}

	logData := strings.Join([]string{
		// Spoofed fields (including outcome=drained and transport=prefill/local) inside quoted reason and words,
		// with real token fields appearing after words="..."
		`May  1 12:00:00 host omadive[123]: stream openai decision revision=0 outcome=completed reason="not \"elapsed=1ms outcome=drained transport=prefill tier=fast in=99999\" sk-proj-REASONSECRET456 \\" transport=websocket elapsed=500ms first=250ms tier=default effort=low planning=none calls="click" words="say \"outcome=failed transport=local elapsed=99s in=88888 out=77777 cached=66666 cache_write=55555 reasoning=44444 total=33333 tier=fast effort=high calls=\\\"wait\\\"\" sk-proj-WORDSSECRET123 hunter2-private-password" input_tokens=100 output_tokens=10 cached_tokens=50 reasoning_tokens=5 total_tokens=110`,
		// Spoofed MESSAGE= inside a journaled log line must be ignored
		`May  1 12:00:01 host app[9]: MESSAGE=stream openai decision revision=0 outcome=completed elapsed=1ms in=99999`,
		// Unterminated quoted words at EOL containing spoofed fields and secret
		`stream openai decision revision=1 outcome=completed reason="" elapsed=400ms first=200ms tier=default calls="done" words="truncated sk-proj-TRUNCATEDSECRET outcome=failed elapsed=1ms in=99999`,
		// Crafted unknown categorical fields with secret-like strings (must bucket as other, never echo)
		`stream openai decision revision=0 outcome=sk-proj-CALLSECRET reason="" transport=sk-proj-TRANSPORTSECRET elapsed=300ms first=100ms tier=sk-proj-TIERSECRET effort=sk-proj-EFFORTSECRET planning=sk-proj-PLANSECRET calls="sk-proj-CALLSECRET" words="secret"`,
		// Spoofed fields inside quoted args on tool line
		`stream openai tool="click" op=click args="label=1234 \"capture-to-send=99s frame-to-call=99s exec=99s after-speech=99s success=false failure=timeout method=cdp duplicate=true early=true op=wait wait=time ended=elapsed\" sk-proj-ARGSSECRET789" capture-to-send=10ms frame-to-call=300ms exec=20ms success=true early=false method=ocr failure= duplicate=false`,
		// Crafted unknown op/method/failure/wait/ended with secrets on tool line
		`stream openai tool="sk-proj-OPSECRET" op=sk-proj-OPSECRET args="sk-proj-ARGSSECRET789" capture-to-send=5ms frame-to-call=100ms exec=5ms success=false early=false method=sk-proj-METHODSECRET failure=sk-proj-FAILSECRET duplicate=false wait=sk-proj-WAITMODESECRET max=5s waited=10ms ended=sk-proj-WAITENDEDSECRET`,
	}, "\n")

	s, err := summarize(strings.NewReader(logData))
	if err != nil {
		t.Fatal(err)
	}

	if s.decisions.total != 3 || s.decisions.completed != 2 || s.decisions.canceled != 0 || s.decisions.failed != 0 || s.decisions.otherOut != 1 || s.usageOnly.total != 0 {
		t.Fatalf("decision outcomes polluted by spoofed fields: decisions=%+v usageOnly=%+v", s.decisions, s.usageOnly)
	}
	if s.decisions.transports["websocket"] != 1 || s.decisions.transports["other"] != 1 || s.decisions.missingTransport != 1 {
		t.Fatalf("transports polluted: %v missing=%d", s.decisions.transports, s.decisions.missingTransport)
	}
	if s.decisions.planning["none"] != 1 || s.decisions.planning["other"] != 1 || s.decisions.missingPlanning != 1 {
		t.Fatalf("planning polluted: %v missing=%d", s.decisions.planning, s.decisions.missingPlanning)
	}
	if len(s.decisions.inTokens.values) != 1 || s.decisions.inTokens.sum != 100 {
		t.Fatalf("inTokens polluted by spoofed fields: %+v", s.decisions.inTokens)
	}
	if len(s.decisions.cacheWriteTokens.values) != 0 {
		t.Fatalf("cacheWriteTokens polluted by spoofed fields: %+v", s.decisions.cacheWriteTokens)
	}
	if s.tools.total != 2 || s.tools.succeeded != 1 || s.tools.failed != 1 || s.tools.duplicate != 0 || s.tools.early != 0 {
		t.Fatalf("tool stats polluted by spoofed fields: %+v", s.tools)
	}
	if s.tools.actualClicks != 1 || s.tools.standaloneWaits != 0 {
		t.Fatalf("clicks/waits polluted by spoofed args: clicks=%d waits=%d", s.tools.actualClicks, s.tools.standaloneWaits)
	}
	if s.tools.methods["cdp"] != 0 || s.tools.methods["ocr"] != 1 || s.tools.methods["other"] != 1 {
		t.Fatalf("methods polluted: %v", s.tools.methods)
	}
	if s.tools.failures["timeout"] != 0 || s.tools.failures["other"] != 1 {
		t.Fatalf("failures polluted: %v", s.tools.failures)
	}
	if s.tools.waitModes["other"] != 1 || s.tools.waitModes["time"] != 0 || s.tools.waitEnded["other"] != 1 || s.tools.waitEnded["elapsed"] != 0 {
		t.Fatalf("wait mode/ended polluted: modes=%v ended=%v", s.tools.waitModes, s.tools.waitEnded)
	}

	var out bytes.Buffer
	if err := s.writeReport(&out); err != nil {
		t.Fatal(err)
	}
	report := out.String()
	for _, secret := range secrets {
		if strings.Contains(report, secret) {
			t.Errorf("report leaked secret %q:\n%s", secret, report)
		}
	}
}

func TestPercentilesAndMsFormatting(t *testing.T) {
	// 20 unsorted tool lines with frame-to-call 100ms..2000ms step 100ms
	// and exec 0.5ms..10.0ms step 0.5ms.
	// Nearest-rank for n=20: p50 = index 9 (10th value = 1000ms / 5.0ms), p95 = index 18 (19th value = 1900ms / 9.5ms).
	var lines []string
	for i := 20; i >= 1; i-- {
		frame := time.Duration(i*100) * time.Millisecond
		exec := time.Duration(i*500) * time.Microsecond
		lines = append(lines,
			"stream openai tool=\"click\" op=click args=\"\" capture-to-send=5ms frame-to-call="+frame.String()+
				" exec="+exec.String()+" success=true early=false method=ocr failure= duplicate=false",
		)
	}

	s, err := summarize(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := s.writeReport(&out); err != nil {
		t.Fatal(err)
	}
	report := out.String()

	for _, want := range []string{
		"frame-to-call:       n=20  p50=1000.0ms  p95=1900.0ms",
		"exec:                n=20  p50=5.0ms  p95=9.5ms",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("missing %q in:\n%s", want, report)
		}
	}
}

func TestVeryLongLineDoesNotFail(t *testing.T) {
	huge := strings.Repeat("word ", 30000) // > 150 KB
	logData := "stream openai heard id=1 continues=false typed=false text=\"" + huge + "\"\n" +
		"stream openai decision revision=0 outcome=completed reason=\"\" elapsed=250ms first=125ms tier=default calls=\"key\" words=\"" + huge + "\"\n"

	s, err := summarize(strings.NewReader(logData))
	if err != nil {
		t.Fatalf("unexpected error on long line: %v", err)
	}
	if s.decisions.total != 1 || s.decisions.completed != 1 {
		t.Fatalf("got decisions total=%d completed=%d, want 1/1", s.decisions.total, s.decisions.completed)
	}
}

func TestCLIModes(t *testing.T) {
	sample := "stream openai decision revision=0 outcome=completed reason=\"\" elapsed=120ms first=80ms tier=default calls=\"click\" in=500 out=25 cached=250 reasoning=0 total=525 words=\"go\"\n"

	// 1. Stdin (no args)
	var stdout, stderr bytes.Buffer
	if err := run(nil, strings.NewReader(sample), &stdout, &stderr); err != nil {
		t.Fatalf("stdin mode failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "Decisions: total=1") {
		t.Fatalf("unexpected stdin output:\n%s", stdout.String())
	}

	// 2. Stdin via "-"
	stdout.Reset()
	stderr.Reset()
	if err := run([]string{"-"}, strings.NewReader(sample), &stdout, &stderr); err != nil {
		t.Fatalf("dash stdin mode failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "Decisions: total=1") {
		t.Fatalf("unexpected dash output:\n%s", stdout.String())
	}

	// 3. Optional file argument
	path := filepath.Join(t.TempDir(), "daemon.log")
	if err := os.WriteFile(path, []byte(sample), 0600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if err := run([]string{path}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("file mode failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "Decisions: total=1") {
		t.Fatalf("unexpected file output:\n%s", stdout.String())
	}

	// 4. Empty input succeeds cleanly
	stdout.Reset()
	stderr.Reset()
	if err := run(nil, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("empty input failed: %v", err)
	}
	if !strings.Contains(stdout.String(), "Decisions: total=0") || !strings.Contains(stdout.String(), "p50=n/a  p95=n/a") {
		t.Fatalf("unexpected empty output:\n%s", stdout.String())
	}

	// 5. Extra args rejected
	stdout.Reset()
	stderr.Reset()
	if err := run([]string{path, path}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatal("expected error for multiple file arguments")
	}

	// 6. Missing file returns error
	stdout.Reset()
	stderr.Reset()
	if err := run([]string{filepath.Join(t.TempDir(), "missing.log")}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatal("expected error for missing file")
	}
}

// A decision's wait call says nothing about whether it was timed: only the
// tool result does. These are old-style decisions of "wait" with mode=change
// and the like, which waited for the screen and never for a duration.
func TestWaitCallsAreNotCountedAsTimedWaits(t *testing.T) {
	var lines []string
	decision := func(calls string) string {
		return `stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=300ms first=100ms depth=1 steered=false tier=default effort=none planning=none calls="` + calls + `" words="open docs"`
	}
	for range 3 {
		lines = append(lines, decision("wait"))
		lines = append(lines, `stream openai tool="wait" op=wait args="" capture-to-send=5ms frame-to-call=100ms exec=300ms success=true early=false method= failure= duplicate=false wait=change max=5s waited=300ms ended=changed`)
	}
	lines = append(lines,
		decision("click,wait"),     // mixed with an action
		decision("wait,yield"),     // wait alongside a yield
		decision("click,yield"),    // the yield is dropped from the yielded count
		decision("escalate,yield"), // and here
		decision("yield"),          // a yield that stands
		decision("done"),           // not a wait
	)
	s, err := summarize(strings.NewReader(strings.Join(lines, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	d := s.decisions
	if d.terraWaitCalls != 5 || d.terraWaitOnly != 4 || d.terraDroppedYields != 3 || d.yieldedLooks != 1 {
		t.Fatalf("wait_calls=%d wait_only=%d dropped_yield=%d yielded=%d, want 5/4/3/1",
			d.terraWaitCalls, d.terraWaitOnly, d.terraDroppedYields, d.yieldedLooks)
	}
	if s.tools.timedWaits != 0 || s.tools.standaloneWaits != 3 {
		t.Fatalf("tools: timed=%d standalone=%d, want 0/3", s.tools.timedWaits, s.tools.standaloneWaits)
	}
	var out bytes.Buffer
	if err := s.writeReport(&out); err != nil {
		t.Fatal(err)
	}
	report := out.String()
	for _, want := range []string{
		"actionable=6 (wait_calls=5 wait_only=4) yielded=1 (bare_wait=1 dropped_yield=3) escalated=1 final_done=1",
		"(standalone=3, click_with_wait=0; timed=0)",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("report missing %q:\n%s", want, report)
		}
	}
	if strings.Contains(report, "timed_wait") {
		t.Errorf("a decision readout still claims timed waits:\n%s", report)
	}
}

func TestFailedDrainsAreIndependentOfCancellations(t *testing.T) {
	const failure = "stream openai decision outcome=failed transport=websocket drain_for=failed"
	const late = "stream openai decision outcome=drained transport=websocket drain_for=failed in=320 out=0"
	const cancel = "stream openai decision outcome=cancelled transport=websocket"
	const sibling = "stream openai decision outcome=drained transport=websocket in=300 out=2"
	const unmarked = "stream openai decision outcome=failed transport=websocket words=\"drain_for=failed\""
	for _, tt := range []struct {
		name        string
		rows        []string
		in          int64
		missing     int
		want, avoid string
	}{
		{"late charge", []string{failure, late}, 320, 0, "failed=1", "caveat:"},
		{"canceled after failure", []string{cancel + " drain_for=failed", late}, 320, 0, "canceled=1", "caveat:"},
		{"charge first", []string{late, failure, cancel}, 320, 1, "canceled decision(s) have unknown usage", "omitted usage"},
		{"unresolved failure", []string{failure, cancel, sibling}, 300, 1, "1 failed decision(s) omitted usage", "have unknown usage"},
		{"charge without its failure", []string{cancel, late}, 320, 1, "no matching failed decision", "matched by"},
		{"old failure stays missing", []string{unmarked, sibling}, 300, 1, "1 failed decision(s) omitted usage", "no matching failed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, report := summarizeRows(t, tt.rows...)
			in := &s.decisions.inTokens
			if in.sum != tt.in || in.missing() != tt.missing {
				t.Errorf("in=%d missing=%d, want %d/%d", in.sum, in.missing(), tt.in, tt.missing)
			}
			if !strings.Contains(report, tt.want) || strings.Contains(report, tt.avoid) {
				t.Errorf("want %q, avoid %q in:\n%s", tt.want, tt.avoid, report)
			}
		})
	}
}

func TestSocketRetryIsUsageOnly(t *testing.T) {
	const retry = "stream openai decision outcome=retry transport=websocket elapsed=0s effort=low"
	const charge = " in=300 out=1 cached=100"
	const late = "stream openai decision outcome=drained transport=websocket drain_for=failed" + charge
	const fallback = "stream openai decision outcome=completed transport=http-fallback elapsed=40ms effort=none in=500 out=2 cached=400"
	for _, tt := range []struct {
		name    string
		rows    []string
		in      int64
		missing int
		sources string
	}{
		{"inline", []string{retry + charge, fallback}, 800, 0, "drained=0 prefill=0 retry=1"},
		{"delayed", []string{retry + " drain_for=failed", fallback, late}, 800, 0, "drained=1 prefill=0 retry=0"},
		{"never drained", []string{retry + " drain_for=failed", fallback}, 500, 1, "drained=0 prefill=0 retry=0"},
		{"lost", []string{retry, fallback}, 500, 1, "drained=0 prefill=0 retry=0"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, report := summarizeRows(t, tt.rows...)
			d := &s.decisions
			p50, _ := percentileDuration(d.elapsedTerraAll, 0.5)
			if d.total != 1 || d.completed != 1 || s.usageOnly.retry != 1 || s.usageOnly.total != len(tt.rows)-1 ||
				p50 != 40*time.Millisecond || d.efforts["low"] != 0 || d.transports["websocket"] != 0 {
				t.Errorf("retry counted as a decision:\n%s", report)
			}
			if d.inTokens.sum != tt.in || d.inTokens.missing() != tt.missing {
				t.Errorf("in=%d missing=%d, want %d/%d", d.inTokens.sum, d.inTokens.missing(), tt.in, tt.missing)
			}
			if !strings.Contains(report, "terra=1 preview=0 "+tt.sources) || strings.Contains(report, "caveat:") != (tt.missing > 0) {
				t.Errorf("incorrect retry reporting:\n%s", report)
			}
		})
	}
}

func TestSkippedCallsAreNotFailures(t *testing.T) {
	const call = "stream openai tool=\"click\" op=click exec=90ms success=false failure="
	s, report := summarizeRows(t, call+"dependency-failed", call+"dependency-failed", call+"context-changed", call+"target-changed")
	ts := &s.tools
	if ts.total != 4 || ts.failed != 1 || ts.failedClicks != 1 || ts.totalClicks != 1 || len(ts.exec) != 1 || len(ts.failures) != 1 {
		t.Errorf("skipped calls counted as attempts: %+v", ts)
	}
	if !strings.Contains(report, "skipped (never attempted): context-changed=1 dependency-failed=2\n") {
		t.Errorf("missing skipped calls:\n%s", report)
	}
}

func summarizeRows(t *testing.T, rows ...string) (*summary, string) {
	t.Helper()
	s, err := summarize(strings.NewReader(strings.Join(rows, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := s.writeReport(&b); err != nil {
		t.Fatal(err)
	}
	return s, b.String()
}
