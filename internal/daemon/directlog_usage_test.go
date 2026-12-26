package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/stream"
)

func intPtr(v int) *int { return &v }

func TestDecisionLineUsageAndEffort(t *testing.T) {
	t.Run("all observed fields", func(t *testing.T) {
		got := decisionLine("openai", stream.DecisionTiming{
			Transport:        "websocket",
			ServiceTier:      "fast",
			Effort:           "low",
			Planning:         "none",
			Elapsed:          412 * time.Millisecond,
			First:            280 * time.Millisecond,
			Depth:            2,
			Steered:          false,
			InputTokens:      intPtr(1420),
			OutputTokens:     intPtr(48),
			CachedTokens:     intPtr(1024),
			CacheWriteTokens: intPtr(396),
			ReasoningTokens:  intPtr(12),
			TotalTokens:      intPtr(1468),
			Revision:         0,
			Outcome:          "completed",
			Calls:            []string{"click"},
			Words:            "click Save",
		})
		want := `stream openai decision revision=0 outcome=completed reason="" transport=websocket elapsed=412ms first=280ms depth=2 steered=false tier=fast effort=low planning=none in=1420 out=48 cached=1024 cache_write=396 reasoning=12 total=1468 calls="click" words="click Save"`
		if got != want {
			t.Fatalf("\ngot:  %s\nwant: %s", got, want)
		}
	})

	t.Run("zero values are printed while nil values are omitted", func(t *testing.T) {
		got := decisionLine("openai", stream.DecisionTiming{
			Transport:        "http",
			ServiceTier:      "default",
			Effort:           "none",
			Planning:         "none",
			InputTokens:      intPtr(0),
			OutputTokens:     intPtr(0),
			CachedTokens:     intPtr(0),
			CacheWriteTokens: intPtr(0),
			ReasoningTokens:  intPtr(0),
			TotalTokens:      intPtr(0),
			Outcome:          "completed",
		})
		for _, want := range []string{"tier=default", "effort=none", " in=0 ", " out=0 ", " cached=0 ", " cache_write=0 ", " reasoning=0 ", " total=0 "} {
			if !strings.Contains(got, want) {
				t.Fatalf("missing %q in %s", want, got)
			}
		}

		partial := decisionLine("openai", stream.DecisionTiming{
			Transport:    "http",
			ServiceTier:  "default",
			Effort:       "low",
			Planning:     "none",
			InputTokens:  intPtr(300),
			OutputTokens: intPtr(20),
			Outcome:      "completed",
		})
		for _, want := range []string{" in=300 ", " out=20 "} {
			if !strings.Contains(partial, want) {
				t.Fatalf("missing %q in %s", want, partial)
			}
		}
		for _, absent := range []string{" cached=", " cache_write=", " reasoning=", " total="} {
			if strings.Contains(partial, absent) {
				t.Fatalf("unexpected %q in %s", absent, partial)
			}
		}
	})

	t.Run("negative token counts are omitted", func(t *testing.T) {
		got := decisionLine("openai", stream.DecisionTiming{
			Transport:        "http",
			ServiceTier:      "default",
			Effort:           "low",
			Planning:         "none",
			InputTokens:      intPtr(-1),
			OutputTokens:     intPtr(5),
			CachedTokens:     intPtr(-2),
			CacheWriteTokens: intPtr(-5),
			ReasoningTokens:  intPtr(-3),
			TotalTokens:      intPtr(-4),
			Outcome:          "completed",
		})
		if !strings.Contains(got, " out=5 ") {
			t.Fatalf("missing out=5 in %s", got)
		}
		for _, absent := range []string{" in=", " cached=", " cache_write=", " reasoning=", " total="} {
			if strings.Contains(got, absent) {
				t.Fatalf("negative token leaked %q in %s", absent, got)
			}
		}
	})
}

