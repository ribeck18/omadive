package daemon

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/ipc"
)

const (
	steadyAnnotationOverlayLua = `hl.layer_rule({name="omadive-annotations", match={namespace="^omadive-annotations$"}, no_anim=true})`
	defaultAnnotationDuration  = 6 * time.Second
	maxActiveAnnotations       = 16
)

// configureDesktopActions wires monitor listing/switching and temporary
// click-through screen drawing onto d.hands. Call once after d.hands is
// initialized.
func (d *Daemon) configureDesktopActions() {
	if d == nil || d.hands == nil {
		return
	}
	d.hands.BeforeHold = d.protectStopDuringHold
	if d.hypr != nil {
		d.hands.Monitors = d.hypr.Monitors
		d.hands.FocusMonitor = func(ctx context.Context, name string) error {
			if err := context.Cause(ctx); err != nil {
				return err
			}
			if err := d.hypr.FocusMonitorByName(name); err != nil {
				return err
			}
			if d.direct != nil {
				d.direct.kick()
			}
			return nil
		}
	}
	if d.server != nil {
		var ruleOnce sync.Once
		ensureLayerRule := func() {
			if d.hypr != nil {
				ruleOnce.Do(func() {
					_ = d.hypr.Eval(steadyAnnotationOverlayLua)
				})
			}
		}
		tracker := newAnnotationTracker(d.server, ensureLayerRule)
		d.server.OnDisconnect(func(int) {
			if d.server.AnnotationSubscribers() == 0 {
				tracker.clearActive()
			}
		})
		d.hands.Draw = tracker.handle
	}
}

type trackedAnnotation struct {
	id    string
	timer *time.Timer
}

type annotationTracker struct {
	server          *ipc.Server
	ensureLayerRule func()

	mu     sync.Mutex
	nextID uint64
	active []trackedAnnotation
}

func newAnnotationTracker(server *ipc.Server, ensureLayerRule func()) *annotationTracker {
	return &annotationTracker{server: server, ensureLayerRule: ensureLayerRule}
}

func (t *annotationTracker) handle(ctx context.Context, spec agent.DrawSpec) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if spec.Clear {
		t.clearActive()
		if t.server == nil || t.server.AnnotationSubscribers() == 0 {
			return fmt.Errorf("%w: no overlay connected", agent.ErrDrawUnavailable)
		}
		t.server.Publish(ipc.Event{
			Type: "annotation",
			Annotation: &ipc.Annotation{
				Monitor: spec.Monitor,
				Shape:   "clear",
			},
		})
		return nil
	}
	if t.server == nil || t.server.AnnotationSubscribers() == 0 {
		return fmt.Errorf("%w: no overlay connected", agent.ErrDrawUnavailable)
	}
	if t.ensureLayerRule != nil {
		t.ensureLayerRule()
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if t.server.AnnotationSubscribers() == 0 {
		return fmt.Errorf("%w: no overlay connected", agent.ErrDrawUnavailable)
	}

	dur := spec.Duration
	if dur <= 0 {
		dur = defaultAnnotationDuration
	}
	ms := max(1, int(dur/time.Millisecond))

	t.mu.Lock()
	t.nextID++
	id := fmt.Sprintf("ann-%d", t.nextID)
	if len(t.active) >= maxActiveAnnotations {
		oldest := t.active[0]
		oldest.timer.Stop()
		t.active = t.active[1:]
	}
	timer := time.AfterFunc(dur, func() { t.expire(id) })
	t.active = append(t.active, trackedAnnotation{id: id, timer: timer})
	t.mu.Unlock()

	t.server.Publish(ipc.Event{
		Type: "annotation",
		Annotation: &ipc.Annotation{
			ID:      id,
			Monitor: spec.Monitor,
			Shape:   spec.Shape,
			X:       spec.X,
			Y:       spec.Y,
			EndX:    spec.EndX,
			EndY:    spec.EndY,
			Ms:      ms,
		},
	})
	return nil
}

func (t *annotationTracker) expire(id string) {
	t.mu.Lock()
	idx := -1
	for i, a := range t.active {
		if a.id == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		t.mu.Unlock()
		return
	}
	t.active = append(t.active[:idx], t.active[idx+1:]...)
	t.mu.Unlock()

	if t.server != nil && t.server.AnnotationSubscribers() > 0 {
		t.server.Publish(ipc.Event{
			Type: "annotation",
			Annotation: &ipc.Annotation{
				ID:    id,
				Shape: "expire",
			},
		})
	}
}

func (t *annotationTracker) clearActive() {
	t.mu.Lock()
	items := t.active
	t.active = nil
	t.mu.Unlock()
	for _, a := range items {
		a.timer.Stop()
	}
}
