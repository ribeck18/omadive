# Omadive architecture

The daemon owns one microphone, a virtual input device and the connection to
the Omarchy shell. It reads Hyprland's active keybindings and filters the
local `omarchy commands --all --json` catalog at startup. OpenAI receives the
complete typed or spoken request. Gemini and OpenRouter can resolve simple
typed requests locally through `agent.MatchLocal`.

The `provider` setting selects the control loop. New installations use
`gemini`. Existing files without a provider retain `openrouter`.
The [setup guide](../README.md#setup) explains how to switch.

## Direct streaming

Gemini Live and OpenAI Realtime each use a bidirectional conversation
WebSocket. OpenAI voice requests add an audio-only transcription socket per
utterance. The daemon starts capture while the conversation socket connects.
Audio, frames, tool execution and tool results run independently.

```text
pw-record ── 16 kHz mono PCM ──────────────┐
                                           ├──► stream.Session ──► provider
Wayland ── latest scaled frame ── JPEG ────┘          ▲                │
                                                      │                │
                                              tool results       provider events
                                                      │                │
Hyprland / uinput / wtype / CDP ◄── Hands.Exec ◄── agent.StreamSession ┘
                                          │
                              action and cursor events
                                          ▼
                                 Omarchy shell plugin
```

### Session lifetime and privacy

`internal/daemon/direct.go` serializes triggers and hands the microphone tap to
one run at a time. A replacement run waits for the old executor to finish
before taking control. If a connection stalls and the bounded microphone
queue fills, the daemon cancels the run to avoid executing a partial command.

| Trigger | What the provider receives |
|---|---|
| Typed request in on-demand mode | The first frame, the text and subsequent screen changes. Microphone audio stays local. |
| Push-to-talk or wake word | Up to 250 ms of pre-roll, live audio and images of the focused monitor. The default follow-up window lasts until 20 seconds of inactivity. |
| Always live | Continuous audio and sampled screen changes, including between requests. The provider can detect speech even when the bar shows 0 FPS. |

`follow_up_seconds = 0` disables follow-ups. In this mode releasing
push-to-talk ends outbound mic audio while the task can continue.
The wake-word path uses provider speech detection to find the end of the
utterance. The daemon keeps the local PipeWire capture open between requests.
The optional keyword spotter can recognize “stop” locally. The dispatcher
also checks incoming transcripts for stop and cancel commands. Use the
emergency key or physical mouse for takeback independent of transcription.

`omadive live on` affects the running daemon. `always_live = true` opts into
sharing on each start. Stop or takeback cancels active work and pauses direct
sharing. The display of `stream_connected` and the measured `stream_fps` is
independent of the agent's idle, listening, thinking and acting states.
Mic silence and heartbeat images do not extend a follow-up window.
A missing key release or a triggered utterance without a speech-end event
times out after two minutes. Another push-to-talk request during the idle
follow-up reuses the socket. A typed follow-up can reuse an always-live
session.

When Google rotates the connection, the daemon can resume Gemini with the
latest valid handle. A fresh connection requires new user input before acting. The daemon
limits reconnect attempts and avoids replaying desktop commands whose
results are uncertain. If a connection drops during speech or push-to-talk,
release the key and start a new request.

### Capture and dispatch

1. `screen.Stream` follows the focused output and publishes only the latest
   sampled JPEG. A slow sender skips obsolete frames. The
   [screen package](../internal/screen/stream.go) owns the change detector,
   scaling and image encoder.
2. The audio worker sends 25 ms PCM chunks. Push-to-talk boundaries use the
   same queue as the samples. A short press waits for the first image before
   completing its turn. Typed input also follows the first image.
3. `agent.StreamSession` receives transcript events and complete function calls.
   `ParseStreamTool` validates arguments before any input is emitted. The
   dispatcher tracks recent call IDs and pending work, rejects unsolicited
   actions and preserves its action budget across a resumed connection.
4. A single executor runs desktop actions in order through `agent.Hands`.
   Pointer calls use the monitor associated with the latest sent image.
   A changed monitor invalidates queued pointer coordinates. A failed action
   prevents dependent actions in the same batch from running on the wrong
   target. The default `max_steps` is 25 actions per request.
5. A separate worker sends results. Visual actions wake the sampler. The
   executor stays available while the provider waits for a new image.
   New speech or cancellation can interrupt pending work and playback.

The shared tools cover `click`, `drag`, `scroll`, `type`, `key`, `launch`,
`open_url`, `omarchy`, `shell`, `browser`, `reply` and `done`. The prompt
includes the user's live shortcut cheat sheet, allowed Omarchy routes and
optional `desktop_context` preferences. Configuration reload refreshes them
on an active connection. The catalog filters the `omarchy` tool. Shell
commands and, where available, browser JavaScript have access to the
user's environment. OpenAI tools can take effect during speech, including
typing, submitting forms, sending messages and running commands.

### OpenAI actions during speech

The [live transcription driver](../internal/stream/openai_live.go) sends
the same 24 kHz audio to [`gpt-live-transcribe`](https://developers.openai.com/api/docs/guides/realtime-transcription).
It opens the first manual transcription connection during conversation
setup. For server voice activity detection (VAD), the conversation socket
supplies the speech boundary. A two-second rolling buffer recovers audio
that arrived before that notification. Each new utterance owns its own
transcription connection. A failed or late connection leaves the original
audio available for the main response.

The [speech scheduler](../internal/agent/speech.go) tracks the latest cumulative
transcript by push-to-talk sequence or VAD item ID. It groups the first
burst of deltas for 220 ms and later bursts for 80 ms. Additional speech
never resets these timers. When inference is busy, newer words replace the
queued transcript. After the first frame, the worker sends a tagged
`response.create` to the primary conversation with the current instruction
and focused window. The model inherits the regular tool set, shortcuts,
desktop images and prior calls and results. There is no local grammar for
selecting spoken actions. Exact stop commands still trigger takeback.

Only one response writes to the conversation at a time. Each completed
response can contain several actions. Desktop input runs in order while
the audio, image and transcript streams continue independently. After a
visual action, a fresh frame or the static-screen timeout triggers the next
model response, even if there are no new words. A live `done` yields until
more speech arrives. It leaves the microphone and task active.

On release or a VAD commit, the executor finishes any in-flight response
and sends its tool outputs. The driver removes the provisional text and
requests a continuation with the complete audio. The actual function
calls and outputs remain in the conversation. The executor checks for
immediate retries and repeated actions at the audio transition. A new turn,
a replaced transcript or a transcription failure invalidates stale queued
actions. A spoken correction cannot reverse earlier input.

### Browser and keyboard context

[Native browser operations](../internal/agent/browser_navigation.go) use
`omarchy-launch-browser --new-window` and can supply a URL in the same
action. The executor verifies the new window against the pre-launch
Hyprland client list and remembers its address, class and process.
`browser.navigate` and subsequent `open_url` requests use the selected
browser's address bar. Navigation checks focus before entering the URL
and pressing Return. Switching apps explicitly releases the window binding.

During push-to-talk, [held input](../internal/input/held.go) uses Hyprland
dispatch with explicit modifiers for application shortcuts and clicks.
Desktop bindings resolve through Omarchy's local keybinding records.
[Text entry](../internal/input/held_text.go) sends batches through a
temporary Wayland keyboard map, leaving the clipboard intact. Conflicting
global wheel shortcuts return an error.

### OpenAI control selection

The desktop `click` tool requires a label. The OpenAI browser tool can
open a window, inspect the focused tab or navigate. It has no indexed
click, indexed typing or JavaScript evaluation operations. The benchmark retains the
coordinate schema to measure the underlying pointer path.

1. For an ordinary left click, look for an exact, unique control via
   [Chromium DevTools](../internal/cdp/label.go) in the focused tab,
   or via [AT-SPI](../internal/accessibility/click.go) in the active process
   when the browser interface is unavailable. Recheck visibility, focus
   and the target before activating it.
2. For visual lookup, `grim` supplies a temporary JPEG up to 2560×1600 at
   quality 94. [Local OCR](../internal/grounding/locate.go) searches inside
   the active window. The high-resolution frame stays local. An isolated
   visual check sends a 384×224 crop with marks around the candidate.
   An unlabeled icon uses a separate `click_icon` proposal and the same
   check. Unverified coordinates alone cannot authorize a click.
3. [The executor](../internal/agent/target.go) rechecks the window,
   monitor, target after hover and compositor cursor position. It defers
   the companion animation until the hover check is complete. For an early
   pointer click, Hyprland's
   [`send_shortcut` dispatcher](https://wiki.hypr.land/configuring/core/dispatchers/)
   delivers mouse button 272 with empty modifiers. This keeps the talk
   shortcut from changing the click.
4. A launch can take time to show its window. Retry only read-only
   lookups that find no control. A failed lookup reports its error and
   prevents typing into an unverified field. A corrected named target or
   new navigation can restore focus. An uncertain activation rules out
   another click until focus is re-established. After a successful click,
   follow-up input planned in the same response is skipped. The next
   response can inspect the result before acting.

### Provider protocols

Both drivers in `internal/stream` use `github.com/coder/websocket`.
`Connect` waits for setup acknowledgement. Setup uses the same validation
path without sending mic data or screen images. The runtime maps tool
cancellations, transcripts, text, optional spoken output and connection
events into a common event channel.

**Gemini Live** uses the v1beta `BidiGenerateContent` endpoint, minimal
thinking, non-blocking tools, proactive video and sliding-window context
compression. The driver sends `realtimeInput.audio` at 16 kHz and
`realtimeInput.video` as JPEG. [Google's video limit](https://aistudio.google.com/docs/live-api/capabilities#send-video)
caps the sampler at 1 FPS. Routine visual results can use `SILENT`
scheduling. [Gemini 4 Live supports audio responses with transcripts](https://discuss.ai.google.dev/t/title-gemini-3-8-live-gemini-4-live-docs-say-output-text-and-audio-but-the-live-api-rejects-text-is-a-text-only-response-possible/212432).
When `voice_reply = false`, Omadive requests concise tool replies and
discards returned audio. The API may still generate audio.

**OpenAI Realtime** uses `/v1/realtime`, bearer authentication and a
[`session.update` configuration](https://developers.openai.com/api/docs/guides/realtime-conversations).
The driver resamples 16 kHz PCM to 24 kHz, selects text or audio output and
adds JPEGs as image conversation items. It keeps the newest two images and
deletes older image items. Push-to-talk can commit a manual turn and switch
back to server voice activity detection for follow-ups. After a visual tool
result, the responder requests a new response once it sends a fresh frame
or reaches the static-screen timeout. The driver coordinates pending
function outputs to avoid overlapping responses. On a voice interruption,
the driver estimates how much audio was played using received sample counts
and elapsed time. PipeWire buffering can make this estimate imprecise.

## OpenRouter

`provider = "openrouter"` selects the HTTP/2 and server-sent events path.
`stt_provider = "local"` loads Parakeet. With `stt_provider = "deepgram"`,
a separate WebSocket sends speech to Deepgram and receives partial and final
transcripts. The optional `always_on` gate sends candidate transcripts to
an OpenRouter decision model. It runs separately from direct streaming.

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

- **Speech.** The engine re-transcribes buffered audio every 250 ms during
  push-to-talk, after the wake word or in an always-on phrase. A final
  transcript can reuse the last partial.
- **Request timing.** A session starts on a key press, a wake word or an
  always-on phrase accepted by the gate. A model call starts when the last
  two partials agree on more words, when the transcript becomes final or
  when the screen responds. Local matches can handle the first clause of a
  longer request while the user continues speaking.
- **Overlap.** Up to two model calls can run concurrently. A larger stable
  prefix can trigger a new call after 300 ms. A final transcript can
  replace an older call immediately. The first call that writes a command
  claims the session and cancels the others.
- **History.** A per-request cache warmup runs for push-to-talk and the wake
  word. History retains one screenshot and replaces older images with
  placeholders. A response containing only `wait` stays out of the history.
- **Execution.** The model writes one command per line, such as
  `click 640 312` or `open mail.google.com`. During speech the executor
  defers potentially committing commands such as Return, Delete, window
  close, shell execution and form submission. A `wait MS` command can
  pause between commands for up to a second. A `done` response after the
  final transcript ends the session.
- **Screen changes.** `screen.Watcher` samples every 500 ms and captures
  more frequently after actions until changes settle. It uses the same
  thumbnail comparison and companion exclusion as direct streaming. The
  physical mouse watch starts at the first OpenRouter live action.

## Processes

Hyprland executes the short-lived CLI for push-to-talk and emergency stop.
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
provides `o.bind(keys, desc, cmd, opts)` and
`o.bind_hold(keys, pressDesc, pressCmd, releaseDesc, releaseCmd)`.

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
with `hypr.MoveCursor`. Unicode text goes through `wtype` (Wayland virtual
keyboard). Key combos go through uinput, so they trigger the user's own
Hyprland binds.

With `fast_cursor = true`, direct control uses one Hyprland warp. The
companion animates independently from a queued cursor event. A single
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
func TypeText(ctx context.Context, text string) error    // wtype -- text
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

### internal/voice — microphone, wake word, push-to-talk, speech-to-text

`pw-record` supplies 16 kHz mono float32 samples. Direct sessions set
`NoLocalASR` and use a level meter, a rolling buffer and the optional local
keyword spotter. `AudioTapWithPreRoll` delivers buffered samples before
installing the live PCM16LE tap without a gap. The callback only queues
audio. `AudioTap(nil)` detaches synchronously. Optional spoken replies
play through `pw-play` at 24 kHz with interruptible, bounded buffering.

OpenRouter uses Silero voice activity detection and either NVIDIA Parakeet
TDT through sherpa-onnx or Deepgram. After a wake word, local segmentation
waits for about 500 ms of silence or the 12-second capture limit. The
transcript drops the leading wake word.

### internal/cdp — Chrome DevTools Protocol

The browser tools use a WebSocket connection pool when Chromium exposes
DevTools on `cdp_port`, default 9222. The daemon can activate tabs, query
elements, navigate, evaluate JavaScript and send input. Without DevTools
the agent can still use desktop shortcuts and mouse actions. The OpenAI
desktop session exposes only the narrower operations described above.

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
func (c *Client) FindTab(ctx context.Context, host string) (*Tab, error)   // reuse an open tab for a site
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
| Gemini | `GEMINI_API_KEY` | `gemini` | `gemini_api_key` |
| OpenAI | `OPENAI_API_KEY` | `openai` | `openai_api_key` |
| OpenRouter | `OPENROUTER_API_KEY` | `openrouter` | `api_key` |
| Deepgram | `DEEPGRAM_API_KEY` | `deepgram` | `deepgram_api_key` |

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
| `SUPER + ALT + SPACE` (hold) | push-to-talk |
| `SUPER + CTRL + ESCAPE` | stop Omadive immediately |
| `SUPER + ALT + J` | typed command bar |

Edit these shortcuts in `config.toml`. Moving, clicking or scrolling the physical
mouse or touchpad during drive mode also stops Omadive (`stop_on_mouse_move`).

## Verification

The [click sprint](../cmd/clickbench/README.md) runs the shared WebSocket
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
