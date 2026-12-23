package stream

import (
	"context"
	"strings"
	"sync"
)

// TextStream carries the text of a type call while the model is still
// writing it. The provider appends, the desktop executor reads. It is
// unbounded, so slow typing can never stall the model connection.
type TextStream struct {
	mu   sync.Mutex
	wake chan struct{}
	buf  strings.Builder
	all  strings.Builder
	end  *TextEnd
}

// TextEnd says how a streamed type call ended.
type TextEnd struct {
	Submit bool  // press Return after the text
	Last   bool  // the model expects this to finish the request
	More   bool  // another call follows in the same response
	Err    error // the response broke off. Text already read stays typed
}

func NewTextStream() *TextStream { return &TextStream{wake: make(chan struct{}, 1)} }

func (s *TextStream) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Append adds decoded text. It never blocks. Text after Finish is dropped.
func (s *TextStream) Append(text string) {
	s.mu.Lock()
	if s.end == nil {
		s.buf.WriteString(text)
		s.all.WriteString(text)
	}
	s.mu.Unlock()
	s.notify()
}

// Finish ends the stream. Only the first call counts.
func (s *TextStream) Finish(end TextEnd) {
	s.mu.Lock()
	if s.end == nil {
		s.end = &end
	}
	s.mu.Unlock()
	s.notify()
}

// Written returns all text so far, whether or not it has been read.
func (s *TextStream) Written() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.all.String()
}

// Next waits for text and returns everything that has arrived. Once the
// text is used up it returns the end instead. There is a single reader.
func (s *TextStream) Next(ctx context.Context) (string, *TextEnd, error) {
	for {
		s.mu.Lock()
		text, end := s.buf.String(), s.end
		s.buf.Reset()
		s.mu.Unlock()
		if text != "" {
			return text, nil, nil
		}
		if end != nil {
			return "", end, nil
		}
		select {
		case <-ctx.Done():
			return "", nil, context.Cause(ctx)
		case <-s.wake:
		}
	}
}
