package stream

import (
	"context"
	"regexp"
	"strings"
)

// Tool results mix two kinds of text. Data is whatever the action produced:
// shell output, page elements, script values, clipboard contents. It comes from
// the machine or the web, so it can say anything and must never steer the loop.
// Control is what the executor itself says about a step, in the fixed words
// below. Only an exact control text may drop a batch tail, raise the effort or
// stop the request, so data that merely quotes one of them is only data.
const (
	// ResultAlreadyPerformed and ResultAlreadyTyped answer a replayed call.
	ResultAlreadyPerformed = "Already performed. Continue from the current screen."
	ResultAlreadyTyped     = "Already performed during this utterance. Continue from the current screen. Do not repeat."

	// ResultScrollUnmoved starts the answer to a scroll that moved nothing.
	ResultScrollUnmoved = "Scrolled, but nothing on screen moved."
)

// Why the executor cut a step short without it having failed. These are the
// texts of its errors, so the "ERROR: " result carrying one is recognizable.
const (
	CutSpeechChanged = "speech changed or transcription interrupted. Use the latest instruction"
	CutPaused        = "paused while the user moved the pointer"
	CutSuperseded    = "action superseded by a newer update or pause"
	CutBatchFailed   = "skipped after earlier action failed or was cancelled. Inspect the screen and try another approach"
	CutMonitor       = "skipped after switching monitors. Inspect the new display before continuing"
	CutContext       = "skipped after switching or submitting. Continue from the current screen"
	CutNoEffect      = "skipped because the preceding action had no visible effect. Inspect the current screen and try another approach"
)

var (
	executorLimit = regexp.MustCompile(`^ERROR: stopped after \d+ actions$`)
	cutTexts      = []string{
		CutSpeechChanged, CutPaused, CutSuperseded, CutBatchFailed, CutMonitor, CutContext, CutNoEffect,
		context.Canceled.Error(),
	}
)

// isNoEffectResult reports whether the executor said the step changed nothing:
// a scroll that did not move the screen, or a call it had already carried out.
func isNoEffectResult(name, result string) bool {
	switch result {
	case ResultAlreadyPerformed, ResultAlreadyTyped:
		return true
	}
	return name == "scroll" && strings.HasPrefix(result, ResultScrollUnmoved)
}

// isExecutorStopError reports whether the executor ended the request, either
// at the step limit or because the user has to speak first.
func isExecutorStopError(result string) bool {
	return executorLimit.MatchString(result) || result == "ERROR: wait for a user request"
}

// isCutResult reports whether an error result only says the step was cut short
// by a correction, a pause, a cancellation or an earlier step. Nothing was
// tried and found wanting, so it is no reason to think harder.
func isCutResult(result string) bool {
	text, ok := strings.CutPrefix(result, "ERROR: ")
	if !ok {
		return false
	}
	for _, cut := range cutTexts {
		// A typed text that stopped partway wraps the cause after a colon.
		if text == cut || strings.HasSuffix(text, ": "+cut) {
			return true
		}
	}
	return false
}
