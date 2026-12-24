package agent

import (
	"context"
	"sync"
	"time"
)

// stopHold pauses desktop execution while a fast-loop live caption is an exact
// stop phrase, before speech end confirms cancellation or more words extend it
// into a normal instruction such as "stop the music".
type stopHold struct {
	mu sync.Mutex
	ch chan struct{} // non-nil while held; closed on release
}

func (h *stopHold) held() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ch != nil
}

func (h *stopHold) hold() {
	h.mu.Lock()
	if h.ch == nil {
		h.ch = make(chan struct{})
	}
	h.mu.Unlock()
}

func (h *stopHold) release() {
	h.mu.Lock()
	ch := h.ch
	h.ch = nil
	h.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (h *stopHold) wait(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		h.mu.Lock()
		ch := h.ch
		h.mu.Unlock()
		if ch == nil {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// holdBeforeExec waits out an active fast-loop stop hold before a pending job
// begins preflight or desktop execution. It returns false if the job was
// cancelled or aborted while held, recording an ERROR result when delivery is
// still open.
func (r *streamRun) holdBeforeExec(j *streamJob) bool {
	if !r.fastLoop() || j.request == nil || !j.request.stopHold.held() {
		return true
	}
	_ = j.request.stopHold.wait(j.execution)
	if j.ctx.Err() != nil {
		return false
	}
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
		return false
	}
	return true
}

func (r *streamRun) waitStopHoldBeforeInput(j *streamJob) {
	if r.fastLoop() && j.request != nil && j.request.stopHold.held() {
		_ = j.request.stopHold.wait(j.ctx)
	}
}
