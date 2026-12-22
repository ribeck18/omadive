package agent

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/stream"
)

// One request spans the rolling transcript and the committed audio. The
// executor owns the action history. The model receives the actual calls and
// their results in its conversation, including actions that failed.
type desktopRequest struct {
	ctx                context.Context
	cancel             context.CancelFunc
	progress           []Action
	lastInstruction    string
	lastRevision       uint64
	failures           int
	handoffPending     atomic.Bool
	invalidLive        atomic.Uint64 // superseded through this revision
	changedSinceSpeech bool
	completed          bool
	recoveryPending    bool   // give a missed target one recheck before accepting completion
	destination        Action // last successful launch until a window or tab change
	expectedSite       string
	navigation         Action
	origin             *hypr.Window
	browserWindow      *hypr.Window
	browserTab         tabSelection
}

func newDesktopRequest(parent context.Context) *desktopRequest {
	ctx, cancel := context.WithCancel(parent)
	return &desktopRequest{ctx: ctx, cancel: cancel}
}

// Only dispatch mutates a speechTurn. At most one model response is in
// flight. Microphone and frame writes continue throughout inference and
// execution, with the latest cumulative caption replacing older captions.
type speechTurn struct {
	id, text, sent, committed  string
	revision                   uint64
	dirty, follow, unavailable bool
	ready                      <-chan time.Time // only back off if the provider explicitly reports busy
	frame                      *sentFrame
}

func (r *streamRun) beginSpeech(id string) {
	if _, ok := r.Session.(stream.SpeechFinalizer); !ok {
		return
	}
	if state, ok := r.Session.(interface{ LiveTranscription() bool }); ok && !state.LiveTranscription() {
		return
	}
	_, live := r.Session.(stream.LiveResponder)
	r.speech = &speechTurn{id: id, unavailable: !live}
}

func (t *speechTurn) partial(text string) {
	text = strings.TrimSpace(text)
	if text == "" || text == t.text || t.committed != "" {
		return
	}
	// "Stop" can be the first word of "stop the music". Leave it to
	// the final transcript to distinguish an isolated cancellation.
	if IsStop(text) {
		t.text, t.dirty = "", false
		return
	}
	// Dispatch the first words immediately. While a response is in flight,
	// overwrite the pending caption so the next turn gets all new words.
	t.text, t.dirty = text, true
}

type planRequest struct {
	ctx  context.Context
	live stream.LiveRequest
}

type planFailure struct {
	revision uint64
	err      error
}

// advanceSpeech runs before each dispatch select. After an action, keep
// working from its result and updated pixels even with no new words. A
// live done/reply yields until the instruction changes. Neither ends input.
func (r *streamRun) advanceSpeech(pending int) <-chan time.Time {
	t := r.speech
	if t == nil || pending != 0 || t.revision != 0 {
		return nil
	}
	if t.committed != "" {
		// All tool outputs have been written, so the final continuation
		// sees the complete conversation and cannot overtake an action.
		select {
		case r.jobs <- &streamJob{request: r.request, ctx: r.request.ctx, finalize: t.committed}:
		case <-r.request.ctx.Done():
			return nil
		}
		r.speech = nil
		return nil
	}
	if t.unavailable || t.text == "" || (!t.dirty && !t.follow) || r.last.Load() == nil || (r.MaxSteps > 0 && r.steps >= r.MaxSteps) {
		return nil
	}
	if t.ready != nil {
		return t.ready
	}
	r.revision++
	t.revision, t.frame, t.sent = r.revision, r.last.Load(), t.text
	t.dirty, t.follow = false, false
	req := stream.LiveRequest{Revision: t.revision, ID: t.id, Text: t.text}
	// Replace a queued write belonging to a superseded speech turn.
	select {
	case <-r.plans:
	default:
	}
	r.plans <- planRequest{r.request.ctx, req}
	return nil
}

