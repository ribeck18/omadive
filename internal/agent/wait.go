package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ribeck18/omadive/internal/grounding"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

const (
	// A page counts as settled after this long without a visible change.
	stillFor = 400 * time.Millisecond
	waitPoll = 25 * time.Millisecond
	// A blinking text cursor changes up to three thumbnail cells. A piece
	// moving on a game board or a loading spinner changes more.
	waitCells = 4
	// Text can appear without a change the thumbnail notices, so look again
	// this often even on a still screen.
	rereadAfter = time.Second
	rereadGap   = 100 * time.Millisecond
)

// screenWait is what the model asked to wait for.
type screenWait struct {
	mode, text string
	max        time.Duration
}

// WaitTiming records one wait for the log. It never includes the words.
type WaitTiming struct {
	Mode      string
	Max, Took time.Duration
	Ended     string
}

// How a wait ended.
const (
	waitSettled     = "settled"
	waitChanged     = "changed"
	waitFound       = "found"
	waitElapsed     = "elapsed"     // time mode ran its course
	waitUnchanged   = "unchanged"   // nothing moved in the whole time
	waitMoving      = "moving"      // something never stopped moving
	waitMissing     = "missing"     // the words never appeared
	waitUnavailable = "unavailable" // text recognition is not installed
	waitSpeech      = "speech"      // the user said something new
	waitCancelled   = "cancelled"
)

// met reports whether the wait saw what it was waiting for.
func (w *WaitTiming) met() bool {
	switch w.Ended {
	case waitSettled, waitChanged, waitFound, waitElapsed:
		return true
	}
	return false
}

// blocks reports whether the actions planned behind the wait must not run.
// Settling is a matter of timing, so they go ahead even if it took too long,
// as they would have after a sleep. A named condition that never came true
// leaves them without a basis, and so does anything new from the user.
func (w *WaitTiming) blocks() bool {
	switch w.Ended {
	case waitMissing, waitUnavailable, waitSpeech, waitCancelled:
		return true
	case waitUnchanged:
		return w.Mode == "change"
	}
	return false
}

const maxTimeWait = time.Hour

func parseWait(tool, mode, text string, seconds *float64) (*screenWait, error) {
	w := &screenWait{mode: mode, text: strings.TrimSpace(text), max: stream.MaxWait}
	if w.mode == "" {
		w.mode = stream.WaitModes[0]
		if w.text != "" {
			w.mode = "text"
		}
	}
	if !slices.Contains(stream.WaitModes, w.mode) {
		return nil, fmt.Errorf("%s can wait for %s", tool, strings.Join(stream.WaitModes, ", "))
	}
	if w.mode == "text" && (!validTarget(w.text) || !grounding.Readable(w.text)) {
		return nil, fmt.Errorf("%s needs the words to wait for", tool)
	}
	if w.mode == "time" && w.text != "" {
		return nil, fmt.Errorf("%s time mode does not accept text", tool)
	}
	if seconds == nil {
		if w.mode == "time" {
			return nil, fmt.Errorf("%s needs max_seconds to wait for a time", tool)
		}
		return w, nil
	}
	if math.IsNaN(*seconds) || math.IsInf(*seconds, 0) || !(*seconds > 0) {
		return nil, fmt.Errorf("%s max_seconds must be positive", tool)
	}
	if w.mode == "time" {
		if *seconds > maxTimeWait.Seconds() {
			return nil, fmt.Errorf("%s time wait must be at most %s", tool, maxTimeWait)
		}
		d := time.Duration(math.Round(*seconds * float64(time.Second)))
		if d <= 0 {
			return nil, fmt.Errorf("%s max_seconds must be positive", tool)
		}
		if d > maxTimeWait {
			return nil, fmt.Errorf("%s time wait must be at most %s", tool, maxTimeWait)
		}
		w.max = d
		return w, nil
	}
	d := time.Duration(math.Round(min(*seconds, stream.MaxWait.Seconds()) * float64(time.Second)))
	if d <= 0 {
		return nil, fmt.Errorf("%s max_seconds must be positive", tool)
	}
	w.max = d
	return w, nil
}

