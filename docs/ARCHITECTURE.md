# Omadive architecture

The daemon owns one microphone, a virtual input device and the connection to
the Omarchy shell. It reads Hyprland's active keybindings and filters the
local `omarchy commands --all --json` catalog at startup. Direct providers receive typed and spoken
requests. OpenRouter can resolve simple instructions locally through
`agent.MatchLocal`.

The `provider` setting selects the control loop. New installations use
`openai`. Existing files without a provider retain `openrouter`.
The [setup guide](../README.md#choose-a-provider) explains how to switch.

## Direct streaming

OpenAI uses transcription-only
WebSockets for speech and the Responses API for desktop actions. Screen
capture, transcription, tool execution and result delivery run independently.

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
session when the microphone is ready, unless `always_live = false`. It
assigns the microphone tap to one run at a time. A replacement run waits
for the old executor to finish before taking control.

| Runtime state | What the direct provider receives |
|---|---|
| Listening enabled | OpenAI receives microphone audio, and screenshots during active requests, including updates during inference and execution. Typed requests share the session. |
| Listening paused | No continuous stream. A typed request can open a session with text and screen images, leaving the microphone local. |
| Daemon stopped | No capture or sharing. |

`omadive live on` enables listening for the running daemon. The bar's Stop
button, emergency shortcut, `omadive stop` and `omadive live off` cancel
work and pause listening. A recognized spoken stop interrupts the task
and leaves the listener available. Set `stop_on_mouse_move = true` to
enable physical pointer interruption. `omadive quit` also releases the
local PipeWire microphone stream.

`stream_connected` reports a connected direct session independently of
whether work is in progress. `stream_fps` can fall to zero when the screen
is still. Continuous sessions retry lost connections.
A fresh connection requires new user input before acting. An interrupted
utterance may need to be repeated.

### Memory of earlier requests

The daemon keeps recent requests in [memory](../internal/stream/memory.go)
and passes the same record to each new OpenAI session. It survives a spoken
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
3. `agent.StreamSession` receives transcript events and complete function calls.
   `ParseStreamTool` validates arguments before any input is emitted. The
   dispatcher tracks recent call IDs and pending work, rejects unsolicited
   actions and preserves its action budget across a resumed connection.
4. A single executor runs desktop actions in order through `agent.Hands`.
   Pointer calls use the monitor associated with the latest sent image.
   A changed monitor invalidates queued pointer coordinates. A failed action
   prevents dependent actions in the same batch from running on the wrong
   target. The model can use a fresh batch to recover. The default
   `max_steps = 0` has no action limit. A positive value limits each request.
5. A separate worker sends results. Visual actions wake the sampler. The
   executor stays available while the provider waits for a new image.
   New speech or cancellation can interrupt pending work and playback.

The shared tools cover `click`, `drag`, `scroll`, `type`, `key`, `launch`,
`open_url`, `omarchy`, `shell`, `browser`, `reply` and `done`. OpenAI also
gets `click_icon` and [`wait`](#waiting-for-the-screen). The prompt
includes the user's live shortcut cheat sheet, allowed Omarchy routes and
optional `desktop_context` preferences. Configuration reload refreshes them
on an active connection. The catalog filters the `omarchy` tool. Shell
commands and, where available, browser JavaScript have access to the
user's environment. OpenAI tools can take effect during speech, including
typing, submitting forms, sending messages and running commands.

### OpenAI actions during speech

The [OpenAI driver](../internal/stream/openai.go) resamples the microphone
to 24 kHz PCM. A transcription session with `gpt-transcribe` detects speech
boundaries with server VAD and returns the final transcript. A separate
[`gpt-live-transcribe` connection](https://developers.openai.com/api/docs/guides/realtime-transcription)
opens during silence and receives speech starting at the VAD boundary,
including buffered pre-roll. If this connection fails, final transcription
still works. Neither socket receives images, tools or desktop instructions.

The [speech scheduler](../internal/agent/speech.go) forwards the first
partial immediately when a frame is available. The [turn manager](../internal/stream/openai_turn.go)
releases common introductory fragments such as “Open my” locally, so the
next words can trigger a decision without waiting for a network round trip.
The first decision uses the current words, focused window title, screen,
preferences, shortcuts and recent tool exchanges. The scheduler keeps
only the latest change per revision while a decision or tool is running.
It never blocks the microphone on window lookup or inference.

The [Responses socket](../internal/stream/responses_live.go) connects in
parallel with capture. Speech detection can prefill the instruction and
tool prefix with `generate: false` while transcription catches up. The
first actionable words proceed even if that request is still pending.
After `response.created`, updates coalesce over 200 ms into at most one
[`response.steer`](https://developers.openai.com/api/docs/guides/steering)
per decision. A steer can contain updated wording, changed pixels or both.
The server can continue automatically or queue the update until its
client tool receives results. The driver distinguishes an accepted update
from one used by the current proposal. It never acts on argument deltas.

The [planner](../internal/stream/openai_ahead.go) can start one independent
HTTP decision while an action is still running. It waits 40 ms to skip
quick operations and has a three-second limit. It sees the current action
as provisional data. It cannot deliver events or access the desktop.
The executor reports actual results before a prepared step can be used.
The next decision never waits for an unfinished prediction. Changed words,
failed or replayed actions, interruption and speech commit discard the plan.
Only a single launch, URL, browser inspection or navigation, or verified
label click can qualify. Screen-dependent targets require the same window,
title and image. A literal app or URL supplied by the user can be independent
of the pixels. The normal routing, validation and execution checks still apply.

After a visual action, a fresh frame releases the next decision. If more
speech arrives, the timeout can shorten to 50 ms after the next eligible
sample. The usual timeout is at least 400 ms. A live `done` yields until
new words arrive or the screen changes. Up to two
screen-only rechecks after new words or a visual action cover delayed rendering. Identical
JPEG heartbeats do not trigger decisions.

A pause doesn't end or cancel a request. The transcriber reports a new speech
item after about 300 ms of silence. While the request is unfinished, the
[turn](../internal/stream/openai_turn.go) adds that item to it. The decision
in flight, queued actions and the running action all continue. A decision
made before the newest words is marked stale, so it can act but can't end the
request. The next decision sees its results and all the words. Speech starts
a new request only once the last one has finished, or after five seconds
without a decision or action.

Added words never cancel anything. A decision acts as soon as it is ready,
without waiting for the final transcript. If the final words contradict the
ones it was made for, it is cancelled as long as it hasn't acted. Capitals,
punctuation and small differences such as `dog` and `dogs` don't count,
because the two transcribers work independently. Numbers and short words
must match. These things still cancel work: a spoken stop, taking over the
mouse if enabled, a typed request, words that take something back such as
"scratch that", and changed words such as F1 becoming F12.
The driver waits for the final transcript and all dispatched tool results
before asking Terra to finish the task. Terra can mark an action as the `last`
one. If it succeeds, the request ends without another decision. During speech
this only applies if the final words match the ones the action was chosen for.
A click at an unchecked estimate, a scroll that moved nothing or a click whose
wait came to nothing always goes back to Terra. The executor checks
for repeated actions at this transition. A new request cancels the previous
inference and invalidates its queued events. Only a typed request or speech
after a finished one counts as new. An ordered typed-request
boundary keeps old calls from borrowing the new request's authorization.
Corrections cancel pending input and lookups while preserving the original
tool IDs for reporting. They cannot undo previously dispatched desktop input.
See the [event sequence and live measurements](INTERLEAVING.md).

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

OpenAI can request a named control or describe an unlabeled target and
propose its location. Bare coordinates cannot trigger a click. For a label, [the executor](../internal/agent/target.go)
can use [Chromium DevTools](../internal/cdp/label.go) in the focused tab,
[AT-SPI](../internal/accessibility/click.go) in the active process or
[local text recognition](../internal/grounding/locate.go). Local lookup
uses a high-resolution frame of the focused monitor, restricted to the
active window when available. It searches around the model's estimate first,
then the whole window. If the label can't be read, the executor falls back to
that estimate. For unlabeled controls and [risky labels](../internal/agent/risk.go)
a separate OpenAI request first checks a 384 × 224 crop with the candidate
marked. Other labels skip that check. For checked and located targets, the executor
checks for movement after hover and reads back the cursor position before
pressing. A rejected point never produces a click animation. The agent can also use keyboard shortcuts and DevTools actions.

If a click fails, the executor requests a screen update and returns an
error describing how to recover. If the click may have taken effect, the
model is told to check before repeating it. A failure does not disable
later shortcuts, typing or other clicks. The model can inspect the new
screen and choose a different tab, target or action.

[Scrolling](../internal/agent/scroll.go) without a position aims at the middle
of the focused window. The result tells the model when nothing moved.

### Waiting for the screen

OpenAI gets a [`wait` tool](../internal/agent/wait.go), and `click` and
`click_icon` accept the same wait through `then_wait`, `wait_text` and
`max_seconds`. A shell command that is only `sleep N` runs as a `settled` wait
of at most N seconds. No wait lasts longer than 5 seconds (`stream.MaxWait`),
whatever the model asks for. It then gets a new screen and can wait again.

The wait compares capture thumbnails every 25 ms. The starting point matters,
because a decision takes over a second and the page can finish loading
meanwhile:

- A wait on its own compares with the image that decision was based on. The
  provider attaches it to each call.
- After an action in the same response, or as part of a click, it compares with
  the screen just before that action. Frames from before the press don't count.

The companion, the area around the pointer and the outermost ring of cells, where
the glow is, are ignored. Fewer than four changed cells count as nothing, so
a blinking text cursor doesn't keep a page from settling. A frame rate below about
four per second lengthens the 0.4 seconds of stillness, since a change could
otherwise fall between two frames.

`text` reads the whole monitor at high resolution. Lines it has already read are
skipped, so only the first look at a full page is slow. It looks again when the
screen changes and at least about once a second, which also catches changes too
small for the thumbnail. After an action, the first look waits for the screen to
react, for up to 0.4 seconds, so words left on the old page don't count. A page
that stays up longer than that can still match, so the prompt asks for words that
only appear once the new one is ready.

New words, resumed speech or a correction end a wait within one 25 ms step, even
during text recognition. A wait never reports an error, since the click before
it has already happened. Later calls in the same response are skipped if speech
ended the wait, or if `change` or `text` never came true. After `settled` runs
out they still go ahead, as they would after a sleep. A click marked `last`
only ends the request if its wait got what it asked for. No next step is planned
while a wait is running.

The [direct timing log](../README.md#diagnosing-a-task) records the action, sanitized argument information,
targeting method, timing, duplicate suppression and failure category.
`early=true` identifies a live transcript response. The local IPC event
stream carries human-readable transcripts, action summaries and replies,
so it can contain more sensitive data than the timing log.

### Provider protocols

The drivers in `internal/stream` use `github.com/coder/websocket`.
Audio connections wait for setup acknowledgement. OpenAI typed requests
while paused use HTTP alone. Setup checks exclude mic data and screen images. The runtime maps tool
cancellations, transcripts, text, optional spoken output and connection
events into a common event channel.

**Gemini Live** has an unfinished driver that users cannot select. The local
benchmarks and reconnect tests use its message format over loopback.

**OpenAI** opens `/v1/realtime?intent=transcription` only for voice input.
Spoken decisions use [Responses WebSocket mode](https://developers.openai.com/api/docs/guides/websocket-mode)
on `/v1/responses` with `store: false`. A matching `previous_response_id`
lets the next request send just the tool results, new words and changed
images as input. The driver rebuilds after six linked responses, including
warmup and automatic continuations. It rebuilds on retracted wording to
avoid inheriting a queued update. A matching final transcript confirms
the existing request once. The API has no way to cancel a response on a
socket, so an abandoned decision closes its connection. A spare connection is
kept open to take over without a new handshake. The [HTTP client](../internal/stream/responses.go)
handles typed input, independent work and transport fallback. Standalone
requests include the current instruction, latest image and bounded history
of complete tool exchanges with their encrypted reasoning items. Every
decision uses low reasoning effort, including after failures.

Both transports hand over calls while the response is still being written. A
complete call goes to the desktop once another one follows it. A `type` call
opens a [text stream](../internal/stream/textstream.go) at its first
characters, and the [executor](../internal/agent/type_stream.go) types them as
they arrive, also while the user is talking. It stops if another window takes
the focus, and holds text back while it could be a repeat of an earlier one.
There is no limit on the length of a response. It fails after 20 seconds
without any data. Nothing is retried once a call has been handed over. The
next decision continues from what was done. After steering, calls wait up to
750 ms, because the update may still replace the response.

The browser actions that need DevTools are only [offered](../internal/daemon/devtools.go)
while Chromium's debug port is open.
The optional `openai_fast_mode` setting requests the higher-priced
`fast` service tier. By default the client omits `service_tier`.
A click preview receives just its own crop, instructions and verification
tool. Its result cannot dispatch a desktop action. The OpenAI driver
never requests or plays spoken replies. Setup also checks model access
using a synthetic text request and the tool definitions.

## OpenRouter

`provider = "openrouter"` selects the HTTP/2 and server-sent events path.
`stt_provider = "local"` loads Parakeet. With `stt_provider = "deepgram"`,
a separate WebSocket sends speech to Deepgram and receives partial and final
transcripts. Listening starts automatically unless `always_on = false`.
The listener feeds phrases to the task loop directly. There is no separate
decision model to distinguish commands from background conversation.

The daemon primes the static prompt prefix. Each model sticks to its first
serving provider, recorded in `~/.local/state/omadive/providers.json`, unless
`provider_order` overrides routing. The classic loop (`live_loop = false`)
waits for the full request and then takes screenshot-and-act turns.

### OpenRouter live loop

`live_loop = true` is the OpenRouter default. The diagram shows local
transcription. Deepgram supplies its own stream of partial transcripts.

```text
Parakeet partial transcripts ────┐
screen.Watcher screenshots ──────┼──► OpenRouter request ──► streamed commands
previous command results ────────┘                              │
                      ▲                                        ▼
                      └──────────────────────────────────── Hands.Exec
```

- **Speech.** Silero detects the start of speech. The local transcriber
  requests a partial immediately, then periodically as speech continues.
  A final transcript can reuse the last partial.
- **Request timing.** Partial transcripts, final speech and screen changes
  can trigger a model call. Local matches can handle the first clause of
  a longer request while the user continues speaking.
- **Overlap.** Up to two model calls can run concurrently. A final
  transcript can replace an older call immediately. The first call that
  writes a command claims the session and cancels the others.
- **History.** The loop retains one screenshot and replaces older images
  with placeholders. A response containing only `wait` stays out of history.
- **Execution.** The model writes one command per line, such as
  `click 640 312` or `open mail.google.com`. Commands, including form
  submission and shell execution, can take effect while the user speaks.
  A `wait MS` command can pause between commands for up to a second.
  A `done` response after the final transcript ends the task.
- **Screen changes.** `screen.Watcher` samples every 500 ms and captures
  more frequently after actions until changes settle. It uses the same
  thumbnail comparison and companion exclusion as direct streaming. When
  enabled, physical mouse detection starts at the first live action.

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

A direct session opens a private Wayland connection and uses
`ext-image-copy-capture-v1` with a reusable shared-memory buffer. The capture
loop targets 30 FPS and can wait for compositor damage. It scales images
to fit 1280×800 by default, preserving aspect ratio. If the compositor
explicitly stops capture, the daemon ends the session. On other failures,
such as a missing capture protocol or unsupported pixel format, the stream
logs a warning and falls back to `grim` PPM capture with CPU downscaling.
The OpenRouter path and OpenAI's local high-resolution control checks
also use `grim`.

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
companion animates from queued cursor events. A named click starts its flight
while the label is looked up, holds it just short of the target until the
hover check is done, and presses when it lands. A single
click sends separate press and release reports without a deliberate hold.
Multi-clicks retain a short gap for debouncing. Cancellation releases held
buttons and modifiers. A marker under the runtime directory lets the daemon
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

`pw-record` supplies 16 kHz mono float32 samples. Direct sessions set
`NoLocalASR` and use a level meter and PCM16LE tap. The callback only
queues audio. `AudioTap(nil)` detaches synchronously. Optional spoken
replies play through `pw-play` at 24 kHz with interruptible, bounded
buffering.

OpenRouter uses Silero voice activity detection and either NVIDIA Parakeet
TDT through sherpa-onnx or Deepgram. The local detector segments phrases
while listening is enabled. There is no keyword model or talk shortcut.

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

### internal/llm — OpenRouter client

The client streams Chat Completions from
`https://openrouter.ai/api/v1/chat/completions` over HTTP/2, using
`cache_control` on prompt content. The default fast model is
`anthropic/claude-haiku-5.5`. Difficult requests can escalate to
`anthropic/claude-sonnet-5.5`.

### internal/agent — the drive-mode loop

Both paths share `agent.Hands`, the local command matcher, shortcut cheat
sheet and Omarchy command catalog. The direct dispatcher lives in
[`stream_session.go`](../internal/agent/stream_session.go).
The OpenRouter live loop parses command lines in `live.go`. The classic
OpenRouter loop uses the batched `act` tool.

### internal/config — settings and credentials

`~/.config/omadive/config.toml` stores provider selection and settings.
Key lookup prefers the environment, then Secret Service with service
`omadive`, then the configuration file.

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

Edit these shortcuts in `config.toml`. Physical pointer interruption is
optional and disabled by default.

## Verification

Run the following offline tests from the checkout.

```sh
go test ./internal/agent ./internal/cdp ./internal/daemon ./internal/stream
```

Focused regressions include [single-destination browser launches](../internal/agent/browser_routes_test.go),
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
minute allows 400 ms from one hit to the next. The 5 FPS default leaves a
200 ms minimum spacing between JPEGs. The measured intervals include frame
sampling and the provider's response time. Tool timings associate calls
with the most recently sent frame because the provider does not identify
which image informed a particular action. Actual hits and misses come from
the page.
