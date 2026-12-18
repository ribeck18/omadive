# JAC control protocol (v1)

Unix socket at `$XDG_RUNTIME_DIR/jac/control.sock` (mode 0600). Newline-delimited
JSON in both directions. Every request carries `"v":1` and `"cmd"`.

## Request / reply commands

Send one line, read one line back, close. A reply with `"ok":false` carries `"error"`.

| cmd | fields | reply |
|---|---|---|
| `ping` | | `{"ok":true,"version":"0.1.0"}` |
| `quit` | | `{"ok":true}`; the daemon exits shortly after replying |
| `status` | | `{"ok":true,"status":{...Status}}` |
| `ptt_start` | | `{"ok":true}` push-to-talk pressed |
| `ptt_stop` | | `{"ok":true}` released; transcription and the task continue asynchronously |
| `ask` | `text` | `{"ok":true}` run a typed command |
| `stop` | | `{"ok":true}` cancel the running task and listening |
| `wake` | `enabled` (bool, optional; omitted = toggle) | `{"ok":true,"wake":true}` |
| `config_reload` | | `{"ok":true}` |

## Subscription

Send `{"v":1,"cmd":"subscribe"}`. The daemon answers `{"ok":true}` and then keeps
the connection open, pushing one event per line until the client disconnects.
The first event is always a full `status`.

### Status object

```json
{
  "state": "idle",            // idle | listening | transcribing | thinking | acting | error
  "wake": true,               // wake word enabled
  "ready": true,              // models loaded, key present
  "model": "anthropic/claude-haiku-5.5",
  "transcript": "open youtube",  // last thing the user said or typed
  "reply": "",                // last text the agent showed the user
  "error": "",
  "step": 0,                  // current turn in the task
  "since": 1765900000123      // unix ms when the state began
}
```

### Events

| type | fields |
|---|---|
| `status` | `status` (Status) — sent on every state change |
| `level` | `value` 0..1 microphone level while listening (≈ 20 Hz) |
| `transcript` | `text`, `final` (bool) |
| `action` | `op`, `summary` (short human text, e.g. "click Send") |
| `reply` | `text` — the agent's message for the reply card |
| `error` | `message` |

Example:

```
{"type":"status","status":{"state":"listening",...}}
{"type":"level","value":0.42}
{"type":"transcript","text":"open youtube","final":true}
{"type":"status","status":{"state":"acting",...}}
{"type":"action","op":"key","summary":"super+space"}
{"type":"reply","text":"Opened YouTube."}
{"type":"status","status":{"state":"idle",...}}
```

## CLI mapping

`jac ptt start|stop`, `jac ask <text>`, `jac stop`, `jac wake [on|off]`,
`jac status [--json]`, `jac watch` (prints the event stream).
