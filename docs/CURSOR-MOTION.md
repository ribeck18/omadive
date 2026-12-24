# Smooth cursor motion and click timing

Review and proposed implementation for `increase-reliability` at `ed6656f`, December 23, 2026. This document supersedes the earlier cursor proposal. The baseline findings below refer to that revision.

## First implementation

The first pass keeps physical input independent of rendering. The overlay starts toward the target during the point check, stays clear of the comparison area and accelerates once verification finishes. At normal speed, ordinary moves request 35–120 ms and the remaining trip after verification requests 18–48 ms. The overlay starts matching click feedback on arrival. These changes do not add a presentation acknowledgement or pace physical drags.

In an offscreen replay of a 500 logical pixel move with a simulated 26 ms check, the previous controller reached the target about 174 ms after input and the updated one reached it 27 ms after input. These are simulated controller positions sampled every millisecond. Live desktop timing depends on event delivery and display refresh. The synchronization and drag work below remains optional follow-up if this still looks too far behind.

**Goal** — When Omadive controls a visible pointer, the user should see its tip on the target when the button goes down. During a drag, the item should follow the tip until release. Keep the fast loop responsive and measure the extra time users actually experience.

## What changed since the first review

The previous checkout (`f8e0257`) is now archived. The two revisions diverged at `99a8685`. The current branch has 16 commits since that base. Comparing their final trees shows 88 changed files. The current checkout build reports `ed6656f` and the local config selects OpenAI with default fast cursor, normal speed and the companion enabled.

| Area | Current behavior | Consequence |
| --- | --- | --- |
| [Click verification](../internal/agent/target.go) and [image comparison](../internal/grounding/spot.go) | The model frame decodes during a fresh capture. Each frame is decoded once per spot. The target patch must match exactly. | An ordinary click can be ready quickly. Drawing over the patch can invalidate a correct click. |
| [Close-up policy](../internal/agent/risk.go) | Some navigation icons and canvas operations skip close-ups. Eligible icons are checked after hover settles. Other controls may require verification before hover and another check afterward. | Available movement time varies by action. Keep the real hover and all required captures in their existing order. |
| [Command execution](../internal/agent/stream_session.go) | One executor accepts predictable batches of up to 32 lines per reply, with continuation, focus guards and interruptible repeated keys. | A fixed delay on each pointer action compounds across a batch. Later typing, keys and other dependent input must stay ordered. |
| [Scheduling](../internal/stream/fast_schedule.go) and [recovery](../internal/stream/fast_recovery.go) | Competing views, recurring motion and growing speech are coalesced. A changed frame can advance the loop. Missing effects can trigger recovery after 500 ms. | Start movement only for the accepted, current command. Cursor motion and ripples in screenshots must not become evidence of application progress. |
| [Timing logs](../internal/daemon/direct.go) | The current branch reports method and total execution time. The archived branch's per-stage point records are absent. | Queue time, actual verification and visual delay need separate measurement. Cache, billing, speech and usage UI changes provide no cursor arrival signal. |

## Why the baseline cursor falls behind

1. [Coordinate clicks](../internal/agent/target.go) take the point-first path, including fast-loop right, middle and double clicks. [Hands](../internal/agent/exec.go) moves the real pointer privately for hover checks. After the checks, the executor starts the visible flight and immediately proceeds to check the compositor position and click. The position check allows one logical pixel per axis. It cannot tell where the overlay is.
2. [ShowPosition](../internal/daemon/drive.go) returns zero. The older lookup path can start an approach and asks how long to wait, but receives zero. Turning off `fast_cursor` alone does not synchronize checked clicks. The normal visible flight requests about 107 ms over 100 logical pixels, 175 ms over 500, 260 ms over 1,000 and at most 350 ms. Those are requested durations, not observed click offsets.
3. [The overlay](../plugin/omadive/Pill.qml) already uses frame callbacks, eased motion and velocity carry-over. It scales durations through the shell style and caps elapsed time at 40 ms per frame. Expanding the overlay or switching screens can stall a frame. The daemon estimates position with a separate curve that omits carried velocity. A timer alone cannot confirm arrival. Leaving drive mode can also redirect an unfinished flight home.
4. [Dragging](../internal/agent/exec.go) moves to the start, presses, then sends 12 positions with no fast-mode spacing after the initial 1 ms press allowance. Each can restart the visual animation. Drag action feedback is published before execution, while normal click feedback follows successful dispatch. Neither event establishes that the cursor was rendered.
5. [IPC](../internal/ipc/ipc.go) counts watchers as subscribers, drops events for full queues and discards incoming subscriber bytes after subscription. A connected watcher cannot prove a cursor is visible. The 30 fps capture setting controls screenshots, not animation refresh.
6. Browser element and accessibility activation can bypass pointer movement entirely. Keep these paths fast. Where there is no reliable screen position, show action feedback without inventing a pointer click.

## Performance evidence and limits

