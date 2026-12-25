package stream

import (
	"slices"
	"strings"
	"time"
)

const (
	thumbW, thumbH = 128, 80 // cells of 10x10 pixels in a 1280x800 shot
	thumbNoise     = 6       // brightness differences up to this are compression noise
	caretCells     = 3       // the most a blinking text cursor changes,
	caretPeak      = 26      // and by how much, being one or two pixels wide
	loopArea       = 80      // the box around a spinner or a thin progress bar

	fastSeenFrames = 8
)

// thumbnailSource is a FrameSource that can share a thumbW x thumbH luminance
// thumbnail. Any change in frames from other sources counts as substantial.
type thumbnailSource interface{ LookThumbnail() []byte }

func thumbnail(p picture) []byte {
	if src, ok := p.source.(thumbnailSource); ok {
		if b := src.LookThumbnail(); len(b) == thumbW*thumbH {
			return b
		}
	}
	return nil
}

// frameMotion remembers which cells got both brighter and darker during a
// round. Carets and spinners do that in place. A new control, even one that
// fades in, only goes one way.
type frameMotion struct {
	last picture
	ref  []byte // brightness when the cell last changed
	dirs []byte // 1 got brighter, 2 got darker, 3 both
}

func (m *frameMotion) observe(p picture) {
	now := thumbnail(p)
	if now == nil || m.ref == nil || !p.source.SameDisplay(m.last.source) {
		*m = frameMotion{last: p}
		if now != nil {
			m.ref, m.dirs = append([]byte(nil), now...), make([]byte, len(now))
		}
		return
	}
	m.last = p
	for i, v := range now {
		switch d := int(v) - int(m.ref[i]); {
		case d > thumbNoise:
			m.dirs[i] |= 1
			m.ref[i] = v
		case d < -thumbNoise:
			m.dirs[i] |= 2
			m.ref[i] = v
		}
	}
}

// changedCells calls each for every cell that differs, and reports false if
// the pictures can't be compared this way.
func changedCells(from, to picture, each func(cell, diff int)) bool {
	a, b := thumbnail(from), thumbnail(to)
	if a == nil || b == nil || !to.source.SameDisplay(from.source) {
		return false
	}
	// The outermost cells show Omadive's own glow.
	for y := 1; y < thumbH-1; y++ {
		for i := y*thumbW + 1; i < (y+1)*thumbW-1; i++ {
			if d := max(int(a[i]), int(b[i])) - min(int(a[i]), int(b[i])); d > thumbNoise {
				each(i, d)
			}
		}
	}
	return true
}

// repeats reports whether the pictures differ only by noise or by motion
// within area cells that has already been seen going back and forth. The first
// change of any cell counts as new, however small or dim.
func (m *frameMotion) repeats(from, to picture, area int) bool {
	fresh := false
	x0, y0, x1, y1 := thumbW, thumbH, -1, -1
	ok := changedCells(from, to, func(cell, _ int) {
		fresh = fresh || m.dirs == nil || m.dirs[cell] != 3
		x, y := cell%thumbW, cell/thumbW
		x0, y0, x1, y1 = min(x0, x), min(y0, y), max(x1, x), max(y1, y)
	})
	return ok && !fresh && (x1 < 0 || (x1-x0+1)*(y1-y0+1) <= area)
}

// postActionChanged reports whether the screen shows an effect of the action
// taken in between, rather than just a blinking text cursor.
func postActionChanged(before, after picture) bool {
	if after.same(before) {
		return false
	}
	changed, peak := 0, 0
	ok := changedCells(before, after, func(_, diff int) { changed, peak = changed+1, max(peak, diff) })
	return !ok || changed > caretCells || peak > caretPeak
}

// activeLooks leaves out cancelled looks that are still unwinding.
func (r *fastRound) activeLooks() int {
	n := 0
	for c := range r.candidates {
		if c.ctx.Err() == nil {
			n++
		}
	}
	return n
}

