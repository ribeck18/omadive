# Omadive plugin for the Omarchy shell

Plugin id: `omadive.panel`. It runs inside `omarchy-shell` (Quickshell) and is a
client of the Omadive daemon's control socket (`docs/PROTOCOL.md`).

One manifest, three kinds:

| kind | entry | what it is |
|---|---|---|
| `service` | `Service.qml` | the single connection to the daemon, plus the drive-mode glow (`Glow.qml`) on every monitor, the reply card (`ReplyCard.qml`) and the floating pill (`Pill.qml`) and click-through drawings (`Annotations.qml`) |
| `bar-widget` | `BarWidget.qml` | status glyph and popup (provider, stream health, transcript, reply, listening switch, Stop, Start, estimated cost) |
| `overlay` | `CommandBar.qml` | typed command bar |

The service subscribes once with `{"v":1,"cmd":"subscribe","annotations":true}`
and parses pushed NDJSON events. This tells the daemon that temporary
annotations can be shown. Each monitor renders only its own drawings.
The overlay lets pointer input through and clears drawings on expiry,
a clear command or a disconnect. While the daemon is down it
reconnects with backoff (0.5 s doubling to 8 s). `OMADIVE_SOCKET` overrides the
socket path (default `$XDG_RUNTIME_DIR/omadive/control.sock`).

Omadive listens continuously by default. A microphone icon means it's ready
for speech. Click **Stop** or right-click the glyph to cancel the current task
and pause listening. A crossed microphone shows the pause. You can still
**Type a command**. Switch **Listen continuously** back on to resume.

Moving, clicking or scrolling the physical mouse during a task
temporarily hands control back to you on both OpenAI and OpenRouter. It keeps
listening if the microphone was on. After two seconds of stillness the task
resumes from a new image. Use **Stop** to prevent it from resuming.

When the plugin is linked to a checkout, **Start** uses the newest executable
of `bin/omadive`, `bin/omadive-fast` and `omadive` in that checkout. Packaged plugins and
checkouts without a build use `omadive` from the shell's PATH.

Continuous listening shares microphone audio with OpenAI, with OpenRouter when
`stt_provider` is `inworld` (the OpenRouter default, public alpha), or with
Deepgram when `stt_provider` is `deepgram`. When `stt_provider` is `local`,
speech recognition stays on your computer. Requests send screenshots, while
typed requests sent when listening is paused do not send microphone audio.

A dot marks a connected direct provider session, including a typed request
while listening is paused. The tooltip and popup show the provider, the
OpenRouter speech backend (`Inworld`, `Local speech` or `Deepgram`), and its
recent frame rate. A still screen can drop to 0 FPS while the session stays
connected. Legacy OpenRouter daemons that report `always_on` without
`always_live` or `stream_connected` keep their non-stream display. If a command
fails, the popup shows the daemon's reason for eight seconds or until the next
command.

With OpenAI only, the bottom of the popup shows the estimated cost per active
minute and for the session, then the cost of canceled requests, the share of
input tokens read from cache, and the reasoning effort and service tier. A dash
means unknown. A **Partial** label and `+` mean some charges are missing, so
the real cost is higher. The figures come from the daemon's `status.usage`.
The plugin makes no billing requests, stores nothing, and hides the section
for OpenRouter, when the daemon disconnects, or when no estimate is sent.

The glow is three 2 px rings (6 px total) on the overlay layer with an empty
input region, shown while the state is `listening`, `transcribing`, `thinking`
or `acting`. The agent's own screenshots include it, which is why it is thin.

## The companion and its cursor

`Pill.qml` (with `PillBody.qml`, `Cursor.qml` and `Looks.js`) draws a floating
companion on a click-through layer window per monitor (empty input region, no
keyboard focus). It is hidden while the daemon is offline or
`status.pill.enabled` is false, and sits at `pill.position` on the focused
monitor (bottom margin 28 px, top margin 52 px to clear the bar).

Its look comes from `status.pill.character` and `status.pill.palette` (set by
`character` and `palette` in config.toml). `Looks.js` holds every character's
outline, face layout and pointer, and every palette's colors; unknown names
fall back to `pill` and `aurora`.

| character | at rest | cursor |
|---|---|---|
| `pill` | rounded capsule, 30x46 | pointer arrow with soft rounded corners |
| `raindrop` | drop, 36x46 | the drop tilted 45° so its point is the tip |
| `octagon` | rounded octagon, 40x40 | pointer with 45° cut corners |
| `dots` | core with eleven floating dots | pointer outline made of dots |

Palettes: `aurora` (teal), `iris` (violet), `signal` (blue), `ember` (orange),
`bloom` (pink), `moss` (green), `mono` (silver). Each has a light, base and deep
shade for the body gradient and an ink color for the face.

