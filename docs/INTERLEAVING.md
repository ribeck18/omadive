# Acting during speech

Omadive listens throughout a spoken request. It can start a clear step,
watch the screen change and consider what to do next while the speaker
continues. Only one worker can send keyboard or pointer input.

## What the model receives

The diagram shows application events. The API exposes messages, images,
tool calls and results. It does not expose the model's private token sequence.

```text
Time flows down

Microphone           Live captions       Terra                   Desktop
  │                     │                 │                        │
  ├─ speech detected ───┼────────────────►│ prepare tools          │
  ├─ more audio ───────►│ “Open a…”       │                        │
  ├─ more audio ───────►│ “Open a note” ─►│ words + screen A       │
  │                     │                 │ decide                 │
  ├─ more audio ───────►│ “…and call it” ►│ update in flight       │
  │                     │                 ├─ complete tool call ──►│ open note
  ├─ more audio ───────►│ “…Copper Sky” ─►│ prepare next step      │ working
  │                     │                 │◄──── result + screen B ┤
  │                     │                 │ check current context  │
  ├─ more audio ───────►│ “…then add…” ──►│ decide from new view   │
  │                     │                 ├─ complete tool call ──►│ type title
  │                     │                 │◄──── result + screen C ┤
  └─ final transcript ──┴────────────────►│ reconcile and finish   │
                                          └─ reply or done ───────►│
```

The two audio connections and screen capture run independently. One
transcriber detects the start and end of speech and produces final text.
The other supplies partial words. A typed instruction can replace the task.
Terra receives text and selected JPEGs, including changed images during
inference. It returns tool calls or text. Long text is typed while Terra is
still writing it. OpenAI replies appear
on screen. This path does not play synthesized speech.

1. **While deciding**, Omadive can send a newer caption or image over the
   same connection. [Steering](https://developers.openai.com/api/docs/guides/steering)
   can continue the response automatically. When Terra has requested a
   desktop action, the server can hold the update until the result arrives.
2. **While acting**, new words and frames still arrive. A slower action
   can overlap a separate provisional decision. The proposed step has no
   authority to act until the previous batch succeeds. Typing and keypresses
   always require a decision with the actual results.
3. **After acting**, the next input usually contains the tool result, just
   the additional words, and a new image if the screen changed. A first
   action can also wait for a loading page and resume when it appears.
   A failed lookup can trigger a fresh look. Added words and pauses never
   cancel anything. “Scratch that” or a rewritten target can cancel pending work. Completed input cannot be undone automatically.
4. **At speech end**, the final words and the last action result can arrive
   in either order. Omadive waits for both and asks Terra to finish the
   remaining work. If the user goes on after a pause, the new words join the
   same request and nothing in progress stops. A typed request replaces it.

## Measured example

Three short trials used the same [AI-generated recording](../tools/waylandbench/testdata/browser.opus)
and live OpenAI transcription and Terra inference. The clock includes
150 ms of leading silence. A private display simulated browser launch
and navigation. The page was a local inbox. Chromium verified the click
and visible draft. No personal inbox or microphone was used and no email
was sent. The test ends once a draft is visible or speech ends.

| Elapsed from playback | Starting checkout | First socket version | Last live trial |
|---|---:|---:|---:|
| “Open a new browser” available | 1.875 s | 1.770 s | 1.995 s |
| Window requested | 3.780 s | 3.216 s | 3.259 s |
| “My email” available | 2.852 s | 2.952 s | 2.947 s |
| Test inbox visible | 5.901 s | 4.687 s | 4.346 s |
| Compose requested | 7.208 s | 6.049 s | 5.227 s |
| Draft visible during speech | Missed | 6.490 s | 5.677 s |

The first trial reached the speech boundary at 7.597 s during target
lookup. In the last trial, the screen showing the inbox reached the
agent at 4.384 s. The three model decisions took 1.264 s, 1.019 s
and 0.843 s. The first two accepted a steering update. “John Doe”
arrived at 5.403 s during the click lookup. The final click and visible
draft took 450 ms from the tool call. The live test did not type a recipient.

Each column is a single run. Speech pacing, network delays, inference
time and actual application launch and load times vary. These measurements
do not establish a typical latency or a comparison with Skydive. OpenAI
describes [direct audio and continuous video in Skydive](https://openai.com/index/meet-skydive/).
The [public Terra interface](https://developers.openai.com/api/docs/models/gpt-6.1-terra)
accepts text and images, so caption latency precedes the first decision.

## Reproducing the checks

The commands below use local servers and scripted model output. The
[private desktop suite](../tools/waylandbench/README.md) also needs Sway,
Chromium, grim, Tesseract with English data and wtype.

```sh
go test -race -count=1 ./internal/agent ./internal/stream ./internal/daemon
OMADIVE_WAYLAND_BENCH=1s go test -v -count=1 -run '^TestWaylandInbox$' ./tools/waylandbench
```

The daemon test holds a write in progress and requires more microphone
audio and a second model request before releasing it. The notebook test
holds the result of an actual Rename click on a private display while the
agent receives more audio, a new title and a changed screen. The inbox
test checks that trusted text input lands in the recipient field during
simulated speech. The [live trial](../tools/waylandbench/README.md#optional-live-openai-inbox-trial)
is a separate billable opt-in. See [architecture](ARCHITECTURE.md#openai-actions-during-speech)
for protocol details and [timing logs](../README.md#diagnosing-a-task)
for local measurements.
