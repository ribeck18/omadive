# Synthetic Terra Plain-Line Benchmark

`internal/stream/terra_bench_test.go` provides an opt-in, self-contained benchmark and protocol probe for `gpt-6.1-terra` using the production plain-command fast-loop format (`FastPrompt`, no JSON tools) through production `responsesClient.stream`, `liveResponses.respond`, `commandReader` (`sink.commandParser()`), and `responseData.validated()`.

It never captures the desktop, reads user preferences/Hyprland bindings, or loads external fixtures. Target screenshots are deterministically rendered 1280×800 JPEGs (quality 70) generated in memory from a fixed seed.

## Opt-in live runs (billable)

Live tests skip unless `OMADIVE_TERRA_BENCH=1` is set. Credentials are resolved exclusively via `config.Config{Provider: "openai"}.ResolveProviderKey()` (`OPENAI_API_KEY`, Secret Service keyring, or `~/.config/omadive/config.toml`). Neither API keys nor provider error bodies are printed.

```sh
# Full 2x2 plain-line matrix (none/low x fast=false/true), 50 matched targets per arm
# (200 calls total), interleaved across warm WebSocket sockets:
OMADIVE_TERRA_BENCH=1 go test -v -count=1 -timeout 30m -run '^TestTerraMatrix$' ./internal/stream

# Smaller smoke run (e.g., targets 1..5 per arm = 20 calls total):
OMADIVE_TERRA_BENCH=1 OMADIVE_TERRA_BENCH_N=5 go test -v -count=1 -run '^TestTerraMatrix$' ./internal/stream

# Resume a partial 1..50 run without duplicate spend (same default seed 20260401):
# 1) Single remaining arm on target 27 (1 call):
OMADIVE_TERRA_BENCH=1 OMADIVE_TERRA_BENCH_START=27 OMADIVE_TERRA_BENCH_N=27 OMADIVE_TERRA_BENCH_CELLS=none-fast \
  go test -v -count=1 -run '^TestTerraMatrix$' ./internal/stream

# 2) Remaining targets 28..50 across all 4 arms (23 x 4 = 92 calls):
OMADIVE_TERRA_BENCH=1 OMADIVE_TERRA_BENCH_START=28 OMADIVE_TERRA_BENCH_N=50 \
  go test -v -count=1 -timeout 30m -run '^TestTerraMatrix$' ./internal/stream

# Linked 4-turn effort alternation (low -> none -> low -> none) on one warm socket:
OMADIVE_TERRA_BENCH=1 go test -v -count=1 -run '^TestTerraLinkedEffortAlternation$' ./internal/stream

# Overlapping independent requests (HTTP x HTTP and WS x HTTP):
OMADIVE_TERRA_BENCH=1 go test -v -count=1 -run '^TestTerraOverlappingIndependentRequests$' ./internal/stream
```

## Offline verification (free, runs by default)

```sh
go test -race -v ./internal/stream ./internal/daemon
```

Offline tests verify usage/effort/tier parsing (`in`, `out`, `cached`, `cache_write`, `reasoning`, `total` with `nil` vs `0` fidelity), safe single-line logging, explicit prompt cache breakpoints, production `commandReader` plain-line streaming (`first` preceding `response.completed`), interleaved matched-target aggregation, linked effort alternation, and overlapping independent requests against local mock servers.

## Environment variables

| Variable | Default | Description |
| --- | --- | --- |
| `OMADIVE_TERRA_BENCH` | *(unset)* | Must be `1` to run billable live tests; empty skips. |
| `OMADIVE_TERRA_BENCH_START` | `1` | 1-based inclusive start target in `[1, N]` for resuming partial runs without duplicate spend. |
| `OMADIVE_TERRA_BENCH_N` | `50` | 1-based inclusive end target, bounded to `[1, 200]`. Targets `START..N` run from the deterministic `1..N` sequence. |
| `OMADIVE_TERRA_BENCH_TRANSPORT` | `ws` | Matrix transport: `ws` (warm `liveResponses`), `http` (SSE), or `both`. |
| `OMADIVE_TERRA_BENCH_CELLS` | all 4 | Comma-separated subset of `none-std,none-fast,low-std,low-fast`. |
| `OMADIVE_TERRA_BENCH_MODEL` | config / `gpt-6.1-terra` | Model override for benchmark requests. |
| `OMADIVE_TERRA_BENCH_SEED` | `20260401` | Deterministic `int64` seed for synthetic tasks. |
| `OMADIVE_TERRA_BENCH_PER_SAMPLE` | `1` | Set to `0` to suppress per-sample lines and print summaries only. |
| `OMADIVE_TERRA_BENCH_FAST` | `0` | Set to `1` to request `service_tier=fast` on linked/overlap probes. |