At rest it bobs gently, blinks and has a tight glow (about 12 px past the
body). Expressions: `hearing` (always-on and `status.hearing`): eyes look up,
slight lean; `listening`: round eyes, open mouth and two rings that pulse
outward, with a bounce that follows the `level` event; `transcribing`/
`thinking`: focused brows, eyes glance side to side and a spark orbits the
body (the dots character spins its dots instead); every `action` event makes
it hop; `error`: frown and a short shake for about 4 s; a reply followed by
idle: a ^ ^ squint for 1.5 s.

Drive mode starts with the first `cursor` event while the state is `thinking`
or `acting`. The companion turns into its pointer, whose click point is exactly
the event's `x`,`y` (global logical layout coordinates; each monitor subtracts
its own origin, and only the monitor holding the point draws it). It glides
there over `ms`. During click verification the pointer can start moving
toward the control, then accelerate into a short final glide. A matching click
starts its ripple and pointer squash on arrival. The actual input can arrive
earlier because the daemon never waits for the animation. When the state returns to `idle`
or `error` the pointer flies home and becomes the companion again. After a request without a
reply it first waits 1.5 s in case another one follows.
Per-frame work only runs while the pointer moves or a ripple fades; each window
is a small box at rest and full screen only during a flight.

## Command bar: Hyprland bind

The overlay is summoned through the shell's IPC. The exact command line:

```
omarchy-shell shell toggle omadive.panel
```

(`omarchy-shell shell summon omadive.panel` and `... hide omadive.panel` also work.
This is the same call Omarchy's own `{ panel = "..." }` binds expand to in
`default/hypr/helpers.lua`.) The daemon registers the default bind at runtime:

```lua
o.bind("SUPER ALT + J", "Omadive command bar", "omarchy-shell shell toggle omadive.panel")
```

Enter sends `{"v":1,"cmd":"ask","text":...}` and closes the bar, Esc closes it.
The plugin must be enabled (below) for the toggle to find it.

## What `omadive plugin install` must do

Modeled on the Superwhisper installer and `omarchy plugin enable`:

1. Resolve the source directory: `/usr/share/omadive/omarchy-plugin/omadive.panel`
   (from the package), or `--from <dir>` for a checkout's `plugin/omadive`.
2. Link it into the user plugin directory, named after the id:
   `ln -sfn <source> "${XDG_CONFIG_HOME:-$HOME/.config}/omarchy/plugins/omadive.panel"`.
   A symlink follows package updates, as Superwhisper's does. (Do not put
   symlinks inside the folder: `omarchy plugin validate` rejects those.) Replace
   an existing `omadive.panel` entry; only one copy may claim the id.
3. Validate: `omarchy plugin validate <source>` (abort on failure).
4. Tell the running shell: `omarchy-shell -q shell rescanPlugins`.
5. Enable it with its bar placement (a no-op if already enabled):
   `omarchy plugin enable omadive.panel right --before omarchy.clock`
   (placement is `<section>` plus optional `--before|--after <widget-id>` or
   `--index N`; sections are left, centerBegin, center, centerEnd, tray, right).
   If `omarchy` or the shell isn't present, skip steps 3-5 and say so.

`omadive plugin uninstall` is the reverse: `omarchy plugin disable omadive.panel`,
then remove the link.

`omadive start` runs the install itself when the link is missing (setup is
skipped once a key and models exist, so an older install can lack it). It
leaves the plugin alone if it's linked but disabled, if
`~/.config/omarchy/plugins/omadive.panel` is a real directory, or after
`omadive plugin uninstall`, which leaves `~/.local/state/omadive/plugin-removed`
behind until the next `omadive plugin install`.

## Developing without the daemon

```bash
python3 tools/test-stream.py                  # offscreen live controls and status checks
python3 tools/fake-daemon.py                 # prints OMADIVE_SOCKET=<path>
python3 tools/fake-daemon.py --state listening
python3 tools/fake-daemon.py --provider openai --no-loop  # test Listen continuously and Stop
python3 tools/fake-daemon.py --provider openrouter --stt local --no-loop
python3 tools/fake-daemon.py --hearing --character raindrop --palette ember --pill-position top-left
python3 tools/fake-daemon.py --screen 2560x1440+0+0   # cursor events roam this layout
omarchy plugin validate .
omarchy agent look plugin . --set forceState=listening forceLevel=0.7
```

`forceState` (`idle`, `paused`, `connecting`, `listening`, `transcribing`, `thinking`, `acting`,
`error`, `offline`) and `forceLevel` are preview hooks on the bar widget. The
look tool can't draw the popup, glow, pill, reply card or command bar (they need
layer shell); see them with the fake daemon running and the plugin enabled.

## Strings

`i18n/en.json`; other languages are added as `i18n/<code>.json` and fall back
to English. Colors and fonts come from the Omarchy theme.