// Focus lookup and writes must never block dispatch of a cancellation.
// Events for an accepted request arrive on the ordinary session channel.
func (r *streamRun) plan(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case p := <-r.plans:
			if p.ctx.Err() != nil {
				continue
			}
			if w, err := r.window(); err == nil && w != nil {
				p.live.Focus = w.Class + " — " + clip(w.Title, 512)
			}
			if err := r.Session.(stream.LiveResponder).RespondLive(p.ctx, p.live); err != nil {
				select {
				case r.failures <- planFailure{p.live.Revision, err}:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
	}
}

func (r *streamRun) planFailed(p planFailure) error {
	t := r.speech
	if t == nil || t.revision != p.revision {
		return nil
	}
	t.revision = 0
	switch {
	case errors.Is(p.err, stream.ErrLiveBusy):
		t.dirty, t.ready = true, time.After(20*time.Millisecond)
	case errors.Is(p.err, stream.ErrLiveStale):
		t.unavailable = true // speech ended or a new turn won the race
	default:
		return p.err
	}
	return nil
}

func (r *streamRun) handoff(ctx context.Context, j *streamJob) error {
	d := j.request
	var progress string
	if len(d.progress) > 0 || d.failures > 0 {
		progress = fmt.Sprintf("%d live actions succeeded, %d failed. See preceding calls and results.", len(d.progress), d.failures)
	}
	d.handoffPending.Store(false)
	return r.Session.(stream.SpeechFinalizer).FinalizeSpeech(ctx, j.finalize, progress)
}

func actionIdentity(a Action) string {
	switch a.Op {
	case "click":
		if a.Label != "" {
			return "label " + strings.ToLower(strings.Join(strings.Fields(a.Label), " "))
		}
		if a.Icon != "" {
			return "icon " + strings.ToLower(strings.Join(strings.Fields(a.Icon), " "))
		}
	case "browser_navigate", "browser_new_window", "open_url":
		if a.Op == "browser_new_window" && a.URL == "" {
			return a.Op
		}
		target, err := normalizeURL(a.URL)
		if err != nil {
			return ""
		}
		u, err := url.Parse(target)
		if err != nil {
			return ""
		}
		u.Host = strings.ToLower(u.Host)
		if u.Path == "/" {
			u.Path = ""
		}
		return "navigate " + u.String()
	case "launch":
		return "app " + normalize(a.App)
	case "type":
		return fmt.Sprintf("type %t %s", a.Submit, a.Text)
	case "key":
		if strings.EqualFold(a.Keys, "Enter") {
			return "key return"
		}
		return "key " + strings.ToLower(a.Keys)
	case "shell", "omarchy":
		return a.Op + " " + a.Command
	}
	return ""
}

// Only successful desktop changes enter the history. A failed click or a
// read-only look at the page cannot undo an earlier launch. An explicit
// switch, another destination or a closed tab makes the old one available
// again. Keep this separate from the live action history sent at handoff.
func (d *desktopRequest) recordAction(a Action) {
	if a.Op == "browser_navigate" && d.destination.Op == "browser_new_window" {
		// Keep the fact that we created this particular window, including
		// its private mode, when later words supply its destination.
		d.destination.URL = a.URL
	} else if navigationAction(a) {
		d.destination = a
	} else if switchesWindow(a) || switchesTab(a) {
		d.forgetDestination()
	}
	if !d.changedSinceSpeech {
		d.progress = append(d.progress, a)
	}
}

func (d *desktopRequest) forgetDestination() {
	d.destination = Action{}
}

// "Open a new window ... at example.org" can produce two new_window
// requests. Fill the blank window that was just opened for this request.
func (d *desktopRequest) continueBrowser(a Action) Action {
	if a.Op != "browser_new_window" || a.URL == "" {
		return a
	}
	prev := d.destination
	if prev.Op == "browser_new_window" && prev.privateBrowser == a.privateBrowser &&
		(prev.URL == "" || prev.URL == "about:blank") {
		a.Op = "browser_navigate"
	}
	return a
}

func (d *desktopRequest) repeatedDestination(a Action) bool {
	prev := d.destination
	if prev.Op == "" || a.Op == "browser_new_window" && prev.privateBrowser != a.privateBrowser {
		return false
	}
	// A fresh window already opened at the destination also satisfies a
	// stale open-window action which arrived without the URL.
	if a.Op == "browser_new_window" && a.URL == "" && prev.Op == a.Op {
		return true
	}
	key := actionIdentity(a)
	return key != "" && key == actionIdentity(prev)
}

// Only count a repeat direction in a new clause added since the successful
// action. "Don't repeat" or an earlier "again" cannot authorize another
// copy on every live revision.
var repeatInstruction = regexp.MustCompile(`(?i)(?:^|\b(?:and|then|now|please)\s+|[,.!?—]\s*)(?:repeat|again|twice|once more|one more time|do (?:it|that) again)\b`)

func asksToRepeat(previous, current string) bool {
	if previous == "" || len(current) <= len(previous) || !strings.EqualFold(previous, current[:len(previous)]) {
		return false
	}
	return repeatInstruction.MatchString(strings.TrimLeft(current[len(previous):], " \t\n.,!?—-"))
}

func sameEffect(a, previous Action) bool {
	key := actionIdentity(a)
	if key == "key return" && previous.Op == "type" && strings.HasSuffix(previous.Text, "\n") {
		return true // submit:true appends the Return to the typed text
	}
	return key != "" && key == actionIdentity(previous)
}

// A caption can keep growing while the model proposes the same action.
// Ordered repeats in a single response and an explicit request to repeat
// a prior effect are distinct from replay across live revisions.
func (d *desktopRequest) repeatedLive(a Action, text string, revision uint64) bool {
	if len(d.progress) == 0 {
		return false
	}
	if navigationAction(a) {
		return d.repeatedDestination(a)
	}
	if d.lastRevision == revision {
		return false
	}
	switch a.Op {
	case "type", "omarchy", "shell":
	case "key":
		if !strings.EqualFold(a.Keys, "Return") && !strings.EqualFold(a.Keys, "Enter") {
			return false
		}
	default:
		return false
	}
	return sameEffect(a, d.progress[len(d.progress)-1]) && !asksToRepeat(d.lastInstruction, text)
}

// Guard the transition from partial text to complete audio only. The same
// action can be intentional later, e.g. Tab in two successive form fields.
func (d *desktopRequest) alreadyPerformed(a Action) bool {
	if navigationAction(a) {
		return d.repeatedDestination(a)
	}
	if d.changedSinceSpeech || a.Op == "key" && (switchesTab(a) || switchesWindow(a)) {
		return false
	}
	for _, done := range slices.Backward(d.progress) {
		if sameEffect(a, done) {
			return true
		}
		// A label or typed value may be the same in two different tabs.
		if navigationAction(done) || switchesWindow(done) || switchesTab(done) {
			break
		}
	}
	return false
}
