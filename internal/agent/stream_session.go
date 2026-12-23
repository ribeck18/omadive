package agent

import (
	"context"
	"errors"
	"fmt"
	"image"
	"io"
	"slices"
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

var errBatchFailed = errors.New("skipped after earlier action failed or was cancelled. Inspect the screen and try another approach")

var errPreviousWindow = errors.New("previous window is still focused. Switch to the destination before typing")

var errSpeechChanged = errors.New("speech changed or transcription interrupted. Use the latest instruction")

var errRecheck = errors.New("the last target was not confirmed. Inspect the current screen. If unfinished, try a different tab, shortcut or visible control. If already complete or genuinely blocked, report the result")

// AudioChunk contains mono 16 kHz microphone samples. The provider
// detects speech boundaries in the uninterrupted stream.
type AudioChunk struct {
	PCM []byte
}

// StreamTiming associates a call with the last frame actually sent when it
// arrived. Providers don't report which frame the model looked at.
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
	Session       stream.Session
	Screen        screen.Stream
	Hands         *Hands
	Audio         <-chan AudioChunk
	Text          <-chan string
	Updates       <-chan string     // replacement system prompts
	FrameInterval time.Duration     // sampler limit, used for static-screen fallback
	ResumeActive  bool              // reuse only for a resumed provider session
	MaxSteps      int               // per request, zero for unlimited
	Allow         func(Action) bool // optional further restriction, e.g. click-only benchmark
	GroundClicks  bool              // resolve labels and verify unlabeled targets before pressing
	CaptureLabel  func(context.Context, hypr.Monitor) (*screen.Shot, error)
	FocusedWindow func() (*hypr.Window, error)
	IgnoreTarget  func(*screen.Shot, float64, float64) bool
	OwnAreas      func(hypr.Monitor) []image.Rectangle // where Omadive draws itself
	OnStream      func(stream.Event)
	OnEvent       func(Event)
	OnFrame       func(*screen.Shot)
	OnTiming      func(StreamTiming)

	// Retain the step budget and recent IDs across a resumed WebSocket.
	recent      [256]string
	next, steps int
	seenVAD     bool

	readText func(string) func(context.Context, *screen.Shot) (bool, error) // replaces text recognition in tests
}

type sentFrame struct {
	shot *screen.Shot
	at   time.Time
}

// Only the ordered executor touches this state. A failed focus operation
// must never turn the next type or Return into input for the wrong app.
type streamBatch struct {
	failed   bool
	visualAt time.Time
	before   view      // the screen just before the last visual action
	acted    time.Time // when that action ran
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
	timing                     StreamTiming
	action                     Action
	shot                       *screen.Shot
	saw                        *screen.Shot // what the model was looking at, without its image
	heard                      uint64       // what the user had said when the call arrived
	unheard                    bool         // and that already went beyond this decision
	step                       int
	result                     string
	visualAt                   time.Time
	more                       bool
	visual, terminal, complete bool
	ended                      bool // the action completed the words so far
	stale                      bool // decided before the newest words
	part                       uint64
}

type streamRun struct {
	*StreamSession
	last          atomic.Pointer[sentFrame]
	shown         shownFrames
	first         chan struct{}
	resultWake    chan struct{} // new frame or speech while waiting for pixels
	observed      chan struct{} // planner and result writer need independent wakeups
	restart       chan bool     // typed request, true if a provider boundary follows
	plans         chan planRequest
	failures      chan planFailure
	revision      uint64
	request       *desktopRequest // dispatch owns the current pointer
	speech        *speechTurn     // dispatch only
	jobs, results chan *streamJob
	finished      chan *streamJob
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
		first:         make(chan struct{}), resultWake: make(chan struct{}, 1), restart: make(chan bool),
		plans: make(chan planRequest, 1), failures: make(chan planFailure, 1),
		jobs: make(chan *streamJob, 64), results: make(chan *streamJob, 64), finished: make(chan *streamJob, 64),
	}
	if _, ok := s.Session.(stream.LiveUpdater); ok {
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
	send := func(shot *screen.Shot) error {
		prev := r.last.Load()
		if shot == nil || (prev != nil && shot.Monitor == prev.shot.Monitor &&
			(shot == prev.shot || shot.StartedAt.Before(prev.shot.StartedAt))) {
			return nil
		}
		if err := r.Session.SendFrame(ctx, shot.JPEG); err != nil {
			return err
		}
		r.shown.add(shot)
		r.last.Store(&sentFrame{shot, time.Now()})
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
	if err := send(r.Screen.Latest()); err != nil {
		return err
	}
	frames := r.Screen.Frames()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case shot, ok := <-frames:
			if !ok {
				return errors.New("stream: capture stopped")
			}
			if err := send(shot); err != nil {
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
			select {
			case r.restart <- ordered:
			case <-ctx.Done():
				return ctx.Err()
			}
			if err := sendText(ctx, task); err != nil {
				return err
			}
		}
	}
}

