package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

// ErrVoiceStop cancels this request. The daemon can immediately resume listening.
var ErrVoiceStop = fmt.Errorf("spoken stop: %w", context.Canceled)

var errBatchFailed = errors.New(stream.CutBatchFailed)

var errPreviousWindow = errors.New("previous window is still focused. Switch to the destination before typing")

var errSpeechChanged = errors.New(stream.CutSpeechChanged)

var errRecheck = errors.New("the last target was not confirmed. Inspect the current screen. If unfinished, try a different tab, shortcut or visible control. If already complete or genuinely blocked, report the result")

var (
	errPaused          = errors.New(stream.CutPaused)
	errInvalidated     = errors.New(stream.CutSuperseded)
	errMonitorChanged  = errors.New(stream.CutMonitor)
	errContextChanged  = errors.New(stream.CutContext)
	errMonitorMoved    = errors.New("screen changed monitors or is not ready")
	errNoEffect        = errors.New(stream.CutNoEffect)
	errUnrequestedWait = errors.New("timed wait or shell sleep is only allowed when the user explicitly requests a duration; do not wait for page readiness, use bare wait to yield")
)

const (
	pointerPauseQuiet     = 2 * time.Second
	resumeCaptureAttempts = 3
	resumeCaptureRetry    = 100 * time.Millisecond
)

var (
	fastOnlySleep = regexp.MustCompile(`^\s*(?:/(?:usr/)?bin/)?sleep\s+(\d+\.?\d*|\.\d+)(ms|[smh])?\s*;?\s*$`)
	fastAnySleep  = regexp.MustCompile(`(?:^|[;&|(\n])\s*(?:/(?:usr/)?bin/)?sleep(?:\s|$)`)
)

func parseFastShellSleep(cmd string) (dur time.Duration, plain, hasSleep bool) {
	if m := fastOnlySleep.FindStringSubmatch(cmd); m != nil {
		n, err := strconv.ParseFloat(m[1], 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 {
			return 0, true, true
		}
		mult := map[string]float64{"": 1, "ms": 0.001, "s": 1, "m": 60, "h": 3600}[m[2]]
		secs := n * mult
		if secs > maxTimeWait.Seconds() {
			return maxTimeWait + time.Second, true, true
		}
		d := time.Duration(math.Round(secs * float64(time.Second)))
		return d, true, true
	}
	if fastAnySleep.MatchString(cmd) {
		return 0, false, true
	}
	return 0, false, false
}

// AudioChunk contains mono 16 kHz microphone samples. The provider
// detects speech boundaries in the uninterrupted stream.
type AudioChunk struct {
	PCM []byte
}

// StreamTiming associates a call with the frame it was decided from. Where a
// provider doesn't report that, it is the last one sent when the call arrived.
type StreamTiming struct {
	ID, Name                      string
	Targeting                     string // lookup method
	Operation, Arguments, Failure string // sanitized metadata only
	Replayed                      bool
	Early                         bool // dispatched from live speech
	DuringSpeech                  bool // action began before the speech-end event
	SpeechToAction                time.Duration
	AfterSpeech                   time.Duration // from the speech-end event, zero during speech
	FrameStarted, FrameSent       time.Time
	Received, Executed            time.Time
	Wait                          *WaitTiming // the wait itself, or the one after a click
	Err                           error
}

// StreamSession drives an open provider session from a running capture stream.
// The caller owns both and closes them after Run. Callbacks may run concurrently
// and must return promptly, in particular when arming physical mouse takeback.
type StreamSession struct {
	Session         stream.Session
	Screen          screen.Stream
	Hands           *Hands
	Audio           <-chan AudioChunk
	Text            <-chan string
	Updates         <-chan string     // replacement system prompts
	FrameInterval   time.Duration     // sampler limit, used for static-screen fallback
	ResumeActive    bool              // reuse only for a resumed provider session
	MaxSteps        int               // per request, zero for unlimited
	Allow           func(Action) bool // optional further restriction, e.g. click-only benchmark
	GroundClicks    bool              // resolve labels and verify unlabeled targets before pressing
	CaptureLabel    func(context.Context, hypr.Monitor) (*screen.Shot, error)
	CapturePoint    func(context.Context, hypr.Monitor) (*screen.Shot, error)
	PointerActivity <-chan struct{}                             // physical pointer movement notifications from daemon
	OnPause         func(bool)                                  // notified when fast-loop pauses/resumes on physical pointer activity
	FreshFrame      func(context.Context) (*screen.Shot, error) // synchronous native snapshot including new output
	FocusedWindow   func() (*hypr.Window, error)
	IgnoreTarget    func(*screen.Shot, float64, float64) bool
	OwnAreas        func(hypr.Monitor) []image.Rectangle // where Omadive draws itself
	OnStream        func(stream.Event)
	OnEvent         func(Event)
	OnFrame         func(*screen.Shot)
	OnTiming        func(StreamTiming)

	// Retain the step budget and recent IDs across a resumed WebSocket.
	recent      [256]string
	next, steps int
	extra       *atomic.Int64 // presses of repeated keys beyond the first
	seenVAD     bool

	readText func(string) func(context.Context, *screen.Shot) (bool, error) // replaces text recognition in tests
}

type sentFrame struct {
	shot  *screen.Shot
	at    time.Time
	fresh bool // true when delivered from a synchronous FreshFrame snapshot
	from  *shownFrame
}

func (f *sentFrame) source() stream.FrameSource {
	if f.from == nil {
		return nil // not a nil pointer in an interface
	}
	return f.from
}

// placed reports whether the model gave a position on the frame it saw.
func (a Action) placed() bool {
	return a.X != nil || a.Y != nil || a.EndX != nil || a.EndY != nil || a.GuessX != nil || a.GuessY != nil
}

// Only the ordered executor touches this state. A failed focus operation
// must never turn the next type or Return into input for the wrong app.
type streamBatch struct {
	failed   bool
	dropErr  error // error for dropped tail lines; defaults to errBatchFailed
	visualAt time.Time
	before   view      // the screen just before the last visual action
	acted    time.Time // when that action ran

	unseen bool // focus moved somewhere the model has not seen in this response

	// Click reference state advanced across this reply's own steps.
	ref          *screen.Shot      // latest confirmed frame in this reply
	window       *hypr.Window      // focused window when this reply started acting
	windowSet    bool              // whether window was recorded
	ownVisual    bool              // an earlier in-window visual step ran since ref
	ownNonDraw   bool              // a non-draw visual step ran since ref
	ownBlocked   bool              // an earlier step may have scrolled/navigated/changed layout globally
	canvasErased bool              // an erase key (Delete/BackSpace) ran since ref
	drawn        []image.Rectangle // logical-coord bounds of draw annotations placed in this reply
	drawnClear   bool              // draw clear ran in this reply
	dragged      []image.Rectangle // logical-coord bounds of drags in this reply

	keysFailed bool // a repeated key was cut short, and the steps after it never ran

	provisional bool // dispatch only: the response began before the final transcript
}

func (b *streamBatch) dropError() error {
	if b.dropErr != nil {
		return b.dropErr
	}
	return errBatchFailed
}

type streamJob struct {
	batch                      *streamBatch
	request                    *desktopRequest
	early, replayed            bool
	revision                   uint64
	pressPossible              bool
	pressed                    time.Time // when a located click went out, after its lookup
	finalize, instruction      string
	ctx                        context.Context
	execution                  context.Context // can be cancelled independently of reporting
	invalidated                <-chan struct{} // closed by session on correction or pause
	pauseGen                   uint64          // request pause generation at arrival
	waitBudget                 time.Duration   // fast loop: how long the user asked to wait
	dropped                    atomic.Bool     // invalidated or paused before completion
	cancelled                  atomic.Bool     // cancelled by the provider; do not run or deliver a result
	frame                      []byte          // exact e.Frame bytes from the tool call event
	timing                     StreamTiming
	action                     Action
	shot                       *screen.Shot
	saw                        *screen.Shot // what the model was looking at
	heard                      uint64       // what the user had said when the call arrived
	unheard                    bool         // and that already went beyond this decision
	step                       int
	extra                      *atomic.Int64 // see streamRun.spent
	attempts, presses          int           // repeated key: presses tried, and completed
	pastLimit                  bool          // unless the steps queued before it never run
	result                     string
	visualAt                   time.Time
	more                       bool
	visual, terminal, complete bool
	ended                      bool // the action completed the words so far
	stale                      bool // decided before the newest words
	provisional                bool // decided after speech, but before its final transcript
	part                       uint64
}

type pendingJob struct {
	cancelDelivery context.CancelFunc
	cancelExec     context.CancelFunc
	job            *streamJob
	instruction    string // immutable snapshot for dispatch-side speech checks
	isTyping       bool   // immutable snapshot so dispatch never races with perform()
}

type textTurn struct {
	ordered bool
	text    string
}

type framePush struct {
	shot           *screen.Shot
	force          bool
	fresh          bool
	switchedFrom   *hypr.Monitor
	switchedCutoff time.Time
	done           chan error
}

type pauseResume struct {
	seq uint64
	err error
}

type streamRun struct {
	*StreamSession
	liveUpdater   stream.LiveUpdater
	sources       stream.FrameSourceSender // fast sessions that report the source of a call's frame
	last          atomic.Pointer[sentFrame]
	shown         shownFrames
	first         chan struct{}
	resultWake    chan struct{} // new frame or speech while waiting for pixels
	observed      chan struct{} // planner and result writer need independent wakeups
	restart       chan textTurn // typed request, ordered=true if a provider boundary follows
	pushFrame     chan framePush
	pauseResumed  chan pauseResume
	pausing       sync.Mutex   // held from stopping input until the session is paused
	typedInFlight atomic.Int32 // typed requests taken from Text but not yet handed to dispatch
	cancelling    sync.Mutex   // held while marking and cancelling a batch of provider tool calls
	plans         chan planRequest
	failures      chan planFailure
	revision      uint64
	request       *desktopRequest // dispatch owns the current pointer
	speech        *speechTurn     // dispatch only
	jobs, results chan *streamJob
	finished      chan *streamJob
	bg            sync.WaitGroup
}

func (r *streamRun) fastLoop() bool {
	if r == nil || r.StreamSession == nil || r.Session == nil {
		return false
	}
	s, ok := r.Session.(interface{ FastLoop() bool })
	return ok && s.FastLoop()
}

func (r *streamRun) setFastPaused(paused bool) {
	if !r.fastLoop() {
		return
	}
	if s, ok := r.Session.(interface {
		FastLoop() bool
		SetPaused(bool)
	}); ok {
		s.SetPaused(paused)
	}
}

// Run returns the cause of takeback, cancellation, or a transport failure.
// Capture, microphone, ordered execution and result writes run independently.
// The receive loop stays responsive to cancellation even during a long action.
// Run updates ResumeActive on return. Reuse sequentially, only on resumption.
func (s *StreamSession) Run(parent context.Context) error {
	if err := context.Cause(parent); err != nil {
		return err
	}
	if s.Session == nil || s.Screen == nil || s.Hands == nil {
		return errors.New("stream: missing session, screen or hands")
	}
	ctx, cancel := context.WithCancelCause(parent)
	r := &streamRun{
		StreamSession: s,
		first:         make(chan struct{}), resultWake: make(chan struct{}, 1), restart: make(chan textTurn),
		pushFrame: make(chan framePush, 4), pauseResumed: make(chan pauseResume, 4),
		plans: make(chan planRequest, 1), failures: make(chan planFailure, 1),
		jobs: make(chan *streamJob, 64), results: make(chan *streamJob, 64), finished: make(chan *streamJob, 64),
	}
	if u, ok := s.Session.(stream.LiveUpdater); ok {
		r.liveUpdater = u
	}
	if r.fastLoop() {
		r.sources, _ = s.Session.(stream.FrameSourceSender)
	}
	if r.liveUpdater != nil || r.fastLoop() {
		r.observed = make(chan struct{}, 1)
	}
	var wg sync.WaitGroup
	for _, pump := range []func(context.Context) error{r.audio, r.frames, r.execute, r.respond, r.plan} {
		wg.Go(func() {
			if err := pump(ctx); err != nil {
				cancel(err)
			}
		})
	}
	cancel(r.dispatch(ctx))
	wg.Wait()
	r.bg.Wait()
	return context.Cause(ctx)
}

func (r *streamRun) audio(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case chunk, ok := <-r.Audio:
			if !ok {
				return nil
			}
			if len(chunk.PCM) > 0 {
				if err := r.Session.SendAudio(ctx, chunk.PCM); err != nil {
					return err
				}
			}

		}
	}
}