## What is measured

- **Plain-line protocol & explicit caching**: Sends production `FastPrompt(...)` with no JSON tools (`tools` omitted, `store: false`) inside a stable initial `developer` `input_text` block with `prompt_cache_breakpoint: {"mode":"explicit"}` when at least 4096 chars.
- **Interleaved matched arms (`TestTerraMatrix`)**: Rotates arm order per target `(target_index + k) % len(arms)` across `none-std`, `none-fast`, `low-std`, and `low-fast` on identical screenshots, preserving exact target generation and rotation when resuming via `OMADIVE_TERRA_BENCH_START`..`OMADIVE_TERRA_BENCH_N`. Immediately aborts **all** arms on the first quota/billing (`credit_balance_exhausted`, `insufficient_quota`, HTTP 402) or auth (`invalid_api_key`, HTTP 401/403) error with zero extra retries, and clearly fails `TestTerraMatrix` whenever any planned arm is incomplete.
- **Timing**: Per-sample time to **first actionable plain command line** (`first`, stamped via `sink.call`/`sink.typing` from production `commandReader` during `response.output_text.delta`, excluding waiting for `response.completed`) and completion (`complete`), summarized as `min`, `p50`, `p90`, `p95`, `p99`, and `max`, plus `early_first` count.
- **Accuracy & separated failure accounting**: Deterministic coordinate/command checks across 5 synthetic archetypes (`button_click`, `row_action`, `icon_click`, `click_and_type`, and no-action `wait_yield` for incomplete speech or loading screens). Valid coordinate clicks do not require labels. Accuracy (`ok/scrd`) counts only model-scored responses (`completed + parse_error`), keeping `quota`, `auth`, and `net` infrastructure failures strictly separate from wrong model decisions.
- **Usage & observed tier/effort**: Tracks observed `in`, `out`, `cached`, `cache_write`, `reasoning`, and `total` tokens (`missing` vs `0`) alongside actual provider-reported `service_tier` and `reasoning.effort`.
- **Linked & overlap probes**: `TestTerraLinkedEffortAlternation` chains 4 plain-line turns (`low -> none -> low -> none`) on one warm `liveResponses` socket via `previous_response_id` without resending earlier facts. `TestTerraOverlappingIndependentRequests` checks concurrent independent requests (`HTTP_x_HTTP` and `WS_x_HTTP`).

## Limitations

- `terra_bench_test.go` uses a compact benchmark-local plain-line parser (`parseTerraFastLine`) mirroring `agent.ParseFastCommand` to avoid a package cycle from `internal/stream` to `internal/agent`, injected into production `callReader`/`commandReader` via `sink.commandParser()`.
- If the model emits a single actionable command line without a trailing newline (e.g., omitting `done`), production `commandReader` settles that line on `response.completed`; `early_first` in the summary reports how many samples streamed their first actionable line strictly before `response.completed`.
- Synthetic 5×7 bitmap-rendered UI frames isolate plain-line grounding, `wait` restraint, and latency cleanly, but do not measure real desktop fonts, Wayland capture, OCR fallback, or live microphone/VAD latency.
- `liveResponses` serializes requests per socket (returning `"Responses socket busy"` on same-socket overlap), so concurrent independent requests require separate sockets or HTTP streaming.
- Live OpenAI requests are billable and opt-in only; default test runs execute offline mocks only.
