# OpenAI live desktop verification

December 21, 2026 · Local branch `codex/direct-streaming`

## What changed

The old speech path matched phrases locally, limited the actions it would
consider during speech and passed the main model a summary after release.
That lost context such as the user's choice of browser. A separate problem
was that the modifiers holding the microphone open could also modify a
shortcut or click sent to an application.

The [live driver](../internal/stream/openai_live.go) now asks the **primary
Realtime model** to act on the current cumulative transcript during speech.
The [scheduler](../internal/agent/speech.go) keeps the latest words while a
response is in progress. The model sees the current desktop, focused window,
live Hyprland shortcuts, Omarchy command catalog, optional user preferences
and the conversation's actual calls and results. It can issue multiple
actions per response and act again when the screen changes after a tool.
Input runs in order. The microphone and screen streams stay active.

A live `done` yields until more speech arrives. Release or server speech
detection commits the complete audio for the same task. The model can
type, submit and run commands **before** this point. A later correction
cannot undo an effect that has already occurred.

[Browser operations](../internal/agent/browser_navigation.go) request a
new window through Omarchy, identify it among Hyprland clients and keep
subsequent URL loads in that window. Focus checks reject input if another
browser takes over. [Click verification](../internal/agent/target.go) still
requires an exact control or an independently checked icon. The tool
reports failed checks so the model can inspect the screen and recover.

## Live service results

These are single successful push-to-talk runs using `gpt-realtime` and
`gpt-live-transcribe`. Both ran from a cold connection, with 150 ms of
leading silence included in the clock. The [opt-in harness](../tools/waylandbench/openai_inbox_test.go)
stops at a trusted Compose click and a visible draft. The audio duration
column gives the full length of each recording without pre-roll.

| Synthetic instruction | Socket ready | Window requested | Inbox visible | Draft visible | Recording |
|---|---:|---:|---:|---:|---:|
| [Open a new browser and go to my email…](../tools/waylandbench/testdata/browser.opus) | 0.555 s | 2.143 s | 3.636 s | **5.126 s** | 11.16 s |
| [Open my Gmail and start composing…](../tools/waylandbench/testdata/command.opus) | 0.535 s | Existing window | 2.077 s | **3.803 s** | 8.86 s |

Both recordings used AI-generated speech. The browser trial returned
`browser.new_window`, then `browser.navigate`, then a labeled Compose
click. It received 16 transcript updates and completed four live model
responses before the test stopped. The direct Gmail trial received 11
updates and two live responses. Each produced exactly one trusted click
before release or speech commit.

The test used a synthetic preference for Gmail and competing browser and
email-app shortcuts. The harness simulated browser launches and address-bar
input. The [inbox](../tools/waylandbench/testdata/inbox.html) ran in real
Chromium on an isolated 5120×2880 Wayland desktop at 2× scale. The executor
used local OCR, a live OpenAI crop check and a virtual pointer. It received
no DOM access or button coordinates. No personal desktop, live microphone,
mail account or personal shortcut list was sent. The harness never entered
a recipient or sent a message. Timing excludes Gmail loading and sign-in.

Earlier development runs exposed two issues. The model sometimes proposed
a generic app launch on an incomplete phrase. It also selected `open_url`
after creating a window, which could lose that window. The new path groups
the initial burst of transcript deltas, permits the model to yield without
a tool call, rejects fuzzy desktop-app substitutions and scopes URL loads
to the confirmed window. The results above do not establish a reliability
percentage. Timing and word recognition can vary.

## Independent checks

- **Real WebSockets with scripted responses.** The [daemon test](../internal/daemon/openai_flow_test.go)
  drove two local sockets through the production audio and desktop loops.
  It checked five live revisions, fresh JPEGs, the shortcut prompt, action
  outputs and three desktop actions before release. A repeated submission
  under a different call ID was suppressed after release.
- **Private Wayland.** All five [offline cases](../tools/waylandbench/inbox_test.go)
  passed, including under the Go race detector. A scripted model opened
  a simulated new browser and navigated to the inbox. In an ordinary
  build, the inbox was visible 688 ms after the first partial and the
  verified draft took another 505 ms. A separate notebook test clicked
  Rename and typed “Citrine” into the focused field in 708 ms, without
  waiting for more words. A typed request also worked. Duplicate Compose
  controls and a target covered with Delete both received zero clicks.
- **Private Hyprland.** A separate nested test exercised input with
  Super+Shift+J held. Address-bar navigation took about 16 ms and a
  custom global shortcut took about 65 ms. The release was recognized.
  The test covered accented and Chinese text, multiple lines, double
  clicks, dragging and scrolling. Chromium rendered a supplementary
  Unicode emoji incorrectly in one experiment. A conflicting global wheel
  binding returns an error. The physical keyboard and microphone were
  outside the test. A local read-only check parsed all **243** distinct
  keyboard entries in the current shortcut sheet without pressing them.
- **Adversarial review.** Regression tests cover stale live revisions,
  cancelled and superseded speech, a new VAD turn during manual commit,
  lost transcription while tools are queued, malformed tool retries,
  inputs targeting a previous window and focus stolen by a different
  browser. A separate check rejects repeated submissions while allowing
  intentional repetition in an ordered batch.
- **Speed.** The [15×15 grid](../cmd/clickbench/index.html) recorded
  **295 correct hits and zero misses in 60 seconds** on private Sway with
  the OpenAI WebSocket protocol and a local JPEG detector. This measures
  local capture, transport and input. It gives no cloud-model click rate.
- **Build checks.** `go vet ./...` and `go test -race -shuffle=on -count=1
  -timeout=150s ./...` passed. See the [test guide](../tools/waylandbench/README.md)
  for the isolated grid, inbox and opt-in billable trials.

## Run the checkout

Start with `./bin/omadive start`. If an older daemon is running, use
`./bin/omadive quit` first. Run `./bin/omadive watch` to follow transcripts
and actions. Hold the configured talk shortcut and speak normally. A short
request, slow connection or failed live transcription can still put the
first action after release. Always-live mode is optional.

Name the service explicitly or set a preference such as
`desktop_context = "I use Gmail for webmail."` in
`~/.config/omadive/config.toml`. Apply preferences with
`./bin/omadive config-reload`. Preferences are sent to the direct provider.

Use the configured stop shortcut or `./bin/omadive stop` to cancel.
Checkout timing logs normally go to `~/.local/state/omadive/omadive.log`.
Look for `early=true` and `method=cdp`, `method=atspi`, `method=ocr` or
`method=icon`.