func TestDecisionLineSanitizesTierAndEffort(t *testing.T) {
	got := decisionLine("openai", stream.DecisionTiming{
		Transport:   "websocket",
		ServiceTier: "fast\nstream openai stopped reason=user",
		Effort:      "low forged=1",
		Planning:    "none",
		Outcome:     "completed",
	})
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("log line broke across lines: %q", got)
	}
	if !strings.Contains(got, "tier=unspecified effort=unspecified ") {
		t.Fatalf("unsafe tier or effort not sanitized: %s", got)
	}
	if strings.Contains(got, "forged=1") || strings.Contains(got, "stopped") {
		t.Fatalf("injected text remained in log line: %s", got)
	}
}

func TestLogDecisionWritesUsageAndEffort(t *testing.T) {
	out := captureLog(t)
	logDecision("openai")(stream.DecisionTiming{
		Transport:        "websocket",
		ServiceTier:      "priority",
		Effort:           "none",
		Planning:         "none",
		InputTokens:      intPtr(100),
		OutputTokens:     intPtr(15),
		CachedTokens:     intPtr(64),
		CacheWriteTokens: intPtr(36),
		ReasoningTokens:  intPtr(0),
		TotalTokens:      intPtr(115),
		Outcome:          "completed",
		Calls:            []string{"type"},
		Words:            "type hello",
	})
	got := out.String()
	for _, want := range []string{"tier=priority", "effort=none", "in=100", "out=15", "cached=64", "cache_write=36", "reasoning=0", "total=115"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
}

func TestDecisionLineMarksFailedDrains(t *testing.T) {
	for _, outcome := range []string{"failed", "retry", "drained"} {
		line := decisionLine("openai", stream.DecisionTiming{Outcome: outcome, DrainCause: "failed"})
		if !strings.Contains(line, " drain_for=failed ") {
			t.Fatalf("missing drain marker: %s", line)
		}
	}
	for _, cause := range []string{"", "cancelled", "failed injected=1"} {
		line := decisionLine("openai", stream.DecisionTiming{Outcome: "drained", DrainCause: cause})
		if strings.Contains(line, "drain_for=") || strings.Contains(line, "injected") {
			t.Fatalf("unexpected marker: %s", line)
		}
	}
}

func TestDecisionLineOpenRouterMetaAndSanitization(t *testing.T) {
	line := decisionLine("openrouter", stream.DecisionTiming{
		Transport: "http",
		Effort:    "none",
		Planning:  "none",
		Model:     "deepseek/deepseek-v4.1-flash-1214:nitro",
		Provider:  "Moonshot AI",
		CostUSD:   floatPtr(0.001234),
		Outcome:   "completed",
		Calls:     []string{"key"},
		Words:     "press tab",
	})
	for _, want := range []string{
		`model=deepseek/deepseek-v4.1-flash-1214:nitro `,
		`provider="Moonshot AI" `,
		`cost_usd=0.001234 `,
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("missing %q in %s", want, line)
		}
	}

	// Unsafe / unbounded / out-of-range fields are sanitized or omitted.
	longProvider := strings.Repeat("x", 100) + "\ninjected=1"
	neg := -0.5
	bad := decisionLine("openrouter", stream.DecisionTiming{
		Transport: "http",
		Planning:  "none",
		Model:     "bad model\nforged=1",
		Provider:  longProvider,
		CostUSD:   &neg,
		Outcome:   "completed",
	})
	if strings.ContainsAny(bad, "\r\n") {
		t.Fatalf("log line broke across lines: %q", bad)
	}
	if !strings.Contains(bad, "model=unspecified ") {
		t.Fatalf("unsafe model not sanitized: %s", bad)
	}
	if strings.Contains(bad, "cost_usd=") {
		t.Fatalf("negative cost leaked: %s", bad)
	}
	if !strings.Contains(bad, `provider="`+strings.Repeat("x", 64)+`…"`) {
		t.Fatalf("provider not bounded/sanitized: %s", bad)
	}
}
