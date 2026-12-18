# Omadive architecture

Omadive is a voice-driven computer-use agent for
Omarchy (Hyprland on Arch). You hold a key or say "Omadive", say what you want,
and Omadive takes over the keyboard and mouse ("drive mode") until the job is done.

Speed is the product. Every design choice below exists to cut latency:

- The daemon stays resident with everything warm: the microphone stream, the
  speech models, the uinput device, the Hyprland socket, the HTTP/2 connection
  to OpenRouter and any Chrome DevTools sockets.
- **It acts while you are still talking** (the live loop, `live_loop = true`,
  below). The classic loop (`live_loop = false`) waits for the whole request,
  then takes screenshot-and-act turns.
- Requests stick to one provider: each model is pinned to the first provider
  that serves it (saved in `~/.local/state/omadive/providers.json`; moved if
  another provider serves three calls in a row), or `provider_order` when set,
  so the prompt cache stays in one place; the static prompt prefix (rules, the
  user's own keybind cheat sheet, the Omarchy command list) is cached.
- Simple commands ("open spotify", "go to youtube.com") never reach the model,
  and neither does the first clause of a longer one when it is that simple
  ("open up Gmail in Chrome and ..." opens Gmail as soon as "and" is heard).

## The live loop

```
 mic ──► Parakeet every 250 ms on the audio so far ──► "heard so far" ─┐
 screen ──► Watcher: capture when kicked (or every 500 ms) ─────────────┼──► tick: one model call
 executor ──► results of the commands that ran ─────────────────────────┘        │
                                                                                 ▼
                                   command lines stream back; each runs when its line ends
```

- **Live transcripts** (`voice`): while push-to-talk is held, after the wake
  word, or during an always-on phrase, the audio so far is re-transcribed every
  250 ms (Parakeet runs at ~0.06x real time on CPU) and sent as `Partial`
  events. The final transcript usually reuses the last partial, so it arrives
  right when the end-of-speech silence (500 ms) is over.
- **Sessions** (`agent.Session`) start the moment the user starts: push-to-talk
  pressed, wake word heard, or an always-on phrase whose first words the gate
  judges a command. A tick goes to the model when the words both of the last
  two partials agree on grow, when the transcript becomes final, or when the
  screen responds to the last commands.
- **Overlapping ticks**: a tick doesn't wait for the one in flight. When the
  stable words grow again (at least 300 ms after the last tick started), or
  the transcript turns final, another call goes out at once, with at most two
  in flight (the final transcript replaces the older one). The first tick to
  write a command claims the session and the rest are cancelled, so nothing
  runs twice. A local fast-path action cancels the ticks that don't know about
  it.
- **"wait" leaves no trace**: a tick that only says `wait` isn't added to the
  conversation, so the history (and the prompt cache) stays as it was and the
  next tick carries all the words heard since. `wait MS` only pauses between
  two commands of one reply (at most 1 s); the loop already waits for the
  screen to respond after each batch.
- **No look after done**: a reply that ends with `done` on the final transcript
  ends the session without another call to check the result.
- **Cache warmup** only for push-to-talk and the wake word, where the session
  starts before the words. Typed and always-on sessions start with words in
  hand, so the first real call would race the warmup.
- **Frames** (`screen.Watcher`): after commands run the watcher captures back
  to back (~130 ms each at 5K) until the screen changes and settles (fine
  128x80 thumbnail diff, skipping the glow at the edges and the animated
  companion), instead of fixed sleeps.
- **Commands, not JSON**: the model writes `click 640 312`, `type ...`,
  `open mail.google.com`, ... one per line, with `wait` for "nothing to do yet"
  and `done` at the end. Fewer tokens before the first action, and nothing to
  hand back between ticks, so the conversation only grows (cache-friendly).
- **Final-only actions**: while the user is still speaking, commands that could
  commit something (Return/Enter, delete, close, ctrl+s, shell, omarchy, eval,
  submit) are held and reported back; the model repeats them once the
  transcript is final.
- **One screenshot in context**: every image in a request adds ~350 ms before
  the first token on Bedrock, cached or not, so older frames are replaced with
  a placeholder. A request costs ~640 ms to the first token without an image
  and ~1 s with one (measured with `TestLiveTTFT`).
- The mouse watch (move the mouse to take over) starts at the first action, not
  while the user is still talking.

## Processes

```
Hyprland binds ──exec──> omadive ptt start|stop / omadive stop / omadive ask "..."
                                │  (short-lived CLI, NDJSON over unix socket)
                                ▼
                    omadive daemon (long-lived, systemd --user omadive.service)
   ┌────────────┬───────────┬──────────┬──────────┬──────────┬──────────┐
   │ voice      │ screen    │ input    │ hypr     │ cdp      │ llm      │
   │ pw-record  │ grim→Go   │ uinput + │ .socket  │ DevTools │ OpenRouter│
   │ KWS+VAD+   │ downscale │ wtype    │ .socket2 │ websocket│ SSE       │
   │ Parakeet   │ → JPEG    │          │          │          │           │
   └────────────┴───────────┴──────────┴──────────┴──────────┴──────────┘
                                │ events (NDJSON push)
                                ▼
            Omarchy shell plugin (QML): bar widget, drive-mode screen glow,
            reply card, command bar
```

Control socket: `$XDG_RUNTIME_DIR/omadive/control.sock`, see `docs/PROTOCOL.md`.

## Packages and contracts

Module path: `github.com/ribeck18/omadive`. Go 1.27. Keep dependencies minimal.
Each package lives under `internal/` and must be testable on its own.

### internal/hypr — Hyprland IPC (Hyprland 0.57+, Lua config)

Hyprland 0.57 uses a Lua config. Dispatchers are Lua expressions:
`dispatch hl.dsp.cursor.move({x=700,y=500})`. Raw socket protocol: connect to
`$XDG_RUNTIME_DIR/hypr/$HYPRLAND_INSTANCE_SIGNATURE/.socket.sock`, write the
command, read until EOF (one connection per request). `j/<cmd>` returns JSON.
`eval <lua>` runs Lua (returns "ok"). Events arrive line by line on
`.socket2.sock` as `EVENT>>DATA`. The global Lua table `o` (Omarchy helpers)
is available inside `eval`: `o.bind(keys, desc, cmd, opts)` and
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

`grim` alone scales slowly (5K capture + `-s 0.5` ≈ 700 ms). Capture full
resolution PPM instead (`grim -o <monitor> -t ppm -`, ≈ 100 ms on 5120×2880),
then box-downscale in Go across goroutines and encode JPEG.

```go
type Shot struct {
    JPEG          []byte
    Width, Height int     // image pixels sent to the model
    Monitor       hypr.Monitor
    Hash          uint64  // perceptual dHash for change detection
    TakenAt       time.Time
}
func Capture(ctx context.Context, mon hypr.Monitor, opt Options) (*Shot, error)
type Options struct { MaxWidth, MaxHeight int /*default 1280x800*/; Quality int /*default 70*/ }
func (s *Shot) ToGlobal(px, py float64) (x, y float64) // image px → global logical coords for hypr.MoveCursor
func (s *Shot) FromGlobal(x, y float64) (px, py float64)
func Distance(a, b uint64) int                          // hamming distance between hashes
```

### internal/input — keyboard and mouse like a real user

One uinput virtual device (keyboard keys + mouse buttons + wheel), created
once at startup and kept open. The cursor is positioned through Hyprland
(`hypr.MoveCursor`), never with relative uinput motion. Unicode text goes
through `wtype` (Wayland virtual keyboard). Key combos go through uinput, so
they trigger the user's own Hyprland binds.

```go
type Device struct{}
func Open() (*Device, error)                  // /dev/uinput; wait until the device is registered
func (d *Device) Close() error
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
sysfs; Omadive's own virtual device is skipped) and fires on a burst of real
motion, a mouse-button press or a wheel turn. Cursor warps by Hyprland (focus
and workspace changes, `cursor:no_warps = false`) don't show up there, so they
never stop a task. Access comes from `70-omadive-pointers.rules` (pointer
devices only). While a pointer can't be read, the daemon also watches the cursor
position and forgives a jump that lands exactly on the focused window's or
monitor's middle, which is where Hyprland warps it.

### internal/voice — microphone, wake word, push-to-talk, speech-to-text

Modeled on Superwhisper for Linux: warm microphone, CPU speech recognition
with NVIDIA Parakeet TDT 0.6B through sherpa-onnx (official Go bindings,
`github.com/k2-fsa/sherpa-onnx-go-linux`), a tiny streaming keyword spotter
for the wake word "Omadive", and Silero VAD to find the end of a wake-word
command.

```go
type Config struct { ModelsDir string; WakeWord string /*"omadive"*/; WakeEnabled bool; Threads int; Device string }
type Engine struct{}
func New(cfg Config) (*Engine, error)               // loads models (slow, once)
func (e *Engine) Start(ctx context.Context) error   // starts pw-record (16 kHz mono f32) + wake loop
func (e *Engine) Events() <-chan Event
func (e *Engine) BeginPTT()                          // push-to-talk pressed: start collecting audio now
func (e *Engine) EndPTT() (string, error)            // released: transcribe collected audio
func (e *Engine) CancelPTT()
func (e *Engine) SetWake(enabled bool)
func (e *Engine) Transcribe(samples []float32) (string, error)
func EnsureModels(ctx context.Context, dir string, progress func(name string, done, total int64)) error
func ModelsPresent(dir string) bool

type Event struct {
    Type  EventType // WakeDetected, UtteranceStart, Utterance (Text set), Level (Value 0..1), Error
    Text  string
    Value float64
    Err   error
}
```

Wake flow: keyword spotter fires → `WakeDetected` → keep recording until VAD
reports ~700 ms of silence (max 12 s) → transcribe from slightly before the
keyword → strip the leading wake word → `Utterance{Text}`.

### internal/cdp — Chrome DevTools Protocol

Fast path for browser work when Chromium/Chrome runs with
`--remote-debugging-port=9222`. Raw CDP over websocket, connection pool kept
warm. All methods take a context and fail fast when no browser is listening.

```go
type Client struct{}
func New(port int) *Client
func (c *Client) Available(ctx context.Context) bool
func (c *Client) Tabs(ctx context.Context) ([]Tab, error)          // page targets only
func (c *Client) ActiveTab(ctx context.Context) (*Tab, error)       // best guess: most recently focused visible page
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

### internal/llm — OpenRouter client (v1 provider)

OpenAI-compatible Chat Completions at `https://openrouter.ai/api/v1/chat/completions`,
streaming SSE, function tools, HTTP/2 with keepalive pings, prompt caching via
`cache_control` on content parts. Default models: `anthropic/claude-haiku-5.5`
(fast) and `anthropic/claude-sonnet-5.5` (escalation for hard or stuck turns).

### internal/agent — the drive-mode loop

System prompt + the user's live keybind cheat sheet (from `hyprctl binds`, so
custom binds are what the model learns, never Omarchy defaults) + a compact
Omarchy command catalog (`omarchy commands --json`, sudo commands removed).
One tool, `act`, carries a batch of actions. Executes actions as they stream.

