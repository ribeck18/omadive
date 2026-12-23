<p align="center">
  <img src="packaging/omadive.svg" width="80" height="80" alt="Omadive icon" />
</p>

<h1 align="center">Omadive</h1>

<p align="center">
  Voice and keyboard control for <a href="https://omarchy.org">Omarchy Linux</a> (Hyprland).<br />
  Say what you want and watch it happen, while you are still talking.<br />
  <em>2027 is the year of the Linux desktop.</em>
</p>

---

Omadive is a desktop agent you talk to. It listens between tasks, looks at your screen, and uses your keyboard, mouse and Omarchy shortcuts to do what you ask. A small companion sits in the corner of your screen. When Omadive needs the mouse, the companion turns into a pointer, glides to the target, clicks, and goes home again.

- **Acts while you talk.** It can open the app you named before you finish the sentence.
- **Knows your desktop.** It reads your current Hyprland keybindings and the `omarchy commands` catalog.
- **Does real work.** It launches apps, types, clicks, drags, scrolls, runs shell commands and controls Chromium.
- **Fits Omarchy.** You get a bar widget, a typed command bar, a reply card and four companion styles in seven palettes.

> [!IMPORTANT]
> **Omadive starts listening as soon as it runs, and it can act without asking first.** That includes typing, submitting forms, sending messages and running commands. Background conversation can trigger it. With OpenAI, your microphone audio is sent continuously while listening is on. Read [what leaves your computer](#what-leaves-your-computer) first, and press **`Super + Ctrl + Escape`** to stop it at any time.

## Install

You need Omarchy with Hyprland 0.57+ on x86_64 or aarch64, and an API key from OpenAI or OpenRouter. There is no prebuilt package yet, so you build it from this repository.

```sh
git clone https://github.com/ribeck18/omadive.git
cd omadive
make dist
(cd packaging && makepkg -si)
omadive start
```

`makepkg` installs the dependencies, the user service, the input permission rules and the shell plugin. The first `omadive start` runs setup, which asks for a provider and key, checks access and adds the bar widget.

If setup reports that `/dev/uinput` is not writable, log out and back in once.

**To update**, run `git pull` in the checkout, then `make dist`, `(cd packaging && makepkg -sif)` and `omadive quit && omadive start`.

**To start at login**, run `systemctl --user enable omadive.service`.

## Choose a provider

| | `openai` (default) | `openrouter` |
|---|---|---|
| Key | [OpenAI Platform](https://platform.openai.com/api-keys) or `OPENAI_API_KEY` | [OpenRouter](https://openrouter.ai/keys) or `OPENROUTER_API_KEY` |
| Speech | OpenAI transcription | On your computer with Parakeet, or Deepgram in the cloud |
| Decisions | `gpt-6.1-terra` | `anthropic/claude-haiku-5.5`, or another model you choose |
| Best for | Acting on live speech, with checked clicks | Keeping speech recognition on your computer |

OpenAI is the recommended choice. Checked clicks and scroll feedback are only available there. It needs no local speech models. OpenRouter with Parakeet downloads its speech models during setup.

To switch later:

```sh
omadive quit
omadive provider openai
omadive setup
omadive start
```

A settings file from an older version that names no provider stays on OpenRouter. One that names Gemini has to choose again, because Gemini isn't supported yet.

Omadive looks for a key in the environment, then your keyring, then `~/.config/omadive/config.toml`. Setup saves to the keyring when `secret-tool` is available, and otherwise to the settings file with owner-only permissions. For OpenAI, setup sends a short synthetic request to check the key, which can incur a small charge.

## Use it

Just speak. For example:

- “Open GitHub and go to my pull requests.”
- “Scroll down.” Then “keep going.”
- “Open a new note and give it the title Copper Sky, then add a line for Tuesday.”

| Shortcut or command | Action |
|---|---|
| `Super + Ctrl + Escape`, right-click the bar icon, or `omadive stop` | Cancel work and pause listening |
| Say “stop” | Interrupt the current task and keep listening |
| `Super + Alt + J` or `omadive ask "<text>"` | Type a request instead |
| **Listen continuously** in the bar popup, or `omadive live on` / `omadive live off` | Resume or pause listening |
| `omadive status` | Show the state, provider and connection |
| `omadive quit` | Shut down and release the microphone |

A correction changes what happens next, but it can't undo finished work. Supervise anything sensitive.

### How clicking works

Name what you see, such as “click Pull requests”. With OpenAI, Omadive looks for that label through Chromium DevTools, then the app's accessibility interface, then text recognition on your computer.

When a label can't be read, it falls back to the model's own estimate:

- **Ordinary labels** are clicked at that estimate right away. This is fast, and it can occasionally miss.
- **Risky labels**, such as Send, Delete, Buy or Save, need a close-up check first. So do unlabeled icons and labels that aren't plain English.

Scrolling aims at the middle of the active window unless the model picks another spot. The model is told when nothing moved, so it can try another way.

With OpenRouter, the model clicks positions it reads from the screenshot, without these checks.

For the most precise browser control, run Chromium with a dedicated profile and `--remote-debugging-port=9222`. Omadive works without it.

## What leaves your computer

**With OpenAI**

- Microphone audio, continuously while listening is on, for speech detection and transcription.
- During a request: the transcript, screenshots of the focused monitor, the focused window title, recent actions and their results.
- A 384 × 224 close-up of a control when Omadive needs to check a click. This happens for unlabeled icons, for risky labels it can't read, and when a control looks different once the pointer is over it.

**With OpenRouter**

- Transcripts and screenshots. Speech recognition stays on your computer unless you set `stt_provider = "deepgram"`, which sends speech audio to Deepgram.

**With either one**

- Your shortcut descriptions, the Omarchy command catalog, tool results and anything in `desktop_context`.
- Typed requests send text and screenshots even while listening is paused. The microphone stays out of those.

The full-resolution images used for text recognition are processed on your computer. Continuous listening and repeated decisions add to your API bill.

Pausing stops sharing, but the daemon keeps its local microphone stream open. Use `omadive quit` to release it. To start paused every time, set `always_live = false` for OpenAI or `always_on = false` for OpenRouter.

## Settings

Run `omadive config` to bring `~/.config/omadive/config.toml` up to date and print its path. Every setting is explained in the file. These are the ones people change most, with their defaults:

```toml
provider = "openai"
always_live = true             # start listening right away (OpenAI)
always_on = true               # start listening right away (OpenRouter)
desktop_context = ""           # e.g. "I use Gmail for webmail."
window_workspace = "current"   # "new" opens windows on the next empty workspace
stop_on_mouse_move = false     # true lets you interrupt by moving the mouse
max_steps = 0                  # limit on actions per request, 0 for none
openai_fast_mode = false       # faster decisions at a higher price
fast_cursor = true             # move the real pointer in one step
character = "pill"             # pill, raindrop, octagon or dots
palette = "aurora"             # aurora, iris, signal, ember, bloom, moss or mono
pill_position = "bottom-center"
```

- `desktop_context` is sent to the provider, so keep passwords and keys out of it.
- `openai_fast_mode` requests OpenAI's [Fast mode](https://developers.openai.com/api/docs/guides/fast-mode). See the [current rates](https://developers.openai.com/api/docs/models/gpt-6.1-terra).
- `omadive config-reload` applies changes to preferences, appearance, cursor and window placement. Restart after changing the provider, a model or a streaming setting.

## Diagnosing a task

Run `omadive watch` for local status, transcripts, actions and replies. This stream may contain private text. Check `journalctl --user -u omadive` for the packaged service or `~/.local/state/omadive/omadive.log` for a checkout started outside systemd. The timing log for direct sessions includes these fields.

| Field | How to read it |
|---|---|
| `tool` and `op` | The original tool and the action Omadive selected. An Omarchy browser launch can become `open_url`. |
| `args` | A summary such as `tab-switch`, a text length, or a fingerprint for a destination or label. Fingerprints change on daemon restart. |
| `early=true` | The model requested this action from a partial transcript. It can finish executing after speech ends. |
| `revision`, `transport`, `decision` | Live revision (zero for typed or final work), WebSocket, HTTP, fallback or prepared proposal, and decision duration. A prepared proposal can overlap execution. |
| `depth`, `steered`, `tier` | Responses chain depth, whether OpenAI accepted an update during inference, and the actual service tier when reported. Acceptance can queue an update until the tool returns. |
| `planning` | Whether a concurrent proposal was used, canceled, or missed the next decision. |
| `speech-to-action` and `during-speech` | Time from speech detection to starting an action and whether execution began before the speech-end event. |
| `method` | For clicks: DevTools (`cdp`), accessibility (`atspi`), text recognition (`ocr`), the model's estimate for an unreadable label (`point`, or `point-check` with a close-up) or an unlabeled control (`icon`). For scrolling: whether the screen `moved` or stayed `unmoved`. |
| `failure` | A failure category such as `target-not-found`, `browser-focus` or `dependency-failed`. |
| `duplicate=true` | Omadive recognized an earlier action and skipped repeating it. |

## Develop

Build and run a checkout with your saved settings:

```sh
go build -o bin/omadive ./cmd/omadive
./bin/omadive quit
./bin/omadive start
```

`start` also links the shell plugin from the checkout. Run the tests with `go test ./...`.

The [click benchmark](cmd/clickbench/README.md) and the [Wayland test](tools/waylandbench/README.md) measure clicking on an isolated browser and desktop, with no provider key needed.

## Docs and license

- [Architecture](docs/ARCHITECTURE.md) · [Acting during speech](docs/INTERLEAVING.md) · [Control protocol](docs/PROTOCOL.md) · [Bar plugin](plugin/omadive/README.md)
- Earlier measurements: [streaming](docs/STREAMING-REPORT.md) · [OpenAI](docs/OPENAI-VERIFICATION.md)
- Inspired by [Benson](https://github.com/kenveroworks/benson) for macOS.
- Licensed under the [Apache License 2.0](LICENSE).
