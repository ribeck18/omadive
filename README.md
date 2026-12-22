<p align="center">
  <img src="packaging/omadive.svg" width="80" height="80" alt="Omadive icon" />
</p>

<h1 align="center">Omadive</h1>

<p align="center">
  Voice and keyboard control for <a href="https://omarchy.org">Omarchy Linux</a> (Hyprland).<br />
  Direct streaming with Gemini Live or OpenAI Realtime, plus OpenRouter with separate speech recognition.<br />
  <em>2027 is the year of the Linux desktop.</em>
</p>

---

Hold `Super + Alt + Space` and ask Omadive to do something on your desktop. Press `Super + Alt + J` to type instead. **Move the mouse or press `Super + Ctrl + Escape` to take back control.**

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
| `openai` | [OpenAI Platform](https://platform.openai.com/api-keys) · `OPENAI_API_KEY` | `gpt-realtime` receives audio and changed JPEGs at up to 5 FPS by default. `gpt-live-transcribe` supplies partial speech while you talk. |
| `openrouter` | [OpenRouter](https://openrouter.ai/keys) · `OPENROUTER_API_KEY` | Sends text and screenshots. Speech recognition uses local Parakeet or optional Deepgram cloud transcription. |

OpenAI [has scheduled `gpt-realtime` for shutdown on January 20, 2027](https://developers.openai.com/api/docs/deprecations). To select its recommended replacement, set `openai_model = "gpt-realtime-2.1"` in the config and run setup to check access.

Direct setup validates the key, model and tools with a WebSocket handshake. A separate screen check captures a frame locally and discards it. Push-to-talk works without speech model downloads. The optional keyword model (about 5 MB) provides local wake and stop detection. Install it later with `omadive models download` and restart. OpenRouter with local transcription needs the larger Parakeet download.

Omadive checks the provider's environment variable first, then the Secret Service keyring, then `~/.config/omadive/config.toml`. Setup uses `secret-tool` when available. If keyring storage fails, it saves the key in the settings file with owner-only permissions. A shell-only environment variable must be visible to the process that starts the daemon.

If setup reports inaccessible `/dev/uinput` or physical pointers after package installation, log out and back in. Run `omadive binds` to inspect the shortcuts available to the agent.

## Talking while Omadive works

With OpenAI selected, hold your talk shortcut and say “Open a new browser and go to my Gmail and start composing an email.” Keep talking normally. **You can leave always-live off.** While you speak, the same model sees your evolving instruction, desktop images, focused window, live Omarchy shortcuts and previous actions. It can issue several actions in order and use the updated screen to decide what comes next. Releasing the key gives it the full audio to finish any remaining work. This also works with voice activation.

**Actions can take effect before you finish speaking.** This includes typing, submitting forms, sending messages and running shell commands. To stop, use the emergency shortcut or `omadive stop`. A correction cannot undo a completed action. A very short command, connection delay or a live transcription outage can still mean the first action happens after release.

New browser windows use the configured Omarchy browser. Further URL requests stay in the selected window. If “my email” means a particular service, name it or add an optional preference in `~/.config/omadive/config.toml` and run `omadive config-reload`. For example, `desktop_context = "I use Gmail for webmail."` This text goes to the direct provider. Keep credentials out of it.

For a button or field, use its visible label. Omadive looks for one enabled control in the focused Chromium tab or the app's accessibility interface. When those are unavailable, it reads the focused window locally and asks OpenAI to verify a close-up of the candidate. An ambiguous, obscured or unverified target can stop the request. Bring the intended window forward and clarify the target. The package includes `grim`, `tesseract` and `tesseract-data-eng` for this fallback. `python-dbus` enables the optional accessibility path when the app exposes it.

After rebuilding in a checkout, run `./bin/omadive start` to use the new binary with your saved settings. If the previous daemon is running, quit it first with `./bin/omadive quit`. Run `./bin/omadive watch` to see transcripts and actions. See the [OpenAI verification report](docs/OPENAI-VERIFICATION.md) for measured timings and limits.

## What leaves your computer

The daemon keeps a local PipeWire microphone stream open. With a direct provider and the default `always_live = false`, network sharing starts on a request.

- **Push-to-talk and wake word** send up to 250 ms of audio from before the trigger, then microphone audio and images of the focused monitor. Sharing continues after release for follow-ups until 20 seconds of inactivity by default. Set `follow_up_seconds = 0` to disable follow-ups.
- **Typed commands** send text and screen images without microphone audio in on-demand mode. OpenAI receives the entire typed request, including app and URL instructions. The stop command stays local.
- **Always live** continuously shares microphone audio and screen changes, including between requests. Use the bar switch or `omadive live on` to opt in for this run. Use `omadive live off` or `omadive stop` to end sharing. Setting `always_live = true` in the file starts sharing again on each daemon launch.
- **OpenAI** also receives the utterance over an audio-only [live transcription connection](https://developers.openai.com/api/docs/guides/realtime-transcription). The main conversation receives the rolling transcript and focused window title. An isolated visual check can send a 384×224 crop of a target, including nearby content. Transcription, repeated responses and verification can add [API charges](https://developers.openai.com/api/docs/pricing/). The higher-resolution full frame used for local text recognition stays on the device.
- **OpenRouter** has a separate `omadive always-on on` mode that sends candidate transcripts to a decision model. With `stt_provider = "deepgram"`, speech audio also goes to Deepgram.

A connected session can show **0 FPS** on a still desktop. Check the bar's connection dot or `omadive status` to see whether a session is open. Sessions can share private screen content, shortcut descriptions, the Omarchy catalog and tool results. The agent can perform actions with your account's permissions. Supervise sensitive tasks. Use `omadive quit` to shut down the daemon and release the mic.

## Controls and configuration

| Default shortcut or command | Action |
|---|---|
| Hold `Super + Alt + Space` | Talk |
| Say “Omadive, …” (oma-dive) | Start a request when the wake model is installed and enabled |
| `Super + Alt + J` | Open the typed command bar |
| `Super + Ctrl + Escape`, right-click the bar icon, or `omadive stop` | Cancel work and stop direct sharing |
| `omadive wake on` / `omadive wake off` | Enable or disable wake-word triggering |
| `omadive watch` | Stream local status, transcripts and action events |
| `omadive provider` | Show the provider selected for the next start |
| `omadive status --json` | Inspect the running daemon and connection |

To switch providers, choose the new one, verify its key and restart. Switching with the CLI clears the saved always-live setting.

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
openai_model = "gpt-realtime"
always_live = false
follow_up_seconds = 20
stream_fps_max = 5
stream_fps_idle = 0
fast_cursor = true
voice_reply = false
max_steps = 25
```

- `stream_fps_max` limits changed frames. `stream_fps_idle = 0` suppresses repeat frames. Set it to `0.5` for a heartbeat every two seconds.
- `fast_cursor` moves the real pointer immediately while the companion animates separately.
- `voice_reply` enables spoken responses. With playback off, OpenAI uses text. [Gemini Live uses an audio response modality](https://discuss.ai.google.dev/t/title-gemini-3-8-live-gemini-4-live-docs-say-output-text-and-audio-but-the-live-api-rejects-text-is-a-text-only-response-possible/212432) and Omadive displays text while discarding returned audio. Audio generation may still incur charges.
- `max_steps` limits direct actions per request. Increase it deliberately for longer tasks. The isolated click benchmark allows only single left clicks and uses a timer instead.
- `window_workspace = "new"` opens new windows on the next empty workspace on the focused monitor. The default `"current"` opens them on the active workspace. Omadive can reuse existing windows and tabs.

For Chromium control over DevTools, use a dedicated browser profile with `--remote-debugging-port=9222`. Match `cdp_port` if you choose another port. Omadive can still use the keyboard and mouse without DevTools.

Use `omadive config-reload` for desktop preferences, companion appearance, cursor visibility and glide, window placement and gate changes. Restart with `omadive quit && omadive start` after changing providers, streaming settings or models. To launch at login with the packaged service, run `systemctl --user enable omadive.service`.

## Measure click speed

See the [implementation and benchmark report](docs/STREAMING-REPORT.md) for local measurements and limitations.

Open [the 15×15 grid](cmd/clickbench/index.html) in a browser to try it by hand. A hit immediately lights a different random square. A miss leaves the target in place. The goal is **150 confirmed hits per minute**, or 400 ms per hit on average.

Run both local controls from the repository root with Chromium installed. Each uses a fresh browser profile, the production streaming dispatcher and a JPEG pixel detector over a loopback WebSocket. No provider key is needed.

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
