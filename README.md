# Omadive

A fast voice computer-use agent for [Omarchy](https://omarchy.org) (Hyprland).
Hold a key or say **"Omadive, …"** (oma-dive) and it drives your real keyboard and mouse
like you would: your own Hyprland keybinds, Omarchy commands, apps, and Chrome
DevTools when a Chromium browser is open. Replies are text on screen only.

Omadive is a Go rewrite of the macOS app Benson for Linux, with speed as the goal.

## How it works

```
mic (pw-record, always warm) ──► Parakeet TDT 0.6B v2 on CPU ──► text
         └► "Omadive" keyword spotter + Silero VAD               │
                                                                 ▼
Hyprland bind (hold) ─► omadive ptt start/stop ─► daemon ◄── omadive ask / command bar
                                                │
           screenshot (grim, taken during STT) ─┤
                                                ▼
                      OpenRouter (Haiku 5.5, Sonnet 5.5 to escalate)
                      one streamed `act` call ─► each action runs as soon
                      as its JSON closes: uinput keys/mouse, Hyprland cursor,
                      wtype text, omarchy commands, app launch, CDP
                                                │
                   omarchy-shell plugin ◄───────┘  (bar widget, edge glow,
                   via the control socket          reply card, command bar)
```

What you see: a small smiling pill floats on screen while Omadive runs. It perks
up when it hears you, listens with sound waves while you talk, glances around
while it thinks, and hops with every action. When Omadive drives the mouse, the
pill turns into a glowing orb that *is* the cursor, leaving a comet trail like
a fairy. The bar widget shows the same state, with a popup for the wake word,
always-on, and stop.

What makes it fast:

- **Everything stays warm.** One daemon keeps the speech models in memory, the
  mic open, the uinput device created, the OpenRouter HTTP/2 connection pinged,
  and the prompt cache primed. Nothing loads when you press the key.
- **Speech-to-text in about 230 ms** from releasing the key, on an i5-10600.
- **The screenshot is taken while speech is transcribed**, so turn 1 has no
  extra wait. Screenshots take about 120 ms (full-resolution PPM, parallel
  downscale in Go).
- **Actions stream.** The model batches several actions into one call, and
  each one runs as soon as its JSON object is complete, while the rest are
  still generating.
- **Local fast path.** "Open Obsidian" or "go to github.com" needs no model:
  calculator was on screen 240 ms after the request.
- **Keyboard first.** The system prompt includes a cheat sheet of *your*
  Hyprland binds (read live from Hyprland, refreshed when your config reloads)
  and the Omarchy command catalog, so the agent uses shortcuts and commands
  instead of hunting for things to click.

## Install

```bash
make dist && cd packaging && makepkg -si
```

Then open **Omadive** from the app launcher (or run `omadive start`). The first start
runs `omadive setup`, which:

1. asks for an [OpenRouter key](https://openrouter.ai/keys), checks it, and
   stores it in your keyring (`secret-tool`), or in `~/.config/omadive/config.toml`;
2. downloads the speech models (about 650 MB, once) to `~/.local/share/omadive/models`;
3. checks `/dev/uinput` access (the package ships a udev rule; log out and back
   in once if it fails);
4. links and enables the bar plugin.

Omadive does not start at login. Run `omadive start` after a reboot, or opt in with
`systemctl --user enable omadive.service`.

## Use

| | |
|---|---|
| **Super + Alt + Space** (hold) | push-to-talk |
| **"Omadive, …"** | wake word, said oma-dive (toggle with `omadive wake` or the bar popup) |
| **Always-on** | `always_on = true` or `omadive always-on on`: just say what you want. Each phrase is judged by a decision model on OpenRouter (`typesafe/jev-1.16`, ~150 ms, ~$0.00001); chatter, calls, and media audio are ignored. `omadive watch` shows each judgement. |
| **Super + Alt + J** | typed command bar |
| **Super + Ctrl + Escape**, or move the mouse | stop immediately |

The keybinds are registered at runtime through Hyprland's IPC. Omadive never edits
your Hyprland config. Change them in `~/.config/omadive/config.toml`.

CLI: `omadive ask <text>`, `omadive stop`, `omadive status`, `omadive watch` (live event
stream), `omadive binds` (the cheat sheet the agent sees), `omadive quit`. See `omadive help`.

### Faster browser control

With a Chromium-based browser started with `--remote-debugging-port=9222`, Omadive
opens URLs, reads page elements, clicks, and types through DevTools instead of
pixels. On Omarchy, add the flag to `~/.config/chromium-flags.conf`.

## Configuration

`~/.config/omadive/config.toml` lists every setting with a short description and
its default, commented out. Uncomment a line to change it; lines left commented
follow Omadive's defaults, including better defaults in later versions. When an
update adds settings, Omadive appends them to the file (commented out) the next
time it starts, and `omadive config` does the same on demand and prints the path.

The settings, with their defaults:

```toml
model          = "anthropic/claude-haiku-5.5"   # fast model, any OpenRouter id
deep_model     = "anthropic/claude-sonnet-5.5"  # used when the agent escalates
reasoning      = "none"                         # fast model thinking
deep_reasoning = "low"
max_steps      = 25
provider_sort  = "latency"
wake_word      = "omadive"
wake_enabled   = true
always_on      = false                          # listen without wake word or key
gate_model     = "typesafe/jev-1.16"            # decides if an always-on phrase is a command
gate_threshold = 0.6
mic_device     = ""                             # pw-record --target
screenshot_width  = 1280
screenshot_height = 800
cdp_port       = 9222
bind_push_to_talk = "SUPER + ALT + SPACE"
bind_stop         = "SUPER + CTRL + ESCAPE"
bind_command_bar  = "SUPER + ALT + J"
stop_on_mouse_move = true
cursor_glide_ms    = 110                        # pointer glide for long moves; 0 = jump
hide_cursor        = true                       # the fairy stands in for the cursor while Omadive drives
pill_enabled       = true
pill_color         = ""                         # "#rrggbb"; empty = Omarchy theme accent
pill_position      = "bottom-center"            # bottom-left|bottom-right|top-center|top-left|top-right
```

After editing, `omadive config-reload` applies pill, gate, and cursor settings
without a restart; other settings need `omadive quit && omadive start`.

The API key is looked up in `OPENROUTER_API_KEY`, then the keyring, then
`api_key` in this file.

## Development

```bash
go test ./...                                     # unit tests
OMADIVE_LIVE_INPUT=1 go test -run TestLiveDrive ./internal/agent   # types into a throwaway foot window
OMADIVE_TEST_TTS=1 go test ./internal/voice           # synthetic-speech tests (needs models)
python3 tools/mock-openrouter.py 18777 /tmp/req.log   # fake provider for end-to-end runs
```

Docs: [architecture](docs/ARCHITECTURE.md), [control protocol](docs/PROTOCOL.md),
[bar plugin](plugin/omadive/README.md).

Layout: `cmd/omadive` (CLI and daemon entry), `internal/daemon` (wiring),
`internal/agent` (loop, prompt, actions, fast paths), `internal/llm`
(OpenRouter streaming), `internal/voice`, `internal/hypr`, `internal/screen`,
`internal/input`, `internal/cdp`, `internal/ipc`, `internal/config`,
`plugin/omadive` (Omarchy shell plugin), `packaging` (PKGBUILD).

## License

MIT