func (r *streamRun) wakeResponder() {
	select {
	case r.resultWake <- struct{}{}:
	default:
	}
}

func (r *streamRun) frames(ctx context.Context) error {
	var text <-chan string
	sender, ordered := r.Session.(stream.TextTurnSender)
	sendText := r.Session.SendText
	if ordered {
		sendText = sender.SendTextTurn
	}
	updates := r.Updates
	var staleMon *hypr.Monitor
	var staleAt time.Time
	send := func(shot *screen.Shot, force, fresh bool) error {
		if shot == nil {
			return nil
		}
		prev := r.last.Load()
		if !force && prev != nil {
			if shot == prev.shot {
				return nil
			}
			if staleMon != nil && shot.Monitor == *staleMon && !shot.StartedAt.After(staleAt) {
				return nil
			}
			if !shot.StartedAt.IsZero() && !prev.shot.StartedAt.IsZero() && shot.StartedAt.Before(prev.shot.StartedAt) {
				return nil
			}
		}
		// The frame can start a decision whose calls arrive before the send
		// returns, so record it first.
		from := r.shown.add(shot)
		var err error
		if r.sources != nil && from != nil {
			err = r.sources.SendFrameFrom(ctx, shot.JPEG, from)
		} else {
			err = r.Session.SendFrame(ctx, shot.JPEG)
		}
		if err != nil {
			return err
		}
		r.last.Store(&sentFrame{shot: shot, at: time.Now(), fresh: fresh, from: from})
		if !force && staleMon != nil && (shot.Monitor != *staleMon || shot.StartedAt.After(staleAt)) {
			staleMon = nil
		}
		if prev == nil {
			close(r.first)
			text = r.Text // typed input must follow its visual context
		}
		r.wakeResponder()
		select {
		case r.observed <- struct{}{}:
		default:
		}
		if r.OnFrame != nil {
			r.OnFrame(shot)
		}
		return nil
	}
	// On reconnect even a completely static desktop needs one frame.
	if err := send(r.Screen.Latest(), false, false); err != nil {
		return err
	}
	frames := r.Screen.Frames()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case p := <-r.pushFrame:
			err := send(p.shot, p.force, p.fresh)
			if err == nil {
				if p.switchedFrom != nil {
					mon := *p.switchedFrom
					staleMon, staleAt = &mon, p.switchedCutoff
				} else if p.force {
					staleMon = nil
				}
			}
			p.done <- err
			if err != nil {
				return err
			}
		case shot, ok := <-frames:
			if !ok {
				return errors.New("stream: capture stopped")
			}
			if err := send(shot, false, false); err != nil {
				return err
			}
		case prompt, ok := <-updates:
			if !ok {
				updates = nil
				continue
			}
			if err := r.Session.UpdateContext(ctx, prompt); err != nil {
				return err
			}
		case task, ok := <-text:
			if !ok {
				text = nil
				continue
			}
			if strings.TrimSpace(task) == "" {
				continue
			}
			if IsStop(task) {
				return context.Canceled
			}
			// dispatch must keep seeing this request as pending between the
			// channel and its restart, or pointer activity there is dropped.
			r.typedInFlight.Add(1)
			select {
			case r.restart <- textTurn{ordered: ordered, text: task}:
				r.typedInFlight.Add(-1)
			case <-ctx.Done():
				r.typedInFlight.Add(-1)
				return ctx.Err()
			}
			if err := sendText(ctx, task); err != nil {
				return err
			}
		}
	}
}

