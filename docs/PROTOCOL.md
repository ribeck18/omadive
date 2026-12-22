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
`always_live = false` for direct providers or `always_on = false` for OpenRouter.

Clients upgrading from the earlier v1 interface should stop sending
`ptt_start`, `ptt_stop` and `wake`. Read `enabled` in toggle replies. The
old `wake` field is gone from both replies and status objects.

## Subscription

Send `{"v":1,"cmd":"subscribe"}`. The daemon replies `{"ok":true}` and then
sends one event per line until the client disconnects. The first event is
a full `status`. Each subscriber has a bounded queue. If a consumer falls
behind, events can be dropped. A separate `status` request fetches the latest
snapshot.

### Status object

A direct session can remain connected and listening between tasks. For
example, a still desktop can produce this status.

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
  `acting` or `error`). `since` is the start of that state in Unix milliseconds.
- Check `always_live` for Gemini and OpenAI or `always_on` for OpenRouter
  to display the listening switch. The optional `stt` field identifies
  speech recognition. `hearing` indicates speech in progress on OpenRouter.
- `stream_connected` and `stream_fps` describe the direct connection and
  recent frame rate. A typed request while paused can send text and images
  with `stream_connected: true` and `always_live: false`. Zero FPS alone
  says nothing about microphone sharing.
- `ready` reports setup readiness. Use `error` for failure details and
  `step` for the current task step. `pill` describes companion appearance.

### Events

| Type | Fields |
|---|---|
| `status` | `status` contains a full snapshot |
| `level` | `value` is the microphone level in 0..1 |
| `transcript` | `text` replaces the previous caption. `final` is true for a finished phrase or typed request. |
| `action` | `op`, `summary` and, for some pointer actions, `x` and `y` |
| `cursor` | `x`, `y` and optional `ms` for the companion's pointer animation |
| `reply` | `text` is the agent's message for the reply card |
| `error` | `message` |

Absent optional fields have their zero values. Coordinates are global logical
Hyprland coordinates, in the same space as `hyprctl cursorpos`. A return to
`idle` or `error` ends the pointer animation. Transcripts, action summaries
and replies can contain private content.

## CLI mapping

Use `omadive ask <text>`, `omadive stop`, `omadive live [on|off]`,
`omadive status [--json]` or `omadive watch` for the event stream.
