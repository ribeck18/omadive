# Native Wayland click benchmark

This opt-in Linux integration test runs the [15 × 15 click sprint](../../cmd/clickbench/index.html) on a private headless Sway desktop. It uses a disposable Chromium profile, a virtual pointer on that compositor and local WebSocket servers. No API keys, physical input devices or visible windows are needed.

Run as a regular user with `sway` and `chromium` on PATH. Sway must support `ext-image-copy-capture-v1` with shared memory and `wlr-virtual-pointer-v1`. The test needs permission to open private Unix sockets and listen on loopback. Sway 1.12 with the software renderer works.

```sh
# Run each sprint for a minute, then check static and changed frames.
OMADIVE_WAYLAND_BENCH=60s go test -v -count=1 ./tools/waylandbench

# Run a short check of explicit tool continuation.
OMADIVE_WAYLAND_BENCH=10s go test -v -count=1 -run TestWaylandClickSprint/OpenAIWire ./tools/waylandbench

# Check speech and labeled clicks without running the grid.
OMADIVE_WAYLAND_BENCH=1s go test -v -count=1 -run TestWaylandInbox ./tools/waylandbench
```

Set `OMADIVE_WAYLAND_CSV` to an existing absolute directory to save one uniquely named file per run with per-click timings. Without it, the test prints aggregate results only.

| Case | Source and scale | Local provider behavior |
| --- | --- | --- |
| GeminiWire | 1280 × 800 at 1× | Acts when the next JPEG arrives |
| OpenAIWire | 1280 × 800 at 1× | Waits for a response request after the tool result and next JPEG |
| HiDPI | 5120 × 2880 at 2× | Uses GeminiWire with 1280 × 720 JPEGs and 2560 × 1440 logical coordinates |

All cases exercise the production Wayland capture, image change gate, JPEG encoder, WebSocket driver, stream dispatcher, normalized coordinate mapping and fast Hands executor. The visual detector sees only JPEGs and sends a single left click for the lime region. Chromium DevTools starts the page timer and retrieves the page's trusted click records. Each run uses seed 123 for repeatable target positions.

The test fails on capture fallback, missed squares, dropped actions or fewer than **150 confirmed hits/min**. The change interval includes the 5 FPS sampler limit. The reported model interval measures the local WebSocket and pixel detector, and execution measures dispatch through the virtual pointer write. The page counts actual clicks within its time limit.

The separate `TestWaylandIdleChange` checks the capture budget without the 200 ms rate limit masking the result. Ten CSS background changes are each preceded by 250 ms of a static desktop. The test checks for zero idle emissions, p50 presentation-to-JPEG below 15 ms, and p50 CSS-change-to-JPEG below 40 ms at 1280 × 800. Use a normal build for latency measurements.

These measurements isolate local overhead. The simulated services both accept 5 FPS. Remote models have their own rate limits, inference and network latency. The private compositor also replaces the normal Hyprland warp and uinput click. Use [clickbench](../../cmd/clickbench) for explicit cloud-provider measurements.

## Inbox regression

`TestWaylandInbox` needs `grim`, `tesseract` and English language data. It renders an [offline inbox](testdata/inbox.html) on a 5120 × 2880 display at 2× scale. The harness intercepts the Gmail launch and reveals that page. Omadive uses screen pixels and a virtual pointer. The mock provider checks for the fixture's blue button in the verification crop and makes no speech action proposals. DevTools observes the page's trusted click log and draft visibility.

The held push-to-talk case feeds cumulative transcript updates. It requires a visible draft after exactly one correct click before allowing key release. The typed case supplies a labeled tool call with no coordinates. Two adversarial cases require an error with zero clicks. One shows two identical Compose controls and the other covers Compose with a Delete button after capture. Timings start at transcript or typed input delivery and exclude microphone recognition, cloud inference and Gmail network latency.

## Optional live OpenAI inbox trial

`TestOpenAIInbox` is a **billable** test. It skips unless `OMADIVE_OPENAI_INBOX` explicitly selects one mode. It uses the configured OpenAI key and Realtime model, a fresh private display and the synthetic inbox above. Voice modes need FFmpeg to decode the [AI-generated speech recording](testdata/command.opus) made with OpenAI's Marin voice. The normal offline benchmark flag alone never enables this test.

```sh
# Choose one. Each invocation opens a separate provider session.
OMADIVE_OPENAI_INBOX=ptt go test -count=1 -v -run '^TestOpenAIInbox$' ./tools/waylandbench
OMADIVE_OPENAI_INBOX=vad go test -count=1 -v -run '^TestOpenAIInbox$' ./tools/waylandbench
OMADIVE_OPENAI_INBOX=typed go test -count=1 -v -run '^TestOpenAIInbox$' ./tools/waylandbench
```

The recording asks for Gmail, a new email to John Doe, the subject “Hello World”, a Python script and finally a send. The test intercepts the URL launch and allows only a single left click on Compose. It cancels at the main response's first proposed tool, before entering a recipient, typing or sending. The typed trial starts with the inbox visible and requests just the Compose click. No real microphone, personal shortcuts, physical input devices, accounts or desktop frames enter the experiment.

The voice clock starts at the first of 150 ms of leading silence. Push-to-talk (`ptt`) includes connection setup while audio buffers. Hands-free (`vad`) starts with the main socket connected and waits for server speech detection. Both must produce live transcript updates, a trusted Compose click and a visible draft **before playback ends**, followed by an audio commit. This measures the speech and visual verification path including network delays. Gmail's actual page load time and physical Hyprland input remain outside this test.
