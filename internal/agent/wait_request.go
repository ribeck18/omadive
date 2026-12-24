package agent

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The fast loop only waits for as long as the user asked. requestedWait finds
// those words: a waiting instruction followed directly by a duration. A
// duration alone ("the 10 minute video", "type meet in 30 minutes") is not a
// request to wait.

var waitWords = regexp.MustCompile(`\d+(?:\.\d+)?|\.\d+|\p{L}+|[.,;:!?]`)

var (
	waitFillers = map[string]bool{"for": true, "about": true, "around": true, "roughly": true, "another": true, "just": true, "only": true}
	// A duration that follows "in" or "after" counts only where a clause begins.
	waitClauseStart = map[string]bool{"": true, ",": true, ".": true, ";": true, "!": true, "?": true, "then": true, "and": true, "so": true}
	waitOnes        = map[string]float64{"one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8, "nine": 9,
		"ten": 10, "eleven": 11, "twelve": 12, "thirteen": 13, "fourteen": 14, "fifteen": 15, "sixteen": 16, "seventeen": 17, "eighteen": 18, "nineteen": 19,
		"twenty": 20, "thirty": 30, "forty": 40, "fifty": 50, "sixty": 60, "seventy": 70, "eighty": 80, "ninety": 90}
	waitUnits = map[string]time.Duration{
		"ms": time.Millisecond, "msec": time.Millisecond, "msecs": time.Millisecond, "millisecond": time.Millisecond, "milliseconds": time.Millisecond,
		"s": time.Second, "sec": time.Second, "secs": time.Second, "second": time.Second, "seconds": time.Second,
		"m": time.Minute, "min": time.Minute, "mins": time.Minute, "minute": time.Minute, "minutes": time.Minute,
		"h": time.Hour, "hr": time.Hour, "hrs": time.Hour, "hour": time.Hour, "hours": time.Hour,
	}
)

// requestedWait is the total time the user asked to wait, zero if they asked
// for none. Vague amounts count as a couple (2) and a few (3).
func requestedWait(text string) time.Duration {
	t := waitWords.FindAllString(strings.ToLower(text), -1)
	var total time.Duration
	for i := 0; i < len(t); i++ {
		from, ok := waitInstruction(t, i)
		if !ok {
			continue
		}
		for from < len(t) && waitFillers[t[from]] {
			from++
		}
		d, next, ok := scanDuration(t, from)
		if !ok {
			continue
		}
		total += d
		i = next - 1
	}
	return min(total, maxTimeWait)
}

func requestsDuration(text string) bool { return requestedWait(text) > 0 }

// waitInstruction reports whether a waiting instruction starts at t[i] and
// where the words after it begin.
func waitInstruction(t []string, i int) (int, bool) {
	switch t[i] {
	case "wait", "pause", "sleep", "delay":
		return i + 1, true
	case "hold", "hang":
		if i+1 < len(t) && t[i+1] == "on" {
			return i + 2, true
		}
	case "give":
		if i+1 < len(t) && t[i+1] == "it" {
			return i + 2, true
		}
	case "in", "after":
		if i == 0 || waitClauseStart[t[i-1]] {
			return i + 1, true
		}
	}
	return 0, false
}

// scanDuration reads "10 seconds", "ten more seconds" or "a minute and 30
// seconds" at t[i].
func scanDuration(t []string, i int) (time.Duration, int, bool) {
	total, next, ok := scanAmount(t, i, true)
	if !ok {
		return 0, i, false
	}
	for {
		from := next
		if from < len(t) && t[from] == "and" {
			from++
		}
		d, n, ok := scanAmount(t, from, false)
		if !ok {
			return total, next, true
		}
		total, next = total+d, n
	}
}

// scanAmount reads one quantity and its unit. An article such as "a minute"
// is only a quantity where articles is set.
func scanAmount(t []string, i int, articles bool) (time.Duration, int, bool) {
	q, j, ok := scanQuantity(t, i, articles)
	if !ok {
		return 0, i, false
	}
	if j < len(t) && t[j] == "more" {
		j++
	}
	if j >= len(t) {
		return 0, i, false
	}
	unit, ok := waitUnits[t[j]]
	if !ok || q <= 0 {
		return 0, i, false
	}
	return time.Duration(q * float64(unit)), j + 1, true
}

func scanQuantity(t []string, i int, articles bool) (float64, int, bool) {
	if i >= len(t) {
		return 0, i, false
	}
	w := t[i]
	if n, err := strconv.ParseFloat(w, 64); err == nil {
		return n, i + 1, true
	}
	skip := func(j int, words ...string) int {
		for _, x := range words {
			if j < len(t) && t[j] == x {
				j++
			}
		}
		return j
	}
	switch w {
	case "half", "quarter":
		q := 0.5
		if w == "quarter" {
			q = 0.25
		}
		j := i + 1
		if w == "quarter" {
			j = skip(j, "of")
		}
		return q, skip(j, "a", "an"), articles
	case "couple":
		return 2, skip(i+1, "of"), true
	case "few":
		return 3, i + 1, true
	case "a", "an":
		if i+1 < len(t) {
			switch t[i+1] {
			case "couple":
				return 2, skip(i+2, "of"), true
			case "few":
				return 3, i + 2, true
			case "half":
				return 0.5, i + 2, true
			}
		}
		return 1, i + 1, articles
	}
	var total, cur float64
	j := i
loop:
	for ; j < len(t); j++ {
		switch v, ok := waitOnes[t[j]]; {
		case ok:
			cur += v
		case t[j] == "hundred":
			cur = max(cur, 1) * 100
		default:
			break loop
		}
	}
	if j == i {
		return 0, i, false
	}
	total = cur
	if j+2 < len(t) && t[j] == "and" && t[j+1] == "a" && t[j+2] == "half" {
		total += 0.5
		j += 3
	}
	return total, j, true
}

// holdRequested runs a fast-loop timed wait within what the user asked for:
// never longer than that, and not again once it has been spent, so that one
// instruction cannot wait twice. A wait that is cut short leaves the rest for
// a later call. Other waits go straight to hold.
func (r *streamRun) holdRequested(j *streamJob, w screenWait) string {
	if !r.fastLoop() || w.mode != "time" || j.waitBudget <= 0 {
		return r.hold(j, w)
	}
	left := j.waitBudget - time.Duration(j.request.waitSpent.Load())
	if left <= 0 {
		return "Already waited " + seconds(j.waitBudget) + " as asked. Do not wait again."
	}
	w.max = min(w.max, left)
	out := r.hold(j, w)
	t := j.timing.Wait
	if t == nil {
		return out
	}
	j.request.waitSpent.Add(int64(t.Took))
	if t.Ended == waitSpeech || t.Ended == waitCancelled {
		out += " " + seconds(max(0, w.max-t.Took)) + " of the " + seconds(w.max) + " wait remained."
	}
	return out
}
