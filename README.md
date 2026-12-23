<p align="center">
  <img src="packaging/omadive.svg" width="80" height="80" alt="Omadive icon" />
</p>

<h1 align="center">Omadive</h1>

<p align="center">
  Voice and keyboard control for <a href="https://omarchy.org">Omarchy Linux</a> (Hyprland).<br />
  Live desktop control with OpenAI Terra or Gemini Live, plus OpenRouter with separate speech recognition.<br />
  <em>2027 is the year of the Linux desktop.</em>
</p>

---

Start Omadive and speak normally. It listens between tasks and can act as you talk. Choose OpenAI for the streaming transcript workflow described below. Press `Super + Alt + J` to type, or **`Super + Ctrl + Escape` to cancel work and pause listening**. Resume with `omadive live on`.

**Before starting or upgrading**, check [what leaves your computer](#what-leaves-your-computer). Listening starts automatically by default, including on existing installations without an explicit pause setting. Gemini and OpenAI receive continuous microphone audio. Gemini streams screen changes and OpenAI receives screenshots when deciding actions. Background conversations can trigger desktop actions.

Omadive reads your current Hyprland keybindings and the `omarchy commands` catalog. It can launch apps, use shortcuts, type, click, drag, scroll, run shell commands and control Chromium through DevTools. The Omarchy bar shows the connection, transcript and reply. A floating companion becomes a pointer while Omadive drives.

## Setup

Build from this checkout on Omarchy with Hyprland 0.57+, Go, Git and the Arch build tools. The package includes the user service, input permission rules and shell plugin.

```sh
make dist
(cd packaging && makepkg -si)
omadive setup
omadive start
omadive status
```

Choose a provider in setup. A new configuration defaults to Gemini. **Existing configurations without a provider stay on OpenRouter.**

| Provider | API key | Speech and screen |
|---|---|---|
| `gemini` | [Google AI Studio](https://aistudio.google.com/apikey) · `GEMINI_API_KEY` | `gemini-4-live` receives microphone audio and JPEGs over a direct WebSocket. Live video is capped at 1 FPS. |
| `openai` | [OpenAI Platform](https://platform.openai.com/api-keys) · `OPENAI_API_KEY` | `gpt-live-transcribe` supplies partial text, `gpt-transcribe` supplies final text and `gpt-6.1-terra` chooses actions from text, tool results and the latest screenshot. |
| `openrouter` | [OpenRouter](https://openrouter.ai/keys) · `OPENROUTER_API_KEY` | Sends text and screenshots. Speech recognition uses local Parakeet or optional Deepgram cloud transcription. |

With `provider = "openai"`, older `gpt-realtime` model settings automatically select [GPT-6.1 Terra](https://developers.openai.com/api/docs/models/gpt-6.1-terra). Omadive uses the Responses API. Terra uses reasoning effort `none` for a short initial navigation request during speech, `low` for routine work and `medium` after a failed tool or three rounds of desktop actions. OpenAI replies appear as text. A typed command while paused needs no audio connection.

Setup checks the selected provider without sharing your microphone or screen. OpenAI setup checks the transcription connection and sends a short synthetic request with the desktop tool definitions, which can incur an API charge. A separate screen check captures a frame locally and discards it. Direct sessions need no local speech models. OpenRouter uses a local speech detector and, for local transcription, Parakeet.

Omadive checks the provider's environment variable first, then the Secret Service keyring, then `~/.config/omadive/config.toml`. Setup uses `secret-tool` when available. If keyring storage fails, it saves the key in the settings file with owner-only permissions. A shell-only environment variable must be visible to the process that starts the daemon.

If setup reports inaccessible `/dev/uinput` or physical pointers after package installation, log out and back in. Run `omadive binds` to inspect the shortcuts available to the agent.

## Talking while Omadive works

Try “Open a new note and give it the title Copper Sky, then add a line for Tuesday.” With OpenAI, the agent can open the note while you are still describing it. A fragment like “Open my” waits for a target. The first clear instruction gets a decision using the latest screenshot and window title. More words and changed images can reach Terra while it is deciding. During a slow desktop action it can also prepare a next step. One executor checks the results and carries out the actions in order.

See the [stream diagram and measured example](docs/INTERLEAVING.md). A short instruction, slow response or transcription outage can still delay the first action until after you finish speaking.

**Actions can take effect without confirmation**, including typing, submitting forms, sending messages and running shell commands. A correction can change subsequent actions but cannot undo completed work. Use `omadive stop` for immediate cancellation and pause.

New browser windows use the configured Omarchy browser. Omadive can reuse a matching tab, track a selection and change tabs to recover from a failed click. DevTools offers the most precise tab control. Without it, support depends on what the browser exposes through accessibility. Keyboard navigation still works when neither interface can identify background tabs.

To define a preferred service, add `desktop_context = "I use Gmail for webmail."` to `~/.config/omadive/config.toml` and run `omadive config-reload`. Direct providers receive this text. Keep credentials out of it.

For a button or field, use its visible label. Omadive can look up controls through Chromium DevTools, the app's accessibility interface or local text recognition. On OpenAI, unlabeled controls require a description and a visual check of the proposed point. Bare coordinates cannot trigger a click. A failed lookup gives the model another chance to inspect the screen and try a different approach. The package includes `grim`, `tesseract` and `tesseract-data-eng` for text recognition. `python-dbus` enables optional accessibility support.

## What leaves your computer

- **Gemini** receives continuous microphone audio and changes on the focused monitor while listening is enabled. A session can show **0 FPS** on a still desktop and still carry audio.
- **OpenAI** receives continuous microphone audio for speech detection and final transcription. An audio-only [live transcription connection](https://developers.openai.com/api/docs/guides/realtime-transcription) also receives speech from its start. The two transcribers use English as a language hint. Terra receives the evolving text, focused window title, screenshots and recent action history. During a request it can receive additional words and frames while deciding, and a separate planning request can include an action in progress. Full-resolution images for local text recognition stay on the device. Unlabeled controls send a separate 384 × 224 close-up to Terra for verification.
- **OpenRouter** receives text and screenshots. Speech detection runs locally. With `stt_provider = "deepgram"`, speech audio also goes to Deepgram. There is no separate model filtering out background conversation.
- **Typed requests** can send text and screen images even while listening is paused. Typing while paused leaves the microphone out of the request. Typing during a live session leaves sharing enabled.

Sessions can share private screen content, shortcut descriptions, the Omarchy catalog and tool results. Continuous streaming, transcription and repeated responses can increase API charges. The agent acts with your account's permissions. Supervise sensitive tasks.

`omadive live off` or `omadive stop` pauses listening for this run. The daemon keeps its local PipeWire microphone stream open. Use `omadive quit` to release the microphone. To start paused on subsequent launches, set `always_live = false` for Gemini or OpenAI, or `always_on = false` for OpenRouter.

## Controls and configuration

| Default shortcut or command | Action |
|---|---|
| Bar's **Listen continuously** switch or `omadive live on` / `omadive live off` | Resume or pause listening |
| `Super + Alt + J` | Open the typed command bar |
| Say “stop” | Interrupt the current task when recognized and keep listening |
| `Super + Ctrl + Escape`, right-click the bar icon, or `omadive stop` | Cancel work and pause listening |
| `omadive quit` | Shut down the daemon |
| `omadive watch` | Stream local status, transcripts and action events |
| `omadive provider` | Show the provider selected for the next start |
| `omadive status --json` | Inspect the running daemon and connection |

To switch providers, choose the new one, verify its key and restart. Check the startup setting for the new provider before starting it.

```sh
omadive quit
omadive provider openai
omadive setup
omadive start
```

Run `omadive config` to update the documented settings file and print its path. Edit the existing entries. A fresh configuration uses these defaults for direct sessions.

```toml
provider = "gemini"
gemini_model = "gemini-4-live"
openai_model = "gpt-6.1-terra"
openai_fast_mode = false
always_live = true
stream_fps_max = 5
stream_fps_idle = 0
fast_cursor = true
voice_reply = false
max_steps = 0
stop_on_mouse_move = false
```

- `openai_fast_mode = false` uses your project's existing service tier. Set it to `true` and restart to request [Fast mode](https://developers.openai.com/api/docs/guides/fast-mode) for desktop decisions, including visual checks and planning. [Terra Fast token rates](https://developers.openai.com/api/docs/models/gpt-6.1-terra) are twice Standard. Additional decisions, including discarded predictions, can also incur charges.
- `stream_fps_max` limits changed frames. `stream_fps_idle = 0` suppresses repeat frames. Set it to `0.5` for a heartbeat every two seconds.
- `fast_cursor` moves the real pointer in one step while the companion glides to it. With OpenAI, clicks wait for the companion to arrive.
- `voice_reply` applies only to Gemini. The OpenAI path has no voice playback. [Gemini Live uses an audio response modality](https://discuss.ai.google.dev/t/title-gemini-3-8-live-gemini-4-live-docs-say-output-text-and-audio-but-the-live-api-rejects-text-is-a-text-only-response-possible/212432) and Omadive displays text while discarding returned audio. Audio generation may still incur charges.
- `max_steps = 0` leaves requests unlimited. Set a positive value to limit long-running tasks.
- `stop_on_mouse_move = true` lets you interrupt a task with physical mouse or touchpad input. The emergency shortcut works independently.
- `window_workspace = "new"` opens new windows on the next empty workspace on the focused monitor. The default `"current"` opens them on the active workspace. Omadive can reuse existing windows and tabs.

For Chromium control over DevTools, use a dedicated browser profile with `--remote-debugging-port=9222`. Match `cdp_port` if you choose another port. Omadive can still use the keyboard and mouse without DevTools.

Older wake-word, push-to-talk, follow-up timeout and decision model settings are ignored. Explicit settings for listening at startup, mouse interruption and step limits still apply.

Use `omadive config-reload` for desktop preferences, companion appearance, cursor visibility and glide, and window placement. Restart with `omadive quit && omadive start` after changing providers, streaming settings or models. To launch at login with the packaged service, run `systemctl --user enable omadive.service`.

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
| `method` | DevTools (`cdp`), accessibility (`atspi`), text recognition (`ocr`) or a checked visual target (`icon`). |
| `failure` | A failure category such as `target-not-found`, `browser-focus` or `dependency-failed`. |
| `duplicate=true` | Omadive recognized an earlier action and skipped repeating it. |

To try a checkout with saved settings, build it with `go build -o ./bin/omadive ./cmd/omadive`. Quit any previous daemon with `./bin/omadive quit`, then use `./bin/omadive start` and `./bin/omadive status`.

## Measure click speed

The [streaming report](docs/STREAMING-REPORT.md) and [OpenAI verification report](docs/OPENAI-VERIFICATION.md) document measurements from the earlier push-to-talk build.

Open [the 15×15 grid](cmd/clickbench/index.html) in a browser to try it by hand. A hit immediately lights a different random square. A miss leaves the target in place. The goal is **150 confirmed hits per minute**, or 400 ms per hit on average.

Run both local controls from the repository root with Chromium installed. Each uses a fresh browser profile, the production streaming dispatcher and a JPEG pixel detector over loopback HTTP (OpenAI) or WebSocket (Gemini). No provider key is needed.

```sh
go run ./cmd/clickbench -provider local,local-openai -seed 20261221
```

The local runs measure the software path without cloud inference. For a **billable** comparison, the following command sends grid images and a click instruction to the configured providers. The zero pass threshold lets you compare scores below the target.

```sh
go run ./cmd/clickbench -provider gemini,openai -seed 20261221 -min-cpm 0
```

[Gemini's live video rate](https://aistudio.google.com/docs/live-api/capabilities#send-video) limits this task to about 60 hits per minute because each target needs a fresh image. A higher local sampling rate cannot raise that ceiling. See the [benchmark guide](cmd/clickbench/README.md) for CSV timing and accuracy, and the [Wayland test](tools/waylandbench/README.md) for an isolated compositor run.

## Docs and license

- [Architecture](docs/ARCHITECTURE.md) · [Control protocol](docs/PROTOCOL.md) · [Bar plugin](plugin/omadive/README.md)
- Inspired by [Benson](https://github.com/kenveroworks/benson) for macOS.
- Licensed under the [Apache License 2.0](LICENSE).
