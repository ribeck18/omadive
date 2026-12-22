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
