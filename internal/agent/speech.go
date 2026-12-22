package agent

import (
	"context"
	"errors"
	"fmt"
	"net/url"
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
	lastVisual         time.Time
	clicks             clickHistory
	handoffPending     atomic.Bool
	invalidLive        atomic.Uint64 // superseded through this revision
	changedSinceSpeech bool
	expectedSite       string
	navigation         Action
	origin             *hypr.Window
	browserWindow      *hypr.Window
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
	turn, revision             uint64
	dirty, follow, unavailable bool
	ready                      <-chan time.Time
	frame                      *sentFrame
}

func (r *streamRun) beginSpeech(id string, turn uint64) {
	if _, ok := r.Session.(stream.SpeechFinalizer); !ok {
		return
	}
	if state, ok := r.Session.(interface{ LiveTranscription() bool }); ok && !state.LiveTranscription() {
		return
	}
	_, live := r.Session.(stream.LiveResponder)
	r.speech = &speechTurn{id: id, turn: turn, unavailable: !live}
}

func (t *speechTurn) partial(text string) bool {
	text = strings.TrimSpace(text)
	if IsStop(text) {
		return true
	}
	if text == "" || text == t.text || t.committed != "" {
		return false
	}
	initial := t.text == ""
	t.text, t.dirty = text, true
	// Batch a burst of token deltas. This timer never slides forward
	// with new speech. Continuous speech must not starve a request.
	if t.ready == nil && t.revision == 0 {
		interval := 80 * time.Millisecond
		if initial {
			// The first ASR packet often contains just a partial syllable.
			// Group its immediate burst into one useful first observation.
			interval = 220 * time.Millisecond
		}
		t.ready = time.After(interval)
	}
	return false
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
	if t.unavailable || (!t.dirty && !t.follow) || r.last.Load() == nil || (r.MaxSteps > 0 && r.steps >= r.MaxSteps) {
		return nil
	}
	if t.ready != nil {
		return t.ready
	}
	r.revision++
	t.revision, t.frame, t.sent = r.revision, r.last.Load(), t.text
	t.dirty, t.follow = false, false
	req := stream.LiveRequest{Revision: t.revision, Turn: t.turn, ID: t.id, Text: t.text}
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
		t.unavailable = true // release or a new turn won the race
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
		// URL loaders are interchangeable once the browser is in focus.
		// A request for a fresh window is distinct even at the same URL.
		if a.Op == "browser_new_window" {
			return "new window " + u.String()
		}
		return "navigate " + u.String()
	case "launch":
		return "app " + normalize(a.App)
	case "type":
		return fmt.Sprintf("type %t %s", a.Submit, a.Text)
	case "key":
		return "key " + strings.ToLower(a.Keys)
	case "shell", "omarchy":
		return a.Op + " " + a.Command
	}
	return ""
}

// Suppress an immediate retry of a side effect on the identical live
// instruction. Allow a new request to repeat it and allow sequences of
// navigation keys (e.g. Tab) that intentionally repeat.
func (d *desktopRequest) repeatedLive(a Action, text string, revision uint64) bool {
	if len(d.progress) == 0 || d.lastInstruction != text || d.lastRevision == revision {
		return false
	}
	switch a.Op {
	case "type", "browser_new_window", "launch", "open_url", "browser_navigate", "omarchy", "shell":
	case "key":
		if !strings.EqualFold(a.Keys, "Return") && !strings.EqualFold(a.Keys, "Enter") {
			return false
		}
	default:
		return false
	}
	key := actionIdentity(a)
	return key != "" && key == actionIdentity(d.progress[len(d.progress)-1])
}

// Guard the transition from partial text to complete audio only. The same
// action can be intentional later, e.g. Tab in two successive form fields.
func (d *desktopRequest) alreadyPerformed(a Action) bool {
	if d.changedSinceSpeech {
		return false
	}
	key := actionIdentity(a)
	if key == "" {
		return false
	}
	for _, done := range d.progress {
		if done.Op == "browser_new_window" && (a.Op == "open_url" || a.Op == "browser_navigate") {
			// The URL was loaded as part of the launch. Reloading it
			// would discard any edits made during the same utterance.
			done.Op = "browser_navigate"
		}
		if key == actionIdentity(done) {
			return true
		}
	}
	return false
}
