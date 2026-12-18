<p align="center">
  <img src="packaging/omadive.svg" width="80" height="80" alt="Omadive icon" />
</p>

<h1 align="center">Omadive</h1>

<p align="center">
  A fast voice &amp; vision computer-use agent built specifically for <a href="https://omarchy.org">Omarchy Linux</a> (Hyprland).<br />
  Local speech recognition, native Hyprland integration, and streaming desktop control.<br />
  <em>2027 is the year of the Linux desktop.</em>
</p>

---

Omadive lets you drive your Omarchy desktop with your voice or a quick typed command. It is inspired by [**Benson**](https://github.com/kenveroworks/benson) — by far the best Skydive clone on macOS that I have tried — and brings that same fast, native experience to Omarchy Linux in Go + QML.

## What it does

- **100% local voice input:** Push-to-talk, hands-free wake word (**"Omadive, ..."** *oma-dive*), or opt-in always-on listening gated by a fast OpenRouter decision model (`typesafe/jev-1.16`) that ignores chatter and media.
- **Keyboard-first native control:** Reads your *live* Hyprland keybindings and `omarchy commands` catalog (excluding `sudo` and destructive groups), drives real input via `/dev/uinput` + `wtype`, and controls Chromium tabs directly over DevTools when available.
- **Acts while you talk:** Parakeet transcribes as you speak and a live loop feeds each new clause and screen change to the model, so *"open up Gmail in Chrome and draft an email to John…"* has Gmail open before you finish the sentence. Commands stream back one per line and run the moment each line ends; anything that would send, submit or delete waits until you've finished talking.
- **Built for speed:** One resident daemon keeps the mic, speech models, uinput device, HTTP/2 connection, and prompt cache warm, requests stick to one provider so the cache stays hot, and simple requests (*"open Obsidian"*, *"go to github.com"*) run locally for $0.
- **Native Omarchy shell UI:** Includes a bar widget, subtle drive-mode screen glow, reply card, typed command bar (`Super + Alt + J`), and a floating companion (pill, raindrop, octagon or floating dots, in one of seven palettes) that turns into a matching pointer while driving.
- **Instant takeback:** Move your mouse, press `Super + Ctrl + Escape`, or say *"stop"* to cancel immediately.

## Setup

Requires **Omarchy Linux** (Hyprland 0.57+), `go`, `git`, and an [OpenRouter API key](https://openrouter.ai/keys). Runtime dependencies (`pipewire-audio`, `grim`, `wtype`, `hyprland`, `gcc-libs`) are installed automatically by the package.

```bash
git clone https://github.com/ribeck18/omadive.git
cd omadive
make dist && cd packaging && makepkg -si
```

Then open **Omadive** from the app launcher, or run:

```bash
omadive setup
omadive start
```

`omadive setup` validates and stores your OpenRouter key (in your keyring via `secret-tool`, or `~/.config/omadive/config.toml`), downloads the local speech models (~650 MB, once), checks `/dev/uinput` permissions (log out and back in once if needed after installing the udev rules), and enables the `omadive.panel` bar plugin.

**Optional extras:**
- **Start at login:** `systemctl --user enable omadive.service`
- **Faster Chromium control:** Add `--remote-debugging-port=9222` to `~/.config/chromium-flags.conf` and restart Chromium.

## Controls & Config

Keybinds are registered dynamically via Hyprland IPC while Omadive runs.

| Trigger | Action |
|---|---|
| `Super + Alt + Space` *(hold)* | Push-to-talk |
| `"Omadive, ..."` *(oma-dive)* | Wake word |
| `Super + Alt + J` | Typed command bar |
| `Super + Ctrl + Escape` *(or move mouse)* | Stop immediately |

**Common CLI commands:** `omadive start`, `omadive quit`, `omadive ask "<text>"`, `omadive stop`, `omadive wake [on|off]`, `omadive always-on [on|off]`, `omadive status`, `omadive watch`, `omadive binds`.

**Configuration:** Run `omadive config` to view/sync `~/.config/omadive/config.toml`. Every option is documented in the file with its default commented out. Uncomment a line to override it, then run `omadive config-reload` for window workspace, pill, cursor, and gate changes, or `omadive quit && omadive start` for other changes.

**Window placement:** Set `window_workspace = "new"` to launch new windows on the next empty workspace on the focused monitor. Use `window_workspace = "current"` (the default) to open them on the active workspace. Omadive can still focus an app that's already open or reuse a browser tab.

## Docs & License

- Docs: [Architecture](docs/ARCHITECTURE.md) · [Control protocol](docs/PROTOCOL.md) · [Bar plugin](plugin/omadive/README.md)
- Inspired by [**Benson**](https://github.com/kenveroworks/benson) for macOS.
- Licensed under the [Apache License 2.0](LICENSE).
