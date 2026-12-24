package stream

import (
	"context"
	"testing"
	"testing/synctest"
)

func TestWaitClosedJoinsFinalUsage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		s := &openAISession{ctx: ctx, cancel: cancel, events: make(chan Event, 1)}
		release, done := make(chan struct{}), make(chan struct{})
		s.workers.Go(func() { <-release })
		go s.run()
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		go func() { s.WaitClosed(); close(done) }()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("returned before the last report")
		default:
		}
		close(release)
		<-done
	})
}
