# Omadive control protocol (v1)

Clients connect to the Unix socket at `$XDG_RUNTIME_DIR/omadive/control.sock`
(mode 0600). Both directions use newline-delimited JSON. Include `"v":1`
and `"cmd"` on each request.

## Request and reply

Send one line, read one line back and close. A reply with `"ok":false`
carries an `"error"` string. Work continues asynchronously after the reply.

| Command | Request fields | Successful reply |
|---|---|---|
| `ping` | | `{"ok":true,"version":"0.1.0"}` |
| `quit` | | `{"ok":true}` followed by daemon shutdown |
| `status` | | `{"ok":true,"status":{...}}` |
| `ask` | `text` | `{"ok":true}` starts a typed command |
| `stop` | | `{"ok":true}` cancels work and pauses listening |
| `live` | `enabled` (optional boolean) | `{"ok":true,"enabled":true}` for listening enabled, `false` for paused |
| `config_reload` | | `{"ok":true}` |

`live` works with every provider. Send an explicit value when setting a state
so a retried request cannot toggle it accidentally.

```json
{"v":1,"cmd":"live","enabled":false}
```

Omitting `enabled` toggles the current state. `always_on` is an alias for
`live`, and `cancel` is an alias for `stop`. These settings apply to the
current daemon. On the next start, listening defaults to enabled unless
`always_live = false` for OpenAI or `always_on = false` for OpenRouter.

Clients upgrading from the earlier v1 interface should stop sending
`ptt_start`, `ptt_stop` and `wake`. Read `enabled` in toggle replies. The
old `wake` field is gone from both replies and status objects.

## Subscription

Send `{"v":1,"cmd":"subscribe"}`. The daemon replies `{"ok":true}` and then
sends one event per line until the client disconnects. The first event is
a full `status`. Each subscriber has a bounded queue. If a consumer falls
behind, events can be dropped. A separate `status` request fetches the latest
snapshot.

A client that can draw temporary marks on the desktop subscribes with
`{"v":1,"cmd":"subscribe","annotations":true}`. Leave the field out on
log viewers and other clients without a drawing surface. Only a drawing
client counts as an available renderer. Every subscriber can see the events.

### Status object

Both OpenAI and OpenRouter run direct sessions that can remain connected
and listening between tasks. For example, a still desktop on OpenAI can
produce this status (OpenRouter uses the same shape with
`"provider": "openrouter"`, `"stt": "inworld"|"local"|"deepgram"`, both
`"always_live"` and `"always_on"` mirrored, and no `"usage"`).

```json
{
  "state": "idle",
  "ready": true,
  "model": "gpt-6.1-terra",
  "provider": "openai",
  "always_live": true,
  "stream_connected": true,
  "stream_fps": 0,
  "transcript": "open youtube",
  "reply": "",
  "error": "",
  "step": 0,
  "since": 1765900000123,
  "always_on": false,
  "hearing": false,
  "pill": {
    "enabled": true,
    "character": "pill",
    "palette": "aurora",
    "position": "bottom-center"
  }
}
```

- `state` describes activity (`idle`, `listening`, `transcribing`, `thinking`,
  `acting`, `paused` or `error`). `since` is the start of that state in Unix milliseconds.
  A task in `paused` is temporarily suspended by pointer activity on either
  OpenAI or OpenRouter. It can resume after two seconds of stillness and a
  fresh screen capture. The microphone may **still be live**. Use the
  listening fields below to distinguish mouse control from a disabled microphone.
- Listening switch fields: OpenAI sets `always_live`. OpenRouter retains
  `always_on` in config and mirrors **both** `always_live` and `always_on`
  in status snapshots. Legacy OpenRouter daemons set only `always_on`
  (leaving `always_live: false` and `stream_connected: false`).
- `stt` is an optional string identifying speech recognition. For OpenRouter
  it reports `"inworld"` (realtime alpha default), `"local"` (on-device
  Parakeet) or `"deepgram"`. OpenAI can report a direct transport label such
  as `"direct (PCM)"` or leave it empty. `hearing` indicates speech in
  progress when reported by local or legacy speech detection.
- `stream_connected` and `stream_fps` describe the direct session connection
  and recent frame rate for both OpenAI and OpenRouter. A typed request
  while paused can send text and images with `stream_connected: true` and
  listening disabled (`always_live: false`, `always_on: false`) without
  sharing microphone audio. Zero FPS alone says nothing about microphone sharing.
- `ready` reports setup readiness. Use `error` for failure details and
  `step` for the current task step. `pill` describes companion appearance.
- OpenAI status only can include `usage`, an in-memory estimate since daemon
  startup. It is omitted for OpenRouter. Clients must not display OpenAI
  cost estimates for OpenRouter. `session_usd` includes `canceled_usd` and
  `speech_usd`. `active_per_min` divides this total by active task minutes.
  Treat it as unavailable when `active_seconds` is zero. `session_seconds`
  also includes idle and paused time. `incomplete` flags unknown charges and
  `missing` counts unresolved reports. Late usage can change both.
- Inside `usage`, `input_tokens` includes `cached_tokens` and
  `cache_write_tokens`. `decisions` excludes previews, warmups, retries
  and late usage reports. `effort` and `tier` describe the last completed
  decision. Empty strings mean unknown.

### Events

| Type | Fields |
|---|---|
| `status` | `status` contains a full snapshot |
| `level` | `value` is the microphone level in 0..1 |
| `transcript` | `text` replaces the previous caption. `final` is true for a finished phrase or typed request. |
| `action` | `op`, `summary` and, for some pointer actions, `x` and `y` |
| `cursor` | `x`, `y` and optional `ms` for the companion's pointer animation |
| `annotation` | A temporary drawing, removal or clear operation in `annotation` |
| `reply` | `text` is the agent's message for the reply card |
| `error` | `message` |

Absent optional fields have their zero values. Coordinates are global logical
Hyprland coordinates, in the same space as `hyprctl cursorpos`. A return to
`idle` or `error` ends the pointer animation. Transcripts, action summaries
and replies can contain private content.

### Temporary drawings

The four drawing shapes are `line`, `arrow`, `box` and `circle`. Each
event has global logical endpoints. Use them as the bounding corners
for boxes and circles, or the start and end points for lines and arrows.
Subtract the target output's origin once when painting locally.

```json
{"type":"annotation","annotation":{"id":"example","monitor":"DP-1","shape":"arrow","x":800,"y":260,"end_x":920,"end_y":340,"ms":6000}}
```

The drawing must let pointer and keyboard input pass through. Expire it
locally after `ms`, even if a later event is lost. A matching `id` with
`shape: "expire"` removes one mark. A `clear` removes all marks on the
specified monitor, or all marks if the monitor is omitted. Clear all
drawings on disconnect. The status snapshot contains no drawings.

## CLI mapping

Use `omadive ask <text>`, `omadive stop`, `omadive live [on|off]`,
`omadive status [--json]` or `omadive watch` for the event stream.
