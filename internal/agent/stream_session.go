package agent

import (
	"context"
	"errors"
	"fmt"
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

// AudioChunk orders manual push-to-talk boundaries with the microphone PCM.
// Start precedes the samples, End follows them. Server VAD needs neither.
type AudioChunk struct {
	PCM        []byte
	Start, End bool
}

// StreamTiming associates a call with the last frame actually sent when it
// arrived. Providers don't report which frame the model looked at.
type StreamTiming struct {
	ID, Name                string
	Targeting               string // method only, never the label or coordinates
	Early                   bool   // dispatched from live speech
	FrameStarted, FrameSent time.Time
	Received, Executed      time.Time
	Err                     error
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
	GroundClicks  bool              // require verified control labels or independently checked icons
	CaptureLabel  func(context.Context, hypr.Monitor) (*screen.Shot, error)
	FocusedWindow func() (*hypr.Window, error)
	IgnoreTarget  func(*screen.Shot, float64, float64) bool
	OnStream      func(stream.Event)
	OnEvent       func(Event)
	OnFrame       func(*screen.Shot)
	OnTiming      func(StreamTiming)

	// Retain the step budget and recent IDs across a resumed WebSocket.
	recent      [256]string
	next, steps int
	seenVAD     bool
}

type sentFrame struct {
	shot *screen.Shot
	at   time.Time
}

// Only the ordered executor touches this state. A failed focus operation
// must never turn the next type or Return into input for the wrong app.
type streamBatch struct {
	failed   bool
	clicked  bool
	visualAt time.Time
}

type streamJob struct {
	batch                      *streamBatch
	request                    *desktopRequest
	early                      bool
	pressPossible              bool
	finalize                   string
	ctx                        context.Context
	timing                     StreamTiming
	action                     Action
	shot                       *screen.Shot
	step                       int
	result                     string
	visualAt                   time.Time
	more                       bool
	visual, terminal, complete bool
}

type streamRun struct {
	*StreamSession
	last          atomic.Pointer[sentFrame]
	speaking      atomic.Bool
	first, fresh  chan struct{}
	restart       chan bool // true for PTT, false for text
	plans         chan planRequest
	proposals     chan planAnswer
	request       *desktopRequest // dispatch owns the current pointer
	speech        *speechTurn     // dispatch only
	jobs, results chan *streamJob
	finished      chan string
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
		first:         make(chan struct{}), fresh: make(chan struct{}, 1), restart: make(chan bool),
		plans: make(chan planRequest, 1), proposals: make(chan planAnswer, 1),
		jobs: make(chan *streamJob, 64), results: make(chan *streamJob, 64), finished: make(chan string, 64),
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
			if chunk.Start {
				r.speaking.Store(true)
				select {
				case r.restart <- true:
				case <-ctx.Done():
					return ctx.Err()
				}
				if err := r.Session.StartTurn(ctx); err != nil {
					return err
				}
			}
			if len(chunk.PCM) > 0 {
				if err := r.Session.SendAudio(ctx, chunk.PCM); err != nil {
					return err
				}
			}
			if chunk.End {
				// An unusually short tap can end before the first capture.
				select {
				case <-r.first:
				case <-ctx.Done():
					return ctx.Err()
				}
				r.speaking.Store(false)
				if err := r.Session.EndTurn(ctx); err != nil {
					return err
				}
			}
		}
	}
}

