<p align="center">
  <img src="packaging/omadive.svg" width="80" height="80" alt="Omadive icon" />
</p>

<h1 align="center">Omadive</h1>

<p align="center">
  Voice control for <a href="https://omarchy.org">Omarchy Linux</a> (Hyprland).<br />
  Say what you want and watch it happen, while you are still talking.<br />
  <em>2027 is the year of the Linux desktop.</em>
</p>

---

Omadive is the ultimate desktop agent. Like Skydive, it lives on screen and acts when you speak at break neck speeds. Omadive aims to be the best computer use agent for Omarchy Linux.

- **Acts while you talk.** It can open the app you named before you finish the sentence.
- **Knows your desktop.** It reads your current Hyprland keybindings and the `omarchy commands` catalog.
- **Does real work.** It launches apps, types, clicks, drags, scrolls, runs shell commands and controls Chromium.
- **Fits Omarchy.** You get a bar widget, a typed command bar, a reply card and four companion styles in seven palettes.

> [!IMPORTANT]
> **Omadive starts listening as soon as it runs, and it can act without asking first.** That includes typing, submitting forms, sending messages and running commands. Background conversation can trigger it. With OpenAI, your microphone audio is sent continuously while listening is on. Read [what leaves your computer](#what-leaves-your-computer) first, and press **`Super + Ctrl + Escape`** to stop it at any time.

## Install

You need Omarchy with Hyprland 0.57+ on x86_64 or aarch64, and an API key from OpenAI or OpenRouter. There is no prebuilt package yet, so you build it from this repository.

>[!Note]
> To get the full use out of Omadive, use OpenAI over Openrouter. Full Openrouter functionality is still on the way.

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

### How waiting works

With OpenAI, Omadive watches the screen instead of sleeping for a fixed time, so it goes on as soon as a page is ready. The model picks what to wait for and a limit of up to 5 seconds. After that it looks at the screen and can wait again:

| Mode | Ends when |
|---|---|
| `settled` | The screen changed, then stayed still for about 0.4 seconds |
| `change` | Anything visible changes, such as the next move in a game |
| `text` | Certain words can be read on screen, using text recognition on your computer |
| `time` | The time is up, for requests like “wait ten seconds, then click” |

A click can carry its own wait, so clicking and waiting take one decision. Saying something new ends any wait. A video or looping animation keeps `settled` going until its limit, and a very small change can go unnoticed.

For the most precise browser control, run Chromium with a dedicated profile and `--remote-debugging-port=9222`. Omadive works without it. With OpenAI or Gemini, the model is only offered the tools for reading and controlling a page through DevTools while that port is open. OpenAI sessions notice within a few seconds when it opens or closes, Gemini sessions when they connect.

## What leaves your computer

**With OpenAI**

- Microphone audio, continuously while listening is on, for speech detection and transcription.
- With each request: up to 24 earlier requests from the last 30 minutes, including anything overheard, with their actions and results. These are kept in memory only and cleared when the daemon stops.
- During a request: the transcript, screenshots of the focused monitor, the focused window title, recent actions and their results.
- A 384 × 224 close-up of a control when Omadive needs to check a click. This happens for unlabeled icons, for risky labels it can't read, and when a control looks different once the pointer is over it.

**With OpenRouter**

- Transcripts and screenshots. Speech recognition stays on your computer unless you set `stt_provider = "deepgram"`, which sends speech audio to Deepgram.

**With either one**

- Your shortcut descriptions, the Omarchy command catalog, tool results and anything in `desktop_context`.
- Typed requests send text and screenshots even while listening is paused. The microphone stays out of those.

The full-resolution images used for text recognition are processed on your computer. Continuous listening and repeated decisions add to your API bill.

Pausing stops sharing, but the daemon keeps its local microphone stream open. Use `omadive quit` to release it. To start paused every time, set `always_live = false` for OpenAI or `always_on = false` for OpenRouter.

## What is kept on your computer

What you say is written to a local log, word for word, so a slow or missed request can be traced. While listening is on, that includes anything overheard. Typed requests are logged too, along with the decisions made for them. Screenshots, audio and API keys are not.

- A checkout logs to `~/.local/state/omadive/omadive.log`, readable only by you. Delete the file while Omadive is stopped to clear it. It is never trimmed automatically.
- The packaged service logs to the systemd journal, which administrators can also read. The journal follows your system's retention settings. `sudo journalctl --rotate --vacuum-time=1s` clears it, for every program on the computer.

The memory of earlier requests described above is separate. It is never written to disk.

## Settings

Run `omadive config` to bring `~/.config/omadive/config.toml` up to date and print its path. Every setting is explained in the file. If an older version of Omadive generated yours, this also removes settings that no longer exist and refreshes the comments. Your active settings are kept and the old file is saved beside it as `config.toml.bak`, which is the only place comments you added yourself are kept. The same update runs when Omadive starts. These are the ones people change most, with their defaults:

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

Run `omadive watch` for local status, transcripts, actions and replies. This stream may contain private text. Check `journalctl --user -u omadive` for the packaged service or `~/.local/state/omadive/omadive.log` for a checkout started outside systemd. The log also holds everything Omadive heard you say, see [what is kept on your computer](#what-is-kept-on-your-computer).

Direct sessions write one line per event:

| Line | What it records |
|---|---|
| `listening` | A session is connected. `microphone=false` is a typed request while paused. `devtools` says whether Chromium's debug port was open. |
| `heard` | The final transcript in `text`. `continues=true` means it added to a request that was still unfinished. |
| `decision` | One model decision, including those that were cancelled. |
| `tool` | One action. |
| `stopped` | Why a session ended: `finished`, `user` (stop key, pause or a typed stop), `spoken-stop`, `mouse`, `typed` (a new typed request), `restarted`, `idle`, `shutdown`, `capture`, `audio-stalled` or `connection`. |

These are the fields worth knowing.

| Field | How to read it |
|---|---|
| `tool` and `op` | The original tool and the action Omadive selected. An Omarchy browser launch can become `open_url`. |
| `args` | A summary such as `tab-switch`, a text length, or a fingerprint for a destination or label. Fingerprints change on daemon restart. |
| `early=true` | The model requested this action from a partial transcript. It can finish executing after speech ends. |
| `outcome` and `reason` | Whether a decision `completed`, was `cancelled` or `failed`, and why. |
| `words` and `calls` | The end of what you had said when the decision was made, and the tools it called. |
| `elapsed` and `first` | How long the decision took, and how long until its first call or typed text. |
| `revision` and `transport` | Live revision (zero for typed or final work), and WebSocket, HTTP, fallback or prepared proposal. A prepared proposal can overlap execution. |
| `depth`, `steered`, `tier` | Responses chain depth, whether OpenAI accepted an update during inference, and the actual service tier when reported. Acceptance can queue an update until the tool returns. |
| `transport=skipped` | An action during speech completed the request, so no final decision was needed. |
| `planning` | Whether a concurrent proposal was used, canceled, or missed the next decision. |
| `speech-to-action` and `during-speech` | Time from speech detection to starting an action and whether execution began before the speech-end event. |
| `after-speech` | Time from the speech-end event to starting an action. |
| `method` | For clicks: DevTools (`cdp`), accessibility (`atspi`), text recognition (`ocr`), the model's estimate for an unreadable label (`point`, or `point-check` with a close-up) or an unlabeled control (`icon`). For scrolling: whether the screen `moved` or stayed `unmoved`. |
| `wait`, `max`, `waited`, `ended` | For a wait, or a click with one: the mode, its limit, how long it took and how it ended. `settled`, `changed`, `found` and `elapsed` (a set time passed) are what was asked for. Otherwise the screen stayed `unchanged` or kept `moving`, the words were `missing`, text recognition was `unavailable`, or it was cut short by `speech` or `cancelled`. `exec` includes this time. `tool="shell"` with `op=wait` is a plain `sleep` that Omadive replaced. |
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
