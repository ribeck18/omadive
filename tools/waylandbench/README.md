# Native Wayland click benchmark

This opt-in Linux integration test runs the [15 × 15 click sprint](../../cmd/clickbench/index.html) on a private headless Sway desktop. It uses a disposable Chromium profile, a virtual pointer on that compositor and local HTTP and WebSocket servers. No API keys, physical input devices or visible windows are needed.

Run as a regular user with `sway` and `chromium` on PATH. Sway must support `ext-image-copy-capture-v1` with shared memory and `wlr-virtual-pointer-v1`. The test needs permission to open private Unix sockets and listen on loopback. Sway 1.12 with the software renderer works.

```sh
# Run each sprint for a minute, then check static and changed frames.
OMADIVE_WAYLAND_BENCH=60s go test -v -count=1 ./tools/waylandbench

# Run a short check of explicit tool continuation.
OMADIVE_WAYLAND_BENCH=10s go test -v -count=1 -run TestWaylandClickSprint/OpenAIWire ./tools/waylandbench

# Check speech and labeled clicks without running the grid.
OMADIVE_WAYLAND_BENCH=1s go test -v -count=1 -run TestWaylandInbox ./tools/waylandbench

# Check simultaneous speech, planning and desktop execution in isolation.
OMADIVE_WAYLAND_BENCH=1s go test -v -count=1 -run '^TestWaylandInbox$/^InterleavedNotebook$' ./tools/waylandbench
```

Set `OMADIVE_WAYLAND_CSV` to an existing absolute directory to save one uniquely named file per run with per-click timings. Without it, the test prints aggregate results only.

| Case | Source and scale | Local provider behavior |
| --- | --- | --- |
| GeminiWire | 1280 × 800 at 1× | Acts when the next JPEG arrives |
| OpenAIWire | 1280 × 800 at 1× | Function-call compatibility path with a local detector, 5 FPS |
| OpenAIWire30FPS | 1280 × 800 at 1× | Same detector and wire protocol, 30 FPS |
| HiDPI | 5120 × 2880 at 2× | Uses GeminiWire with 1280 × 720 JPEGs and 2560 × 1440 logical coordinates |

All cases exercise the production Wayland capture, image change gate, JPEG encoder, WebSocket driver, stream dispatcher, normalized coordinate mapping and fast Hands executor. The visual detector sees only JPEGs and sends a single left click for the lime region. Chromium DevTools starts the page timer and retrieves the page's trusted click records. Each run uses seed 123 for repeatable target positions.

The test fails on capture fallback, missed squares, dropped actions or fewer than **150 confirmed hits/min**. The change interval includes the sampler limit for the selected case. The reported model interval measures the local WebSocket and pixel detector, and execution measures dispatch through the virtual pointer write. The page counts actual clicks within its time limit.

The separate `TestWaylandIdleChange` checks the capture budget without the 200 ms rate limit masking the result. Ten CSS background changes are each preceded by 250 ms of a static desktop. The test checks for zero idle emissions, p50 presentation-to-JPEG below 15 ms, and p50 CSS-change-to-JPEG below 40 ms at 1280 × 800. Use a normal build for latency measurements.

These measurements isolate local overhead. The two OpenAIWire cases isolate the effect of changing the local capture rate. Remote models have their own rate limits, inference and network latency. The private compositor also replaces the normal Hyprland warp and uinput click. Use [clickbench](../../cmd/clickbench) for explicit cloud-provider measurements.

## Inbox regression

`TestWaylandInbox` needs `grim`, `wtype`, `tesseract` and English language data. It renders an [offline inbox](testdata/inbox.html) or a [notebook](testdata/notebook.html) on a 5120 × 2880 display at 2× scale. A scripted provider responds to live inference requests. Each request must contain the latest words and window context, and previous tool results must have reached the provider. Omadive receives no click coordinates or DevTools access. The harness reads Chromium's trusted event log and checks the resulting page.

All four speech cases require exactly one trusted click and a visible result before speech ends.

| Case | What the test verifies |
| --- | --- |
| `ContinuousSpeech` | The script adds words during inference. After a simulated window launch and address-bar navigation, the provider must see the painted inbox before proposing Compose. Chromium must receive trusted text input for John in the focused recipient field. |
| `TabRecovery` | A Compose lookup in a competing blank tab fails. A coordinate guess leaves the pointer unmoved. The script uses Ctrl+Tab to return to the inbox, checks the screen and clicks Compose without opening another tab. |
| `RenameNotebook` | The click on Rename prompts a fresh decision from the updated screen without another word from the user. The executor types the title in the focused editor. |
| `InterleavedNotebook` | The private pointer sends the Rename click and holds its result. While it is pending, the microphone pump must deliver another audio packet and `LiveUpdater` must deliver the new title and a screenshot showing the editor. The script prepares the title during that interval. Only after the click succeeds and the next decision arrives can typing begin. |

The typed case supplies a labeled tool call. Two adversarial cases require an error with zero clicks. One shows two identical Compose controls and the other covers Compose with a Delete button after capture. These tests measure local execution and exclude speech recognition, cloud inference and Gmail network latency.

## Compatibility checks for the older wait tools

`TestWaylandWait` needs the same programs as the inbox test. It clicks a button on a [page](testdata/loading.html) that loads in visible steps for 1.5 seconds. A `settled` and a `text` wait must not end before the page is ready, and must end within 0.9 and 1.8 seconds after it. It also checks that a blinking text cursor doesn't count as a change, and that a plain `sleep` command on a page that keeps moving stops at its own limit.

