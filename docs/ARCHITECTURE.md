# Omadive architecture

The daemon owns one microphone, a virtual input device and the connection to
the Omarchy shell. It reads Hyprland's active keybindings and filters the
local `omarchy commands --all --json` catalog at startup. Both `openai` and
`openrouter` run as direct providers on the shared fast loop and receive typed
and spoken requests. Both can resolve simple, unambiguous open requests locally.

The `provider` setting selects the backend. New installations use
`openai`. Existing files without a provider retain `openrouter`.
The [setup guide](../README.md#choose-a-provider) explains how to switch.

## Direct streaming

Both OpenAI and OpenRouter share the single fast loop: screen capture,
speech transcription, overlapping Responses API decisions, tool execution,
click verification, scroll feedback and automatic pointer pause run through
the same pipeline. OpenAI uses transcription-only WebSockets and its Responses
WebSocket (with HTTP fallback). OpenRouter uses the Responses API over warm
HTTP/SSE connections paired with its configured `stt_provider` (`inworld`,
`local` or `deepgram`).

```text
pw-record ── 16 kHz mono PCM ──────────────┐
                                           ├──► stream.Session ──► provider
Wayland ── latest scaled frame ── JPEG ────┘          ▲                │
                                                      │                │
                                              tool results       provider events
                                                      │                │
Hyprland / uinput / text / CDP  ◄── Hands.Exec ◄── agent.StreamSession ┘
                                          │
                              action and cursor events
                                          ▼
                                 Omarchy shell plugin
```

### Session lifetime and privacy

The [direct controller](../internal/daemon/direct.go) starts a continuous
session when the microphone is ready, unless `always_live = false` (OpenAI) or
`always_on = false` (OpenRouter). For OpenRouter, the daemon mirrors both
`always_live` and `always_on` in IPC status and publishes `stt` (`inworld`,
`local` or `deepgram`). It assigns the microphone tap to one run at a time.
A replacement run waits for the old executor to finish before taking control.

| Runtime state | What the provider receives |
|---|---|
| Listening enabled | OpenAI streams mic audio to OpenAI transcription. OpenRouter streams raw mic audio to OpenRouter realtime (`stt_provider = "inworld"`, public alpha default), sends speech audio to Deepgram (`stt_provider = "deepgram"`), or keeps speech local with Parakeet (`stt_provider = "local"`). During active requests, both providers receive transcripts, screenshots (including updates during inference and execution) and verification close-ups. Typed requests share the session. |
| Listening paused | No continuous audio stream. A typed request opens a session with text and screen images only, leaving the microphone local and unopened for cloud STT. |
| Daemon stopped | No capture or sharing. |

`omadive live on` enables listening for the running daemon. The bar's Stop
button, emergency shortcut, `omadive stop` and `omadive live off` cancel
work and pause listening. A recognized spoken stop interrupts the task
and leaves the listener available. On both OpenAI and OpenRouter, physical
mouse activity during a task pauses execution. The listener stays connected.
The executor cancels queued lines and active input, then requires two seconds
of stillness and a fresh frame before it resumes. The deadline restarts on
further motion, clicks or scrolls. Holding a physical button down keeps
the pause active on readable input devices. There is no keyboard pause.
`omadive quit` also releases the local PipeWire microphone stream.

`stream_connected` reports a connected direct session independently of
whether work is in progress. `stream_fps` can fall to zero when the screen
is still. Continuous sessions retry lost connections.
A fresh connection requires new user input before acting. An interrupted
utterance may need to be repeated.

### Memory of earlier requests

The daemon keeps recent requests in [memory](../internal/stream/memory.go)
and passes the same record to each new OpenAI or OpenRouter session. It survives a spoken
stop, a pause, a typed request and a reconnect, and ends with the daemon. It
is never written to disk, unlike the [diagnostic log](../README.md#what-is-kept-on-your-computer).
Each entry has the user's words, the start time,
whether the request finished, and its calls and results. Images are left out.
An interrupted request is kept even if nothing had been done. Its unanswered
calls are recorded as having an unknown outcome. Entries expire
after 30 minutes, 24 requests or 256 KB. The prompt tells the model to use
them to resolve references, never to resume them unasked.

### Capture and dispatch

1. `screen.Stream` follows the focused output and publishes only the latest
   sampled JPEG. A slow sender skips obsolete frames. The
   [screen package](../internal/screen/stream.go) owns the change detector,
   scaling and image encoder.
2. The audio worker sends PCM chunks as they arrive. Typed input follows
   the first image. The provider detects speech boundaries.
3. The shared [scheduler](../internal/stream/fast_loop.go) races up to
   five views of the same step. It launches on new words or a changed
   image, coalescing updates roughly every 300 ms. It sends the time
   since the last action so a slow page need not get a second click.
   A static image with the same words never creates a polling loop.
   The [motion check](../internal/stream/fast_schedule.go) reuses the
   capture thumbnail. While another look runs, a small repeating change
   can wait up to 1.2 seconds. A new signal keeps the ordinary cadence.
   A growing caption can race three wordings before the first action
   and two afterward. Corrections bypass this delay.
4. The [line reader](../internal/stream/command_reader.go) and
   [command parser](../internal/agent/fast_commands.go) turn streamed
   text into validated events. The first actionable command wins.
   Other responses lose permission to act. The executor associates
   every pointer command with the actual image and monitor the model saw.
5. One [desktop executor](../internal/agent/stream_session.go) applies
   commands through `agent.Hands` and acknowledges the result of each.
   A failed step drops the rest of the batch. A correction, stop or
   pointer pause can also interrupt execution before the next line.
   A [focus change](../internal/agent/stream_context.go) cuts off input
   into an unseen destination until a checked click, a predictable
   focus shortcut or a new look. Each reply can run up to 32 commands,
   including `done`. Extra lines are discarded. When that happens, the
   next look uses the recorded results and a fresh screen. Omadive drops
   the response link so the model cannot mistake discarded lines for work
   it completed. Reaching the limit alone does not trigger recovery.
   A [repeated key](../internal/agent/key_repeat.go) such as `key Shift+Left 12`
   takes one command slot and allows 1 to 100 presses. Each press counts
   toward a configured step limit. The default `max_steps = 0` imposes
   no action count limit.
6. On OpenAI, decisions start at `low`, drop to `none` after a bare `wait`
   until the wording changes or an action runs, retry a first failure at
   `low`, and run one solo `medium` look on a second failure of the same
   action (with the model's `escalate` requesting `low`). On OpenRouter,
   normal looks use `model` and `reasoning`, while repeated failure or a
   model-requested `escalate` runs one solo look using `deep_model` and
   `deep_reasoning` (both `model` and `deep_model` default to
   `deepseek/deepseek-v4.1-flash-1214`). On both providers, a changed frame
   after a visual action can trigger the next look immediately. A failed
   action, an unmoved scroll or 500 ms without a visible effect triggers
   [recovery](../internal/stream/fast_recovery.go). The third failure of
   the same action or six failures without progress ends the request
   locally. Progress and corrections reset recovery, and a bare `wait`
   preserves the failure count.

The [command list](../internal/stream/fast_prompt.go) includes screen input,
clipboard, apps, browser controls, shell and the allowed Omarchy routes.
Timed key and button holds release on cancellation. A monitor switch
requires a new image before using coordinates there. Arrows, boxes, circles
and lines use a temporary click-through shell overlay. The command list
stays fixed when Chromium's debug port opens or closes. Operations that
require DevTools can fail and the next decision can use native input.
Shell commands and browser JavaScript can access the user's environment.

### Actions during speech

The [OpenAI driver](../internal/stream/openai.go) resamples microphone
audio to 24 kHz PCM. The main transcriber detects speech and supplies the
final text. The [live transcriber](../internal/stream/openai_live.go)
receives buffered audio from the start boundary and feeds cumulative
captions to the current request.

The OpenRouter driver feeds live partial and final transcripts into the same
fast loop from its configured `stt_provider`:

- `inworld` (new OpenRouter default): connects with the same OpenRouter API
  key to OpenRouter's public alpha realtime WebSocket
  (`wss://openrouter.ai/api/alpha/realtime`) using
  [`inworld/inworld-stt-1.5-realtime`](https://openrouter.ai/inworld/inworld-stt-1.5-realtime).
  Requires access to OpenRouter's realtime alpha endpoint and shares raw
  microphone audio while listening is enabled. Paused typed requests never
  open the STT socket or send microphone audio.
- `local`: uses Silero voice activity detection and on-device NVIDIA Parakeet
  TDT via sherpa-onnx. `omadive setup` downloads the Parakeet/Silero models
  when `local` is chosen.
- `deepgram`: explicit legacy compatibility option using local Silero voice
  activity detection and a separate Deepgram streaming WebSocket, requiring a
  second API key (`DEEPGRAM_API_KEY` or `deepgram_api_key`).

Upgrading an existing OpenRouter configuration preserves its `local` or
explicit `stt_provider` rather than switching it to cloud speech.

On both providers, a typed request replaces the current request, and further
speech during unfinished work extends it. A clear partial can trigger a
decision mid-sentence. An unambiguous [local open](../internal/agent/local.go)
bypasses the model. At the speech boundary the latest usable caption can start
the finishing decision. Matching final words keep the work already done.
Changed wording invalidates conflicting decisions and queued commands. This
cannot reverse a click, keystroke or command that has already reached the
desktop. There is no confirmation gate for sending, submitting, buying or
deleting.

The executor keeps accepting words and frames during long input.
`type` opens a [text stream](../internal/stream/textstream.go) as soon as
text is available. The [typing worker](../internal/agent/type_stream.go)
checks the focused window and holds back a prefix that might duplicate
earlier input. Commands after the text still run in sequence. See
[acting during speech](INTERLEAVING.md) for the event sequence.

### Browser selection and recovery

Omadive normalizes equivalent browser requests before checking for repeats.
The [browser launcher parser](../internal/agent/browser_routes.go) removes
the stray `app` from `launch browser app https://mail.google.com` so the
browser receives just the Gmail URL. If a later phrase supplies a
destination, the executor can load it in the blank window it just
opened. The live and completed utterance share the history of successful
actions.

[Native navigation](../internal/agent/browser_navigation.go) can start the
configured browser with `omarchy-launch-browser --new-window` and a URL.
The executor checks the pre-launch Hyprland client list to identify the
new window. It tracks window address, process and class separately from
the selected tab. An explicit application switch releases the window
selection. Tab shortcuts such as Ctrl+Tab, Ctrl+Shift+Tab and Ctrl+1
let the model change tabs, including after a failed lookup.

Chromium DevTools exposes target IDs and URLs. The
[tab tracker](../internal/agent/browser_tabs.go) uses these to reuse
the intended page and restore selection after a focus change. Where
available, AT-SPI supplies tab identity inside the focused browser. With
neither interface available, Omadive relies on the address bar, shortcuts
and visual feedback. This fallback cannot reliably identify hidden tabs.

### Control selection and feedback

Both OpenAI and OpenRouter use normalized coordinates between 0 and 1000. The
[point check](../internal/agent/target.go) compares pixels around the model's
point in the reference frame with a fresh [snapshot](../internal/screen/snapshot.go)
of the same output. Plain clicks tolerate a blinking caret or tiny noise and
advance their reference across Omadive's own earlier in-window steps in the
same reply when the window stays in front with the same geometry and no broad
change occurred; irreversible buttons and icons keep exact checks against the
original frame. A missing image, changed output or changed target causes a new
decision. The normal path skips label lookup and never waits for the companion
animation. A stable point can still be the wrong control.

Omadive requests a separate 384 × 224 close-up for
[irreversible labels and ambiguous icons](../internal/agent/risk.go).
Ordinary Save and OK buttons and clearly described navigation icons such
as Back to inbox, Older and Search use the local check alone. A bare
point can inherit risk from the instruction. When the focused browser
title identifies Excalidraw or tldraw, a request to erase and then draw
can place points inside that window without a close-up. A control
labeled Delete still requires one. Titles and icon descriptions are
hints and cannot establish what is under a point.

An isolated verifier that cannot take desktop actions receives the crop.
Another local check catches changes during verification.
When a low-risk icon needs verification, Omadive hovers first so one close-up
covers its hover styling. Icons that may be irreversible are checked at rest
before the pointer moves, and again if hovering changes them.
The compatibility path for label-only calls retains DevTools, AT-SPI and
local text recognition.

After scrolling, the executor checks for visible movement and reports
the result. When nothing moved, even a trailing `done` must leave room
for recovery.

### Waiting for the screen

A bare `wait` means there is nothing to do on this image. The scheduler
discards it without adding a desktop step, chaining its response or
occupying the executor. Other looks can still win. Such requests can
still incur charges. A timed `wait MS` requires an explicit duration in
the user's request and supports up to one hour. The older function-call
driver still supports its screen-settling, change and text waits for
compatibility tests.

The [timing log](../README.md#diagnosing-a-task) records effort, service
tier, available token counts, frame and action timings, duplicate
suppression and failure categories. The log contains transcripts. Use
`go run ./cmd/loopstats` to summarize a selected interval locally.

### Provider protocols

The drivers in `internal/stream` use `github.com/coder/websocket` and
shared Responses API streaming.

The daemon loads the shortcut list, compact Omarchy command catalog and
preferences at startup. These form a stable developer message with the
command grammar. There is no per-request list of JSON tools in the fast
loop. When a competing look loses, the reader discards its remaining output
and can still collect usage. No decision may be retried after input has
been exposed to the executor.

**OpenAI**

- Opens transcription sockets only for voice sessions. Typed and voice
  sessions both warm a [Responses WebSocket](../internal/stream/responses_live.go)
  with `store: false` and support streaming HTTP fallback. Concurrent looks
  use separate named streams on the warm socket. Incoming events are bound
  to their stream and response.
- Chains turns with `previous_response_id` (a prefix change invalidates old
  links, and the chain is rebuilt from bounded local history at 24 links).
  Effort changes use configuration updates so the reusable prefix stays the
  same.
- Terra [cache writes](../internal/stream/fast_cache.go) mark the rules and
  reusable history. New screenshots, changing captions and elapsed times
  stay outside the last breakpoint. Speech can warm the rules before a
  first request.
- `openai_fast_mode` requests the paid `fast` tier for subsequent decisions.
  It is omitted by default and reloadable via `omadive config-reload`. The
  fast loop is active on both tiers.
- Retains the exclusive in-memory session cost estimator (`status.usage`).
- Setup uses a synthetic request and sends no microphone or screen data.

**OpenRouter**

- Uses the OpenRouter Responses API (`<base_url>/responses`, default
  `https://openrouter.ai/api/v1/responses`) over warm HTTP/2 + SSE
  connections.
- Does not use `previous_response_id`. Each look sends the stable developer
  prompt prefix together with bounded local history and the latest screen
  state.
- Sends a daemon-scoped per-model `session_id` (see
  [OpenRouter prompt caching](https://openrouter.ai/docs/guides/best-practices/prompt-caching)).
  OpenRouter routes each model to its first successful upstream provider for
  this daemon, allows automatic failover and makes no cache guarantee.
  Manual `provider_order` overrides this routing (`provider_sort` remains
  configurable). The new path does not maintain a local provider pin store.
- Both `model` and `deep_model` are configurable and default to
  `deepseek/deepseek-v4.1-flash-1214`, with `reasoning` and `deep_reasoning`
  controlling effort.
- Does not populate the OpenAI cost estimator (`status.usage` is omitted).

The Gemini Live driver remains unavailable as a provider and is used for
loopback tests.

## Processes

Hyprland executes the short-lived CLI for emergency stop.
The CLI and the QML plugin both connect to the resident daemon over a Unix
socket at `$XDG_RUNTIME_DIR/omadive/control.sock`. The bar, reply card,
companion and glow consume [NDJSON events](PROTOCOL.md). Each subscriber
has its own bounded queue so a slow animation cannot block input dispatch.

## Packages and contracts

The Go module is `github.com/ribeck18/omadive`. The examples below show
the core contracts. See [go.mod](../go.mod) for toolchain and dependencies.

### internal/hypr — Hyprland IPC (Hyprland 0.57+, Lua config)

Hyprland 0.57 uses Lua dispatchers such as
`dispatch hl.dsp.cursor.move({x=700,y=500})`. The client connects to
`$XDG_RUNTIME_DIR/hypr/$HYPRLAND_INSTANCE_SIGNATURE/.socket.sock`, writes the
command and reads until EOF (one connection per request). `j/<cmd>` returns JSON.
`eval <lua>` runs Lua (returns "ok"). Events arrive line by line on
`.socket2.sock` as `EVENT>>DATA`. The global Lua table `o` (Omarchy helpers)
provides `o.bind(keys, desc, cmd, opts)`.

```go
type Client struct{ /* socket paths */ }
func New() (*Client, error)                         // from env; error if not in Hyprland
func (c *Client) Request(cmd string) ([]byte, error)
func (c *Client) JSON(cmd string, v any) error      // cmd without "j/" prefix, e.g. "monitors"
func (c *Client) Dispatch(luaExpr string) error     // "hl.dsp.cursor.move({x=1,y=2})"; error unless reply is "ok"
func (c *Client) Eval(lua string) error
func (c *Client) MoveCursor(x, y float64) error     // global logical coordinates
func (c *Client) CursorPos() (x, y float64, err error)
func (c *Client) Monitors() ([]Monitor, error)
func (c *Client) FocusedMonitor() (Monitor, error)
func (c *Client) ActiveWindow() (*Window, error)    // nil when none
func (c *Client) Clients() ([]Window, error)
func (c *Client) Binds() ([]Bind, error)
func (c *Client) Events(ctx context.Context) (<-chan Event, error) // socket2, auto-reconnect

type Monitor struct { ID int; Name string; Width, Height int /*physical px*/; Scale float64; X, Y int /*logical*/; Focused bool; Transform int }
func (m Monitor) LogicalSize() (w, h float64)        // Width/Scale, Height/Scale (swap when rotated 90/270)
type Window struct { Address, Class, Title string; At [2]int; Size [2]int; Workspace struct{ID int; Name string}; Floating bool; PID int; Monitor int }
type Bind struct { Modmask int; Key string; Description string; Dispatcher, Arg string; Release, Mouse, Locked, Repeat bool }
func (b Bind) Combo() string                         // "SUPER+SHIFT+B" (mod bits: 1 SHIFT, 4 CTRL, 8 ALT, 64 SUPER)
type Event struct { Name, Data string }
```

### internal/screen — fast screenshots

A direct session (OpenAI or OpenRouter) opens a private Wayland connection and uses
`ext-image-copy-capture-v1` with a reusable shared-memory buffer. The capture
loop targets 30 FPS and can wait for compositor damage. It scales images
to fit 1280×800 by default, preserving aspect ratio. If the compositor
explicitly stops capture, the daemon ends the session. On other failures,
such as a missing capture protocol or unsupported pixel format, the stream
logs a warning and falls back to `grim` PPM capture with CPU downscaling.
Click point checks use a fresh snapshot with matching scaling and JPEG settings.

The sampler reads the latest scaled frame from an atomic slot. It compares
a 128×80 grayscale thumbnail with the last sent image. Two changed cells
qualify, ignoring the outer glow and companion area. The JPEG still
contains these areas. Changed frames are encoded at quality 70 by default,
using libjpeg-turbo when available and Go's JPEG encoder otherwise.
The optional idle heartbeat reuses the last image. An action can wake the
sampler immediately, subject to the provider rate limit.

`Shot.ToGlobalNorm` maps each axis from 0…1000 to the monitor's logical
size and adds the output origin. The far edge clamps to the last logical
pixel. For example, a 5120×2880 monitor at 2× scale has a 2560×1440
logical extent. A normalized click at (500, 500) falls at (1280, 720)
relative to the monitor's origin, regardless of the JPEG dimensions.

```go
type Stream interface {
    Start(context.Context) error
    Latest() *Shot
    Frames() <-chan *Shot
    Kick()
    Close() error
}

type Shot struct {
    JPEG          []byte
    Width, Height int     // image pixels sent to the model
    Monitor       hypr.Monitor
    Hash          uint64  // perceptual dHash for change detection
    Thumb         []byte
    StartedAt, TakenAt time.Time
}
func Capture(ctx context.Context, mon hypr.Monitor, opt Options) (*Shot, error)
type Options struct { MaxWidth, MaxHeight int /*default 1280x800*/; Quality int /*default 70*/ }
func (s *Shot) ToGlobal(px, py float64) (x, y float64) // image px → global logical coords for hypr.MoveCursor
func (s *Shot) ToGlobalNorm(nx, ny float64) (x, y float64)
func (s *Shot) FromGlobal(x, y float64) (px, py float64)
func Distance(a, b uint64) int                          // hamming distance between hashes
```

### internal/input — keyboard and mouse like a real user

The daemon creates a uinput device for keyboard keys, mouse buttons and
wheel events once at startup. It positions the pointer through Hyprland
with `hypr.MoveCursor`. Text goes through a
[Wayland virtual keyboard](../internal/input/virtual_keyboard_linux.go) that
stays connected, at about 0.25 ms per character. `wtype` takes over if the
compositor refuses it. Key combos go through uinput, so they trigger the user's own
Hyprland binds.

With `fast_cursor = true`, direct control uses one Hyprland warp. The
companion animates independently using the selected `pointer_speed`
preset. With a real glide, the movement is interruptible. The four
presets are `instant`, `fast`, `normal` and `slow`. A single fast click
sends separate press and release reports. Multi-clicks keep a short
gap for debouncing. Timed holds last up to 30 seconds. Cancellation
releases held keys, buttons and modifiers. For an extra held modifier,
the daemon temporarily registers a matching stop chord and removes
its own binding when the hold ends. A marker under the runtime directory lets the daemon
restore a hidden cursor after a crash.

```go
type Device struct{}
func Open() (*Device, error)                  // /dev/uinput; wait until the device is registered
func (d *Device) Close() error
func (d *Device) Commands(ctx context.Context, fast bool) Commands
func (d *Device) Click(button Button, count int) error   // count 2 = double click
func (d *Device) Press(button Button) error              // for drags
func (d *Device) Release(button Button) error
func (d *Device) Scroll(dx, dy int) error                // wheel notches; dy>0 scrolls down
func (d *Device) Combo(combo string) error               // "super+space", "ctrl+shift+t", "Return", "alt+F4"
func (d *Device) KeyDown(name string) error
func (d *Device) KeyUp(name string) error
func TypeText(ctx context.Context, text string) error    // virtual keyboard, else wtype
func ParseCombo(s string) ([]uint16, error)              // evdev codes; modifiers first
type Button int // Left, Right, Middle
```

`WatchPointers(ctx)` is how drive mode notices the user taking over. It reads
the physical mice and touchpads (evdev nodes, found through world-readable
sysfs), skips Omadive's virtual device and fires on a burst of real motion,
a mouse-button press or a wheel turn. Hyprland cursor warps on focus and
workspace changes produce no physical pointer events. The package grants
access through `70-omadive-pointers.rules`. When a pointer cannot be read,
the daemon also watches the cursor position. It ignores jumps that land near
the center of the focused window or monitor, where Hyprland warps it.

### internal/voice — microphone and speech recognition

`pw-record` supplies 16 kHz mono float32 samples. Only OpenAI and OpenRouter
with `stt_provider = "inworld"` set `NoLocalASR` and use a level meter and
PCM16LE tap. The callback only queues audio, and `AudioTap(nil)` detaches
synchronously.

When OpenRouter uses `stt_provider = "local"`, `internal/voice` runs Silero
voice activity detection and NVIDIA Parakeet TDT through sherpa-onnx to
emit live partial and final transcripts locally. Explicit legacy
`stt_provider = "deepgram"` also uses local Silero voice activity detection
with its own streaming WebSocket and requires a second API key. Direct
providers display replies as text rather than spoken audio. There is no
keyword model or talk shortcut.

### internal/cdp — Chrome DevTools Protocol

The browser tools use a WebSocket connection pool when Chromium exposes
DevTools on `cdp_port`, default 9222. The daemon can activate tabs, query
elements, navigate, evaluate JavaScript and send input. Without DevTools
the agent can still use desktop shortcuts and mouse actions.

```go
type Client struct{}
func New(port int) *Client
func (c *Client) Available(ctx context.Context) bool
func (c *Client) Tabs(ctx context.Context) ([]Tab, error)          // page targets only
func (c *Client) ActiveTab(ctx context.Context) (*Tab, error)       // best guess: most recently focused visible page
func (c *Client) FocusedTab(ctx context.Context) (*Tab, error)
func (c *Client) ClickLabelOnHost(ctx context.Context, label, host string) error
func (c *Client) Activate(ctx context.Context, id string) error
func (c *Client) NewTab(ctx context.Context, url string) (*Tab, error)
func (c *Client) Navigate(ctx context.Context, id, url string) error
func (c *Client) Eval(ctx context.Context, id, js string) (string, error)  // JSON-stringified result
func (c *Client) Elements(ctx context.Context, id string, limit int) ([]Element, error)
func (c *Client) ClickElement(ctx context.Context, id string, elem int) error
func (c *Client) TypeInto(ctx context.Context, id string, elem int, text string, submit bool) error
func (c *Client) FindTab(ctx context.Context, host string) (*Tab, error)
func (c *Client) DestinationTab(ctx context.Context, target, previous string) (*Tab, bool, error) // tab, navigate, error
type Tab struct { ID, Title, URL, WebSocketDebuggerURL string }
type Element struct { Index int; Role, Name, Tag, Href string; X, Y, W, H float64 /*CSS px in viewport*/ }
```

### internal/agent — the drive-mode loop

Both OpenAI and OpenRouter run through the shared direct dispatcher in
[`stream_session.go`](../internal/agent/stream_session.go), sharing
`agent.Hands`, the local command matcher, shortcut cheat sheet and Omarchy
command catalog.

### internal/config — settings and credentials

`~/.config/omadive/config.toml` stores provider selection and settings.
Key lookup prefers the environment, then Secret Service with service
`omadive`, then the configuration file. OpenRouter's key authenticates both
OpenRouter Responses decisions and the default Inworld realtime STT
endpoint (`stt_provider = "inworld"`). Deepgram's key is only used when
`stt_provider = "deepgram"`.

| Use | Environment | Keyring key | TOML |
|---|---|---|---|
| OpenAI | `OPENAI_API_KEY` | `openai` | `openai_api_key` |
| OpenRouter | `OPENROUTER_API_KEY` | `openrouter` | `api_key` |
| Deepgram | `DEEPGRAM_API_KEY` | `deepgram` | `deepgram_api_key` |

`config.Sync` runs at startup and from `omadive config`. It appends settings
the file lacks, and rebuilds an outdated generated file from the template
after backing it up. Hand-written files and files with unknown settings are
only appended to. When removing a setting, add its key to `retired` in
[`template.go`](../internal/config/template.go) so old files lose it.

## Packaging

`packaging/PKGBUILD` builds `/usr/bin/omadive` (cgo, links the sherpa-onnx shared
libraries installed to `/usr/lib/omadive/`), installs `omadive.desktop`, a systemd user
unit disabled by default, udev rules granting the logged-in user access to
`/dev/uinput` and physical pointers, and the Omarchy plugin under
`/usr/share/omadive/omarchy-plugin/`. Setup downloads selected speech models
to `~/.local/share/omadive/models` by default.

## Hyprland binds

The daemon registers binds through `eval` at runtime and on
`configreloaded`. The user's Hyprland files stay unchanged.

| Default | Action |
|---|---|
| `SUPER + CTRL + ESCAPE` | cancel work and pause listening |
| `SUPER + ALT + J` | typed command bar |

Edit these shortcuts in `config.toml`. Both OpenAI and OpenRouter watch
physical pointers during a request for automatic mouse pause. Without
access to the pointer event nodes, the fallback watches compositor cursor
positions. It can miss clicks, scrolling and a stationary held button.

## Verification

Run the following offline tests from the checkout.

```sh
go test ./internal/agent ./internal/cdp ./internal/daemon ./internal/stream
```

Fast-loop regressions cover [concurrent decisions](../internal/stream/fast_loop_test.go),
[command streaming](../internal/stream/command_reader_test.go),
[provisional speech](../internal/agent/fast_speech_integration_test.go),
[physical interruption](../internal/agent/fast_loop_integration_test.go)
and [click checks](../internal/agent/target_point_first_test.go).

Compatibility tests also include [single-destination browser launches](../internal/agent/browser_routes_test.go),
[tab switching after failed clicks](../internal/agent/target_test.go),
[immediate partial transcripts and retries](../internal/agent/speech_test.go),
[live steering and screen changes](../internal/agent/interleave_test.go),
[Responses wire order](../internal/stream/responses_live_test.go),
[planning during execution](../internal/daemon/openai_flow_test.go)
and [continuous listening, reconnects and paused typing](../internal/daemon/direct_test.go).
The historical [OpenAI report](OPENAI-VERIFICATION.md) covers an earlier build.

The [click sprint](../cmd/clickbench/README.md) runs the shared provider
drivers and executor against an isolated Chromium page. Local runs use the
JPEG alone to find the target. A separate [Wayland test](../tools/waylandbench/README.md)
exercises native capture, including a 5K monitor, through a private compositor.
Both tests use a local detector. The Wayland test substitutes Sway and a
virtual pointer for the user's Hyprland session and uinput device.

```sh
go run ./cmd/clickbench -provider local,local-openai -seed 20261221
OMADIVE_WAYLAND_BENCH=60s go test -v -count=1 ./tools/waylandbench
```

For a target that changes only after each successful click, 150 hits per
minute allows 400 ms from one hit to the next. The paired 5 FPS and 30 FPS
cases measure the effect of local sampling on the same detector.
The [fast-loop fixture](../tools/waylandbench/testdata/fast_loop.html)
records readiness and trusted clicks in Chromium. Its optional live
trial includes network and inference latency. The timing logs show the
frame supplied to the winning decision, which can be older than the
latest image on the desktop.