func (r *streamRun) pushShot(ctx context.Context, shot *screen.Shot, force, fresh bool, switchedFrom *hypr.Monitor, switchedCutoff time.Time) error {
	if shot == nil {
		return nil
	}
	done := make(chan error, 1)
	select {
	case r.pushFrame <- framePush{
		shot:           shot,
		force:          force,
		fresh:          fresh,
		switchedFrom:   switchedFrom,
		switchedCutoff: switchedCutoff,
		done:           done,
	}:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// decidedFrom returns the frame a call was decided from, or nil if it is
// unknown or could have been on either of two displays.
func (r *streamRun) decidedFrom(e stream.Event) *shownFrame {
	if e.Source == nil && r.sources == nil {
		return r.shown.find(e.Frame)
	}
	from, _ := e.Source.(*shownFrame)
	return from.with(e.Frame)
}

// showing reports whether the display in shot is still the one in view.
func (r *streamRun) showing(shot *screen.Shot) bool {
	latest := r.latestShot()
	return shot != nil && latest != nil && latest.Monitor == shot.Monitor
}

func (r *streamRun) latestShot() *screen.Shot {
	screenShot := r.Screen.Latest()
	if !r.fastLoop() {
		return screenShot
	}
	last := r.last.Load()
	if last == nil || !last.fresh || last.shot == nil {
		return screenShot
	}
	if screenShot == nil {
		return last.shot
	}
	if !last.shot.StartedAt.IsZero() && !screenShot.StartedAt.IsZero() && last.shot.StartedAt.After(screenShot.StartedAt) {
		return last.shot
	}
	return screenShot
}

func isPostQuietShot(shot, prev *screen.Shot, since time.Time) bool {
	if shot == nil || len(shot.JPEG) == 0 {
		return false
	}
	if prev != nil && shot == prev {
		return false
	}
	if t := takenAt(shot); !t.IsZero() && t.Before(since) {
		return false
	}
	return true
}

func (r *streamRun) captureResumeFrame(ctx context.Context, since time.Time) error {
	var prev *screen.Shot
	if last := r.last.Load(); last != nil {
		prev = last.shot
	}
	r.Screen.Kick()
	if r.FreshFrame != nil {
		var lastErr error
		for attempt := range resumeCaptureAttempts {
			if ctx.Err() != nil {
				return nil
			}
			shot, err := r.FreshFrame(ctx)
			if ctx.Err() != nil {
				return nil
			}
			if err == nil && isPostQuietShot(shot, prev, since) {
				return r.pushShot(ctx, shot, true, true, nil, time.Time{})
			}
			if err == nil {
				err = errors.New("stale or empty snapshot")
			}
			lastErr = err
			if attempt+1 < resumeCaptureAttempts {
				sleepCtx(ctx, resumeCaptureRetry)
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("resume snapshot failed: %w", lastErr)
	}
	wait := max(400*time.Millisecond, r.FrameInterval+200*time.Millisecond)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	tick := time.NewTicker(waitPoll)
	defer tick.Stop()
	for {
		if last := r.last.Load(); last != nil && !takenAt(last.shot).IsZero() && isPostQuietShot(last.shot, prev, since) {
			return nil
		}
		if latest := r.Screen.Latest(); latest != nil && !takenAt(latest).IsZero() && isPostQuietShot(latest, prev, since) {
			return r.pushShot(ctx, latest, true, true, nil, time.Time{})
		}
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			return errors.New("resume snapshot failed: no post-quiet frame available")
		case <-tick.C:
		}
	}
}

func (r *streamRun) refreshAfterMonitor(ctx context.Context, prev *screen.Shot, started time.Time) error {
	r.Screen.Kick()
	var prevMon *hypr.Monitor
	var prevAt time.Time
	if prev != nil {
		m := prev.Monitor
		prevMon, prevAt = &m, prev.StartedAt
	} else if last := r.last.Load(); last != nil {
		m := last.shot.Monitor
		prevMon, prevAt = &m, last.shot.StartedAt
	}
	if r.FreshFrame != nil {
		shot, err := r.FreshFrame(ctx)
		if err != nil {
			return err
		}
		if shot == nil || len(shot.JPEG) == 0 {
			return errors.New("fresh frame of new monitor unavailable")
		}
		var fromMon *hypr.Monitor
		if prevMon != nil && shot.Monitor != *prevMon {
			fromMon = prevMon
		}
		return r.pushShot(ctx, shot, true, true, fromMon, prevAt)
	}
	wait := max(500*time.Millisecond, r.FrameInterval+300*time.Millisecond)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	tick := time.NewTicker(waitPoll)
	defer tick.Stop()
	for {
		if last := r.last.Load(); last != nil && ((prevMon != nil && last.shot.Monitor != *prevMon) || takenAt(last.shot).After(started)) {
			return nil
		}
		if latest := r.Screen.Latest(); latest != nil && ((prevMon != nil && latest.Monitor != *prevMon) || takenAt(latest).After(started)) {
			var fromMon *hypr.Monitor
			if prevMon != nil && latest.Monitor != *prevMon {
				fromMon = prevMon
			}
			return r.pushShot(ctx, latest, true, true, fromMon, prevAt)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return errors.New("fresh frame of new monitor unavailable")
		case <-tick.C:
			r.Screen.Kick()
		}
	}
}

func (r *streamRun) emit(e Event) {
	if r.OnEvent != nil {
		r.OnEvent(e)
	}
}

func (r *streamRun) emitDone(d *desktopRequest, part uint64) {
	if d == nil {
		r.emit(Event{Kind: "done"})
		return
	}
	if d.doneEmitted.Swap(part+1) != part+1 {
		r.emit(Event{Kind: "done"})
	}
}

func chanClosed(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (r *streamRun) dispatch(ctx context.Context) error {
	events := r.Session.Events()
	pending := make(map[string]pendingJob)
	var transcript, transcriptID, reply, speechID, latestWords string
	var hadTool, inSpeech, finishing bool
	var finishingReq *desktopRequest
	var finishingPart uint64
	var textStarts int
	batch := new(streamBatch)
	active := r.ResumeActive
	r.request = newDesktopRequest(ctx)
	defer func() { r.request.cancel() }()
	// Never restore permission from an incomplete utterance. We may
	// have lost its final words, including an instruction to cancel.
	defer func() { r.ResumeActive = active && !inSpeech && r.speech == nil }()

	var (
		paused        bool
		pauseReady    bool
		pauseSeq      uint64
		pauseTimer    *time.Timer
		pauseCh       <-chan time.Time
		cancelSnap    context.CancelFunc
		snapRunning   bool
		sessionPaused bool
		typedPause    bool // paused by a pointer while a typed request was still starting
	)
	stopPauseTimer := func() {
		if pauseTimer != nil {
			pauseTimer.Stop()
			pauseTimer = nil
		}
		pauseCh = nil
	}
	stopSnap := func() {
		if cancelSnap != nil {
			cancelSnap()
			cancelSnap = nil
		}
		snapRunning = false
	}
	defer stopPauseTimer()
	defer stopSnap()

	clearPauseLocal := func() {
		pauseSeq++
		paused, pauseReady, typedPause = false, false, false
		stopPauseTimer()
		stopSnap()
	}
	unpauseSession := func() {
		if !sessionPaused {
			return
		}
		sessionPaused = false
		if r.OnPause != nil {
			r.OnPause(false)
		}
		r.setFastPaused(false)
	}
	cancelAllExec := func() {
		for _, p := range pending {
			p.job.dropped.Store(true)
			p.cancelExec()
		}
		if r.speech != nil {
			r.request.invalidLive.Store(r.revision)
			for _, stop := range r.speech.stopActions {
				stop()
			}
			r.speech.stopActions = nil
		}
	}
	invalidatePendingByWords := func(words string) {
		if strings.TrimSpace(words) == "" {
			return
		}
		for _, p := range pending {
			if p.instruction == "" {
				continue
			}
			if correctedInstruction(p.instruction, words, p.isTyping) {
				p.job.dropped.Store(true)
				p.cancelExec()
			}
		}
	}
	maybeStartResumeSnapshot := func() {
		if !paused || !pauseReady || snapRunning || len(pending) > 0 {
			return
		}
		if (!active && !inSpeech && r.speech == nil && !r.request.handoffPending.Load()) || r.request.finished() {
			clearPauseLocal()
			r.request.paused.Store(false)
			return
		}
		seq := pauseSeq
		snapRunning = true
		snapCtx, stop := context.WithCancel(r.request.ctx)
		cancelSnap = stop
		since := time.Now()
		r.bg.Go(func() {
			defer stop()
			err := r.captureResumeFrame(snapCtx, since)
			select {
			case r.pauseResumed <- pauseResume{seq: seq, err: err}:
			case <-ctx.Done():
			}
		})
	}
	reset := func(authorized bool) {
		clearPauseLocal()
		r.cancelling.Lock()
		for _, p := range pending {
			p.job.cancelled.Store(true)
		}
		r.request.cancel()
		for _, p := range pending {
			p.cancelDelivery()
		}
		r.cancelling.Unlock()
		r.request, r.speech = newDesktopRequest(ctx), nil
		active, transcript, reply, latestWords, hadTool, finishing = authorized, "", "", "", false, false
		r.restartSteps()
		finishingReq, finishingPart = nil, 0
		batch = new(streamBatch)
	}
	var pointerCh <-chan struct{}
	if r.fastLoop() {
		pointerCh = r.PointerActivity
	}
	first := r.first
	for {
		ready := r.advanceSpeech(len(pending))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-first:
			first = nil
		case <-r.observed:
			// advanceSpeech reads the latest frame, skipping superseded ones.
		case <-ready:
			r.speech.ready = nil
		case _, ok := <-pointerCh:
			if !ok {
				pointerCh = nil
				continue
			}
			// A typed request owns the desktop from the moment it is queued,
			// before its first frame, restart or ordered TextStart.
			typedPending := len(r.Text) > 0 || r.typedInFlight.Load() > 0 || textStarts > 0
			taskActive := paused || active || inSpeech || r.speech != nil || len(pending) > 0 || r.request.handoffPending.Load() || typedPending
			if !taskActive {
				continue
			}
			if typedPending {
				typedPause = true
			}
			pauseSeq++
			pauseReady = false
			stopSnap()
			stopPauseTimer()
			pauseTimer = time.NewTimer(pointerPauseQuiet)
			pauseCh = pauseTimer.C
			if !paused {
				// Input stops first, without waiting for the session. The
				// results of what this cancels must then find it paused, or
				// they would start another look.
				r.pausing.Lock()
				paused = true
				r.request.paused.Store(true)
				r.request.pauseGen.Add(1)
				cancelAllExec()
				sessionPaused = true
				r.setFastPaused(true)
				r.pausing.Unlock()
				if r.OnPause != nil {
					r.OnPause(true)
				}
			} else {
				cancelAllExec()
			}
		case <-pauseCh:
			stopPauseTimer()
			if paused {
				pauseReady = true
				maybeStartResumeSnapshot()
			}
		case res := <-r.pauseResumed:
			if res.seq != pauseSeq || !paused {
				continue
			}
			stopSnap()
			if res.err != nil {
				return res.err
			}
			if (!active && !inSpeech && r.speech == nil && !r.request.handoffPending.Load()) || r.request.finished() {
				clearPauseLocal()
				r.request.paused.Store(false)
				continue
			}
			paused, pauseReady = false, false
			r.request.paused.Store(false)
			if r.speech != nil && r.speech.committed == "" && r.speech.text != "" {
				r.speech.follow = true
			}
			if r.OnPause != nil {
				r.OnPause(false)
			}
			sessionPaused = false
			r.setFastPaused(false)
		case req := <-r.restart:
			// A pointer that moved while this request was starting still
			// owns the desktop. Anything older is replaced by the new task.
			keepPause := paused && typedPause
			reset(!req.ordered)
			latestWords = req.text
			if req.ordered {
				textStarts++
			} else if !keepPause {
				unpauseSession()
			}
			if keepPause {
				r.pausing.Lock()
				paused, typedPause = true, true
				r.request.paused.Store(true)
				r.request.pauseGen.Add(1)
				r.pausing.Unlock()
				pauseSeq++
				pauseTimer = time.NewTimer(pointerPauseQuiet)
				pauseCh = pauseTimer.C
			}
			speechID = ""
			inSpeech = false
		case failure := <-r.failures:
			if err := r.planFailed(failure); err != nil {
				return err
			}
		case j := <-r.finished:
			if j.request == r.request && !j.cancelled.Load() && j.ctx.Err() == nil {
				if j.step > 0 && !j.pressPossible && (errors.Is(j.timing.Err, errSpeechChanged) || errors.Is(j.timing.Err, errInvalidated) || errors.Is(j.timing.Err, errPaused)) {
					r.steps-- // superseded or paused before dispatch, no input consumed
				}
				if r.speech != nil {
					// The task goes on between words, whichever decision
					// the finished action came from.
					fast := r.fastLoop()
					if fast && j.timing.Err == nil && (j.complete || r.speech.localSettled) {
						r.speech.follow = false
						r.speech.looks = 0 // settled for words so far; wait for more speech
					} else {
						r.speech.follow = !j.terminal && !j.ended
						if j.ended {
							r.speech.looks = 0 // only new words can add work
						} else if j.visual {
							r.speech.looks = 2
						}
					}
				} else if j.complete && j.closing() && j.canFinish() {
					active = false
				}
			}
			if p, ok := pending[j.timing.ID]; ok {
				p.cancelExec()
				p.cancelDelivery()
				delete(pending, j.timing.ID)
			}
			if finishing && len(pending) == 0 {
				finishing = false
				r.emitDone(finishingReq, finishingPart)
				finishingReq, finishingPart = nil, 0
			}
			if paused && pauseReady && len(pending) == 0 {
				maybeStartResumeSnapshot()
			}
		case e, ok := <-events:
			if !ok {
				return io.EOF
			}
			if textStarts > 0 {
				// SendText may still be waiting for transcription to release
				// its lock. Never execute a queued call as the new request.
				if e.Kind == stream.EventTextStart {
					textStarts--
					active = textStarts == 0
					if active && !paused {
						unpauseSession()
					}
				}
				if e.Kind != stream.EventError || e.Obsolete != nil {
					continue
				}
			}
			select {
			case <-e.Obsolete:
				continue
			default:
			}
			if r.speech != nil && e.ID != r.speech.id && (e.Kind == stream.EventLiveTranscript || e.Kind == stream.EventSpeechEnd || e.Kind == stream.EventLiveUnavailable) {
				continue // late event from a superseded utterance
			}
			if e.Live != 0 && (r.speech == nil || r.speech.revision != e.Live) {
				continue // cancelled or superseded live response
			}
			eventInvalidated := chanClosed(e.Invalidated)
			if eventInvalidated {
				switch e.Kind {
				case stream.EventReply, stream.EventError:
					continue
				case stream.EventTurnEnd:
					if e.Live != 0 {
						r.speech.revision = 0
						r.speech.updated = nil
						hadTool, batch = false, new(streamBatch)
						continue
					}
					transcript, reply, hadTool = "", "", false
					batch = new(streamBatch)
					continue
				}
			}
			frame, received := r.last.Load(), time.Now()
			if e.Live != 0 {
				if !r.fastLoop() {
					frame = r.speech.frame
				}
				if e.LiveText != "" {
					// The server may already have used words received while
					// thinking. Check any later correction against those words.
					t := r.speech
					if r.fastLoop() && t.stop {
						t.sent = e.LiveText
					} else {
						t.sent, t.dirty = e.LiveText, e.LiveText != t.text
						r.request.moreSpeech.Store(t.dirty)
						if t.corrected(t.text) {
							r.invalidateSpeech()
							invalidatePendingByWords(t.text)
						}
					}
				}
			}
			// Cancel desktop work before calling out to the UI. Restoring
			// the cursor via compositor IPC can itself take some time.
			switch e.Kind {
			case stream.EventSpeechStart:
				speechID, inSpeech, r.seenVAD = e.ID, true, true
				if e.Continues {
					finishing = false
					finishingReq, finishingPart = nil, 0
					if e.Words != "" {
						latestWords = e.Words
					}
					r.request.stopHold.release()
					r.resumeSpeech(e)
				} else {
					reset(false)
					unpauseSession()
					r.beginSpeech(speechID)
				}
				if r.speech != nil {
					r.request.speechStarted.Store(received.UnixNano())
				}
			case stream.EventLiveTranscript:
				if e.ID != speechID {
					continue
				}
				if r.speech == nil || r.speech.committed != "" {
					if r.fastLoop() && !inSpeech && IsStop(e.Text) {
						return ErrVoiceStop
					}
					// The caption of a short utterance can follow its end. The
					// session acts on it by itself. Without these words, the
					// calls answering them would look outdated.
					if e.Words != "" {
						latestWords = e.Words
					}
					break
				}
				if r.fastLoop() && IsStop(e.Text) {
					r.speech.partial(e.Text)
					r.request.heard.Add(1) // a timed wait ends here too
					r.request.stopHold.hold()
					r.request.moreSpeech.Store(false)
					break
				}
				if r.fastLoop() && r.speech.stop && strings.TrimSpace(e.Text) == "" {
					break
				}
				words := joinWords(r.speech.before, e.Text)
				if r.speech.corrected(words) {
					r.invalidateSpeech()
				}
				invalidatePendingByWords(words)
				before := r.speech.text
				r.speech.partial(e.Text)
				if r.speech.text != "" {
					latestWords = r.speech.text
				}
				if !stream.SameWords(before, r.speech.text) || r.fastLoop() && IsStop(e.Text) {
					r.request.heard.Add(1) // a stop caption adds no words, but ends a timed wait
				}
				r.request.moreSpeech.Store(r.speech.dirty)
				if r.fastLoop() && !r.speech.stop {
					r.request.stopHold.release()
				}
				if r.speech.dirty && r.observed != nil {
					r.wakeResponder()
				}
			case stream.EventLiveUnavailable:
				if r.speech != nil && e.ID == r.speech.id {
					r.speech.unavailable = true
					r.speech.stop = false
					r.request.stopHold.release()
					r.invalidateSpeech()
				}
			case stream.EventSpeechEnd:
				if r.fastLoop() && r.speech != nil && e.ID != "" && r.speech.stop {
					return ErrVoiceStop
				}
				if inSpeech && speechID == e.ID {
					if e.ID == "" && IsStop(transcript) {
						return ErrVoiceStop
					}
					inSpeech, active = false, true
				}
				if r.speech != nil && e.ID != "" {
					r.speech.committed = e.ID
					r.request.stopHold.release()
					r.request.speechEnded.Store(received.UnixNano())
					r.request.handoffPending.Store(true)
				}
			case stream.EventTranscript:
				if e.ID != "" && e.ID != speechID {
					// The user went on before this arrived.
					if e.Final && IsStop(e.Text) {
						return ErrVoiceStop
					}
					if e.Final && e.Words != "" {
						words := e.Words
						if t := r.speech; t != nil {
							said := strings.TrimSpace(strings.TrimPrefix(t.text, t.before))
							words = joinWords(e.Words, said)
							if t.committed == "" {
								before := t.text
								t.before, t.text = e.Words, words
								if !stream.SameWords(before, t.text) {
									t.dirty = true
									r.request.heard.Add(1)
									r.request.moreSpeech.Store(true)
								}
							}
							if t.correctedFinal(words) {
								r.invalidateSpeech()
							}
						} else if _, ok := stream.WordsAfter(e.Words, latestWords); ok {
							// Later speech was handed off already. Words that
							// agree with its beginning are no correction, and
							// the work decided on all of it stays valid.
							words = latestWords
						}
						if words != "" {
							latestWords = words
						}
						invalidatePendingByWords(words)
					}
					continue
				}
				if e.Final || transcriptID != e.ID {
					transcript = e.Text
				} else {
					transcript += e.Text
				}
				transcriptID = e.ID
				// Check both live revisions (including committed captions) and
				// post-handoff pending actions against final wording. Added
				// words never stop them.
				words := e.Words
				if words == "" {
					words = e.Text
				}
				if e.Final {
					if words != "" {
						latestWords = words
					}
					if t := r.speech; t != nil && t.correctedFinal(words) {
						r.invalidateSpeech()
					}
					invalidatePendingByWords(words)
				} else if transcript != "" {
					latestWords = transcript
				}
				// Noise that transcribes to nothing adds no words.
				if t := r.speech; e.Final && t != nil && !stream.SameWords(t.sent, words) && !(r.fastLoop() && strings.TrimSpace(e.Text) == "") {
					r.request.heard.Add(1) // the live words missed some of it
				}
				// OpenAI deltas such as "stop" may grow into "stop the music".
				// Gemini can send untagged transcripts without a final event.
				if (e.Final || e.ID == "" && !inSpeech) && IsStop(transcript) {
					return ErrVoiceStop
				}
				// Item transcriptions can arrive after the corresponding
				// response. Only a speech start authorizes these turns. Untagged
				// transcripts also cover providers without VAD events.
				if e.ID == "" && !active && (inSpeech || !r.seenVAD) && strings.TrimSpace(transcript) != "" {
					reset(true)
					transcript, transcriptID = e.Text, e.ID
				}
				if e.Final {
					transcript = ""
					if r.fastLoop() {
						if r.speech != nil {
							r.speech.stop = false
						}
						r.request.stopHold.release()
					}
				}
			case stream.EventToolCancel:
				if len(e.IDs) == 0 {
					if r.speech != nil || r.request.handoffPending.Load() {
						continue
					}
					reset(false)
				} else {
					r.cancelling.Lock()
					for _, id := range e.IDs {
						if p, ok := pending[id]; ok {
							p.job.cancelled.Store(true)
						}
					}
					for _, id := range e.IDs {
						if p, ok := pending[id]; ok {
							p.cancelDelivery()
						}
					}
					r.cancelling.Unlock()
				}
			}
			if r.OnStream != nil {
				r.OnStream(e)
			}
			switch e.Kind {
			case stream.EventGoAway:
				return io.EOF
			case stream.EventError:
				if e.Err == nil {
					return errors.New("stream: provider error")
				}
				return e.Err
			case stream.EventReply:
				reply += e.Text
				r.emit(Event{Kind: "reply", Text: reply})
			case stream.EventTurnEnd:
				if e.Live != 0 {
					if r.fastLoop() && e.Decision.Transport == "local" {
						r.speech.localSettled = true
					}
					r.speech.revision = 0
					r.speech.updated = nil // a pending action can now use the latest words
					hadTool, batch = false, new(streamBatch)
					continue
				}
				// A pause interrupts an ordinary turn. A definitive reply
				// has already closed the provider request and cannot resume.
				if active && !hadTool && !inSpeech && r.speech == nil && !r.request.handoffPending.Load() && (!paused || e.Final) && !r.request.finished() {
					// Even a silent final turn must release the desktop.
					// Drain any pending cancellation before handing back.
					doneReq, donePart := r.request, r.request.part.Load()
					reset(false)
					if e.Final {
						unpauseSession()
					}
					finishing = len(pending) > 0
					if finishing {
						finishingReq, finishingPart = doneReq, donePart
					} else {
						r.emitDone(doneReq, donePart)
					}
				}
				transcript, reply, hadTool = "", "", false
				batch = new(streamBatch)
			case stream.EventToolCall:
				group := batch
				if !r.fastLoop() && !e.MoreInBatch {
					batch = new(streamBatch)
				}
				if e.ID == "" {
					return errors.New("stream: tool call missing ID")
				}
				if _, exists := pending[e.ID]; exists || slices.Contains(r.recent[:], e.ID) {
					continue
				}
				if len(pending) == cap(r.jobs) {
					return errors.New("stream: too many pending tool calls")
				}
				r.recent[r.next] = e.ID
				r.next = (r.next + 1) % len(r.recent)
				hadTool = true
				if e.Live != 0 {
					r.speech.called = true
					r.speech.typing = r.speech.typing || e.Typing != nil
				}
				// Calls decided before a pause still belong to this request.
				resumed := r.request.part.Load() > 0
				authorized := e.Live != 0 || (active && (resumed || r.speech == nil && !r.request.handoffPending.Load()))
				j := r.prepare(e, frame, received, authorized, paused || eventInvalidated, latestWords)
				// Gemini can issue a terminal call during ongoing audio without
				// tagging it as a live revision. Treat it as a yield, too.
				if j.complete && inSpeech && j.timing.Err == nil {
					j.early, j.timing.Early = true, true
				}
				j.batch, j.more = group, e.MoreInBatch && e.Typing == nil
				if r.fastLoop() && e.Stale && e.Live == 0 && e.Asked != "" {
					group.provisional = true
				}
				j.provisional = group.provisional
				j.invalidated = e.Invalidated
				j.pauseGen = r.request.pauseGen.Load()
				var cancelDelivery, cancelExec context.CancelFunc
				j.ctx, cancelDelivery = context.WithCancel(r.request.ctx)
				j.execution, cancelExec = context.WithCancel(j.ctx)
				pending[e.ID] = pendingJob{
					cancelDelivery: cancelDelivery,
					cancelExec:     cancelExec,
					job:            j,
					instruction:    j.instruction,
					isTyping:       j.action.Op == "type" || j.action.typing != nil,
				}
				if paused || eventInvalidated {
					j.dropped.Store(true)
					cancelExec()
				} else {
					if e.Live != 0 && (!j.complete || e.Invalidated != nil) {
						stop := func() {
							j.dropped.Store(true)
							cancelExec()
						}
						r.speech.stopActions = append(r.speech.stopActions, stop)
					}
					if e.Invalidated != nil {
						inv := e.Invalidated
						execCtx := j.execution
						job := j
						r.bg.Go(func() {
							select {
							case <-inv:
								job.dropped.Store(true)
								cancelExec()
							case <-execCtx.Done():
							}
						})
					}
				}
				select {
				case r.jobs <- j:
				default:
					return errors.New("stream: desktop queue full")
				}
			}
		}
	}
}

func (r *streamRun) prepare(e stream.Event, frame *sentFrame, received time.Time, active, alreadyAborted bool, latestWords string) *streamJob {
	j := &streamJob{request: r.request, early: e.Live != 0, stale: e.Stale, instruction: e.Asked, part: r.request.part.Load(), frame: e.Frame,
		timing: StreamTiming{ID: e.ID, Name: e.Name, Received: received, Early: e.Live != 0}}
	if r.extra == nil {
		r.extra = new(atomic.Int64)
	}
	j.extra = r.extra
	j.heard = r.request.heard.Load()
	unheard := e.Stale
	if r.fastLoop() && e.Stale && e.Live == 0 {
		// Provisional fast-loop calls before the final transcript arrives carry
		// Stale=true so they cannot close the request early. Only mark unheard
		// when newer words actually arrived beyond what this call answered.
		unheard = latestWords != "" && e.Asked != "" && !stream.SameWords(e.Asked, latestWords)
	}
	j.unheard = unheard || r.speech != nil && r.speech.dirty && !stream.SameWords(r.speech.sent, r.speech.text)
	if frame != nil {
		j.shot = frame.shot
		j.timing.FrameStarted, j.timing.FrameSent = frame.shot.StartedAt, frame.at
		if !r.fastLoop() {
			j.saw = frame.shot
		}
	}
	if from := r.decidedFrom(e); from != nil {
		j.saw = &from.Shot
		j.timing.FrameStarted, j.timing.FrameSent = from.StartedAt, from.sent
		if frame == nil || frame.from != nil && from.seq > frame.from.seq {
			j.shot = j.saw // this call overtook the end of its own frame's send
		}
	}
	if alreadyAborted {
		j.timing.Err = errInvalidated
		return j
	}
	if !active {
		j.timing.Err = errors.New("wait for a user request")
		j.terminal = true
		return j
	}
	if j.early {
		j.instruction, j.revision = r.speech.sent, e.Live
	}
	if e.Typing != nil {
		j.action = Action{Op: "type", typing: e.Typing}
	} else {
		j.action, j.timing.Err = ParseStreamTool(e.Name, e.Args)
		if j.timing.Err == nil {
			j.timing.Err = r.checkKeyRepeat(j.action)
		}
	}
	if j.timing.Err != nil {
		r.steps++
		j.terminal = r.MaxSteps > 0 && r.spent() >= r.MaxSteps
		j.complete = j.terminal
		return j
	}
	effectiveWords := j.instruction
	if effectiveWords == "" {
		effectiveWords = latestWords
	}
	if r.fastLoop() {
		if j.action.Op == "shell" {
			if dur, plain, hasSleep := parseFastShellSleep(j.action.Command); hasSleep {
				if !plain {
					j.timing.Err = errUnrequestedWait
					r.steps++
					j.terminal = r.MaxSteps > 0 && r.spent() >= r.MaxSteps
					j.complete = j.terminal
					return j
				}
				if dur <= 0 || dur > maxTimeWait {
					j.timing.Err = fmt.Errorf("wait duration must be between 1ms and %s", maxTimeWait)
					r.steps++
					j.terminal = r.MaxSteps > 0 && r.spent() >= r.MaxSteps
					j.complete = j.terminal
					return j
				}
				j.action = Action{Op: "wait", wait: &screenWait{mode: "time", max: dur}}
			}
		}
		if j.action.Op == "wait" {
			j.waitBudget = requestedWait(effectiveWords)
			if j.action.wait == nil || j.action.wait.mode != "time" || j.waitBudget <= 0 {
				j.timing.Err = errUnrequestedWait
				r.steps++
				j.terminal = r.MaxSteps > 0 && r.spent() >= r.MaxSteps
				j.complete = j.terminal
				return j
			}
		}
	} else if r.GroundClicks {
		j.action, _ = sleepWait(j.action)
	}
	j.action.focusedOnly = r.GroundClicks || r.Hands.FocusedWindow != nil
	switch {
	case j.action.Op == "reply" || j.action.Op == "done":
		j.complete, j.terminal = true, true
	case j.action.Op == "yield":
		j.terminal = j.early
	case r.MaxSteps > 0 && r.spent() >= r.MaxSteps:
		j.timing.Err = fmt.Errorf("stopped after %d actions", r.spent())
		j.pastLimit = true
		j.complete, j.terminal = true, true
	case r.Allow != nil && !r.Allow(j.action):
		j.timing.Err = errors.New("action not allowed")
		j.terminal = true
	default:
		r.steps++
		j.step = r.steps
	}
	return j
}

func (j *streamJob) isInvalidated() bool {
	return chanClosed(j.invalidated)
}

func (j *streamJob) isPaused() bool {
	return j.request != nil && (j.request.paused.Load() || j.request.pauseGen.Load() != j.pauseGen)
}

func (j *streamJob) abortedErr() error {
	switch {
	case j.cancelled.Load():
		return context.Canceled
	case j.isPaused():
		return errPaused
	case j.isInvalidated():
		return errInvalidated
	case j.dropped.Load():
		return errSpeechChanged
	case j.execution != nil && j.execution.Err() != nil:
		if cause := context.Cause(j.execution); cause != nil {
			return cause
		}
		return j.execution.Err()
	}
	return nil
}

func (j *streamJob) canFinish() bool {
	return !j.cancelled.Load() && j.ctx.Err() == nil && (j.execution == nil || j.execution.Err() == nil) &&
		!j.isInvalidated() && !j.dropped.Load() && !j.isPaused()
}

func (j *streamJob) superseded() bool {
	return j.early && j.revision != 0 && j.revision <= j.request.invalidLive.Load()
}

// closing reports whether this job may end the request. The user can have
// said more since, before or after it was decided.
func (j *streamJob) closing() bool {
	return !j.early && !j.stale && j.part == j.request.part.Load()
}

// ends reports whether the model's last action can stand as the end of the
// request. Anything unconfirmed goes back to the model for another look.
func (j *streamJob) ends() bool {
	if !j.action.last || j.more || j.complete || j.timing.Err != nil || !j.canFinish() || j.request.recoveryPending {
		return false
	}
	switch j.timing.Targeting {
	case "point", "unmoved":
		return false // an unchecked estimate, or a scroll that did nothing
	}
	if w := j.timing.Wait; w != nil && !w.met() {
		return false // the click didn't lead where the model expected
	}
	return !j.early || !literalAction(j.action)
}

// Executor only, after the action has run.
func (j *streamJob) finish() {
	ends := j.ends()
	switch {
	case j.closing():
		if ends {
			j.complete, j.terminal = true, true
			j.request.completed.Store(j.part + 1)
		}
	case ends && !j.stale:
		j.ended, j.request.doneWith = true, j.instruction
	case !j.complete:
		j.request.doneWith = "" // a later step left something open
	}
}

func (r *streamRun) execute(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case j := <-r.jobs:
			r.cancelling.Lock()
			r.cancelling.Unlock() // only waits for a cancellation batch under way
			if j.finalize != "" {
				if j.ctx.Err() == nil {
					if err := r.handoff(ctx, j); err != nil {
						return err
					}
				}
				continue
			}
			if !j.cancelled.Load() && j.ctx.Err() == nil {
				if err := j.abortedErr(); err != nil {
					j.timing.Err = err
					j.complete, j.terminal = false, false
					j.result = "ERROR: " + err.Error()
					j.timing.Executed = time.Now()
					j.timing.Operation, j.timing.Arguments, j.timing.Failure = j.action.Op, actionArguments(j.action), failureReason(err)
					if r.OnTiming != nil {
						r.OnTiming(j.timing)
					}
					j.batch.failed = true
				} else if r.holdBeforeExec(j) {
					if j.superseded() && !(j.action.Op == "done" && j.action.Text == "") {
						j.timing.Err = errSpeechChanged
						j.terminal = true
					}
					if j.request.finished() {
						j.timing.Err = errors.New("wait for a user request")
						j.terminal, j.complete = true, false
					} else if (j.timing.Err == nil || j.pastLimit && j.batch.keysFailed) && (j.batch.failed || j.batch.unseen && blindInput(j.action)) {
						if !j.batch.failed {
							j.batch.failed, j.batch.dropErr = true, errContextChanged
						}
						// A terminal call in the same response was planned before the
						// model knew the result. Return the error and let it recover.
						j.timing.Err = j.batch.dropError()
						if j.batch.keysFailed && j.step > 0 {
							j.extra.Add(-1)
						}
						j.complete, j.terminal = false, false
					} else if j.request.recoveryPending && j.complete && j.closing() && j.timing.Err == nil {
						// Give the model one opportunity to correct a premature
						// finish. Never retry the underlying action automatically.
						j.request.recoveryPending = false
						j.timing.Err = errRecheck
						j.complete, j.terminal = false, false
					}
					delivery := j.ctx
					j.ctx = j.execution
					r.perform(j)
					j.finish()
					if j.complete && j.closing() {
						if j.canFinish() {
							j.request.completed.Store(j.part + 1)
						} else {
							j.complete, j.terminal = false, false
							if j.timing.Err == nil {
								err := j.abortedErr()
								j.timing.Err = err
								j.result = "ERROR: " + err.Error()
							}
						}
					}
					j.ctx = delivery
				}
			}
			if j.timing.Err != nil || j.cancelled.Load() || j.ctx.Err() != nil || (j.execution != nil && j.execution.Err() != nil) || j.isInvalidated() || j.isPaused() {
				j.batch.failed = true
			}
			select {
			case r.results <- j:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

// The executor resolves browser context after the preceding action has
// finished. Both streaming and classic requests use the same routing.
func (d *desktopRequest) prepareBrowser(ctx context.Context, h *Hands, a Action) (Action, error) {
	d.reconcileBrowserTab(ctx, h, a)
	a = d.routeBrowser(h, d.continueBrowser(a))
	err := d.ensureBrowserFocus(ctx, h, a)
	a.browserWindow = d.browserWindow
	return a, err
}

func (d *desktopRequest) afterAction(ctx context.Context, h *Hands, a Action, origin *hypr.Window) {
	d.recordAction(a)
	d.updateFocus(a, origin)
	d.updateBrowserFocus(a, origin)
	d.trackBrowserTab(ctx, h, a)
}

func (r *streamRun) perform(j *streamJob) {
	a := j.action
	t := &j.timing
	if d := j.request; d.progressPart != j.part {
		// Repeating something after a pause is a new wish, not a replay.
		d.progressPart, d.progress, d.changedSinceSpeech = j.part, nil, false
		d.provisional, d.provisionalBatch, d.refused, d.interrupted = "", nil, nil, nil
	}
	if t.Err == nil && !j.complete && r.stepsLeft(j) <= 0 {
		// Repeated keys queued before this call have used up the limit.
		t.Err = fmt.Errorf("stopped after %d actions", r.MaxSteps)
		j.complete, j.terminal = true, true
	}
	// Coordinates only mean something on the frame the model took them from.
	// The last one sent can already show another display.
	ref, placed := j.shot, r.fastLoop() && a.placed()
	if placed {
		ref = j.saw
		if t.Err == nil && (ref == nil || len(ref.JPEG) == 0 || !bytes.Equal(ref.JPEG, j.frame)) {
			t.Err = errTargetChanged
		}
	}
	// A queued call must never jump to a different output after focus moves.
	if t.Err == nil && a.X != nil && a.Icon == "" && !r.showing(ref) {
		t.Err = errMonitorMoved
	}
	if t.Err == nil && !j.complete {
		a, t.Err = j.request.prepareBrowser(j.ctx, r.Hands, a)
		// A launcher may have returned while the old terminal still owns
		// focus. Allow recovery shortcuts, but don't paste into that terminal.
		if t.Err == nil && a.Op == "type" && j.request.origin != nil {
			w, err := r.window()
			if err != nil || w == nil || j.request.stillOnPreviousScreen(w) {
				t.Err = errPreviousWindow
			} else if j.batch != nil && !j.batch.windowSet {
				j.batch.window, j.batch.windowSet = w, true
			}
		}
		if j.superseded() {
			t.Err = errSpeechChanged
		} else if err := j.abortedErr(); err != nil {
			t.Err = err
		}
	}
	if t.Err == nil && a.Op == "scroll" && r.GroundClicks {
		a = r.aimScroll(a, ref)
		j.action = a
	}
	if j.complete {
		if !j.canFinish() {
			err := j.abortedErr()
			j.complete, j.terminal = false, false
			t.Err = err
		} else {
			say := a.Text
			if t.Err != nil {
				say = t.Err.Error()
			}
			if say != "" {
				r.emit(Event{Kind: "reply", Text: say})
			}
			j.result = "ok"
		}
	} else if t.Err == nil && a.Op == "yield" {
		j.result = "ok"
	} else if t.Err == nil && j.request.replays(j, &a) {
		j.result = stream.ResultAlreadyTyped
		j.replayed = true
	} else if t.Err == nil {
		r.emit(Event{Kind: "state", State: "acting", Step: j.step})
		ev := Event{Kind: "action", Op: a.Op, Summary: a.Summary()}
		if a.Op != "click" {
			if x, y, ok := PointerTarget(a, ref); ok {
				ev.X, ev.Y = &x, &y
			}
			r.emit(ev)
		}
		started := time.Now()
		if at := j.request.speechStarted.Load(); at != 0 {
			t.SpeechToAction = started.Sub(time.Unix(0, at))
			// Handoff waits for every live job, including any decision
			// confirmed by the final transcript after speech ended.
			end := j.request.speechEnded.Load()
			t.DuringSpeech = !j.request.handoffPending.Load() && (j.early || end == 0)
			if end != 0 {
				t.AfterSpeech = started.Sub(time.Unix(0, end))
			}
		}
		var origin *hypr.Window
		if navigationAction(a) {
			origin, _ = r.window()
			if a.Op == "browser_navigate" && a.browserWindow == nil && a.focusedOnly && r.Hands.FocusedWindow != nil {
				a.browserWindow = origin
			}
		}
		if r.GroundClicks && a.Op != "wait" {
			j.batch.before, j.batch.acted = r.look(), time.Now()
		}
		if j.batch != nil && !j.batch.windowSet && r.FocusedWindow != nil && a.typing == nil && needsBatchWindow(a) {
			if w, err := r.pointWindow(); err == nil {
				j.batch.window, j.batch.windowSet = w, true
			}
		}
		// Focus and browser lookups can block while a correction arrives.
		// Check the revision again at dispatch, after all preflight work.
		r.waitStopHoldBeforeInput(j)
		switch {
		case j.superseded():
			t.Err = errSpeechChanged
		case j.abortedErr() != nil:
			t.Err = j.abortedErr()
		case placed && a.X != nil && a.Icon == "" && !r.showing(ref):
			t.Err = errMonitorMoved
		case a.typing != nil:
			var end stream.TextEnd
			a.Text, end, t.Err = r.typeStreamBatch(j.ctx, a.typing, j.request.typedBefore(j), &j.request.stopHold, j.batch)
			j.more, a.last, a.typing = end.More, end.Last, nil
			j.action, j.result = a, "ok"
			if errors.Is(t.Err, errAlreadyTyped) {
				t.Err, j.replayed = nil, true
				j.result = stream.ResultAlreadyTyped
			}
		case a.Op == "browser_new_window":
			j.result, t.Err = j.request.execBrowser(j.ctx, r.Hands, a)
		case a.Op == "click" && (r.GroundClicks || a.Label != "" || a.Icon != ""):
			j.result, t.Err = r.groundedClick(j)
		case a.Op == "scroll" && r.GroundClicks:
			j.result, t.Err = r.checkedScroll(j, a, ref)
		case a.Op == "wait" && a.wait != nil:
			j.result = r.holdRequested(j, *a.wait)
		case a.Op == "key" && a.Count > 1:
			j.result, t.Err = r.repeatKey(j, a)
		default:
			j.result, t.Err = r.Hands.Exec(j.ctx, a, ref)
		}
		// The overlay draws a ring at the action point. Only publish a
		// dispatched click, using the resolved position after local lookup.
		if a.Op == "click" && t.Err == nil {
			if x, y, ok := PointerTarget(j.action, ref); ok {
				ev.X, ev.Y = &x, &y
			}
			r.emit(ev)
		}
		if a.Op == "monitor" {
			// Discard any queued commands in the same batch; they were decided
			// before seeing the new display.
			j.batch.failed = true
			j.batch.dropErr = errMonitorChanged
			if t.Err == nil {
				if err := r.refreshAfterMonitor(j.ctx, j.shot, started); err != nil {
					t.Err = err
				} else if now := r.last.Load(); now != nil && j.shot != nil && !sameFrameOutput(now.shot, j.shot) {
					r.shown.keepDisplay(now.shot)
				}
			}
		}
		// Keep successful external output distinct from the protocol's
		// error and replay markers, even when it quotes them exactly.
		if r.fastLoop() && t.Err == nil && !j.replayed &&
			(strings.HasPrefix(j.result, "ERROR:") || j.result == stream.ResultAlreadyTyped || j.result == stream.ResultAlreadyPerformed) {
			j.result = "Output: " + j.result
		}
		// What the action printed is data. Only the scroll check says it moved nothing.
		noEffect := t.Err == nil && j.timing.Targeting == "unmoved"
		if noEffect {
			// A subsequent queued call (including done) in the same batch must
			// not complete prematurely after an action had no visible effect.
			j.batch.failed = true
			j.batch.dropErr = errNoEffect
		}
		j.visual = t.Err == nil && !j.replayed && !noEffect && a.Op != "browser_elements" && a.Op != "browser_eval" && a.Op != "wait" && a.Op != "monitors" && a.Op != "yield"
		if j.visual {
			if j.provisional {
				j.request.provisional, j.request.provisionalBatch = j.instruction, j.batch
			} else if !j.early {
				j.request.changedSinceSpeech = true
				if a.Op == "key" {
					j.request.interrupted = nil // gone on from there
				}
			}
			if r.GroundClicks && a.Op == "click" {
				// Control lookup and activation may span several frames.
				// A frame received during lookup cannot show this click.
				started = time.Now()
			}
			if navigationAction(a) || a.Op == "monitor" {
				started = time.Now()
			}
			j.request.afterAction(j.ctx, r.Hands, a, origin)
			if r.fastLoop() {
				j.batch.trackContext(a)
			}
			j.batch.recordOwnStep(a, ref)
			j.batch.visualAt = started
			if !j.pressed.IsZero() {
				j.batch.acted = j.pressed // only later frames can show its effect
			}
			if a.Op == "click" && a.wait != nil {
				j.result += ". " + r.hold(j, *a.wait)
			}
		}
	}
	if j.replayed && !j.early {
		j.request.refused = j.batch
	}
	if j.early && !j.complete {
		if errors.Is(t.Err, errSpeechChanged) {
			j.terminal = true
		}
		if t.Err != nil {
			j.request.failures++
		} else if !j.replayed {
			j.request.lastInstruction, j.request.lastRevision = j.instruction, j.revision
		}
	}
	t.Executed = time.Now()
	// A miss may mean the tab or focus changed. Give the model a chance
	// to see that change before deciding how to recover, even when the
	// last call of the batch is a skipped done.
	refresh := t.Err != nil && !errors.Is(t.Err, errSpeechChanged) && !errors.Is(t.Err, errPaused) && !errors.Is(t.Err, errInvalidated) && !j.batch.failed && (a.Op == "click" || navigationAction(a) || errors.Is(t.Err, errBrowserFocus))
	if refresh {
		j.batch.visualAt = t.Received
		j.request.recoveryPending = true
	} else if j.visual {
		j.request.recoveryPending = false
	}
	t.Operation, t.Arguments, t.Failure, t.Replayed = a.Op, actionArguments(a), failureReason(t.Err), j.replayed
	if t.Err != nil && j.attempts > 0 {
		t.Arguments += fmt.Sprintf(" pressed=%d", j.presses)
	}
	if t.Err != nil && a.Op == "" && t.Failure == "execution-failed" {
		t.Failure = "invalid-call"
	}
	// Snapshot the latest visual action in this batch for the writer.
	j.visualAt = j.batch.visualAt
	if j.visual || refresh || j.presses > 0 {
		r.Screen.Kick()
	}
	if t.Err != nil {
		j.result = "ERROR: " + t.Err.Error()
	}
	if r.OnTiming != nil {
		r.OnTiming(*t)
	}
	if j.ctx.Err() == nil && t.Err == nil && r.Hands.Pointer != nil {
		switch a.Op {
		case "key", "launch", "omarchy", "open_url", "browser_navigate", "browser_new_window", "shell", "monitor":
			r.Hands.Rebaseline()
		}
	}
}

func (r *streamRun) visualDeadline(j *streamJob) time.Time {
	maxWait := max(400*time.Millisecond, r.FrameInterval+200*time.Millisecond)
	if j.early && r.observed != nil && j.visual && j.request.moreSpeech.Load() && !j.request.handoffPending.Load() {
		// Budget one presentation after the next eligible sample.
		// On a still desktop the sampler may already be eligible.
		// A later image can steer the next decision in flight.
		if last := r.last.Load(); last != nil {
			next := last.at.Add(r.FrameInterval).Sub(j.visualAt)
			maxWait = min(maxWait, max(0, next)+50*time.Millisecond)
		}
	}
	if j.timing.Err != nil && !j.visual {
		maxWait = min(maxWait, 200*time.Millisecond)
	}
	return j.visualAt.Add(maxWait)
}

// respond sends results immediately. Providers with explicit response requests
// need a fresh image *before* requesting the next turn. Coalesce a burst of
// actions, and never stall the executor if the screen didn't visibly change.
func (r *streamRun) respond(ctx context.Context) error {
	cont, explicit := r.Session.(stream.Continuer)
	fast := r.fastLoop()
	var wait *streamJob
	var deadline time.Time
	var fallback <-chan time.Time
	var cancelled <-chan struct{}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case j := <-r.results:
			if j.cancelled.Load() || j.ctx.Err() != nil {
				r.finished <- j
				continue
			}
			// Guard against an invalidation or pause racing after execute()
			// marked a terminal call complete. Never let stale work finish.
			if j.complete && !j.canFinish() {
				j.complete, j.terminal = false, false
				j.request.completed.CompareAndSwap(j.part+1, 0)
				if j.action.Op == "done" || j.action.Op == "reply" {
					if err := j.abortedErr(); err != nil {
						j.timing.Err = err
						j.result = "ERROR: " + err.Error()
					}
				}
			}
			if fast {
				r.pausing.Lock()
				r.pausing.Unlock() // only waits for a pause under way
				if closer, ok := r.Session.(stream.RequestCloser); ok && j.complete && j.closing() && j.canFinish() {
					closed, err := closer.CloseRequest(ctx, j.timing.ID, j.timing.Name, j.result)
					if err != nil {
						return err
					}
					if !closed {
						// The user has just said more, dispatch will hear it next.
						j.stale = true
						j.request.completed.CompareAndSwap(j.part+1, 0)
					}
				} else if err := r.Session.SendToolResult(ctx, j.timing.ID, j.timing.Name, j.result, true); err != nil {
					return err
				}
				if j.complete && j.closing() && j.canFinish() {
					r.emitDone(j.request, j.part)
				}
				r.finished <- j
				continue
			}
			silent := explicit || j.early || j.visual || j.terminal || j.more
			if err := r.Session.SendToolResult(ctx, j.timing.ID, j.timing.Name, j.result, silent); err != nil {
				return err
			}
			if wait != nil {
				r.finished <- wait
				wait, fallback, cancelled = nil, nil, nil
			}
			if !j.early && (!explicit || j.terminal && !(j.complete && !j.closing())) || j.more {
				if j.complete && j.closing() && j.canFinish() {
					r.emitDone(j.request, j.part)
				}
				r.finished <- j
				continue
			}
			wait = j
			if !j.visualAt.IsZero() && !r.freshAfter(j.visualAt) {
				deadline = r.visualDeadline(j)
				fallback = time.After(time.Until(deadline))
				cancelled = j.ctx.Done()
				continue
			}
		case <-r.resultWake:
			if wait == nil {
				continue
			}
			if !r.freshAfter(wait.visualAt) {
				// More words may arrive after the result. Never extend the
				// original wait for repeated captions or stale frames.
				if next := r.visualDeadline(wait); next.Before(deadline) {
					deadline = next
					fallback = time.After(time.Until(deadline))
				}
				continue
			}
		case <-fallback:
		case <-cancelled:
		}
		if !wait.early && !wait.cancelled.Load() && wait.ctx.Err() == nil {
			if err := cont.Continue(ctx); err != nil {
				return err
			}
		}
		r.finished <- wait
		wait, fallback, cancelled = nil, nil, nil
	}
}

func (r *streamRun) freshAfter(t time.Time) bool {
	last := r.last.Load()
	if last == nil {
		return false
	}
	// A compositor may wait for damage after a copy request. Use the
	// presentation time, not the time we started waiting for pixels.
	taken := last.shot.TakenAt
	if taken.IsZero() {
		taken = last.shot.StartedAt
	}
	return taken.After(t)
}