func (r *streamRun) emit(e Event) {
	if r.OnEvent != nil {
		r.OnEvent(e)
	}
}

func (r *streamRun) dispatch(ctx context.Context) error {
	events := r.Session.Events()
	pending := make(map[string]context.CancelFunc)
	var transcript, transcriptID, reply, speechID string
	var hadTool, inSpeech, finishing bool
	var textStarts int
	batch := new(streamBatch)
	active := r.ResumeActive
	r.request = newDesktopRequest(ctx)
	defer func() { r.request.cancel() }()
	// Never restore permission from an incomplete utterance. We may
	// have lost its final words, including an instruction to cancel.
	defer func() { r.ResumeActive = active && !inSpeech && r.speech == nil }()
	reset := func(authorized bool) {
		r.request.cancel()
		r.request, r.speech = newDesktopRequest(ctx), nil
		for _, stop := range pending {
			stop()
		}
		active, r.steps, transcript, reply, hadTool, finishing = authorized, 0, "", "", false, false
		batch = new(streamBatch)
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
		case ordered := <-r.restart:
			reset(!ordered)
			if ordered {
				textStarts++
			}
			speechID = ""
			inSpeech = false
		case failure := <-r.failures:
			if err := r.planFailed(failure); err != nil {
				return err
			}
		case j := <-r.finished:
			if j.request == r.request && j.ctx.Err() == nil {
				if j.step > 0 && errors.Is(j.timing.Err, errSpeechChanged) && !j.pressPossible {
					r.steps-- // superseded before dispatch, no input consumed
				}
				if r.speech != nil {
					// The task goes on between words, whichever decision
					// the finished action came from.
					r.speech.follow = !j.terminal && !j.ended
					if j.ended {
						r.speech.looks = 0 // only new words can add work
					} else if j.visual {
						r.speech.looks = 2
					}
				} else if j.complete && j.closing() {
					active = false
				}
			}
			pending[j.timing.ID]()
			delete(pending, j.timing.ID)
			if finishing && len(pending) == 0 {
				finishing = false
				r.emit(Event{Kind: "done"})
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
			frame, received := r.last.Load(), time.Now()
			if e.Live != 0 {
				frame = r.speech.frame
				if e.LiveText != "" {
					// The server may already have used words received while
					// thinking. Check any later correction against those words.
					t := r.speech
					t.sent, t.dirty = e.LiveText, e.LiveText != t.text
					r.request.moreSpeech.Store(t.dirty)
					if t.corrected(t.text) {
						r.invalidateSpeech()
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
					r.resumeSpeech(e)
				} else {
					reset(false)
					r.beginSpeech(speechID)
				}
				if r.speech != nil {
					r.request.speechStarted.Store(received.UnixNano())
				}
			case stream.EventLiveTranscript:
				if r.speech == nil || e.ID != r.speech.id {
					continue
				}
				words := joinWords(r.speech.before, e.Text)
				if r.speech.corrected(words) {
					r.invalidateSpeech()
				}
				before := r.speech.text
				r.speech.partial(e.Text)
				if !stream.SameWords(before, r.speech.text) {
					r.request.heard.Add(1)
				}
				r.request.moreSpeech.Store(r.speech.dirty)
				if r.speech.dirty && r.observed != nil {
					r.wakeResponder()
				}
			case stream.EventLiveUnavailable:
				if r.speech != nil && e.ID == r.speech.id {
					r.speech.unavailable = true
					r.invalidateSpeech()
				}
			case stream.EventSpeechEnd:
				if inSpeech && speechID == e.ID {
					if e.ID == "" && IsStop(transcript) {
						return ErrVoiceStop
					}
					inSpeech, active = false, true
				}
				if r.speech != nil && e.ID != "" {
					r.speech.committed = e.ID
					r.request.speechEnded.Store(received.UnixNano())
					r.request.handoffPending.Store(true)
				}
			case stream.EventTranscript:
				if e.ID != "" && e.ID != speechID {
					// The user went on before this arrived.
					if e.Final && IsStop(e.Text) {
						return ErrVoiceStop
					}
					if t := r.speech; e.Final && t != nil && t.committed == "" && e.Words != "" {
						said := strings.TrimSpace(strings.TrimPrefix(t.text, t.before))
						t.before, t.text = e.Words, joinWords(e.Words, said)
					}
					continue
				}
				if e.Final || transcriptID != e.ID {
					transcript = e.Text
				} else {
					transcript += e.Text
				}
				transcriptID = e.ID
				// The provider holds back a decision that is still pending and
				// checks it against the final words. Check delivered actions here.
				// Added words never stop them.
				words := e.Words
				if words == "" {
					words = e.Text
				}
				if t := r.speech; e.Final && t != nil && (t.revision == 0 || t.called) && t.corrected(words) {
					r.invalidateSpeech()
				}
				if t := r.speech; e.Final && t != nil && !stream.SameWords(t.sent, words) {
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
				}
			case stream.EventToolCancel:
				if len(e.IDs) == 0 {
					if r.speech != nil || r.request.handoffPending.Load() {
						continue
					}
					reset(false)
				}
				for _, id := range e.IDs {
					if stop := pending[id]; stop != nil {
						stop()
					}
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
					r.speech.revision = 0
					r.speech.updated = nil // a pending action can now use the latest words
					hadTool, batch = false, new(streamBatch)
					continue
				}
				// A provider turn can end in the middle of a sequence of tools.
				if active && !hadTool && !inSpeech && r.speech == nil && !r.request.handoffPending.Load() {
					// Even a silent final turn must release the desktop.
					// Drain any pending cancellation before handing back.
					reset(false)
					finishing = len(pending) > 0
					if !finishing {
						r.emit(Event{Kind: "done"})
					}
				}
				transcript, reply, hadTool = "", "", false
				batch = new(streamBatch)
			case stream.EventToolCall:
				group := batch
				if !e.MoreInBatch {
					batch = new(streamBatch)
				}
				if e.ID == "" {
					return errors.New("stream: tool call missing ID")
				}
				if pending[e.ID] != nil || slices.Contains(r.recent[:], e.ID) {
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
				j := r.prepare(e, frame, received, authorized)
				// Gemini can issue a terminal call during ongoing audio without
				// tagging it as a live revision. Treat it as a yield, too.
				if j.complete && inSpeech && j.timing.Err == nil {
					j.early, j.timing.Early = true, true
				}
				j.batch, j.more = group, e.MoreInBatch && e.Typing == nil
				j.ctx, pending[e.ID] = context.WithCancel(r.request.ctx)
				j.execution = j.ctx
				if e.Live != 0 && !j.complete {
					var stop context.CancelFunc
					j.execution, stop = context.WithCancel(j.ctx)
					r.speech.stopActions = append(r.speech.stopActions, stop)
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

func (r *streamRun) prepare(e stream.Event, frame *sentFrame, received time.Time, active bool) *streamJob {
	j := &streamJob{request: r.request, early: e.Live != 0, stale: e.Stale, instruction: e.Asked, part: r.request.part.Load(),
		timing: StreamTiming{ID: e.ID, Name: e.Name, Received: received, Early: e.Live != 0}}
	j.heard = r.request.heard.Load()
	j.unheard = e.Stale || r.speech != nil && r.speech.dirty && !stream.SameWords(r.speech.sent, r.speech.text)
	if frame != nil {
		j.shot, j.saw = frame.shot, frame.shot
		if s := r.shown.find(e.Frame); s != nil {
			j.saw = s
		}
		j.timing.FrameStarted, j.timing.FrameSent = frame.shot.StartedAt, frame.at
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
	}
	if j.timing.Err != nil {
		r.steps++
		j.terminal = r.MaxSteps > 0 && r.steps >= r.MaxSteps
		j.complete = j.terminal
		return j
	}
	if r.GroundClicks {
		j.action, _ = sleepWait(j.action)
	}
	j.action.focusedOnly = r.GroundClicks || r.Hands.FocusedWindow != nil
	switch {
	case j.action.Op == "reply" || j.action.Op == "done":
		j.complete, j.terminal = true, true
	case r.MaxSteps > 0 && r.steps >= r.MaxSteps:
		j.timing.Err = fmt.Errorf("stopped after %d actions", r.steps)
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
	if !j.action.last || j.more || j.complete || j.timing.Err != nil || j.ctx.Err() != nil || j.request.recoveryPending {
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
			if j.finalize != "" {
				if j.ctx.Err() == nil {
					if err := r.handoff(ctx, j); err != nil {
						return err
					}
				}
				continue
			}
			if j.ctx.Err() == nil {
				if j.superseded() && !(j.action.Op == "done" && j.action.Text == "") {
					j.timing.Err = errSpeechChanged
					j.terminal = true
				}
				if j.request.finished() {
					j.timing.Err = errors.New("wait for a user request")
					j.terminal, j.complete = true, false
				} else if j.batch.failed && j.timing.Err == nil {
					// A terminal call in the same response was planned before the
					// model knew the result. Return the error and let it recover.
					j.timing.Err = errBatchFailed
					j.complete, j.terminal = false, false
				} else if j.request.recoveryPending && j.complete && j.closing() && j.timing.Err == nil {
					// Give the model one opportunity to correct a premature
					// finish. Never retry the underlying action automatically.
					j.request.recoveryPending = false
					j.timing.Err = errRecheck
					j.complete, j.terminal = false, false
				}
				if j.complete && j.closing() {
					j.request.completed.Store(j.part + 1)
				}
				delivery := j.ctx
				j.ctx = j.execution
				r.perform(j)
				j.finish()
				j.ctx = delivery
			}
			if j.timing.Err != nil || j.ctx.Err() != nil {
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
	}
	if t.Err == nil && a.X != nil && a.Icon == "" {
		// A queued call must never jump to a different output after focus moves.
		if latest := r.Screen.Latest(); j.shot == nil || latest == nil || latest.Monitor != j.shot.Monitor {
			t.Err = errors.New("screen changed monitors or is not ready")
		}
	}
	if t.Err == nil && !j.complete {
		a, t.Err = j.request.prepareBrowser(j.ctx, r.Hands, a)
		// A launcher may have returned while the old terminal still owns
		// focus. Allow recovery shortcuts, but don't paste into that terminal.
		if t.Err == nil && a.Op == "type" && j.request.origin != nil {
			w, err := r.window()
			if err != nil || w == nil || j.request.stillOnPreviousScreen(w) {
				t.Err = errPreviousWindow
			}
		}
		if j.superseded() {
			t.Err = errSpeechChanged
		}
	}
	if t.Err == nil && a.Op == "scroll" && r.GroundClicks {
		a = r.aimScroll(a, j.shot)
		j.action = a
	}
	if j.complete {
		say := a.Text
		if t.Err != nil {
			say = t.Err.Error()
		}
		if say != "" {
			r.emit(Event{Kind: "reply", Text: say})
		}
		j.result = "ok"
	} else if t.Err == nil && ((j.early && j.request.repeatedLive(a, j.instruction, j.revision)) || (!j.early && j.request.alreadyPerformed(a))) {
		j.result = "Already performed during this utterance. Continue from the current screen. Do not repeat."
		j.replayed = true
	} else if t.Err == nil {
		r.emit(Event{Kind: "state", State: "acting", Step: j.step})
		ev := Event{Kind: "action", Op: a.Op, Summary: a.Summary()}
		if a.Op != "click" {
			if x, y, ok := PointerTarget(a, j.shot); ok {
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
		// Focus and browser lookups can block while a correction arrives.
		// Check the revision again at dispatch, after all preflight work.
		switch {
		case j.superseded():
			t.Err = errSpeechChanged
		case a.typing != nil:
			var end stream.TextEnd
			a.Text, end, t.Err = r.typeStream(j.ctx, a.typing, j.request.typedBefore(j))
			j.more, a.last, a.typing = end.More, end.Last, nil
			j.action, j.result = a, "ok"
			if errors.Is(t.Err, errAlreadyTyped) {
				t.Err, j.replayed = nil, true
				j.result = "Already performed during this utterance. Continue from the current screen. Do not repeat."
			}
		case a.Op == "browser_new_window":
			j.result, t.Err = j.request.execBrowser(j.ctx, r.Hands, a)
		case a.Op == "click" && (r.GroundClicks || a.Label != "" || a.Icon != ""):
			j.result, t.Err = r.groundedClick(j)
		case a.Op == "scroll" && r.GroundClicks:
			j.result, t.Err = r.checkedScroll(j, a)
		case a.Op == "wait" && a.wait != nil:
			j.result = r.hold(j, *a.wait)
		default:
			j.result, t.Err = r.Hands.Exec(j.ctx, a, j.shot)
		}
		// The overlay draws a ring at the action point. Only publish a
		// dispatched click, using the resolved position after local lookup.
		if a.Op == "click" && t.Err == nil {
			if x, y, ok := PointerTarget(j.action, j.shot); ok {
				ev.X, ev.Y = &x, &y
			}
			r.emit(ev)
		}
		j.visual = t.Err == nil && !j.replayed && a.Op != "browser_elements" && a.Op != "browser_eval" && a.Op != "wait"
		if j.visual {
			if !j.early {
				j.request.changedSinceSpeech = true
			}
			if r.GroundClicks && a.Op == "click" {
				// Control lookup and activation may span several frames.
				// A frame received during lookup cannot show this click.
				started = time.Now()
			}
			if navigationAction(a) {
				started = time.Now()
			}
			j.request.afterAction(j.ctx, r.Hands, a, origin)
			j.batch.visualAt = started
			if !j.pressed.IsZero() {
				j.batch.acted = j.pressed // only later frames can show its effect
			}
			if a.Op == "click" && a.wait != nil {
				j.result += ". " + r.hold(j, *a.wait)
			}
		}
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
	refresh := t.Err != nil && !errors.Is(t.Err, errSpeechChanged) && !j.batch.failed && (a.Op == "click" || navigationAction(a) || errors.Is(t.Err, errBrowserFocus))
	if refresh {
		j.batch.visualAt = t.Received
		j.request.recoveryPending = true
	} else if j.visual {
		j.request.recoveryPending = false
	}
	t.Operation, t.Arguments, t.Failure, t.Replayed = a.Op, actionArguments(a), failureReason(t.Err), j.replayed
	if t.Err != nil && a.Op == "" && t.Failure == "execution-failed" {
		t.Failure = "invalid-call"
	}
	// Snapshot the latest visual action in this batch for the writer.
	j.visualAt = j.batch.visualAt
	if j.visual || refresh {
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
		case "key", "launch", "omarchy", "open_url", "browser_navigate", "browser_new_window", "shell":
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
	var wait *streamJob
	var deadline time.Time
	var fallback <-chan time.Time
	var cancelled <-chan struct{}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case j := <-r.results:
			if j.ctx.Err() != nil {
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
				if j.complete && j.closing() && j.ctx.Err() == nil {
					r.emit(Event{Kind: "done"})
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
		if !wait.early && wait.ctx.Err() == nil {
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
