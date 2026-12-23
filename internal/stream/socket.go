package stream

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// socket owns the single reader for one provider connection. coder/websocket
// serializes concurrent writes, so encoding a frame needn't hold up audio.
type socket struct {
	ctx       context.Context
	cancel    context.CancelFunc
	stopClose func() bool
	conn      *websocket.Conn
	events    chan Event
	key       string
}

func dial(ctx context.Context, endpoint string, headers http.Header) (*socket, error) {
	return dialWithLifetime(ctx, ctx, endpoint, headers)
}

// A turn can abandon the upgrade without shortening the lifetime of a
// connection that succeeds and is shared by future turns.
func dialWithLifetime(handshake, session context.Context, endpoint string, headers http.Header) (*socket, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, errors.New("invalid streaming endpoint")
	}
	key := u.Query().Get("key")
	if key == "" {
		key = headers.Get("X-Goog-Api-Key")
	}
	if key == "" {
		key = strings.TrimPrefix(headers.Get("Authorization"), "Bearer ")
	}
	dialCtx, cancelDial := context.WithTimeout(handshake, 10*time.Second)
	defer cancelDial()
	conn, resp, err := websocket.Dial(dialCtx, endpoint, &websocket.DialOptions{
		HTTPHeader: headers,
		// Never forward a key or a Referer containing one to another host.
		HTTPClient: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	})
	if err != nil {
		if dialCtx.Err() != nil {
			return nil, dialCtx.Err()
		}
		if resp != nil {
			return nil, fmt.Errorf("stream handshake: HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
		}
		// net/http wraps network errors in a url.Error containing the full
		// request URL. Strip that wrapper before reporting the cause.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("stream handshake: %w", redactKey(err, key))
	}
	conn.SetReadLimit(8 << 20) // allow large audio chunks and tool arguments
	lifetime, cancel := context.WithCancel(session)
	return &socket{
		ctx: lifetime, cancel: cancel, conn: conn, key: key,
		events: make(chan Event, 32),
		// Interrupt even a blocked writer with a different context while
		// the reader is handling an event rather than waiting in Read.
		stopClose: context.AfterFunc(lifetime, func() { conn.CloseNow() }),
	}, nil
}

func redactKey(err error, key string) error {
	if err == nil || key == "" {
		return err
	}
	msg := err.Error()
	safe := strings.ReplaceAll(msg, url.QueryEscape(key), "[redacted]")
	safe = strings.ReplaceAll(safe, key, "[redacted]")
	if msg == safe {
		return err
	}
	return errors.New(safe)
}

func (s *socket) send(ctx context.Context, msg any) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Bound a stalled network write even during a long-lived voice session.
	writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return redactKey(wsjson.Write(writeCtx, s.conn, msg), s.key)
}

func (s *socket) read(ctx context.Context) ([]byte, error) {
	_, b, err := s.conn.Read(ctx)
	return b, redactKey(err, s.key)
}

// run takes over reading after the provider has validated its setup reply.
func (s *socket) run(handle func([]byte) error) {
	s.runWithCleanup(handle, nil)
}

// A session with secondary event producers must stop them after cancellation
// and before closing the shared event stream.
func (s *socket) runWithCleanup(handle func([]byte) error, cleanup func()) {
	go func() {
		defer close(s.events)
		if cleanup != nil {
			defer cleanup()
		}
		defer s.Close()
		for s.ctx.Err() == nil {
			b, err := s.read(s.ctx)
			if err == nil {
				err = handle(b)
			}
			if err != nil {
				s.emit(Event{Kind: EventError, Err: err})
				return
			}
		}
	}()
}

// emit is only called by the reader. Never lose a tool or cancellation event,
// and release the reader on shutdown even if the consumer stopped draining.
func (s *socket) emit(e Event) bool {
	if s.ctx.Err() != nil {
		return false
	}
	e.Err = redactKey(e.Err, s.key)
	select {
	case s.events <- e:
		return true
	case <-s.ctx.Done():
		return false
	}
}

func (s *socket) Events() <-chan Event { return s.events }

func (s *socket) Close() error {
	s.stopClose()
	s.cancel()
	err := s.conn.CloseNow()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return redactKey(err, s.key)
}
