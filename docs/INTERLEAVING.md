# Acting during speech

Omadive listens throughout a spoken request. It can start a clear step,
watch the screen change and consider what to do next while the speaker
continues. Only one worker can send keyboard or pointer input.

## What the model receives

Terra sees text and selected still images. The two transcription sockets
and local capture run independently. The following example shows one
possible sequence of application events.

```text
Speech                   Omadive                       Desktop
“Open GitHub”            local open                    browser launches
“…and go to”             look at loading page
“…my pull requests”      look at loaded page
                         first look returns wait
                         second look returns click     compare point, click
speech boundary          finish from live words
matching final text      keep the current decision
                         done                          release the task
```

A new caption or screen can start a competing decision before the older
one finishes. The first command wins and queued output from other
decisions is discarded. A bare `wait` leaves the task active. A single
response can run several complete lines, for example a click followed
by typing and Return. Long text starts flowing before the line ends.

The final transcript can confirm the current work or invalidate a
conflicting decision. Words added during input become part of the same
request. A correction can stop pending work but cannot retract input
that already reached the desktop. Physical pointer activity suspends
work until a fresh image is available after two seconds of stillness.
See the [fast-loop checks](FAST-LOOP.md) for hands-on tests.

## Earlier measurements with the function-call driver

These measurements predate the fast loop and describe the earlier driver.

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