### internal/daemon — wiring, state machine, event broadcast
### internal/ipc — NDJSON protocol types, server and client
### internal/config — `~/.config/omadive/config.toml`, API key lookup

API key lookup order: `OPENROUTER_API_KEY` env, then the Secret Service
(`secret-tool lookup service omadive key openrouter`), then `api_key` in the config file.

## Packaging

`packaging/PKGBUILD` builds `/usr/bin/omadive` (cgo, links the sherpa-onnx shared
libraries installed to `/usr/lib/omadive/`), installs `omadive.desktop`, a systemd user
unit (not enabled: launching Omadive from the app launcher starts it), udev rules
giving the logged-in user `/dev/uinput` and read access to pointer devices, and the Omarchy plugin under
`/usr/share/omadive/omarchy-plugin/`. Models download on first run to
`~/.local/share/omadive/models`.

## Hyprland binds

Registered at runtime by the daemon through `eval` (nothing is written to the
user's config), and re-registered on the `configreloaded` event:

| Default | Action |
|---|---|
| `SUPER + ALT + SPACE` (hold) | push-to-talk |
| `SUPER + CTRL + ESCAPE` | stop Omadive immediately |
| `SUPER + ALT + J` | typed command bar |

All configurable in `config.toml`. Moving, clicking or scrolling the physical
mouse or touchpad during drive mode also stops Omadive (`stop_on_mouse_move`).
