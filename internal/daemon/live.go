package daemon

import (
	"context"
	"errors"
	"image"
	"log"
	"strings"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/screen"
)

// Live sessions: with live_loop on, a request starts the moment the user
// starts talking (push-to-talk pressed, wake word heard, or an always-on
// phrase judged a command from its first words). Live transcripts feed the
// session as they come, so Omadive acts while the user is still talking.

type liveState struct {
	s      *agent.Session
	source string // ptt | wake | ambient | typed
	id     int    // task id
	arm    func() // starts the mouse watch (at the first action)
}

// startLive starts a session and makes it the current task.
func (d *Daemon) startLive(source string, first *screen.Shot) *agent.Session {
	if d.agent == nil {
		d.fail("still starting up")
		return nil
	}
	if hint := d.setupHint(); hint != "" {
		d.fail(hint)
		return nil
	}
	d.stopTask(errors.New("replaced by a new request"))
	ctx, cancel := context.WithCancelCause(context.Background())
	d.mu.Lock()
	d.taskID++
	id := d.taskID
	d.taskCancel = cancel
	d.lastUse = time.Now()
	d.mu.Unlock()

	s := d.agent.StartLive(ctx, agent.LiveOptions{
		First: first,
		// Caching the first frame ahead only pays off when the session
		// starts before the words do (key pressed, wake word heard). Typed
		// and always-on sessions start with words already in hand, so the
		// first real call would race the warmup and gain nothing.
		Prewarm: source == "ptt" || source == "wake",
		Ignore:  d.companionArea(),
	})
	armed := false
	arm := func() {
		// Watching starts with the first action, not while the user is
		// still talking: a hand resting on the mouse shouldn't cancel a
		// request before Omadive has touched anything.
		if armed || !d.cfg.StopOnMouseMove {
			return
		}
		armed = true
		d.hands.Rebaseline()
		go d.watchMouse(ctx, cancel)
	}
	d.mu.Lock()
	d.live = &liveState{s: s, source: source, id: id, arm: arm}
	d.mu.Unlock()
	go d.finishLive(ctx, cancel, id, s, source)
	return s
}

// currentLive returns the running session when it came from source and is
// still taking transcripts.
func (d *Daemon) currentLive(sources ...string) *agent.Session {
	d.mu.Lock()
	l := d.live
	d.mu.Unlock()
	if l == nil {
		return nil
	}
	select {
	case <-l.s.Done():
		return nil
	default:
	}
	if _, final := l.s.Transcript(); final {
		return nil
	}
	for _, src := range sources {
		if l.source == src {
			return l.s
		}
	}
	return nil
}

// armMouse starts the current live session's mouse watch (first action).
func (d *Daemon) armMouse() {
	d.mu.Lock()
	l := d.live
	cur := l != nil && l.id == d.taskID
	d.mu.Unlock()
	if cur && l.arm != nil {
		l.arm()
	}
}

// hear forwards a transcript to the session and the UI.
func (d *Daemon) hear(s *agent.Session, text string, final bool) {
	s.Hear(text, final)
	if text == "" {
		return
	}
	d.server.Publish(ipc.Event{Type: "transcript", Text: text, Final: final})
	d.setState("", func(st *ipc.Status) { st.Transcript = text })
}

func (d *Daemon) finishLive(ctx context.Context, cancel context.CancelCauseFunc, id int, s *agent.Session, source string) {
	defer cancel(nil)
	res, err := s.Wait()
	text, _ := s.Transcript()
	log.Printf("live %s %q: %s, err=%v", source, clip(text, 60), s.Timing(), err)

	d.mu.Lock()
	current := d.taskID == id
	if current {
		d.taskCancel = nil
		d.live = nil
	}
	d.mu.Unlock()
	if !current {
		return // a newer task took over; it owns the state
	}
	d.endDrive()
	if err != nil {
		cause := context.Cause(ctx)
		if cause != nil && !errors.Is(cause, context.Canceled) {
			err = cause
		}
		msg := err.Error()
		if errors.Is(err, agent.ErrUserMoved) || strings.HasPrefix(msg, "stopped") || strings.HasPrefix(msg, "interrupted") ||
			strings.HasPrefix(msg, "nothing heard") {
			if strings.HasPrefix(msg, "nothing heard") {
				msg = ""
			}
			d.setState("idle", func(st *ipc.Status) { st.Reply = msg })
			if msg != "" {
				d.server.Publish(ipc.Event{Type: "reply", Text: msg})
			}
			return
		}
		d.fail(friendly(err))
		return
	}
	d.setState("idle", func(st *ipc.Status) { st.Reply = res.Say })
}

// cancelLive ends the current session from source (e.g. the user said nothing).
func (d *Daemon) cancelLive(why string, sources ...string) bool {
	if d.currentLive(sources...) == nil {
		return false
	}
	d.stopTask(errors.New(why))
	return true
}