```sh
OMADIVE_WAYLAND_BENCH=1s go test -v -count=1 -run '^TestWaylandWait$' ./tools/waylandbench
```

## Changing-screen fast loop

`TestWaylandFastLoop` exercises production command parsing, scheduling and
point checks on a [synthetic round](testdata/fast_loop.html). A local HTTP
server reads the JPEGs and deliberately delays a bare wait. The newer
ready frame must win and produce one trusted click within a second.
The page validates the actual target and timing. No API credentials
are used.

```sh
OMADIVE_WAYLAND_BENCH=1s go test -count=1 -v -run '^TestWaylandFastLoop$' ./tools/waylandbench
```

## Optional live OpenAI timing trials

The commands in this section **spend OpenAI credits**. Each requires its
own explicit opt-in. The private game uses the real Terra decision path
and only permits a left click on the isolated display. The short voice
trial uses a synthetic “Open my Gmail” recording and an in-memory launch
callback. It never opens Gmail. Compare the normal local matcher with
`model` to measure a request that involves Terra. FFmpeg is required
to decode the voice fixture.

```sh
OMADIVE_FAST_TERRA=1 go test -count=1 -v -run '^TestFastLoopTerra$' ./tools/waylandbench
OMADIVE_FAST_VOICE=1 go test -count=1 -v -run '^TestFastVoice$' ./tools/waylandbench
OMADIVE_FAST_VOICE=model go test -count=1 -v -run '^TestFastVoice$' ./tools/waylandbench
```

For the private game, set `OMADIVE_FAST_TERRA_TIER=standard` or `fast`
to override the configured tier for that process. Use
`OMADIVE_FAST_TERRA_WARM=1` to allow 1.5 s for the initial connection
before sending the request. Set `OMADIVE_FAST_TERRA_DELAY_MS` between
400 and 1600 to vary readiness. The default is 900. Keep the same
delays on each tier. The first image can land anywhere in the 300 ms
scheduling interval, so a single delay can skew results.

For model-only measurements the following matrix runs 50 matched
synthetic tasks at each combination of `none` and `low` reasoning and
standard and paid Fast service. It sends generated images over warmed
WebSockets. Run it separately from latency-sensitive desktop trials.

```sh
OMADIVE_TERRA_BENCH=1 go test -count=1 -v -run '^TestTerraMatrix$' -timeout=25m ./internal/stream
```

Choose a smaller sample with `OMADIVE_TERRA_BENCH_N` and one or more
of `none-std,none-fast,low-std,low-fast` in `OMADIVE_TERRA_BENCH_CELLS`.
Use `OMADIVE_TERRA_BENCH_START` for a one-based starting task. The
default end is task 50. See [benchmark details](../terra-bench.md) for
the paired resolution test and [results](../../docs/FAST-LOOP-RESULTS.md)
for the measurements. For interactive checks on your own desktop use
the [live test checklist](../../docs/FAST-LOOP.md).

## Optional live OpenAI inbox trial

`TestOpenAIInbox` is a **billable** test. It skips unless `OMADIVE_OPENAI_INBOX` explicitly selects one mode. It uses the configured OpenAI key and Responses model, a fresh private display and the synthetic inbox above. Voice modes need FFmpeg to decode the [Gmail recording](testdata/command.opus) or the [new browser recording](testdata/browser.opus). Both use AI-generated speech with OpenAI's Marin voice. The normal offline benchmark flag alone never enables this test.

```sh
# Choose one. Each invocation opens a separate provider session.
OMADIVE_OPENAI_INBOX=browser go test -count=1 -v -run '^TestOpenAIInbox$' ./tools/waylandbench
OMADIVE_OPENAI_INBOX=vad go test -count=1 -v -run '^TestOpenAIInbox$' ./tools/waylandbench
OMADIVE_OPENAI_INBOX=typed go test -count=1 -v -run '^TestOpenAIInbox$' ./tools/waylandbench
```

The original recording asks for Gmail, a new email to John Doe, the subject “Hello World”, a Python script and finally a send. The `browser` recording starts with “Open a new browser and go to my email” and continues with a draft request. The model receives a synthetic webmail preference and competing browser and email app shortcuts. Browser mode must open a new window and navigate in it. The harness simulates browser launches and address-bar navigation to `mail.google.com`. A fallback through `xdg-open` after opening the new window fails the test. Only a single left click on Compose can reach the page. The test ends as soon as it sees the trusted click and visible draft. It limits actions and live responses and has a 15-second timeout. The typed trial starts with the inbox visible and requests just the Compose click. No real microphone, personal shortcuts, physical input devices, mail accounts or desktop frames enter the experiment.

The voice clock starts at the first of 150 ms of leading silence. Both voice modes start with the final transcription socket connected and use server speech detection. Both must produce live transcript updates, a trusted Compose click and a visible draft **before playback ends**. This measures speech and click timing including network delays. Gmail's actual page load time and physical Hyprland input remain outside this test.

## Optional live OpenAI story trial

`TestOpenAIStory` is also **billable** and opt-in. The [recording](testdata/story.opus), AI-generated with OpenAI's Marin voice, asks for a new document, pauses, describes a 500-word story, pauses again and adds to it while the story is being written.

```sh
OMADIVE_OPENAI_STORY=1 go test -count=1 -v -run '^TestOpenAIStory$' ./tools/waylandbench
```

The document must open before the story has been described. The story must have at least 350 words and must keep growing while the voice is talking. No decision may be cancelled once it has acted. The test allows a few editing keys, no commands, at most 12 actions per request, and stops after 25 decisions or 60 seconds.
