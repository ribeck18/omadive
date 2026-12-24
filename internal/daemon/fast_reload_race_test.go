package daemon

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/stream"
)

// gatedFastSession holds its first SetFastMode call, as if Connect's own
// application were still in flight when a config reload arrives.
type gatedFastSession struct {
	*testSession
	entered, release, held chan struct{} // held closes when the gated call returns
	calls                  atomic.Int32

	mu    sync.Mutex
	modes []bool
}

// SetFastMode records a mode when its call completes, so the last entry is
// the one the session ends up with.
func (s *gatedFastSession) SetFastMode(on bool) {
	first := s.calls.Add(1) == 1
	if first {
		close(s.entered)
		<-s.release
	}
	s.mu.Lock()
	s.modes = append(s.modes, on)
	s.mu.Unlock()
	if first {
		close(s.held)
	}
}

func (s *gatedFastSession) last() (bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.modes) == 0 {
		return false, false
	}
	return s.modes[len(s.modes)-1], true
}

// The daemon starts on the paid tier and the user turns it off while connect
// is applying it. The session must end up off: a stale connect must never
// overwrite the reload, which would leave the user paying with the setting off.
func TestFastModeReloadDuringConnectNeverLeavesStaleTier(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "test-key")
	off := config.Default()
	off.Provider, off.OpenAIFastMode = "openai", false
	if err := config.Save(off); err != nil {
		t.Fatal(err)
	}

	f := setupDirect(t)
	f.d.cfg.OpenAIFastMode = true
	s := &gatedFastSession{
		testSession: &testSession{events: make(chan stream.Event, 16)},
		entered:     make(chan struct{}), release: make(chan struct{}), held: make(chan struct{}),
	}
	f.d.direct.provider = providerFunc(func(context.Context, stream.SessionConfig) (stream.Session, error) { return s, nil })

	if rep := f.d.handle(ipc.Request{Cmd: "live"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	timeout := time.After(10 * time.Second)
	select {
	case <-s.entered:
	case <-timeout:
		t.Fatal("connect never applied the tier")
	}

	reloaded := make(chan struct{})
	go func() {
		defer close(reloaded)
		f.d.handle(ipc.Request{Cmd: "config_reload"})
	}()
	for {
		f.d.mu.Lock()
		fast := f.d.cfg.OpenAIFastMode
		f.d.mu.Unlock()
		if !fast {
			break
		}
		select {
		case <-timeout:
			t.Fatal("reload never published the new setting")
		case <-time.After(time.Millisecond):
		}
	}
	// Serialized, the reload waits for connect. Unserialized, it finishes now
	// and connect then overwrites it.
	select {
	case <-reloaded:
	case <-time.After(100 * time.Millisecond):
	}
	close(s.release)
	for _, done := range []chan struct{}{reloaded, s.held} {
		select {
		case <-done:
		case <-timeout:
			t.Fatal("reload or connect did not finish")
		}
	}

	if on, ok := s.last(); !ok || on {
		t.Fatalf("session left on the paid tier after reload turned it off: modes=%v", s.modes)
	}
	f.d.handle(ipc.Request{Cmd: "stop"})
}