var onlySleep = regexp.MustCompile(`^\s*(?:/(?:usr/)?bin/)?sleep\s+(\d+\.?\d*|\.\d+)([smh]?)\s*;?\s*$`)

// sleepWait turns a command that does nothing but sleep into a wait that can
// end as soon as the screen has settled.
func sleepWait(a Action) (Action, bool) {
	m := onlySleep.FindStringSubmatch(a.Command)
	if a.Op != "shell" || m == nil {
		return a, false
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil || n <= 0 {
		return a, false
	}
	n *= map[string]float64{"": 1, "s": 1, "m": 60, "h": 3600}[m[2]]
	limit := time.Duration(min(n, stream.MaxWait.Seconds()) * float64(time.Second))
	return Action{Op: "wait", wait: &screenWait{mode: "settled", max: limit}}, true
}

// view is a frame to compare against, with the places where Omadive itself
// was drawn at the time.
type view struct {
	shot *screen.Shot
	own  []image.Rectangle
}

// around covers the drawn pointer, its glow and the ring of a click.
func around(x, y float64) image.Rectangle {
	return image.Rect(-48, -48, 48, 48).Add(image.Pt(int(x), int(y)))
}

func (r *streamRun) ownAreas(shot *screen.Shot) []image.Rectangle {
	var own []image.Rectangle
	if r.OwnAreas != nil && shot != nil {
		own = r.OwnAreas(shot.Monitor)
	}
	if r.Hands.Pointer != nil {
		if x, y, err := r.Hands.Pointer.CursorPos(); err == nil {
			own = append(own, around(x, y))
		}
	}
	return own
}

func (r *streamRun) look() view {
	shot := r.Screen.Latest()
	return view{shot, r.ownAreas(shot)}
}

func takenAt(s *screen.Shot) time.Time {
	if s.TakenAt.IsZero() {
		return s.StartedAt
	}
	return s.TakenAt
}

// shownFrame remembers a frame sent to the model without retaining its image
// bytes. It doubles as the frame's stream.FrameSource, so a call names the
// very frame it was decided from however many have been sent since.
type shownFrame struct {
	screen.Shot // JPEG is only set on a copy from with
	key         [sha256.Size]byte
	size        int
	sent        time.Time
	seq         uint64
}

func (s *shownFrame) SameDisplay(other stream.FrameSource) bool {
	o, ok := other.(*shownFrame)
	return ok && sameFrameOutput(&s.Shot, &o.Shot)
}

// with returns the frame together with its image, or nil if jpeg isn't it.
func (s *shownFrame) with(jpeg []byte) *shownFrame {
	if s == nil || len(jpeg) == 0 || s.size != len(jpeg) || s.key != sha256.Sum256(jpeg) {
		return nil
	}
	out := *s
	out.JPEG, out.Thumb = slices.Clone(jpeg), slices.Clone(s.Thumb)
	return &out
}

// shownFrames holds the most recent ones, for sessions that only return the
// image a decision was based on.
type shownFrames struct {
	mu    sync.Mutex
	next  int
	seq   uint64
	shots [256]*shownFrame
}

func (f *shownFrames) add(s *screen.Shot) *shownFrame {
	if s == nil || len(s.JPEG) == 0 {
		return nil
	}
	small := &shownFrame{
		Shot: screen.Shot{
			Width:     s.Width,
			Height:    s.Height,
			Thumb:     slices.Clone(s.Thumb),
			Hash:      s.Hash,
			Monitor:   s.Monitor,
			StartedAt: s.StartedAt,
			TakenAt:   s.TakenAt,
		},
		key:  sha256.Sum256(s.JPEG),
		size: len(s.JPEG),
		sent: time.Now(),
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	small.seq = f.seq
	f.shots[f.next] = small
	f.next = (f.next + 1) % len(f.shots)
	return small
}

func sameFrameOutput(a, b *screen.Shot) bool {
	return a.Width == b.Width && a.Height == b.Height &&
		a.Monitor.ID == b.Monitor.ID &&
		a.Monitor.Name == b.Monitor.Name &&
		a.Monitor.Width == b.Monitor.Width &&
		a.Monitor.Height == b.Monitor.Height &&
		a.Monitor.Scale == b.Monitor.Scale &&
		a.Monitor.X == b.Monitor.X &&
		a.Monitor.Y == b.Monitor.Y &&
		a.Monitor.Transform == b.Monitor.Transform
}

// find looks a frame up by its image. The same image shown on two displays is
// ambiguous, and nothing is returned.
func (f *shownFrames) find(jpeg []byte) *shownFrame {
	if len(jpeg) == 0 {
		return nil
	}
	key := sha256.Sum256(jpeg)
	f.mu.Lock()
	defer f.mu.Unlock()
	var match *shownFrame
	for i := range f.shots {
		x := f.shots[(f.next-1-i+2*len(f.shots))%len(f.shots)]
		if x == nil || x.key != key || x.size != len(jpeg) {
			continue
		}
		if match == nil {
			match = x
			continue
		}
		if !sameFrameOutput(&match.Shot, &x.Shot) {
			return nil
		}
	}
	return match.with(jpeg)
}

// keepDisplay forgets the frames of every other display, so an image seen on
// both stops being ambiguous. This is only sound after our own switch, which
// drops the rest of its batch: anything decided later has seen the new display.
func (f *shownFrames) keepDisplay(shot *screen.Shot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, x := range f.shots {
		if x != nil && !sameFrameOutput(&x.Shot, shot) {
			f.shots[i] = nil
		}
	}
}

// spoken reports whether the user said something this job doesn't know about.
func (j *streamJob) spoken() bool {
	return j.unheard || j.request.heard.Load() != j.heard || j.superseded()
}

// motion follows the screen from a reference frame. Changes add up against
// that frame, so slow movement counts and a blinking cursor doesn't.
type motion struct {
	from    view
	since   time.Time // when the awaited action ran, zero if there was none
	seen    *screen.Shot
	changed bool
	last    time.Time
}

func (m *motion) update(r *streamRun) {
	now := r.Screen.Latest()
	if now == nil || now == m.seen {
		return
	}
	m.seen = now
	// A frame from before the action can't show its effect.
	if !m.since.IsZero() && !takenAt(now).After(m.since) {
		return
	}
	ref := m.from.shot
	own := r.ownAreas(now)
	if ref == nil || ref.Monitor != now.Monitor || screen.ChangedCells(ref, now, append(own, m.from.own...)...) >= waitCells {
		m.changed, m.last = true, takenAt(now)
		m.from = view{now, own}
	}
}

func (m *motion) still(d time.Duration) bool {
	last := m.last
	if m.since.After(last) {
		last = m.since
	}
	return time.Since(last) >= d
}

// hold waits as asked and tells the model how it went. It never fails. The
// action before it has already happened, and must not look as if it hadn't.
func (r *streamRun) hold(j *streamJob, w screenWait) string {
	from, since := j.batch.before, j.batch.acted
	if from.shot == nil {
		// Nothing ran since the decision. Deciding took a while, so compare
		// with the screen the model saw, not with the one there is now.
		from = view{j.saw, r.ownAreas(j.saw)}
	}
	start := time.Now()
	r.Screen.Kick()
	ended := r.await(j, w, &motion{from: from, since: since})
	t := &WaitTiming{Mode: w.mode, Max: w.max, Took: time.Since(start), Ended: ended}
	j.timing.Wait = t
	if t.blocks() {
		j.batch.failed = true
	}
	// A later wait in this batch starts from here, and the next decision
	// needs the frame that ended this one.
	now := r.look()
	j.batch.before, j.batch.acted = now, time.Time{}
	if now.shot != nil {
		j.batch.visualAt = takenAt(now.shot).Add(-1)
	}
	return t.report(w)
}

func (r *streamRun) await(j *streamJob, w screenWait, m *motion) string {
	ctx, cancel := context.WithCancel(j.ctx)
	defer cancel()
	start := time.Now()
	// The capture rate limits how soon a change can be seen.
	still := max(stillFor, r.FrameInterval+150*time.Millisecond)
	words := newTextWatch(r, w.text)
	for {
		switch {
		case j.spoken():
			return waitSpeech
		case ctx.Err() != nil:
			return waitCancelled
		}
		switch w.mode {
		case "settled":
			if m.update(r); m.changed && m.still(still) {
				return waitSettled
			}
		case "change":
			if m.update(r); m.changed {
				return waitChanged
			}
		case "text":
			// Right after a click the old page is still up, perhaps with
			// the same words on it. Give it a moment to react.
			if m.update(r); !m.changed && !m.still(stillFor) {
				break
			}
			switch found, err := words.look(ctx); {
			case found:
				return waitFound
			case errors.Is(err, grounding.ErrUnavailable):
				return waitUnavailable
			}
		}
		left := w.max - time.Since(start)
		if left <= 0 {
			switch {
			case w.mode == "time":
				return waitElapsed
			case w.mode == "text":
				return waitMissing
			case m.changed:
				return waitMoving
			}
			return waitUnchanged
		}
		sleepCtx(ctx, min(left, waitPoll))
	}
}

func seconds(d time.Duration) string {
	return strconv.FormatFloat(d.Round(100*time.Millisecond).Seconds(), 'f', -1, 64) + " s"
}

func (t *WaitTiming) report(w screenWait) string {
	took := seconds(t.Took)
	switch t.Ended {
	case waitSettled:
		return "The screen settled after " + took + "."
	case waitChanged:
		return "The screen changed after " + took + "."
	case waitFound:
		return fmt.Sprintf("%q appeared after %s.", w.text, took)
	case waitElapsed:
		return "Waited " + took + "."
	case waitUnchanged:
		return "Nothing changed in " + took + "."
	case waitMoving:
		return "The screen was still changing after " + took + "."
	case waitMissing:
		return fmt.Sprintf("%q did not appear in %s.", w.text, took)
	case waitUnavailable:
		return "The wait ended at once because text can't be read on this computer. Wait for settled or change instead."
	case waitSpeech:
		return "The wait stopped after " + took + " because the user said more."
	}
	return "The wait was cancelled after " + took + "."
}

// textWatch reads the screen in the background, so speech can end a wait while
// a lookup is still running. Only one lookup runs at a time.
type textWatch struct {
	r       *streamRun
	find    func(context.Context, *screen.Shot) (bool, error)
	results chan textResult
	busy    bool
	seen    *screen.Shot
	done    time.Time
}

type textResult struct {
	found bool
	err   error
}

func newTextWatch(r *streamRun, text string) *textWatch {
	if text == "" {
		return nil
	}
	t := &textWatch{r: r, results: make(chan textResult, 1)}
	if r.readText != nil {
		t.find = r.readText(text)
	} else {
		t.find = grounding.NewReader(text).Find
	}
	return t
}

func (t *textWatch) look(ctx context.Context) (bool, error) {
	if t.busy {
		select {
		case res := <-t.results:
			t.busy, t.done = false, time.Now()
			if res.found || res.err != nil {
				return res.found, res.err
			}
		default:
			return false, nil
		}
	}
	now := t.r.Screen.Latest()
	idle := time.Since(t.done)
	if now == nil || idle < rereadGap || now == t.seen && idle < rereadAfter {
		return false, nil
	}
	t.seen, t.busy = now, true
	mon := now.Monitor
	go func() { t.results <- t.read(ctx, mon) }()
	return false, nil
}

func (t *textWatch) read(ctx context.Context, mon hypr.Monitor) textResult {
	shot, err := t.r.targetFrame(ctx, mon)
	if err != nil {
		return textResult{err: err}
	}
	found, err := t.find(ctx, shot)
	return textResult{found, err}
}
