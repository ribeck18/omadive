package daemon

import (
	"context"
	"errors"
	"image"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/ipc"
)

// Live sessions start with the first words or a typed command.
type liveState struct {
	s      *agent.Session
	source string // ambient | typed
	id     int    // task id
	arm    func() // starts the mouse watch (at the first action)
}

// startLive starts a session and makes it the current task.
func (d *Daemon) startLive(source string) *agent.Session {
	if d.agent == nil {
		d.fail("still starting up")
		return nil
	}
	if hint := d.setupHint(); hint != "" {
		d.fail(hint)
		return nil
	}
	d.mu.Lock()
	if source == "ambient" && !d.status.AlwaysOn {
		d.mu.Unlock()
		return nil
	}
	if d.taskCancel != nil {
		d.taskCancel(errors.New("replaced by a new request"))
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	d.taskID++
	id := d.taskID
	d.taskCancel = cancel
	d.lastUse = time.Now()
	d.mu.Unlock()

	s := d.agent.StartLive(ctx, agent.LiveOptions{Ignore: d.companionArea()})
	arm := sync.OnceFunc(func() {
		// Watching starts with the first action, not while the user is
		// still talking: a hand resting on the mouse shouldn't cancel a
		// request before Omadive has touched anything.
		if !d.cfg.StopOnMouseMove || ctx.Err() != nil {
			return
		}
		d.hands.Rebaseline()
		go d.watchMouse(ctx, cancel)
	})
	d.mu.Lock()
	if d.taskID == id && ctx.Err() == nil {
		d.live = &liveState{s: s, source: source, id: id, arm: arm}
	}
	d.mu.Unlock()
	go d.finishLive(ctx, cancel, id, s, source)
	return s
}

// currentLive returns the running session when it came from source and is
// still taking transcripts.
func (d *Daemon) currentLive(sources ...string) *agent.Session {
	d.mu.Lock()
	l := d.live
	active := l != nil && l.id == d.taskID && d.taskCancel != nil
	d.mu.Unlock()
	if !active {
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
	log.Printf("live %s: %s, err=%v", source, s.Timing(), err)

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