// companionArea is where the companion sits on the focused monitor: it
// animates while listening, which must not count as the screen changing.
func (d *Daemon) companionArea() []image.Rectangle {
	m, err := d.hypr.FocusedMonitor()
	if err != nil {
		return nil
	}
	return d.companionOn(m)
}

func (d *Daemon) companionOn(m hypr.Monitor) []image.Rectangle {
	d.mu.Lock()
	enabled, pos := d.cfg.PillEnabled, d.cfg.PillPosition
	d.mu.Unlock()
	if !enabled {
		return nil
	}
	lw, lh := m.LogicalSize()
	const bw, bh = 220, 112 // Pill.qml boxW/boxH
	x := m.X + int(lw-bw)/2
	y := m.Y + int(lh) - bh
	if strings.HasPrefix(pos, "top") {
		y = m.Y
	}
	switch {
	case strings.HasSuffix(pos, "left"):
		x = m.X
	case strings.HasSuffix(pos, "right"):
		x = m.X + int(lw) - bw
	}
	return []image.Rectangle{image.Rect(x, y, x+bw, y+bh)}
}

// ---- always-on with live transcripts ----

// gateEvery is how many more words a live transcript needs before the gate
// judges it again after a "not a command".
const gateEvery = 3

// ambientPartial handles a live transcript of an always-on phrase that no
// session owns yet: addressed ("Omadive, ...") starts one at once; otherwise
// the gate judges the first few words, and a command starts a session while
// the user is still talking.
func (d *Daemon) ambientPartial(text string, addressed bool) {
	a := &d.amb
	a.mu.Lock()
	utter := a.utter
	if a.finalized || a.liveUtter == utter && utter != 0 {
		a.mu.Unlock()
		return
	}
	a.latest = text
	start := addressed
	// The gate judges the first few words, and again every few more words
	// while it says "not a command": "Hey, uh, can you" isn't one yet, but
	// the rest of the sentence may make it one.
	words := len(strings.Fields(text))
	judge := !addressed && !a.gating && words >= 3 && (a.gatedAt == 0 || words >= a.gatedAt+gateEvery) && worthJudging(text)
	if start {
		a.liveUtter = utter
	}
	if judge {
		a.gating = true
	}
	recent := a.contextLocked(time.Now())
	a.mu.Unlock()

	if start {
		if s := d.startLive("ambient", nil); s != nil {
			d.hear(s, text, false)
		}
		return
	}
	if !judge {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		res, err := d.llm.Decide(ctx, d.gateRequest(text, recent))
		cancel()
		p, ok := 0.0, false
		if err == nil {
			p, ok = res.Prob(gateQuestion)
			log.Printf("gate (live) %.2f in %s: %q", p, res.Elapsed.Round(time.Millisecond), clip(text, 80))
		} else {
			log.Printf("gate (live) %s: %v", d.cfg.GateModel, err)
		}
		a.mu.Lock()
		a.gating = false
		if a.utter != utter || a.finalized {
			a.mu.Unlock()
			return // the phrase ended meanwhile; the final gate decides
		}
		if !ok || p < d.cfg.GateThreshold {
			a.gatedAt = len(strings.Fields(text)) // not a command so far: judged again with more words
			a.mu.Unlock()
			return
		}
		a.liveUtter = utter
		latest := a.latest
		a.mu.Unlock()
		if s := d.startLive("ambient", nil); s != nil {
			d.hear(s, latest, false)
		}
	}()
}

// ambientStarted marks the start of a new always-on phrase.
func (d *Daemon) ambientStarted() {
	a := &d.amb
	a.mu.Lock()
	a.utter++
	a.gating, a.gatedAt, a.finalized, a.latest = false, 0, false, ""
	a.mu.Unlock()
}

// ambientFinal routes a finished always-on phrase to the session that owns
// it. It reports false when no session does (the classic gate decides).
func (d *Daemon) ambientFinal(text string) bool {
	a := &d.amb
	a.mu.Lock()
	a.finalized = true
	owned := a.liveUtter == a.utter && a.utter != 0
	a.mu.Unlock()
	if !owned {
		return false
	}
	s := d.currentLive("ambient")
	if s == nil {
		return false
	}
	a.add(strings.TrimSpace(text), time.Now())
	d.hear(s, text, true)
	return true
}

// ambientOwned reports whether the current always-on phrase belongs to the
// live session.
func (d *Daemon) ambientOwned() bool {
	d.amb.mu.Lock()
	defer d.amb.mu.Unlock()
	return d.amb.utter != 0 && d.amb.liveUtter == d.amb.utter && !d.amb.finalized
}

// ambientEnded finishes the live session of a phrase that ended without a
// final transcript, with the newest live one.
func (d *Daemon) ambientEnded() {
	d.amb.mu.Lock()
	d.amb.finalized = true
	latest := d.amb.latest
	d.amb.mu.Unlock()
	if s := d.currentLive("ambient"); s != nil {
		if latest == "" {
			d.cancelLive("nothing heard", "ambient")
			return
		}
		d.hear(s, latest, true)
	}
}
