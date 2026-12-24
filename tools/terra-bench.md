# Measuring Terra decisions

Start with the [recorded results](../docs/FAST-LOOP-RESULTS.md). The
[image matrix](../internal/stream/terra_bench_test.go) measures the time
between sending a request and receiving a command. The separate
[Wayland trials](waylandbench/README.md) measure through to a trusted
input event on a private desktop.

All benchmark images, shortcuts, app preferences and catalog entries are
synthetic. The harness uses the configured OpenAI key and model. No
personal desktop, microphone or real input device is involved. The
following tests use local stubs and run without an API key.

```sh
go test -race -count=1 -run '^TestTerra(Bench|ResOffline|LinkedAndOverlapProbesOffline)' ./internal/stream
```

## Billable model runs

The full matrix makes 200 decisions including 100 on the paid Fast tier.
A five-target run makes 20. Run these only when you want new measurements.
An environment flag affects only the command on its line.

```sh
OMADIVE_TERRA_BENCH=1 OMADIVE_TERRA_BENCH_N=5 go test -v -count=1 -run '^TestTerraMatrix$' ./internal/stream
OMADIVE_TERRA_BENCH=1 go test -v -count=1 -timeout 30m -run '^TestTerraMatrix$' ./internal/stream
```

Each group of five images contains a button, a row action, an icon, a
click followed by typing, and an example where yielding is appropriate.
The same 1280 × 800 JPEG goes to each combination of effort and tier.
The order rotates on each target. The system prompt uses a fixed developer
message, no JSON tools and `store=false`.

### December 23 reliability rewrite comparison

Both builds saw the same ten synthetic targets on standard Terra at
effort `none`, seed `20260401`. Each five-target block used a new WebSocket.
The earlier build ran first on targets 1–5 and second on targets 6–10.
The medians below average the middle two samples. First command excludes
the two correct waits in each arm. Completion includes them.

| Build | Correct | Median first command | Median completion | Requests with cached reads | Estimated total |
|---|---:|---:|---:|---:|---:|
| Earlier branch (`f8e0257`) | 10/10 | 897 ms | 911 ms | 9/10 | $0.01477 |
| Rewrite | 10/10 | 1,198 ms | 1,164 ms | 8/10 | $0.01607 |

The rewrite was slower on seven of eight paired commands, including
five where both builds read the prefix from cache. The sample cannot
separate provider variation from prompt effects. These single-response
trials exclude speech, overlapping looks, tool execution and linked
history. Measure those with the [live checklist](../docs/FAST-LOOP.md).

### Run settings

| Variable | Default | Meaning |
|---|---|---|
| `OMADIVE_TERRA_BENCH` | unset | Set to `1` to enable the matrix and protocol probes. |
| `OMADIVE_TERRA_BENCH_START` | 1 | First target, inclusive. |
| `OMADIVE_TERRA_BENCH_N` | 50 | Last target, inclusive, from 1 to 200. |
| `OMADIVE_TERRA_BENCH_CELLS` | All four | Comma-separated subset of `none-std,none-fast,low-std,low-fast`. |
| `OMADIVE_TERRA_BENCH_TRANSPORT` | `ws` | Warm WebSockets, `http` for SSE, or `both` for twice as many requests. |
| `OMADIVE_TERRA_BENCH_MODEL` | Configured model | Overrides the model for this test. |
| `OMADIVE_TERRA_BENCH_SEED` | `20260401` | Integer seed for repeatable images. |
| `OMADIVE_TERRA_BENCH_PER_SAMPLE` | 1 | Set to `0` to print summaries only. |
| `OMADIVE_TERRA_BENCH_FAST` | 0 | Set to `1` to request Fast for the protocol probes or resolution test. The matrix selects the tier per cell. |

The matrix stops when it detects an authentication or quota rejection.
Inspect the per-sample log before resuming. For example, if only
`none-fast` was missing from target 27 and everything after it remained,
these two commands would run the remaining 93 requests. Keep the same
seed, model and checkout.

```sh
OMADIVE_TERRA_BENCH=1 OMADIVE_TERRA_BENCH_START=27 OMADIVE_TERRA_BENCH_N=27 OMADIVE_TERRA_BENCH_CELLS=none-fast \
  go test -v -count=1 -run '^TestTerraMatrix$' ./internal/stream
OMADIVE_TERRA_BENCH=1 OMADIVE_TERRA_BENCH_START=28 OMADIVE_TERRA_BENCH_N=50 \
  go test -v -count=1 -timeout 30m -run '^TestTerraMatrix$' ./internal/stream
```

## Reading the measurements

- `first` measures the first command delivered to the sink, including
  the start of streamed typing. `complete` includes the rest of the
  response. A last line with no newline can finish only when the response
  ends. `early_first` counts responses that delivered a command earlier.
- `ok/scrd` counts correct commands among scored responses, including
  parse errors in the denominator. Quota, authentication and transport
  failures are separate. The standard matrix allows 15 extra units around
  the target on a 0–1000 axis. The paired resolution test also reports
  strict, in-bounds hits.
- Compare the observed service tiers and effort with what was requested.
  Missing token counts differ from zero. Cached reads and cache writes are
  portions of the input count. The synthetic bitmap screen cannot predict
  accuracy on particular websites, font sizes or monitor configurations.

## Paired resolution test

This separate [experiment](../internal/stream/terra_resolution_test.go)
interleaves 1280 × 800, 960 × 600 and 768 × 480 versions of ten targets.
It makes 30 billable requests by default and keeps image detail high.
`OMADIVE_TERRA_RESOLUTION_N` sets the final target, up to 50.
`OMADIVE_TERRA_RESOLUTION_START`, `_MODEL`, `_SEED` and `_EFFORT` use
the same prefix. The default effort is `none`.

```sh
OMADIVE_TERRA_RESOLUTION=1 go test -v -count=1 -timeout 10m -run '^TestTerraResolution$' ./internal/stream
```

## Protocol probes

The first probe alternates effort across four linked replies. The second
overlaps independent HTTP requests and a WebSocket with HTTP. These are
billable transport checks. The matrix uses a serial connection per arm
to isolate model time. The production loop can instead run up to five
simultaneous looks on named streams of one warm WebSocket. Use the
[private game](waylandbench/README.md) to exercise that path.

```sh
OMADIVE_TERRA_BENCH=1 go test -v -count=1 -run '^TestTerraLinkedEffortAlternation$' ./internal/stream
OMADIVE_TERRA_BENCH=1 go test -v -count=1 -run '^TestTerraOverlappingIndependentRequests$' ./internal/stream
```
