# JAC plugin for the Omarchy shell

Plugin id: `jac.panel`. It runs inside `omarchy-shell` (Quickshell) and is a
client of the JAC daemon's control socket (`docs/PROTOCOL.md`).

One manifest, three kinds:

| kind | entry | what it is |
|---|---|---|
| `service` | `Service.qml` | the single connection to the daemon, plus the drive-mode glow (`Glow.qml`) on every monitor and the reply card (`ReplyCard.qml`) |
| `bar-widget` | `BarWidget.qml` | status glyph and popup (transcript, reply, wake-word switch, Stop, Start) |
| `overlay` | `CommandBar.qml` | typed command bar |

The service subscribes once (`{"v":1,"cmd":"subscribe"}`) and parses the pushed
NDJSON events; nothing polls a running daemon. While the daemon is down it
reconnects with backoff (0.5 s doubling to 8 s). `JAC_SOCKET` overrides the
socket path (default `$XDG_RUNTIME_DIR/jac/control.sock`).

The glow is three 2 px rings (6 px total) on the overlay layer with an empty
input region, shown while the state is `listening`, `transcribing`, `thinking`
or `acting`. The agent's own screenshots include it, which is why it is thin.

## Command bar: Hyprland bind

The overlay is summoned through the shell's IPC. The exact command line:

```
omarchy-shell shell toggle jac.panel
```

(`omarchy-shell shell summon jac.panel` and `... hide jac.panel` also work.
This is the same call Omarchy's own `{ panel = "..." }` binds expand to in
`default/hypr/helpers.lua`.) The daemon registers the default bind at runtime:

```lua
o.bind("SUPER ALT + J", "JAC command bar", "omarchy-shell shell toggle jac.panel")
```

Enter sends `{"v":1,"cmd":"ask","text":...}` and closes the bar, Esc closes it.
The plugin must be enabled (below) for the toggle to find it.

## What `jac plugin install` must do

Modeled on the Superwhisper installer and `omarchy plugin enable`:

1. Resolve the source directory: `/usr/share/jac/omarchy-plugin/jac.panel`
   (from the package), or `--from <dir>` for a checkout's `plugin/jac`.
2. Link it into the user plugin directory, named after the id:
   `ln -sfn <source> "${XDG_CONFIG_HOME:-$HOME/.config}/omarchy/plugins/jac.panel"`.
   A symlink follows package updates, as Superwhisper's does. (Do not put
   symlinks inside the folder: `omarchy plugin validate` rejects those.) Replace
   an existing `jac.panel` entry; only one copy may claim the id.
3. Validate: `omarchy plugin validate <source>` (abort on failure).
4. Tell the running shell: `omarchy-shell -q shell rescanPlugins`.
5. Enable it with its bar placement (a no-op if already enabled):
   `omarchy plugin enable jac.panel right --before omarchy.clock`
   (placement is `<section>` plus optional `--before|--after <widget-id>` or
   `--index N`; sections are left, centerBegin, center, centerEnd, tray, right).
   If `omarchy` or the shell isn't present, skip steps 3-5 and say so.

`jac plugin uninstall` is the reverse: `omarchy plugin disable jac.panel`,
then remove the link.

## Developing without the daemon

```bash
python3 tools/fake-daemon.py                 # prints JAC_SOCKET=<path>
python3 tools/fake-daemon.py --state listening
omarchy plugin validate .
omarchy agent look plugin . --set forceState=listening forceLevel=0.7
```

`forceState` (`idle`, `listening`, `transcribing`, `thinking`, `acting`,
`error`, `offline`) and `forceLevel` are preview hooks on the bar widget. The
look tool can't draw the popup, glow, reply card or command bar (they need
layer shell); see them with the fake daemon running and the plugin enabled.

## Strings

`i18n/en.json`; other languages are added as `i18n/<code>.json` and fall back
to English. Colors and fonts come from the Omarchy theme.
