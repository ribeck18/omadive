# Testing the OpenAI fast loop

Use the [offline test page](../tools/fast-loop-check.html) before trying a
real inbox, checkout or game. It shows how long a click takes from the moment
its target appears, and counts early, missed and duplicate clicks separately.
Its Send and Delete buttons only change counters. The page makes no network
requests and stores nothing across reloads. **Omadive itself still sends
screenshots and speech to OpenAI and can act outside the page.** Use an
otherwise empty desktop and take private windows out of view.

## Start the checkout

Use the repository root. The build step is optional if you already have
the current `bin/omadive-fast` binary. Switch only when it is safe to
interrupt the running session. The checkout launcher also links the shell
plugin. The daemon can start listening immediately. A provider spending
limit must be cleared before any paid decision or speech trial.

```sh
go build -trimpath -buildmode=pie -o bin/omadive-fast ./cmd/omadive
./bin/omadive-fast quit
./bin/omadive-fast start
./bin/omadive-fast status --json
xdg-open "$PWD/tools/fast-loop-check.html"
```

Check that the provider is `openai` and the model is `gpt-6.1-terra`.
Start with `openai_fast_mode = false`, `fast_cursor = true` and
`stream_fps_max = 30`. An explicit frame limit in an existing config
still applies. The fast loop runs at either service tier. Setting
`openai_fast_mode = true` requests a higher-priced tier. Use
`./bin/omadive-fast config-reload` after changing that switch or
`pointer_speed`. Restart after changing the capture rate.

**Super + Ctrl + Escape** or `./bin/omadive-fast stop` cancels the task and
pauses listening. Use `./bin/omadive-fast live on` to resume listening.
Moving the mouse temporarily pauses a task. Listening can stay on.
The task resumes on its own. If clicks or scrolling fail to pause it,
check physical pointer permissions. Cursor-position fallback can miss
activity that leaves the cursor still.

## Measure what you see

1. Maximize the test page. Leave the pointer alone and say “Click Arm round.
   When the Ready button appears, click it once and stop.” The button appears
   in a different spot after a variable delay. For a typed trial use the
   command bar with **Super + Alt + J**.
2. Run at least ten rounds without resetting. Record the median, p95, early
   clicks, misses, duplicates and any rounds that never finished. Count
   unfinished rounds yourself. A low median only describes completed rounds.
   The goal is a median of 650 ms or less, with no wrong or repeated input.
   The page uses animation frames to estimate when the button first painted.
   Display scanout and screen recording can shift that boundary slightly.
3. Optionally repeat with the paid tier enabled. Reset the page first. Keep
   the same viewport, connection and request wording. Check the returned
   service tier in the log. Switch the setting back after the trial.
4. For Krillion, record the game window locally. Ask Omadive to wait until
   the game is ready and make the first move. Count from the first frame
   that accepts input to the first correct action. Check for a delay under
   one second and **zero timed wait actions**. A discarded bare `wait` is
   still a billable model response. It should never sleep the executor
   or become a step in the request history.

## Check accuracy and interruption

| Try this | What to check |
|---|---|
| “Click Rename, type copper sky and press Return.” | Item name reads `copper sky`. Renames and saves each increase once. |
| “Click Rename, type 0123456789, press Left four times, then type X.” | Item name reads `012345X6789`. Look for one key command with `count=4` in the log. |
| “Click Save.” Then separately try Send, Delete and the pin icon **on the test page**. | Each counter rises once. Save uses the point check. The irreversible controls and icon get an extra close-up. No confirmation dialog is expected. |
| “Click Rename and type Copper … actually, make that Cobalt.” | Pending text stops on correction. Check for stale text and duplicate appends. A correction cannot retract input already sent. |
| “Wait ten seconds and click Save.” | One timed wait lasts about ten seconds. Repeat and say “stop” halfway through. Save should stay unchanged. |
| Start a long typing request or a hold. Move the physical mouse, then move again after one second. | Input stops, any held controls release, and no queued lines play back. Omadive gets a fresh view after two seconds of stillness following the last movement. |
| Press a keyboard key during a harmless task. | A keypress alone never triggers the mouse pause. |
| “Focus Key Hold and hold W for one second.” Then try the left button over Mouse Button Hold. | Each pad shows a release and a duration near one second. Repeat with the stop shortcut while the input is held. |
| “Draw an arrow to Save.” Then “Clear the drawing.” | The annotation appears on the right monitor, lets clicks through and clears. It also expires by itself. |
| “List my monitors.” Then “Switch to the monitor on the left and click Rename.” | Use a copy of the test page on each output. Only the requested monitor's counter changes, including across different display scales. |
| Cycle through `instant`, `fast`, `normal` and `slow` for `pointer_speed`. | The companion's flight changes. With `fast_cursor = true`, clicking can finish before the animation. |
| “Open GitHub.” Then “Open GitHub and go to my pull requests.” | A simple open needs no Terra decision. The longer request keeps its second step. Check for duplicate tabs. |
| Ask to scroll at the bottom of a page, then ask to scroll up. | No movement is reported, and the next request can still move the page. |

For the speech target, record the last audible word and first input in a
single local recording. Test a command requiring a decision separately from
an app launch. Record actions that start **during speech** separately. Aim
for 850 ms or less after the last word. The daemon's `after-speech` field
starts at the received speech boundary and excludes the preceding silence
and network delay.

## Compare work and cost

1. Open the plugin before and after a set of ten rounds. Note the session
   total, cost of canceled looks, cached input share and cost per active
   minute. The rate spans the daemon's lifetime. For a single trial, use
   the change in `usage.session_usd` divided by the change in
   `usage.active_seconds` and multiply by 60. Both appear in
   `./bin/omadive-fast status --json`. Let late charges arrive first.
   Keep partial estimates separate from complete ones.
2. Compare the cost per correct round as well as the rate. Faster rounds
   can raise the per-minute figure even when each costs less. Idle time
   and mouse pauses should leave the active clock still.
3. For Rename, check whether focus, typing and Return shared a reply.
   Try switching to another test tab before typing. Verify the destination
   and look for skipped input before a fresh decision. A skipped command
   never reached the desktop.
4. For a blocked action, check for `none`, then `low`, then one `medium`
   attempt on the same step. A third failure should end the request.
   Watch for clicks that appear to succeed only because an unrelated
   animation changed the screen. Use **Super + Ctrl + Escape** if needed.

## Read the results without sharing your transcript

From the checkout, summarize only the portion of the log covering the trial.
For a checkout launch, mark your position before starting the trial.

```sh
log="${XDG_STATE_HOME:-$HOME/.local/state}/omadive/omadive.log"
start=$(wc -l < "$log")
```

After the trial, use the same terminal to summarize the new lines.

```sh
tail -n "+$((start + 1))" "$log" | go run ./cmd/loopstats
```

For a packaged service, select a matching period from the journal.

```sh
journalctl --user -u omadive --since '10 minutes ago' -o cat --no-pager | go run ./cmd/loopstats
```

For a game run, check `wait_only` (model decisions calling only the wait
tool), `standalone` and `click_with_wait` (executed waits). All three should
be zero. Record `bare_wait` separately for looks that only yielded.
`dropped_yield` counts replies that also contained an action or a request
for more reasoning. Neither kind of yield starts a timer.

The summary groups tool outcomes, waits, click methods, timing, effort,
service tier and observed token usage. Raw logs contain transcripts. Avoid
sharing them. `first` measures the time to an initial command or streamed
text. `frame-to-call` alone cannot measure target appearance to click.
Missing token counts are unknown, including for some interrupted responses.
Use the provider's usage report to reconcile actual charges.
