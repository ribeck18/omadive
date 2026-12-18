package agent

import (
	"testing"
)

// slowPointer blocks MoveCursor until released, like a glide in flight.
type slowPointer struct {
	fakePointer
	started, release chan struct{}
}

func (s *slowPointer) MoveCursor(x, y float64) error {
	close(s.started)
	<-s.release
	return s.fakePointer.MoveCursor(x, y)
}

func TestUserMovedIgnoresOwnMoves(t *testing.T) {
	p := &slowPointer{started: make(chan struct{}), release: make(chan struct{})}
	h := &Hands{Pointer: p}
	h.Rebaseline() // expected = 0,0

	done := make(chan error)
	go func() { done <- h.setCursor(500, 400) }()
	<-p.started
	// Mid-glide: expected is already the target, the cursor isn't there yet.
	if h.UserMoved(40) {
		t.Fatal("our own glide counted as the user moving")
	}
	h.Rebaseline() // must not record the mid-glide position
	close(p.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if h.UserMoved(40) {
		t.Fatal("cursor at our target counted as moved (stale rebaseline?)")
	}

	// Something else moves the cursor (the user, or a compositor warp).
	p.fakePointer.MoveCursor(900, 100)
	if !h.UserMoved(40) {
		t.Fatal("outside move not seen")
	}
	h.Rebaseline()
	if h.UserMoved(40) {
		t.Fatal("rebaseline did not take")
	}
}
