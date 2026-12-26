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
> **Omadive starts listening as soon as it runs, and it can act without asking first.** That includes typing, submitting forms, sending messages and running commands. Background conversation can trigger it. With OpenAI, or with OpenRouter's default Inworld speech (public alpha), your microphone audio is sent continuously while listening is on. Read [what leaves your computer](#what-leaves-your-computer) first, and press **`Super + Ctrl + Escape`** to stop it at any time.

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
| Speech | OpenAI transcription | [Inworld realtime](https://openrouter.ai/inworld/inworld-stt-1.5-realtime) via OpenRouter (default, public alpha), local Parakeet, or Deepgram |
| Decisions | `gpt-6.1-terra` | `deepseek/deepseek-v4.1-flash-1214` (default for `model` and `deep_model`, selectable) |
| Best for | Responses WebSocket, optional Fast mode and popup cost estimate | OpenRouter model selection, or keeping speech local with Parakeet |

Both providers use the same fast loop, scheduling, recovery, checked clicks, scroll feedback and automatic mouse pause. OpenAI retains its Responses WebSocket, prompt cache writes, optional Fast tier and popup cost estimate.

For new OpenRouter setups, `stt_provider` defaults to `"inworld"`. It uses your OpenRouter key over `wss://openrouter.ai/api/alpha/realtime` with [`inworld/inworld-stt-1.5-realtime`](https://openrouter.ai/inworld/inworld-stt-1.5-realtime). This is a public alpha endpoint on OpenRouter that requires access, and it streams raw microphone audio while listening is on. Set `stt_provider = "local"` for on-device Parakeet (setup downloads the models when chosen), or `stt_provider = "deepgram"` for explicit Deepgram compatibility with a separate Deepgram key.

**Upgrading an existing OpenRouter install:** active `model`, `deep_model` and `stt_provider` settings in `~/.config/omadive/config.toml` are preserved. Only unset or commented model defaults move to `deepseek/deepseek-v4.1-flash-1214`, and an unset `stt_provider` stays `"local"` so upgrades never opt you into cloud audio automatically. To switch an existing install, set `stt_provider = "inworld"` or `stt_provider = "local"` in `config.toml` (run `omadive setup` if switching to `"local"` without downloaded models), then run `omadive quit && omadive start`.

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

### How the fast loop works

Both OpenAI and OpenRouter run the same fast loop. Omadive acts on a clear live caption and can finish before the final transcript arrives. A correction cancels pending input. **A click or Enter key that already went through cannot be recalled.** Simple requests like “Open GitHub” can run locally without a desktop model decision. Spoken requests still use the configured speech backend.

During a task, Omadive samples the screen locally at up to 30 frames per second. New content can start another look about every 300 ms, with up to five in flight. Repeating motion such as a blinking caret gets fewer looks. The first actionable response wins. Predictable steps can share a reply and run line by line. After a tab or window switch, Omadive checks the new screen before typing into an unknown field. On OpenAI, this loop also works with the paid Fast tier turned off.

- **Recovery and escalation** follow the same rules on both providers: progress or a correction resets recovery, and after three failures of the same step or six failures without progress, Omadive explains that it is stuck and stops the request.
  - On **OpenAI**, Terra uses low reasoning by default, watches for screen changes after a bare `wait` with reasoning off, retries a first failure at low effort, and uses one solo medium-effort look if the same step fails twice.
  - On **OpenRouter**, both `model` and `deep_model` are selectable in config and default to `deepseek/deepseek-v4.1-flash-1214`. Repeated failure or a model-requested `escalate` runs a solo escalation look with `deep_model` and `deep_reasoning`. OpenRouter uses the Responses API over warm HTTP/SSE connections with bounded local history (no `previous_response_id`) and a stable prompt prefix. A per-model `session_id` lets OpenRouter stick to the first successful provider for the daemon while allowing automatic failover with no cache guarantee ([prompt caching guide](https://openrouter.ai/docs/guides/best-practices/prompt-caching)). Manual `provider_order` overrides this routing.
- **Clicks** use the point the model chose. Omadive compares the area there with the screenshot the model saw. If it changed, Omadive looks again. Clear navigation icons such as Back to inbox usually need only that local check. Ambiguous icons and controls identified as irreversible, such as Send, Delete and Buy, get a separate close-up. These checks cannot guarantee the model picked the right control.
- **Repeated keys** can run from one command. For example, `key Right 66` presses Right 66 times and can be interrupted between presses. If a reply reaches 32 commands before the task finishes, Omadive takes another look and continues from the work it completed.
- **Waiting** for a page or game costs no desktop steps. A bare `wait` reply is discarded. It can still cost tokens. For “wait ten seconds”, Omadive runs an interruptible timer. A timer can last up to one hour.
- **Taking over** with the physical mouse or touchpad pauses the task and drops queued input. After two seconds of stillness, Omadive takes a fresh picture and continues. A keyboard key alone does not pause it. Use **Super + Ctrl + Escape** to stop completely.
- **Desktop controls** include temporary arrows, lines, circles and boxes through the shell plugin, key or mouse-button holds up to 30 seconds, and switching monitors by name or direction. Omadive sees one focused monitor at a time.

Scrolling aims at the middle of the active window unless the model picks another spot. The model gets feedback when nothing moved.

For browser control, Chromium can use a dedicated profile with `--remote-debugging-port=9222`. Omadive also supports keyboard and pointer control when DevTools is unavailable.

See the [measured results and limits](docs/FAST-LOOP-RESULTS.md). Try the [live test checklist](docs/FAST-LOOP.md) with the [offline test page](tools/fast-loop-check.html) before using a real inbox or game.

## What leaves your computer

**With OpenAI**

- Microphone audio, continuously while listening is on, for speech detection and transcription.
- With each request: up to 24 earlier requests from the last 30 minutes, including anything overheard, with their actions and results. These are kept in memory only and cleared when the daemon stops.
- During a request, the transcript, selected screenshots of the focused monitor, the focused window title, recent actions and their results. Changing screens can send several images per second, including images in requests that are later canceled.
- A 384 × 224 close-up for icon checks and controls classified as irreversible.

**With OpenRouter**

- Microphone audio depends on `stt_provider`:
  - `inworld` (default for new OpenRouter setups, public alpha): raw microphone audio is sent continuously to OpenRouter (`wss://openrouter.ai/api/alpha/realtime`, `inworld/inworld-stt-1.5-realtime`) while listening is on.
  - `local`: speech recognition stays on your computer with Parakeet. No microphone audio leaves your computer.
  - `deepgram`: speech audio is sent to Deepgram while listening is on.
  - Existing OpenRouter setups keep their `local` or explicit `stt_provider` and are never switched to cloud audio automatically.
- With each request: up to 24 earlier requests from the last 30 minutes (including anything overheard), with their actions and results. Kept in memory only and cleared when the daemon stops.
- During a request: the transcript, selected screenshots of the focused monitor, the focused window title, recent actions and their results, and 384 × 224 close-ups for checked clicks and icons. Changing screens can send several images per second, including images in requests that are later canceled.

**With either one**

- Your shortcut descriptions, the Omarchy command catalog, tool results and anything in `desktop_context`.
- Typed requests while listening is paused send text and screenshots, **not** microphone audio.

Continuous listening, overlapping decisions and close-ups add to your API bill. A mouse pause keeps listening active.

The popup cost estimate is **OpenAI only** (never shown for OpenRouter). It estimates the session total and average cost per active minute since the daemon started. Idle listening and pointer pauses add no active time. The total includes estimated transcription charges and reported usage from canceled looks. The popup flags missing usage. Short tasks can make the average swing sharply. Check your provider's bill for actual charges.

Turning listening off stops continuous audio sharing. The daemon keeps its local microphone stream open. Use `omadive quit` to release it. To start paused every time, set `always_live = false` for OpenAI or `always_on = false` for OpenRouter.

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
model = "deepseek/deepseek-v4.1-flash-1214"       # OpenRouter fast model
deep_model = "deepseek/deepseek-v4.1-flash-1214"  # OpenRouter escalation model
stt_provider = "inworld"       # OpenRouter speech: "inworld" (alpha), "local" or "deepgram"
provider_order = []            # optional OpenRouter upstream provider override
desktop_context = ""           # e.g. "I use Gmail for webmail."
window_workspace = "current"   # "new" opens windows on the next empty workspace
stream_fps_max = 30            # local capture limit on a changing screen
max_steps = 0                  # limit on actions per request, 0 for none
openai_fast_mode = false       # OpenAI only: faster decisions at a higher price
fast_cursor = true             # move the real pointer in one step
pointer_speed = "normal"       # instant, fast, normal or slow
character = "pill"             # pill, raindrop, octagon or dots
palette = "aurora"             # aurora, iris, signal, ember, bloom, moss or mono
pill_position = "bottom-center"
```

- `desktop_context` is sent to the provider, so keep passwords and keys out of it.
- `openai_fast_mode` requests OpenAI's [Fast mode](https://developers.openai.com/api/docs/guides/fast-mode). See the [current rates](https://developers.openai.com/api/docs/models/gpt-6.1-terra).
- `omadive config-reload` applies changes to `openai_fast_mode`, preferences, appearance, cursor and window placement. Restart with `omadive quit && omadive start` after changing the provider, a model, `stt_provider` or the capture rate. Existing explicit frame limits are preserved.

## Diagnosing a task

Run `omadive watch` for local status, transcripts, actions and replies. This stream may contain private text. Check `journalctl --user -u omadive` for the packaged service or `~/.local/state/omadive/omadive.log` for a checkout started outside systemd. The log also holds everything Omadive heard you say, see [what is kept on your computer](#what-is-kept-on-your-computer).

Direct sessions write one line per event:

| Line | What it records |
|---|---|
| `listening` | A session is connected. `microphone=false` is a typed request while paused. `devtools` says whether Chromium's debug port was open. |
| `heard` | The final transcript in `text`. `continues=true` means it added to a request that was still unfinished. |
| `decision` | One model decision, including those canceled, or a usage report for a warmup, retry or late charge. |
| `tool` | One action. |
| `stopped` | Why a session ended: `finished`, `user` (stop key, pause or a typed stop), `spoken-stop`, `mouse`, `typed` (a new typed request), `restarted`, `idle`, `shutdown`, `capture`, `audio-stalled` or `connection`. |

These are the fields worth knowing.

| Field | How to read it |
|---|---|
| `tool` and `op` | The original tool and the action Omadive selected. An Omarchy browser launch can become `open_url`. |
| `args` | A summary such as `tab-switch`, a text length, or a fingerprint for a destination or label. Fingerprints change on daemon restart. |
| `early=true` | The model requested this action from a partial transcript. It can finish executing after speech ends. |
| `outcome` and `reason` | Whether a decision `completed`, was `cancelled` or `failed`, and why. The outcomes `prefill`, `retry` and `drained` report usage only. |
| `words` and `calls` | The end of what you had said when the decision was made, and the tools it called. |
| `elapsed` and `first` | How long the decision took, and how long until its first call or typed text. |
| `revision` and `transport` | Speech revision, zero for typed or final work. Transports include WebSocket (OpenAI), HTTP/SSE (OpenRouter and OpenAI fallback), `local` for a direct open and `preview` for a close-up. |
| `depth`, `effort`, `tier` | Linked response count (OpenAI), requested reasoning level and service tier returned by OpenAI. OpenRouter decisions can also record `model`, upstream `provider` and reported `cost`. |
| `in`, `out`, `cached`, `cache_write`, `reasoning`, `total` | Token counts when reported. Cached and cache-write tokens are part of the input. Missing counts are unknown. |
| `speech-to-action` and `during-speech` | Time from speech detection to starting an action and whether execution began before the speech-end event. |
| `after-speech` | Time from the speech-end event to starting an action. |
| `method` | `point` for local comparison alone, including recognized navigation icons. A close-up uses `point-check` or, for an unlabeled icon, `icon`. Scrolling reports `moved` or `unmoved`. |
| `args` for repeated keys | `count` gives the planned number of presses. An interrupted sequence can also report the number completed as `pressed`. |
| `wait`, `max`, `waited`, `ended` | A requested timer, its limit, its duration and how it ended. Discarded `yield` decisions never execute a timer. |
| `failure` | A failure category such as `target-not-found`, `browser-focus` or `dependency-failed`. |
| `duplicate=true` | Omadive recognized an earlier action and skipped repeating it. |

To summarize a trial without printing transcripts, pipe the relevant log lines into `go run ./cmd/loopstats`. The [checklist](docs/FAST-LOOP.md#read-the-results-without-sharing-your-transcript) has commands for checkout and packaged installs.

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
- Built by [Riley Beck](https://rileybeck.com).
- Licensed under the [Apache License 2.0](LICENSE).
