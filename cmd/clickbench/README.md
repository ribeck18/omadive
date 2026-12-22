# Click sprint

Open [index.html](index.html) in a browser to play. One of 225 squares lights up at a time. A hit immediately lights a different square. A miss leaves the target in place. The first attempt starts a 60-second manual round.

## Automated benchmark

Run from the repository root with Chromium on PATH.

```sh
go run ./cmd/clickbench
go run ./cmd/clickbench -provider local,local-openai -seed 20261221 -csv /tmp/omadive-local
```

The default is one minute at 5 FPS. The page records trusted clicks anywhere in its viewport. Only hits within the fixed window count toward the 150 hits/min goal. Timing starts at first target activation and includes the first capture and model turn. Browser startup and provider handshakes happen before the clock starts. Use `-seed` to replay the same sequence, `-duration` for a shorter smoke test, `-fps` for a different sampling limit and `-min-cpm` to set the pass threshold. The command exits nonzero on errors or below-threshold runs.

Both local controls use a pixel detector on the JPEG. The detector receives no DOM state, seed or target coordinates. `local` exercises Gemini's WebSocket message format on loopback. `local-openai` exercises the OpenAI Responses API over HTTP, including explicit requests for the next response. These measure the local software path. They omit remote inference, network latency and provider rate limits.

Add `-local-delay 300ms` to test how much inference and network delay the loop can tolerate. The local server waits after each detection before returning a tool call. The model column includes this delay. This controlled experiment cannot predict a particular model’s speed or accuracy.

## Live providers

```sh
go run ./cmd/clickbench -provider gemini,openai -seed 20261221 -csv /tmp/omadive-live
```

This command uses Omadive's configured models and provider keys, **sends the test grid and instruction to the selected services and can incur API charges**. Run one provider by passing only its name. Runs are sequential and share a seed. The live Gemini video limit is 1 FPS, so one click per fresh screenshot caps that run at roughly 60 hits/min. OpenAI waits for explicit continuations. Use `-min-cpm 0` for comparisons where a lower score is expected.

All modes run the production provider driver, streaming dispatcher, normalized click parser and fast executor. Only single left clicks in a temporary Chromium profile are allowed. CDP supplies viewport JPEGs and mouse input. The tool never controls the desktop browser, reads the microphone or sends desktop screenshots. This headless test does not exercise a compositor, hardware input or mouse takeback. The [Wayland benchmark](../../tools/waylandbench) covers the compositor and frame sampler separately.

## Interpreting the report

The summary shows confirmed hits, accuracy, hits per minute and median/95th-percentile latency in milliseconds. `-csv DIR` creates one CSV per mode in a fresh directory. Existing files are never overwritten.

- `t_change_detect_ms` runs from the page activating the target until the image write completes. It includes sampling delays and capture. The page and client share the machine's clock.
- `t_model_rtt_ms` runs from that write until the dispatcher receives a tool call. Providers do not identify the exact image used, so this is relative to the most recent frame sent.
- `t_exec_ms` runs from receipt through normalized mapping and CDP move, press and release.

The page is the source of truth for scoring. Empty timing cells indicate a missing measurement or a frame sent before the current target appeared.
