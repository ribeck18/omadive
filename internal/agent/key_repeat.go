package agent

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
)

const (
	maxKeyRepeat = 100

	// Presses without any gap can overflow the kernel's event buffer while the
	// compositor is busy, and leave no room to interrupt them.
	keyRepeatGap = 8 * time.Millisecond
)

var errKeyFocus = errors.New("could not check which window has the focus")

// checkKeyRepeat rejects counts the executor won't run. Only the fast loop
// can repeat a key.
func (r *streamRun) checkKeyRepeat(a Action) error {
	switch {
	case a.Op != "key" || a.Count == 0 || a.Count == 1:
		return nil
	case a.Count < 0 || a.Count > maxKeyRepeat:
		return fmt.Errorf("key count must be 1..%d", maxKeyRepeat)
	case !r.fastLoop():
		return errors.New("key takes no count")
	}
	return nil
}

// spent is how much of the step limit is used up. Every call counts as one step
// when it arrives. The further presses of a repeated key are added once they
// have been tried, as it can be cut short.
func (r *streamRun) spent() int {
	if r.extra == nil {
		return r.steps
	}
	return r.steps + int(r.extra.Load())
}

// restartSteps gives jobs already queued their old count to add to.
func (r *streamRun) restartSteps() { r.steps, r.extra = 0, new(atomic.Int64) }

// stepsLeft is the executor's view of the limit, for this job and its presses.
func (r *streamRun) stepsLeft(j *streamJob) int {
	if r.MaxSteps <= 0 || j.step == 0 || j.extra == nil {
		return maxKeyRepeat
	}
	return r.MaxSteps - (j.step - 1) - int(j.extra.Load())
}

// repeatKey presses a key a.Count times. Anything that would keep a separate
// key call from running also ends the repeat before its next press.
func (r *streamRun) repeatKey(j *streamJob, a Action) (string, error) {
	has := comboKeys(a.Keys)
	// Such combos can be meant to change the window, others never are.
	moves := has("super", "super_r", "alt", "alt_r")
	focused := func() (*hypr.Window, error) {
		if moves || r.FocusedWindow == nil {
			return nil, nil
		}
		w, err := r.FocusedWindow() // no window is fine, e.g. a launcher on an empty workspace
		if err != nil {
			return nil, errKeyFocus
		}
		return w, nil
	}
	home, err := focused()
	if err == nil && !moves && j.batch != nil && !j.batch.windowSet && r.FocusedWindow != nil {
		j.batch.window, j.batch.windowSet = home, true
	}
	hold := &j.request.stopHold
	ready := func() error {
		// Words can arrive during a lookup, and focus can move during a hold.
		for looked := j.presses == 0; ; looked = true {
			held := hold.held()
			r.waitStopHoldBeforeInput(j)
			if err := j.keyAborted(); err != nil || moves || looked && !held {
				return err
			}
			if now, err := focused(); err != nil {
				return err
			} else if !sameWindow(home, now) {
				return errors.New("another window took the focus")
			}
		}
	}
	left := r.stepsLeft(j)
	for j.presses < min(a.Count, left) && err == nil {
		if j.presses > 0 {
			sleepCtx(j.ctx, keyRepeatGap)
			if j.batch.trackContext(a); j.batch.unseen && blindInput(a) {
				err = errContextChanged
				break
			}
		}
		if err = ready(); err != nil {
			break
		}
		j.attempts++
		j.pressPossible = true
		if _, err = r.Hands.Exec(j.ctx, a, nil); err == nil {
			j.presses++
		} else if cause := j.keyAborted(); cause != nil {
			err = cause
		}
	}
	if j.extra != nil && j.attempts > 1 {
		j.extra.Add(int64(j.attempts - 1))
	}
	if err == nil && a.Count > left {
		// The next press would be past the limit, like a separate call.
		if err = j.keyAborted(); err == nil {
			err = fmt.Errorf("stopped after %d actions", r.MaxSteps)
			j.complete, j.terminal = true, true
			r.emit(Event{Kind: "reply", Text: err.Error()})
			return "", err
		}
	}
	if err == nil {
		return fmt.Sprintf("ok, pressed %d times", j.presses), nil
	}
	j.batch.keysFailed = true
	if j.attempts == 0 {
		return "", err
	}
	j.request.keysInterrupted(a, j.presses)
	var maybe string
	if j.attempts > j.presses {
		maybe = ", and one more may have registered"
	}
	return "", fmt.Errorf("key stopped after %d of %d presses%s. Check the screen and continue from there without repeating them: %w", j.presses, a.Count, maybe, err)
}

func (j *streamJob) keyAborted() error {
	if j.superseded() {
		return errSpeechChanged
	}
	return j.abortedErr()
}

// keysInterrupted notes how far a repeat got, and forgets what those presses
// made outdated. They stay out of the history, which would refuse the rest.
func (d *desktopRequest) keysInterrupted(a Action, presses int) {
	if a.Count = presses; presses > 0 {
		d.interrupted = append(d.interrupted, a)
	}
	if switchesWindow(a) || switchesTab(a) {
		d.forgetDestination()
	}
	d.updateFocus(a, nil)
	d.updateBrowserFocus(a, nil)
}

// replays reports whether an earlier response already did a. A repeated key may
// have been done in part, and is then cut down to what is missing.
func (d *desktopRequest) replays(j *streamJob, a *Action) bool {
	if left, known := d.keysLeft(j, *a); known {
		if left <= 0 {
			return true
		}
		a.Count = min(a.Count, left)
		return false
	}
	if j.early {
		return d.repeatedLive(*a, j.instruction, j.revision)
	}
	return d.alreadyPerformed(*a) && (navigationAction(*a) || !d.mayRepeat(j, *a))
}

// keysLeft reports how many presses are still missing when the user named a key
// and how often to press it, and an earlier response already did some of that.
// Without repeated keys, or such words, the general replay rules decide.
func (d *desktopRequest) keysLeft(j *streamJob, a Action) (left int, known bool) {
	if a.Op != "key" || d.changedSinceSpeech && len(d.interrupted) == 0 {
		return 0, false
	}
	if j.early && d.lastRevision == j.revision || !j.early && j.batch == d.provisionalBatch {
		return 0, false // ordered steps of one response
	}
	done, repeated := 0, a.Count > 1 || len(d.interrupted) > 0
	for _, prev := range slices.Concat(d.progress, d.interrupted) {
		if sameEffect(a, prev) {
			done += max(1, prev.Count)
			repeated = repeated || prev.Count > 1
		}
	}
	if done == 0 || !repeated {
		return 0, false
	}
	said := slices.DeleteFunc(plainWords(j.instruction), func(w string) bool {
		return w == "arrow" || w == "key" || w == "button" // "the right arrow key 3 times"
	})
	asked, named, rest := timesNamed(said, a)
	if !named || asked < 2 || repeatInstruction.MatchString(strings.Join(rest, " ")) {
		return 0, false
	}
	return asked - done, true
}
