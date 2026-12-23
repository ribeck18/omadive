# Omadive fast loop measurements

December 23, 2026 · Omarchy Linux · OpenAI GPT-6.1 Terra

**The default tier missed the 600 ms decision gate.** In a private game with a
changing screen, all six Fast trials clicked the right target in under a
second. None of the six standard trials did. The 650 ms target was met in
two Fast trials. The higher-priced tier remains off by default.

The trials used generated screens, isolated Wayland desktops and recorded
speech. A real Krillion round, the physical pointer on your machine and a
live microphone still need the [live checks](FAST-LOOP.md). There is no
claim of general desktop accuracy or parity with Skydive.

## What got faster

| Measure | December 23 reference | Goal | Measured on standard | Measured on Fast |
|---|---:|---:|---:|---:|
| Notice a screen change | 194 ms | 50 ms | 27 ms locally | Same local capture |
| First command in the image benchmark, instant | 1,263 ms | 550 ms | 835 ms | 676 ms |
| Checked ordinary click in the private game | 634 ms | 50 ms | 29 ms | 15 ms |
| Target ready to trusted click in the private game | ~2,090 ms | 650 ms | 1,303 ms | 789 ms |
| End of spoken “Open my Gmail” to local launch | ~2,050 ms | 850 ms | 164 ms | Untested |
| Same recording with the shortcut disabled | ~2,050 ms | 850 ms | 970 ms | Untested |

These are medians. The reference column comes from the original plan.
The tasks differ, so only the controlled comparisons below isolate a
particular change. Different rows come from different trials. Adding the
medians would miss scheduling delay and overlap. All percentiles here use
nearest rank, taking the lower middle value for an even count. With five
or six samples, p95 is the slowest observation.

### Capture rate

A local detector clicked a changing target for 30 seconds per setting on
the same headless compositor. The capture limit was the only change.

| Limit | Correct hits | Change p50 | Change p95 |
|---|---:|---:|---:|
| 5 fps | 148/148 | 193.85 ms | 194.77 ms |
| 30 fps | 806/806 | 27.21 ms | 28.23 ms |

That is an 86% reduction in median detection time. The detector bypasses
Terra. An explicit lower frame limit in an existing config still applies.

### Model latency and accuracy

The [200 scored responses](data/terra-2026-12-23.csv) cover 50 matched
1280 × 800 images at each effort and tier, rotating the order. Each group
has ten examples each of a button, a row action, an icon, a click followed
by typing and a case where waiting is correct. The clock starts with the
request on a warmed WebSocket and stops at the first complete command,
including a bare wait. The matrix uses an early version of the compact
prompt and line reader. The current harness uses the production reader.

| Service | Effort | First p50 | First p95 | Complete p50 | First ≤600 ms | Scored correct |
|---|---|---:|---:|---:|---:|---:|
| Standard | none | 835 ms | 1,361 ms | 884 ms | 0/50 | 50/50 |
| Standard | low | 815 ms | 1,282 ms | 853 ms | 0/50 | 50/50 |
| Fast | none | 676 ms | 922 ms | 706 ms | 16/50 | 50/50 |
| Fast | low | 712 ms | 988 ms | 743 ms | 7/50 | 50/50 |

Excluding wait cases, the first-command medians were 835, 842, 678 and
722 ms respectively. Instant did not consistently beat low. The easy
bitmap tasks allow a coordinate margin of 15 on a 0–1000 axis. They test
the command choices and coordinates without running a desktop click.

A quota interruption left 107 scored responses. After the refill, the run
resumed with the missing 93 combinations. Twenty rejected attempts are
excluded from timing and accuracy. All 200 scored target, tier and effort
combinations are unique.

A separate [paired resolution experiment](data/resolution-2026-12-23.csv)
used standard service, instant effort and high image detail. All 30
responses passed stricter checks with no coordinate margin. The eight
action cases at each size gave medians of 954 ms at 1280 × 800, 1,061 ms
at 960 × 600 and 945 ms at 768 × 480. Each size also had two correct
yields. There was no consistent speed benefit to justify losing detail.

### Full loop on a moving screen

The [twelve game trials](data/rounds-2026-12-23.csv) used real Terra,
a fresh private Sway and Chromium session, a synthetic instruction
prefix and a 1.5 s connection warm-up. The loading animation ran for
725–975 ms in 50 ms increments to vary where readiness fell in the
300 ms scheduling interval. The model saw only screenshots. The page
independently recorded trusted browser input and the target bounds.

