# Omadive direct streaming implementation report

December 21, 2026 · Local branch `codex/direct-streaming` · Base `b011e02`

> **Historical results.** These measurements predate continuous listening by
> default, immediate transcript scheduling, tab recovery and the revised click
> path. They describe the earlier build. See the [current setup and controls](../README.md)
> and [architecture](ARCHITECTURE.md) for today's behavior.

## Result

The local loop cleared the target of **150 correct clicks in 60 seconds**.
A private Wayland desktop recorded 295 hits in each of three final runs.
Adding 300 ms to every simulated model decision in a separate Chromium
run produced 171 hits. The page reported zero misses across all six runs.

**These grid runs measured local performance.** The subsequent
[OpenAI inbox trials](OPENAI-VERIFICATION.md) measured real speech and
visual verification on an isolated desktop. No cloud model was timed
on the grid. A local detector calculated the centroid of the lime pixels
from JPEG images. It received no DOM, seed, cell index or geometry.
Each result passed through a production WebSocket driver, tool parser,
normalized coordinate mapping and fast executor. This measures software
overhead and the effect of a controlled delay. It does not establish a
general model's ability to locate, reason about or operate desktop controls.

## Measurement

The [grid](../cmd/clickbench/index.html) contains 225 cells. Exactly one
lights up, and only a trusted hit advances the sequence. Browser startup
and the connection handshake happen before the clock starts. Each round
includes first capture and the first decision. The target allows an
average of 400 ms from illumination to the next correct click.

| Capture and input | Local WebSocket protocol | Hits / attempts in 60 s | Accuracy | Target-to-hit p50 / p95 (ms) |
|---|---|---:|---:|---:|
| Wayland 1280×800 | Gemini | 295 / 295 | 100% | 203.7 / 204.7 |
| Wayland 1280×800 | OpenAI | 295 / 295 | 100% | 203.7 / 204.9 |
| Wayland 5120×2880 at 2× | Gemini | 295 / 295 | 100% | 203.4 / 209.0 |
| Chromium CDP | Gemini | 299 / 299 | 100% | 200.5 / 208.6 |
| Chromium CDP | OpenAI | 299 / 299 | 100% | 200.5 / 212.0 |
| Chromium CDP with 300 ms extra per decision | OpenAI | 171 / 171 | 100% | 350.0 / 351.9 |

### Where time went

The local controls accepted up to five frames per second. The roughly
200 ms sampling interval dominated the fast runs. Below are independent
stage medians in milliseconds. The page measures a hit after dispatch,
so the end-to-end column above includes browser event delivery too.

| Run | Target lit to JPEG sent | JPEG sent to tool call | Tool call to input dispatch |
|---|---:|---:|---:|
| Wayland, Gemini protocol | 194.52 | 8.50 | 0.03 |
| Wayland, OpenAI protocol | 194.38 | 8.58 | 0.03 |
| Wayland 5K, Gemini protocol | 195.02 | 7.55 | 0.04 |
| Chromium, Gemini protocol | 191.70 | 7.52 | 1.67 |
| Chromium, OpenAI protocol | 190.57 | 8.56 | 1.66 |
| Chromium, OpenAI protocol with 300 ms extra | 41.07 | 307.61 | 1.82 |

With the sampler already eligible to send, the 1280×800 Wayland test
measured **8.18 ms** median presentation to JPEG and **13.79 ms**
median CSS change to JPEG. No frames arrived during the ten 250 ms static
intervals. The separate populated shared-memory benchmark measured
4.8 ms at 1280×800 and 9.1 ms from 5K to 1280×720 with TurboJPEG. Those
processing times exclude the wait for the compositor.

The Wayland tests used a private headless Sway compositor and a virtual
pointer. The Chromium tests used an isolated profile and CDP. Neither
clicked the user's desktop. Actual Hyprland warp and uinput timing, live
microphone recognition, speaker output and remote model costs remain
unmeasured. The installed Hyprland session advertised the needed capture
protocols. Live device access was disabled in the automated suite.

## What changed in that build

- Direct Gemini Live and OpenAI Realtime sessions send microphone PCM,
  sampled JPEGs and asynchronous tool results over WebSockets. OpenRouter
  remains available. Existing provider-less configurations stay on OpenRouter.
- Persistent Wayland capture tracks focus and transforms, ignores overlay
  animation, and falls back to grim on unsupported systems. A compositor
  stop ends sharing. Fast mode warps the pointer once while QML animates.
- Push-to-talk and optional local wake detection share up to 250 ms of
  pre-roll. The default 20-second follow-up window reuses the connection.
  That build offered optional always-live mode. Typed requests in triggered
  mode kept the microphone local.
- Setup, keyring lookup, provider selection, a runtime live toggle and
  bar status expose the active provider and measured frame rate.
- Independent review found and drove fixes for stale frame timing, repeated
  tools after reconnect, failed batches, late transcripts, interrupted
  command trees, denied Omarchy aliases, lost key release and silent turns.
  The default daemon limit is 25 actions per request. Benchmarks substitute
  a one-minute timer and permit only single left clicks.

## Verification and reproduction

The shuffled race suite passed across 15 Go packages with live-device
tests disabled. Go vet, CLI builds, Omarchy plugin validation and isolated
Quickshell controls passed. Mock WebSockets exercised setup, audio,
tools, cancellation, video, context updates and reconnection. The daemon's
loopback test forced both an orderly rotation and an abrupt disconnect,
then replayed the same call ID and verified one execution.

From the checkout, use distinct CSV directories for new runs.

```sh
go run ./cmd/clickbench -provider local,local-openai -seed 20261221 -csv dist/repeat
go run ./cmd/clickbench -provider local-openai -seed 20261221 -local-delay 300ms -csv dist/repeat-delay
mkdir -p dist/repeat-wayland
OMADIVE_WAYLAND_CSV="$PWD/dist/repeat-wayland" OMADIVE_WAYLAND_BENCH=60s \
  go test -v -count=1 ./tools/waylandbench
```

The original per-click CSVs and Wayland log are local build artifacts in
`dist/benchmarks/`. See the [Chromium guide](../cmd/clickbench/README.md)
and [Wayland guide](../tools/waylandbench/README.md) for prerequisites.

For a **billable** run with configured credentials, the command below
sends only the isolated grid and its instructions to the selected APIs.
[Google's Live video limit](https://aistudio.google.com/docs/live-api/capabilities#send-video)
is one frame per second, so Gemini's documented ceiling for this
one-fresh-frame-per-hit task is about 60 hits/min. The comparison disables
the pass threshold so both scores can be recorded. Use `-provider openai`
without `-min-cpm 0` to enforce the 150-hit threshold on OpenAI alone.

```sh
go run ./cmd/clickbench -provider gemini,openai -seed 20261221 -csv dist/cloud -min-cpm 0
```