func (r *streamRun) frames(ctx context.Context) error {
	var text <-chan string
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
		r.last.Store(&sentFrame{shot, time.Now()})
		if prev == nil {
			close(r.first)
			text = r.Text // typed input must follow its visual context
		}
		select {
		case r.fresh <- struct{}{}:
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
			if kind, _ := MatchLocal(task, nil); kind == LocalStop {
				return context.Canceled
			}
			select {
			case r.restart <- false:
			case <-ctx.Done():
				return ctx.Err()
			}
			if err := r.Session.SendText(ctx, task); err != nil {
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
	var manualTurn uint64
	var hadTool, inSpeech, finishing bool
	batch := new(streamBatch)
	active := r.ResumeActive
	r.request = newDesktopRequest(ctx)
	defer func() { r.request.cancel() }()
	// Never restore permission from an incomplete utterance. We may
	// have lost its final words, including an instruction to cancel.
	defer func() { r.ResumeActive = active && !inSpeech && r.speech == nil && !r.speaking.Load() }()
	reset := func(authorized bool) {
		r.request.cancel()
		r.request, r.speech = newDesktopRequest(ctx), nil
		for _, stop := range pending {
			stop()
		}
		active, r.steps, transcript, reply, hadTool, finishing = authorized, 0, "", "", false, false
		batch = new(streamBatch)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case manual := <-r.restart:
			reset(true)
			speechID = ""
			inSpeech = false
			if manual {
				manualTurn++
				r.beginSpeech("")
			}
		case proposal := <-r.proposals:
			r.acceptProposal(proposal)
		case id := <-r.finished:
			pending[id]()
			delete(pending, id)
			if finishing && len(pending) == 0 {
				finishing = false
				r.emit(Event{Kind: "done"})
			}
		case e, ok := <-events:
			if !ok {
				return io.EOF
			}
			if e.Turn != 0 && e.Turn != manualTurn {
				continue // queued before the next StartTurn
			}
			if r.speech != nil && (e.Kind == stream.EventLiveTranscript || e.Kind == stream.EventSpeechEnd || e.Kind == stream.EventLiveUnavailable) {
				if r.speech.id == "" && e.Turn == 0 || r.speech.id != "" && (e.ID != r.speech.id || e.Turn != 0) {
					continue // stale VAD during a press, or a late manual acknowledgement
				}
			}
			frame, received := r.last.Load(), time.Now()
			// Cancel desktop work before calling out to the UI. Restoring
			// the cursor via compositor IPC can itself take some time.
			switch e.Kind {
			case stream.EventSpeechStart:
				if r.speech != nil && r.speech.id == "" {
					continue // delayed VAD from before a manual press
				}
				reset(false)
				speechID, inSpeech, r.seenVAD = e.ID, true, true
				r.beginSpeech(speechID)
			case stream.EventLiveTranscript:
				if !r.speechMatches(e.ID) {
					continue
				}
				if r.partial(e.Text) {
					return context.Canceled
				}
			case stream.EventLiveUnavailable:
				if r.speechMatches(e.ID) {
					r.speech.cancel()
				}
			case stream.EventSpeechEnd:
				if e.Turn != 0 {
					if r.speech == nil || r.speaking.Load() {
						continue
					}
					if e.ID == "" {
						reset(false)
						r.emit(Event{Kind: "done"})
						continue
					}
					speechID = e.ID
				}
				if inSpeech && speechID == e.ID {
					inSpeech, active = false, true
				}
				if err := r.finishSpeech(ctx, e.ID); err != nil {
					return err
				}
			case stream.EventTranscript:
				if e.ID != "" && (r.speech != nil && r.speech.id == "" || speechID != "" && speechID != e.ID) {
					continue
				}
				if e.Final || transcriptID != e.ID {
					transcript = e.Text
				} else {
					transcript += e.Text
				}
				transcriptID = e.ID
				if kind, _ := MatchLocal(transcript, nil); kind == LocalStop {
					return context.Canceled
				}
				if e.Final && r.request.stopEarly != nil && speechHold.MatchString(speechDictation.Split(transcript, 2)[0]) {
					r.request.stopEarly()
				}
				// Item transcriptions can arrive after the corresponding
				// response. Only VAD or PTT authorizes these turns. Untagged
				// transcripts also cover providers without VAD events.
				if e.ID == "" && !active && (inSpeech || !r.seenVAD) && strings.TrimSpace(transcript) != "" {
					active, r.steps, batch = true, 0, new(streamBatch)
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
				// A provider turn can end in the middle of a sequence of tools.
				if active && !hadTool && !inSpeech && !r.speaking.Load() && r.speech == nil && !r.request.handoffPending.Load() {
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
				j := r.prepare(e, frame, received, active && r.speech == nil && !r.request.handoffPending.Load(), inSpeech || r.speaking.Load())
				if j.complete {
					active = false
				}
				j.batch, j.more = group, e.MoreInBatch
				j.ctx, pending[e.ID] = context.WithCancel(ctx)
				select {
				case r.jobs <- j:
				default:
					return errors.New("stream: desktop queue full")
				}
			}
		}
	}
}

func (r *streamRun) prepare(e stream.Event, frame *sentFrame, received time.Time, active, speaking bool) *streamJob {
	j := &streamJob{request: r.request, timing: StreamTiming{ID: e.ID, Name: e.Name, Received: received}}
	if frame != nil {
		j.shot = frame.shot
		j.timing.FrameStarted, j.timing.FrameSent = frame.shot.StartedAt, frame.at
	}
	if !active {
		j.timing.Err = errors.New("wait for a user request")
		j.terminal = true
		return j
	}
	j.action, j.timing.Err = ParseStreamTool(e.Name, e.Args)
	if j.timing.Err != nil {
		return j
	}
	j.action.focusedOnly = r.GroundClicks
	switch {
	case speaking && (heldWhileSpeaking(j.action) || j.action.Op == "reply" || j.action.Op == "done"):
		j.timing.Err = errors.New("wait until the user finishes speaking")
		j.terminal = true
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
				if j.batch.failed && j.timing.Err == nil {
					j.timing.Err = errors.New("skipped after earlier action failed or was cancelled")
				}
				if j.batch.clicked && !j.complete && j.timing.Err == nil {
					// A model can request click and type in a single response.
					// Both were decided before the new focus was visible.
					j.timing.Err = errors.New("skipped follow-up to click. Check the new screen and focus before proceeding")
				}
				r.perform(j)
			}
			if j.timing.Err != nil || j.ctx.Err() != nil {
				j.batch.failed = true
			}
			if j.early {
				continue // report these once, via the final audio handoff
			}
			select {
			case r.results <- j:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}

func (r *streamRun) perform(j *streamJob) {
	a := j.action
	t := &j.timing
	if t.Err == nil && a.X != nil && a.Icon == "" {
		// A queued call must never jump to a different output after focus moves.
		if latest := r.Screen.Latest(); j.shot == nil || latest == nil || latest.Monitor != j.shot.Monitor {
			t.Err = errors.New("screen changed monitors or is not ready")
		}
	}
	if !j.complete && !j.early && j.request.clicks.blocked != nil {
		// A failed lookup is not permission to start guessing or to type
		// into whatever had focus. Allow the model one clarification turn.
		t.Err = j.request.clicks.blocked
		j.complete, j.terminal = true, true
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
	} else if t.Err == nil && j.request.alreadyPerformed(a) {
		j.result = "Already performed during this utterance. Continue from the current screen. Do not repeat."
	} else if t.Err == nil {
		r.emit(Event{Kind: "state", State: "acting", Step: j.step})
		ev := Event{Kind: "action", Op: a.Op, Summary: a.Summary()}
		if x, y, ok := PointerTarget(a, j.shot); ok {
			ev.X, ev.Y = &x, &y
		}
		r.emit(ev)
		started := time.Now()
		switch {
		case a.Op == "click" && (r.GroundClicks || a.Label != "" || a.Icon != ""):
			j.result, t.Err = r.groundedClick(j)
		case r.GroundClicks && (a.Op == "browser_click" || a.Op == "browser_type" || a.Op == "browser_eval"):
			t.Err = errors.New("use click with the exact control label and type into a verified field")
		default:
			j.result, t.Err = r.Hands.Exec(j.ctx, a, j.shot)
		}
		j.visual = t.Err == nil && a.Op != "browser_elements" && a.Op != "browser_eval" && a.Op != "shell"
		if j.visual {
			if j.early {
				j.request.progress = append(j.request.progress, a)
			} else {
				j.request.changedSinceSpeech = true
			}
			if r.GroundClicks && a.Op == "click" {
				// OCR and close-up verification may span several frames.
				// A frame received during lookup cannot show this click.
				started = time.Now()
				j.batch.clicked = !j.early
			}
			j.request.lastVisual = started
			switch a.Op {
			case "open_url", "browser_navigate", "launch":
				j.request.expectedSite = ""
				if site, ok := strings.CutPrefix(actionIdentity(a), "site "); ok {
					j.request.expectedSite = site
				}
			case "key":
				j.request.expectedSite = ""
			case "click":
				if !j.early {
					j.request.expectedSite = ""
				}
			}
			j.batch.visualAt = started
		}
	}
	t.Executed = time.Now()
	// Snapshot the latest visual action in this batch for the writer.
	j.visualAt = j.batch.visualAt
	if j.visual {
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
		case "key", "launch", "omarchy", "open_url", "browser_navigate", "shell":
			r.Hands.Rebaseline()
		}
	}
}

// respond sends results immediately. Providers with explicit response requests
// need a fresh image *before* requesting the next turn. Coalesce a burst of
// actions, and never stall the executor if the screen didn't visibly change.
func (r *streamRun) respond(ctx context.Context) error {
	cont, explicit := r.Session.(stream.Continuer)
	var wait *streamJob
	var fallback <-chan time.Time
	var cancelled <-chan struct{}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case j := <-r.results:
			if j.ctx.Err() != nil {
				r.finished <- j.timing.ID
				continue
			}
			silent := explicit || j.visual || j.terminal || j.more
			if err := r.Session.SendToolResult(ctx, j.timing.ID, j.timing.Name, j.result, silent); err != nil {
				return err
			}
			if wait != nil {
				r.finished <- wait.timing.ID
				wait, fallback, cancelled = nil, nil, nil
			}
			if !explicit || j.terminal || j.more {
				if j.complete && j.ctx.Err() == nil {
					r.emit(Event{Kind: "done"})
				}
				r.finished <- j.timing.ID
				continue
			}
			wait = j
			if !j.visualAt.IsZero() && !r.freshAfter(j.visualAt) {
				maxWait := max(400*time.Millisecond, r.FrameInterval+200*time.Millisecond)
				fallback = time.After(time.Until(j.visualAt.Add(maxWait)))
				cancelled = j.ctx.Done()
				continue
			}
		case <-r.fresh:
			if wait == nil || !r.freshAfter(wait.visualAt) {
				continue
			}
		case <-fallback:
		case <-cancelled:
		}
		if wait.ctx.Err() == nil {
			if err := cont.Continue(ctx); err != nil {
				return err
			}
		}
		r.finished <- wait.timing.ID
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