| Service | Correct clicks | Under 1 s | ≤650 ms | Ready to click p50 / p95 | Winning decision p50 / p95 | Click p50 / p95 |
|---|---:|---:|---:|---:|---:|---:|
| Standard | 6/6 | 0/6 | 0/6 | 1,303 / 1,722 ms | 1,114 / 1,568 ms | 29 / 52 ms |
| Fast | 6/6 | 6/6 | 2/6 | 789 / 913 ms | 543 / 675 ms | 15 / 27 ms |

In the original Krillion log, 26 of 56 decisions called only a wait tool.
Eight clicks also included a wait. Those waits checked the screen for a
change, a stable image or text.

The private game used **zero wait tools**. Each tier still produced **19
discarded yields** and one canceled look. A yield neither sleeps nor takes
a desktop step. The model can still charge for it. This is a different
game, so the result does not establish the Krillion acceptance criterion.

The click measurement includes checking the nominated point against a
fresh screenshot. Irreversible controls and icons also require a close-up
and a second comparison. Their cost is outside this ordinary-click result.

### Speech and continued instructions

The [ten voice trials](data/voice-2026-12-23.csv) alternated two routes
for a single recording. Both used the real speech services and an
instrumented launcher. The clock starts at the last voiced audio sample,
so it includes speech detection delay. No real inbox was opened.

| Route | Median | Slowest | ≤850 ms |
|---|---:|---:|---:|
| Local shortcut | 164 ms | 1,064 ms | 4/5 |
| Terra decision | 970 ms | 1,217 ms | 2/5 |

Four local launches used the live caption. One needed the final
transcript. A shortcut still incurs speech processing and may overlap
prefix preparation.

An earlier synthetic inbox check opened one draft with exactly one trusted
click in each of three scenarios. Both spoken scenarios acted during
speech. A cold typed request that fell back to HTTP took 7.178 seconds
to display the draft. The warmed results do not describe cold starts.

A long-form trial initially lost an added detail. A later run produced 510
words with 1,477 of 2,872 characters entered during speech. Inspection
caught an old completion signal ending the newly extended request early.
This led to further fixes and deterministic regression tests. The earlier
result alone cannot certify that every spoken correction works.

The API key reached its spending limit during a later rerun. The three
inbox retries were rejected by the provider. Those attempts contribute
no timing data. The final changes to speech and interruption handling
were checked offline.

### Checks on the integrated build

- A scripted model on a private Wayland desktop delayed its first answer.
  The next look won and clicked the right target once in 218 ms. This
  measures the local loop with scripted timing, not the speed of Terra.
- A private browser accepted Rename, typing `copper sky` and Return once
  per run in eight consecutive runs without a test delay after the click.
  Save skipped the close-up. Send, Delete and the pin icon each received
  exactly one click. Hover and pixel changes sometimes required another
  close-up or a fresh decision.
- The annotation layer drew four shapes on the requested second output
  at 2× scale and cleared them on expiry. The first output was unchanged.
  This used private Sway and Quickshell sessions with test theme values.
- The shuffled Go race suite and `go vet ./...` passed. Regression tests
  cover corrections during an active response, holding the next text
  chunk on “stop”, returning to the same task after a pointer pause, and
  rejecting late context from a previous speech segment.

## Usage and cache behavior

The matrix recorded 460,356 input tokens, including 240,234 cached reads
and 219,522 cache writes, plus 2,453 output tokens. The provider reported
zero reasoning tokens. These counts total 462,809 tokens. Cache reads
and writes are subsets of the input count.

The **estimated $0.45** covers only the 200 scored decisions. This uses
[Terra pricing](https://developers.openai.com/api/docs/models/gpt-6.1-terra)
of $1.00 per million ordinary input tokens, $0.05 for cached reads, $1.25
for 30-minute writes and $5.00 for output, with the
[Fast multiplier](https://developers.openai.com/api/docs/guides/fast-mode/)
of two applied per Fast row. It excludes speech, other trials, interrupted
requests and any unreported usage. It cannot establish a cost per hour.

On this installation, 280 allowed Omarchy routes went from 22,932 to
7,701 bytes of catalog text. Instructions plus catalog went from 27,232
to 11,599 bytes, a 57% reduction before personal shortcuts, preferences
and tool declarations. In a separate transport probe, switching effort
reused 3,122 tokens and two concurrent child responses each reused 3,144
tokens from their parent. Both returned the expected answer. Actual cache
reuse varies with prefix length and prior requests.

## How to repeat the checks

- See the [local desktop benchmark](../tools/waylandbench/README.md) for
  the free, isolated test suite and the optional real model and speech runs.
- See the [Terra benchmark](../tools/terra-bench.md) for the billable
  matrix, scoring and paired resolution controls.
- Use the [live checklist](FAST-LOOP.md) and its offline form for mouse
  takeover, real displays, corrections and game timing. Keep counts for
  failed, early, late and repeated actions alongside your latency numbers.
