# Omadive control protocol (v1)

Unix socket at `$XDG_RUNTIME_DIR/omadive/control.sock` (mode 0600). Newline-delimited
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
| `always_on` | `enabled` (bool, optional; omitted = toggle) | `{"ok":true,"wake":true}` (the reply reuses the `wake` field for the new always-on value) |
| `live` | `enabled` (bool, optional, omit to toggle) | `{"ok":true,"wake":true}` (the new always-live value for Gemini or OpenAI) |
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
  "provider": "openrouter",  // gemini | openai | openrouter
  "always_live": false,      // continuous mic and screen sharing enabled
  "stream_connected": false, // direct provider session established
  "stream_fps": 0,           // recent screen frames sent per second
  "transcript": "open youtube",  // last thing the user said or typed
  "reply": "",                // last text the agent showed the user
  "error": "",
  "step": 0,                  // current turn in the task
  "since": 1765900000123,     // unix ms when the state began
  "always_on": false,         // listening for commands without wake word or key
  "hearing": false,           // always-on: someone is speaking; not yet judged a command
  "pill": {                   // floating companion, from config.toml
    "enabled": true,
    "character": "pill",      // pill|raindrop|octagon|dots
    "palette": "aurora",      // aurora|iris|signal|ember|bloom|moss|mono
    "position": "bottom-center" // bottom-center|bottom-left|bottom-right|top-center|top-left|top-right
  }
}
```

A triggered session can report `stream_connected: true` with `always_live: false`.
A still screen can report 0 FPS while the session remains connected. Use
`stop` to cancel the current session. A client that wants to enable continuous
sharing should send `live` with an explicit `enabled: true`.

### Events

| type | fields |
|---|---|
| `status` | `status` (Status) — sent on every state change |
| `level` | `value` 0..1 microphone level while listening (≈ 20 Hz) |
| `transcript` | `text`, `final` (bool). With the live loop, live transcripts (`final: false`) arrive several times a second while the user is talking; each replaces the last. |
| `action` | `op`, `summary` (short human text, e.g. "click Send"); `x`, `y` for pointer ops (click, double_click, right_click, middle_click, move, drag end) |
| `cursor` | `x`, `y`, `ms` — the agent's pointer glides from where it is to (`x`,`y`) over `ms` milliseconds (ease-out). The real cursor is hidden while the agent drives, so the overlay draws it. |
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

Coordinates in `cursor` and `action` are global logical Hyprland layout
coordinates (the same space as `hyprctl cursorpos` and monitor `x`/`y`).

The agent "drives" from its first `cursor` event of a task until the state
returns to `idle` or `error`.

## CLI mapping

`omadive ptt start|stop`, `omadive ask <text>`, `omadive stop`, `omadive wake [on|off]`, `omadive always-on [on|off]`,
`omadive live [on|off]`, `omadive status [--json]`, `omadive watch` (prints the event stream).