// Under s.mu. Recovery at medium effort is slow and expensive, so nothing
// else starts until it ends.
func (r *fastRound) hasRoom() bool {
	for c := range r.candidates {
		if c.ctx.Err() == nil && c.effort == "medium" {
			return false
		}
	}
	return r.activeLooks() < fastMaxConcurrency
}

// wordingsInFlight counts looks at the same words once, so that those started
// by motion never hold back a growing request.
func (r *fastRound) wordingsInFlight() int {
	var asked []string
	for c := range r.candidates {
		if c.ctx.Err() == nil && !slices.ContainsFunc(asked, func(w string) bool { return fastWordsMatch(w, c.asked) }) {
			asked = append(asked, c.asked)
		}
	}
	return len(asked)
}

func (r *fastRound) wordsChanged() bool {
	return r.asked != r.lastLookWords && !fastWordsMatch(r.lastLookWords, r.asked)
}

type seenFrame struct {
	picture
	seq uint64 // launch sequence of the look that yielded on this frame
}

// answeredAfter reports whether a look launched after seq has already found
// nothing to do on this very picture and wording.
func (r *fastRound) answeredAfter(p picture, seq uint64) bool {
	if !fastWordsMatch(r.seenWords, r.asked) {
		return false
	}
	for _, seen := range r.seen {
		if seen.seq > seq && p.same(seen.picture) {
			return true
		}
	}
	return false
}

// answered reports whether any look at this very picture and wording has
// already found nothing to do.
func (r *fastRound) answered(p picture) bool {
	return r.answeredAfter(p, 0)
}

// covered reports whether a look at this very picture and wording is still in
// flight or has already found nothing to do. Asking again can't add anything.
func (r *fastRound) covered(p picture) bool {
	for c := range r.candidates {
		if c.ctx.Err() == nil && fastWordsMatch(c.asked, r.asked) && p.same(c.frame) {
			return true
		}
	}
	return r.answered(p)
}

// foundNothing records a look that ended in a yield.
func (r *fastRound) foundNothing(c *fastCandidate) {
	if !fastWordsMatch(c.asked, r.asked) {
		return
	}
	if !fastWordsMatch(r.seenWords, c.asked) {
		r.seen = nil
	}
	r.seenWords = c.asked
	r.seen = append(r.seen, seenFrame{picture: c.frame, seq: c.seq})
	if len(r.seen) > fastSeenFrames {
		r.seen = append([]seenFrame(nil), r.seen[1:]...)
	}
}

func (r *fastRound) unsee(p picture) {
	r.seen = slices.DeleteFunc(r.seen, func(s seenFrame) bool { return p.same(s.picture) })
}

// lookDue returns when the next look may start. New views and corrections
// only keep the usual interval. While a look is in flight, two kinds of
// change can wait for it, but never indefinitely: repeated motion, and speech
// that merely goes on when looks at several shorter wordings are already racing.
// Whatever starts then uses the newest frame and words.
func (r *fastRound) lookDue(t *desktopTurn, frame picture, active int) time.Time {
	due := r.lastLookAt.Add(fastLookInterval)
	area := loopArea
	if t.effort == fastEffortLow && active >= 2 {
		area = thumbW * thumbH // two careful looks at any constant motion are enough
	}
	if active == 0 || !frame.same(r.lastLook()) && !r.motion.repeats(r.lastLook(), frame, area) {
		return due
	}
	if !r.wordsChanged() {
		return r.lastLookAt.Add(4 * fastLookInterval) // about as long as a look takes
	}
	racing := 2
	if t.actionRounds == 0 {
		racing = 3 // the first words that make sense matter most
	}
	if r.wordingsInFlight() < racing || !speechGrew(r.lastLookWords, r.asked) {
		return due
	}
	if paused := r.wordsAt.Add(fastLookInterval); paused.After(due) {
		return paused
	}
	return due
}

// speechGrew reports whether now only continues said, possibly in the middle
// of its last word, without taking anything back.
func speechGrew(said, now string) bool {
	return (fastWordsExtend(said, now) || strings.HasPrefix(strings.ToLower(now), strings.ToLower(said))) &&
		!Retracts(said, now)
}
