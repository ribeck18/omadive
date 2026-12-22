# OpenAI speech and click verification

December 21, 2026 · Local branch `codex/direct-streaming`

## What failed

The conversation model received microphone audio continuously, but the
desktop waited for a completed turn before doing useful work. Its original
click tool also accepted a coordinate estimate on a reduced screenshot.
Mapping a point correctly to a 5K monitor could still put the pointer on
the wrong control. A new tool call could try a different point.

[Live transcription](../internal/stream/openai_live.go) now feeds reversible
navigation into the ordered executor during speech. The conversation
model receives the full audio and completed actions. [Control selection](../internal/agent/target.go)
requires an exact label or a separate visual check of an unlabeled icon.
The executor stops when it cannot verify a proposed target.

## Real OpenAI trials

The test used `gpt-realtime`, `gpt-live-transcribe`, a
[synthetic recording](../tools/waylandbench/testdata/command.opus) and a
[local Chromium inbox](../tools/waylandbench/testdata/inbox.html).
The recording asks for Gmail, a draft to John Doe, the subject “Hello
World”, a Python script and a send. It contains one continuous spoken
instruction. Both trials used real-time audio playback into the stream,
5K Wayland capture at 2× scale, local English OCR, a live OpenAI visual
check and a virtual pointer. The agent received no DOM or button position.

| Trial | Inbox visible | Draft visible | Audio ended | Main audio committed | Live updates |
|---|---:|---:|---:|---:|---:|
| Push-to-talk, cold connection | 1.429 s | 3.990 s | 9.025 s | 9.118 s | 33 |
| Server speech detection, connected | 1.948 s | 3.869 s | 9.025 s | 9.243 s | 33 |

Times start at playback, including 150 ms of leading silence. The cold
trial began recording before connecting. Its main socket was ready at
606 ms. In both trials Chromium reported exactly one trusted Compose
click and a visible draft more than five seconds before speech ended.
The next proposed tool was `type`. The test ended before executing it.
A separate typed request to click Compose produced a visible draft in
about 1.72 seconds in an earlier live trial.

The harness intercepted the requested Gmail URL and revealed the local
page on a private Sway display. The clock therefore includes OpenAI
network and inference latency and excludes real Gmail loading and sign-in.
There was no use of a personal desktop, microphone or mailbox. No recipient
was entered and no email was sent. These are individual observations,
not guarantees of recognition accuracy or a maximum response time.

An early trial using a robotic speech synthesizer produced an unclear
opening phrase. Early navigation waited for the main response. The live
driver now supplies desktop vocabulary hints. A user correction can stop
pending work but cannot undo an already completed launch or click.

## Local verification

- **Omarchy.** A separate offline test used the installed Hyprland 0.57.2
  nested on private headless Sway with a 5120×2880 output at 2× scale.
  A virtual keyboard exercised Omarchy's `o.bind_hold`. Ordinary pointer
  injection initially passed the held modifiers to Chromium. The revised
  Hyprland dispatch delivered one trusted click with no modifiers. Both
  the default talk chord and a custom Super + Shift + J chord were tested.
  The custom chord registered its release after the click in both runs.
  From the Compose transcript update to a visible draft took 609 and
  657 ms in those two runs. This test used simulated transcript updates
  and a local visual verifier. It did not exercise the physical microphone
  or kernel input device.
- **Wrong controls.** The private inbox tests required zero clicks for a
  duplicate Compose button and for a Delete button covering the target
  after capture. Other tests covered a wrong cursor position, changed
  tabs, moved or disabled buttons, stale voice events, interrupted requests,
  the previous window remaining visible for three seconds and a click
  followed by premature typing in a single model response.
- **Speed.** The [15×15 sprint](../cmd/clickbench/index.html) recorded
  **295 correct clicks, zero misses in 60 seconds** on both the private
  1280×800 Sway run and a separate nested 5K Hyprland run. Each used the
  OpenAI WebSocket protocol and a local JPEG color detector. This is a
  measure of the capture, transport and pointer loop. It does not predict
  cloud model throughput or the speed of verified desktop clicks.
- **Build checks.** `go vet ./...` and the full shuffled race-test suite
  passed. The four opt-in offline inbox tests also passed under the race
  detector. The extra nested Hyprland checks used a local test overlay.
  The [checked-in harness](../tools/waylandbench/README.md) uses private
  Sway and offers separate opt-in, billable OpenAI trials.

## Use the updated checkout

Run `./bin/omadive quit && ./bin/omadive start` from the repository.
Keep your existing settings. Hold the shortcut configured in
`bind_push_to_talk`. Run `./bin/omadive watch` to follow live transcripts
and actions. Use `./bin/omadive stop` or the configured stop shortcut to
cancel. If the action is ambiguous, bring the desired window forward and
name the exact visible control.

For a checkout-launched daemon, timing logs normally go to
`~/.local/state/omadive/omadive.log`. Look for `early=true` and
`method=cdp`, `method=atspi`, `method=ocr` or `method=icon`.
A live transcription failure leaves the main audio turn available and
can delay action until the end of the instruction. The additional audio
connection and small visual checks can incur [OpenAI API charges](https://developers.openai.com/api/docs/pricing/).
The architecture guide explains [what the executor checks](ARCHITECTURE.md#openai-control-selection).
