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
		`2026-05-01T12:00:04-0700 host omadive[123]: stream openai tool="click_icon" op=click args="icon" capture-to-send=20ms frame-to-call=500ms exec=25ms success=true early=true method=icon failure= duplicate=false wait=settled max=5s waited=1.2s ended=settled`,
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

	if s.decisions.total != 8 {
		t.Fatalf("decisions.total = %d, want 8", s.decisions.total)
	}
	if s.decisions.completed != 5 || s.decisions.canceled != 2 || s.decisions.failed != 1 || s.decisions.otherOut != 0 {
		t.Fatalf("outcomes = completed:%d canceled:%d failed:%d other:%d, want 5/2/1/0",
			s.decisions.completed, s.decisions.canceled, s.decisions.failed, s.decisions.otherOut)
	}
	// Yielded looks: rev=1 calls="done", rev=2 calls="", and rev=0 reason="yield" -> 3
	// Final done: rev=0 calls="done" without yield reason -> 1
	if s.decisions.yieldedLooks != 3 || s.decisions.finalDone != 1 {
		t.Fatalf("looks: yielded=%d finalDone=%d, want 3/1", s.decisions.yieldedLooks, s.decisions.finalDone)
	}
	if len(s.decisions.firstPositive) != 4 {
		t.Fatalf("firstPositive count = %d, want 4 (0s must be excluded)", len(s.decisions.firstPositive))
	}
	if s.decisions.tiers["default"] != 3 || s.decisions.tiers["fast"] != 2 || s.decisions.tiers["priority"] != 1 || s.decisions.tiers["unspecified"] != 1 || s.decisions.missingTier != 1 {
		t.Fatalf("tiers = %v, missing=%d", s.decisions.tiers, s.decisions.missingTier)
	}
	if s.decisions.efforts["low"] != 3 || s.decisions.efforts["medium"] != 1 || s.decisions.efforts["high"] != 1 || s.decisions.efforts["none"] != 1 || s.decisions.missingEffort != 2 {
		t.Fatalf("efforts = %v, missing=%d", s.decisions.efforts, s.decisions.missingEffort)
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
	if s.tools.succeeded != 6 || s.tools.failed != 2 || s.tools.duplicate != 1 || s.tools.early != 2 {
		t.Fatalf("tool outcomes = succ:%d fail:%d dup:%d early:%d, want 6/2/1/2",
			s.tools.succeeded, s.tools.failed, s.tools.duplicate, s.tools.early)
	}
	// Waits: 2 standalone (wait + shell->wait) + 1 click_with_wait = 3 waits
	// Clicks: 5 total click calls (4 click + 1 browser_click), 3 actual clicks (2 click + 1 browser_click), 1 failed, 1 duplicate
	if s.tools.standaloneWaits != 2 || s.tools.clickWithWait != 1 {
		t.Fatalf("waits: standalone=%d clickWithWait=%d, want 2/1", s.tools.standaloneWaits, s.tools.clickWithWait)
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
		"frame-to-call:",
		"capture-to-send:",
		"after-speech:",
		"waits vs actual clicks: waits=3 (standalone=2, click_with_wait=1) actual_clicks=3 (total_click_calls=5, failed=1, duplicate=1)",
		"outcomes: completed=5 canceled=2 failed=1",
		"looks: yielded=3 final_done=1",
		"cache_write: n=2 (missing=6)  sum=750",
		"55.0% of paired in, n=3",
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

func TestMissingUsageDistinctFromMeasuredZero(t *testing.T) {
	logData := strings.Join([]string{
		// Decision 1: explicit measured zeros
		`stream openai decision revision=0 outcome=completed reason="" elapsed=100ms first=50ms tier=default effort=none calls="click" in=0 out=0 cached=0 reasoning=0 total=0 words=""`,
		// Decision 2: non-zero usage (no cache_write)
		`stream openai decision revision=0 outcome=completed reason="" elapsed=200ms first=100ms tier=default effort=low calls="click" in=1000 out=50 cached=500 reasoning=0 total=1050 words=""`,
		// Decision 3: completely missing usage & effort, plus non-integer reasoning value
		`stream openai decision revision=0 outcome=cancelled reason="stop" elapsed=50ms first=0s tier=default reasoning=low calls="" words=""`,
		// Decision 4: in present, cached missing (must not dilute paired cache ratio or cached p50)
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
		"effort: low=2 none=1 missing=1",
		"in:          n=3 (missing=1)  sum=3000  p50=1000  p95=2000",
		"out:         n=3 (missing=1)  sum=60  p50=10  p95=50",
		"cached:      n=2 (missing=2)  sum=500  p50=0  p95=500  (50.0% of paired in, n=2)",
		"cache_write: n=0 (missing=4)  not present",
		"reasoning:   n=2 (missing=2)  sum=0  p50=0  p95=0",
		"total:       n=3 (missing=1)  sum=3060  p50=1050  p95=2010",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("missing expected line %q in:\n%s", want, report)
		}
	}
}

func TestUsageOutsideDecisionsOnlyCountsTokens(t *testing.T) {
	s, err := summarize(strings.NewReader(strings.Join([]string{
		`stream openai decision revision=0 outcome=prefill reason="" transport=websocket elapsed=9s first=0s tier=default effort=none planning=none in=3000 out=0 cached=0 cache_write=3000 total=3000 calls="" words=""`,
		`stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=600ms first=500ms tier=default effort=none planning=none in=3100 out=10 cached=3000 total=3110 calls="click" words="go"`,
		`stream openai decision revision=0 outcome=cancelled reason="another look won" transport=websocket elapsed=300ms first=0s tier= effort=none planning=none calls="" words="go"`,
		`stream openai decision revision=0 outcome=drained reason="" transport=websocket elapsed=8s first=0s tier=default effort=none planning=none in=3200 out=20 cached=3000 total=3220 calls="" words=""`,
	}, "\n")))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := s.writeReport(&out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"matched=4 (decisions=2 tools=0)",
		"Decisions: total=2",
		"outcomes: completed=1 canceled=1 failed=0\n",
		"drained=1 prefill=1",
		"elapsed (all):       n=2  p50=300.0ms  p95=600.0ms",
		"in:          n=3 (missing=1)  sum=9300",
		"out:         n=3 (missing=1)  sum=30",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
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
		"sk-proj-CALLSECRET",
		"sk-proj-OPSECRET",
		"sk-proj-METHODSECRET",
		"sk-proj-FAILSECRET",
		"sk-proj-TRUNCATEDSECRET",
		"hunter2-private-password",
	}

	logData := strings.Join([]string{
		// Spoofed fields inside quoted reason and words, including escaped quotes and backslashes,
		// with real token fields appearing after words="..."
		`May  1 12:00:00 host omadive[123]: stream openai decision revision=0 outcome=completed reason="not \"elapsed=1ms outcome=cancelled tier=fast in=99999\" sk-proj-REASONSECRET \\" transport=websocket elapsed=500ms first=250ms tier=default effort=low calls="click" words="say \"outcome=failed elapsed=99s in=88888 out=77777 cached=66666 cache_write=55555 reasoning=44444 total=33333 tier=fast effort=high calls=\\\"wait\\\"\" sk-proj-WORDSSECRET123 hunter2-private-password" input_tokens=100 output_tokens=10 cached_tokens=50 reasoning_tokens=5 total_tokens=110`,
		// Spoofed MESSAGE= inside a journaled log line must be ignored
		`May  1 12:00:01 host app[9]: MESSAGE=stream openai decision revision=0 outcome=completed elapsed=1ms in=99999`,
		// Unterminated quoted words at EOL containing spoofed fields and secret
		`stream openai decision revision=1 outcome=completed reason="" elapsed=400ms first=200ms tier=default calls="done" words="truncated sk-proj-TRUNCATEDSECRET outcome=failed elapsed=1ms in=99999`,
		// Crafted unknown categorical fields with secret-like strings (must bucket as other, never echo)
		`stream openai decision revision=0 outcome=sk-proj-CALLSECRET reason="" elapsed=300ms first=100ms tier=sk-proj-TIERSECRET effort=sk-proj-EFFORTSECRET calls="sk-proj-CALLSECRET" words="secret"`,
		// Spoofed fields inside quoted args on tool line
		`stream openai tool="click" op=click args="label=1234 \"capture-to-send=99s frame-to-call=99s exec=99s after-speech=99s success=false failure=timeout method=cdp duplicate=true early=true op=wait\" sk-proj-ARGSSECRET789" capture-to-send=10ms frame-to-call=300ms exec=20ms success=true early=false method=ocr failure= duplicate=false`,
		// Crafted unknown op/method/failure with secrets on tool line
		`stream openai tool="sk-proj-OPSECRET" op=sk-proj-OPSECRET args="sk-proj-ARGSSECRET789" capture-to-send=5ms frame-to-call=100ms exec=5ms success=false early=false method=sk-proj-METHODSECRET failure=sk-proj-FAILSECRET duplicate=false`,
	}, "\n")

	s, err := summarize(strings.NewReader(logData))
	if err != nil {
		t.Fatal(err)
	}

	if s.decisions.total != 3 || s.decisions.completed != 2 || s.decisions.canceled != 0 || s.decisions.failed != 0 || s.decisions.otherOut != 1 {
		t.Fatalf("decision outcomes polluted by spoofed fields: %+v", s.decisions)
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