- All 18 packages passed `go test ./... -count=1`. The current [agent](../internal/agent/target_point_first_test.go) and [daemon](../internal/daemon/drive_test.go) tests explicitly enforce zero animation wait. The [legacy wait test](../internal/agent/pointer_speed_test.go) uses a fake returning 150 ms.
- Three 15-iteration runs of `BenchmarkPointFirstClickDuringCapture` averaged 25.3–25.8 ms per operation at 1280 × 720 with a simulated 20 ms capture, fake input and no renderer. Reproduce with `go test ./internal/agent -run '^$' -bench '^BenchmarkPointFirstClickDuringCapture$' -benchtime=15x -count=3`.
- Local OpenAI log sample, December 23, 19:41–19:45 Boise time, successful nonduplicate rows only. Of 72 drags, 47 completed in under 16.67 ms and the median was 9.8 ms. For 50 ordinary point clicks the median was 251.8 ms. The log measures receipt through completion, including queue time. It does not identify the binary per row, measure rendered frames or establish how much time can be overlapped.
- The [earlier isolated trials](FAST-LOOP-RESULTS.md) measured ordinary checked clicks at 15 and 29 ms median in different tiers. These are historical context. Neither those trials nor this review establish live cursor smoothness.

The earlier 200 ms verification example overestimated the time available for many clicks. Even if all 26 ms of a synthetic check overlapped with a 175 ms flight, about 149 ms would remain before presentation. Waiting 20 ms or less is a stretch goal to test on common workloads. A long, unexpected move cannot always meet it. Retire the proposed universal 20–40 ms dwell and fixed 100–550 ms travel bands.

## Original implementation proposal

### 1. Measure the current build before tuning

Give each accepted pointer action a sequence number. Record monotonic durations for queueing, capture, verification, motion start, target frame, button down and up, and first application effect. Record duration, distance band, speed preset, render status and cancellation reason without screen content or exact coordinates. Distinguish a QML position update, a submitted frame and an actually displayed frame. Validate ordering with a timestamped test surface and a high-frame-rate recording of the overlay and input indicator. Measure clock offsets if combining processes.

### 2. Give the visible cursor one owner

Extend the existing subscription capability pattern to identify a visible cursor renderer. Associate each movement with its connection, display, sequence and destination. Use a reliable completion message for the final pose, separate from best-effort progress events. Reject stale, duplicate and wrong-output completions. Use the destination window's frame submission or presentation signal where available. Confirm its semantics on Quickshell before relying on it. A frame callback that only assigns coordinates is insufficient.

Keep frame-driven easing and redirect from the current rendered position and velocity. Bound overshoot on reversals and short moves. Use one agreed duration for input and drawing, respect instant and reduced-motion settings, and investigate first-frame window expansion before increasing animation costs. Avoid waiting for decorative morphs or ripple fades.

### 3. Overlap only safe movement

- Begin a visual approach when the winning command has validated coordinates, output, ownership and focus. Do not move on a partial command, losing model response or queued future action.
- Keep the tip, glow and previous ripples clear of verification captures. The existing 90 logical pixel approach distance protects a small patch in many cases. It does not cover every [384 × 224 image-pixel close-up](../internal/agent/target.go). Account for scaling and the entire path. Where capture cannot exclude the overlay, hold outside the required crop or start after the last sensitive capture. Never weaken pixel checks to accommodate the cursor.
- For ordinary points, overlap safe travel with capture and decode. For verified icons and irreversible controls, use the longer checks for the approach while preserving private hover and any required pre-hover approval. On rejection, cancel the approach without a click or ripple.
- Once ready, finish from the actual visible position. Shorten the remaining travel smoothly within measured frame and speed limits. Skip redundant movement at an already confirmed position. Wait only for the matching landing frame. Keep the existing executor order, cancellation, focus, monitor, request revision and real-position checks immediately before dispatch. Revalidate stale targets after a material delay using an unobscured capture or abandon the click. Record the press and start effect timing at dispatch.
- If no renderer is active, keep the physical cursor visible and avoid a visual wait. For a stalled or disconnected renderer, bound the wait, restore native visibility and invalidate the old flight. If the target or visible handoff cannot be confirmed, cancel the pending press and request a fresh view. Never send a late click from a timeout or acknowledgement.

### 4. Handle continuous motion separately

Use one timed trajectory per drag, with a confirmed start before pressing, elapsed-time sampling for the real pointer and matching visual progress. Coalesce obsolete intermediate samples while preserving the path, corners, endpoints and button transitions. Confirm the endpoint before release. Release immediately on cancellation and stop all remaining motion. Benchmark rapid drawing separately because even a single frame per drag can change throughput substantially. Apply the same positional checks to targeted button holds and scrolling. Coalesce standalone moves only when no hover or dependent input relies on them.

### 5. Verify before changing defaults

Run paired baseline and candidate trials with the same targets, model tier, display scale, speed and refresh rate. Use the [fast-loop test page](../tools/fast-loop-check.html) for trusted input and the real companion for rendering. Include cold starts, repeated targets, long jumps, direction reversals, rapid drawing, mixed-scale displays, close-ups, focus changes, a correction mid-flight, physical takeover, lost acknowledgements, watcher-only sessions and disabled overlays.

- Require zero early, wrong, duplicate or post-cancellation presses and no stuck buttons. Check the actual tip at button down and drag release. Verify cancellation and failed verification never emit success feedback.
- Compare median and p95 added input latency, end-to-end task time, actions per second, frame gaps and missed frames by workload. Check false target mismatches, retries and extra model calls. Keep the existing [650 ms ready-to-click goal](FAST-LOOP.md) visible alongside paired changes.
- Replace zero-wait assertions only for confirmed visible renderers. Keep fast-path tests for headless execution and verify no added waits for keyboard-only tasks. Update the protocol, architecture and fast-loop checks with the implementation.
- Tune against the measured results. Report any remaining speed versus visibility tradeoff before adopting defaults. No live rendering or before-and-after performance claim is made in this review.
