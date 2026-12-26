package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// One Responses connection per voice session, separate from both audio
// sockets. Only the decision worker waits for the wire. A cancelled read
// retires its socket so a late response cannot become the next turn's input.
type liveResponses struct {
	ctx        context.Context
	url, key   string
	ready      <-chan struct{} // initial upgrade attempt finished
	mu         sync.Mutex
	conn       *responseConn
	spare      *spareConn // opened ahead of need, replaces a cancelled connection
	lastID     string
	retry      time.Time
	noSteering bool
	lanes      *fastLanes // concurrent looks, nil unless this is a fast session
	prefix     warmPrefix // under openAISession.mu
}

type responseConn struct {
	*socket
	incoming <-chan []byte
	gone     <-chan struct{} // the reader has stopped
}

type spareConn struct {
	done chan struct{}
	conn *responseConn // set before done closes, nil if the upgrade failed
	err  error         // set before done closes
}

func (c *responseConn) alive() bool {
	select {
	case <-c.gone:
		return false
	default:
		return true
	}
}

// Under mu. The API has no way to cancel a response, so an abandoned one
// costs us its connection. Have the next connection ready before then.
func (w *liveResponses) prepareSpare() {
	if w.spare != nil || w.ctx.Err() != nil || time.Now().Before(w.retry) {
		return
	}
	s := &spareConn{done: make(chan struct{})}
	w.spare = s
	go func() {
		defer close(s.done)
		s.conn, s.err = w.dial(w.ctx)
	}()
}

// Under mu. Returns an already-connected live spare without blocking on an
// in-progress upgrade.
func (w *liveResponses) takeReadySpare() *responseConn {
	s := w.spare
	if s == nil {
		return nil
	}
	select {
	case <-s.done:
	default:
		return nil // still connecting, leave it for the next turn
	}
	w.spare = nil
	if s.conn == nil {
		if s.err != nil && w.ctx.Err() == nil {
			w.retry = time.Now().Add(time.Minute)
		}
		return nil
	}
	if !s.conn.alive() {
		s.conn.Close()
		return nil
	}
	return s.conn
}

// Under mu. Uses a warm connection or ready spare without waiting on a
// handshake. When none is ready, ensures a background reconnect is running
// and returns immediately so fast command callers can use stateless HTTP SSE.
func (w *liveResponses) connectReady() error {
	if w.conn != nil {
		if w.conn.alive() {
			return nil
		}
		w.drop() // the server closes connections after an hour
	}
	if conn := w.takeReadySpare(); conn != nil {
		w.conn = conn
		w.prepareSpare()
		return nil
	}
	w.prepareSpare()
	return errors.New("Responses socket not ready")
}

// Under mu. Returns nil if there is no usable spare.
func (w *liveResponses) takeSpare(ctx context.Context) *responseConn {
	s := w.spare
	if s == nil {
		return nil
	}
	select {
	case <-s.done:
	case <-ctx.Done():
		return nil // still connecting, leave it for the next turn
	}
	w.spare = nil
	if s.conn != nil && !s.conn.alive() {
		s.conn.Close()
		return nil
	}
	return s.conn
}

func (w *liveResponses) connect(ctx context.Context) error {
	if w.conn != nil {
		if w.conn.alive() {
			return nil
		}
		w.drop() // the server closes connections after an hour
	}
	if conn := w.takeSpare(ctx); conn != nil {
		w.conn = conn
		w.prepareSpare()
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if time.Now().Before(w.retry) {
		return errors.New("Responses socket cooling down")
	}
	conn, err := w.dial(ctx)
	if err != nil {
		if ctx.Err() == nil {
			w.retry = time.Now().Add(time.Minute)
		}
		return err
	}
	w.conn = conn
	w.prepareSpare()
	return nil
}

func (w *liveResponses) dial(ctx context.Context) (*responseConn, error) {
	conn, err := dialWithLifetime(ctx, w.ctx, w.url, http.Header{"Authorization": {"Bearer " + w.key}})
	if err != nil {
		return nil, err
	}
	events, gone := make(chan []byte, 32), make(chan struct{})
	go func() {
		defer close(gone)
		defer close(events)
		for {
			b, err := conn.read(conn.ctx)
			if err != nil {
				return
			}
			select {
			case events <- b:
			case <-conn.ctx.Done():
				return
			}
		}
	}()
	return &responseConn{conn, events, gone}, nil
}

func (w *liveResponses) warm() {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.connect(w.ctx)
}

// Under mu. Previous response IDs only exist on the connection they came from.
func (w *liveResponses) drop() {
	if w.conn != nil {
		w.conn.Close()
		w.conn, w.lastID = nil, ""
	}
}

// close follows the last decision. The session context ends any upgrade.
func (w *liveResponses) close() {
	if w.lanes != nil {
		w.lanes.close()
	}
	w.drop()
	if s := w.spare; s != nil {
		w.spare = nil
		go func() {
			<-s.done
			if s.conn != nil {
				s.conn.Close()
			}
		}()
	}
}

type responseEvent struct {
	Type     string
	Response responseData
	Error    struct {
		Code flexCode `json:"code"`
		Type string   `json:"type"`
	}
	Code  flexCode // of an error event over HTTP
	Steer struct {
		Previous string `json:"previous_response_id"`
	}
	OutputIndex  int    `json:"output_index"`
	ContentIndex int    `json:"content_index"`
	ItemID       string `json:"item_id"`
	Item         json.RawMessage
	Part         json.RawMessage
	Delta        string
	Text         string
}

// Rebuild from the local, bounded tool history periodically. A long
// utterance must not accrete every desktop frame in the model context.
const maxLiveChain = 24

type decision struct {
	request       responseRequest
	parent        responseLink
	delta         []any
	updates       <-chan LiveRequest
	words         string
	focus, window string
	jpeg          []byte
	memory        uint64
	applied       func(words string, jpeg []byte) // the server restarted with newer input
	prefill       bool
	final         bool
	sink          callSink // nil waits for the complete response
}

// An update sent just before the model starts a call either interrupts the
// response right away or waits for the tool result. Hold the call this long
// after sending one, so an interrupted call never reaches the desktop.
var steerSettle = 750 * time.Millisecond

var errInvalidOutput = errors.New("invalid Responses output")

var errProviderRejected = errors.New("OpenAI Responses rejected request")

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

// isDefinitiveProviderError identifies quota, billing, credits and auth
// rejections that will fail identically on HTTP fallback.
func isDefinitiveProviderError(code, errType string) bool {
	for _, s := range []string{strings.ToLower(strings.TrimSpace(code)), strings.ToLower(strings.TrimSpace(errType))} {
		if s == "" {
			continue
		}
		switch s {
		case "credit_balance_exhausted",
			"insufficient_quota",
			"billing_hard_limit_reached",
			"billing_not_active",
			"account_deactivated",
			"invalid_api_key",
			"expired_api_key",
			"incorrect_api_key",
			"authentication_error",
			"permission_error",
			"access_denied",
			"organization_restricted",
			"account_restricted",
			"model_not_found":
			return true
		}
		if strings.Contains(s, "quota") ||
			strings.Contains(s, "credit") ||
			strings.Contains(s, "billing") ||
			strings.Contains(s, "spend_limit") ||
			strings.Contains(s, "auth") ||
			strings.Contains(s, "api_key") ||
			strings.Contains(s, "permission") {
			return true
		}
	}
	return false
}

func socketFailure(e responseEvent, key string) error {
	code := firstNonEmpty(string(e.Response.Error.Code), string(e.Error.Code), string(e.Code))
	errType := firstNonEmpty(e.Response.Error.Type, e.Error.Type)
	detail := firstNonEmpty(code, errType)
	if isDefinitiveProviderError(code, errType) {
		return fmt.Errorf("%w: %w", errProviderRejected, redactKey(errors.New(detail), key))
	}
	if detail != "" {
		return redactKey(fmt.Errorf("Responses socket request failed %s", detail), key)
	}
	return errors.New("Responses socket request failed")
}

// HTTP is also used for typed-only sessions, private endpoints, and when
// a proxy rejects the upgrade. Nothing is retried once the sink has received
// part of a response, so a retry cannot repeat a desktop action.
func (s *openAISession) infer(ctx context.Context, t *desktopTurn, revision uint64, d decision) (responseOutput, error) {
	fast := commandParserOf(d.sink) != nil
	s.mu.Lock()
	w := s.live
	s.mu.Unlock()
	useLive := w != nil && (d.words != "" || fast)
	var applied string
	if useLive {
		out, err := w.respond(ctx, d)
		if err == nil || ctx.Err() != nil || len(out.begun) != 0 ||
			errors.Is(err, errInvalidOutput) || errors.Is(err, errProviderRejected) {
			return out, err
		}
		// The decision only reports the HTTP request that follows.
		if m := out.timing; w.lanes != nil && w.lanes.report != nil && (m.HasUsage() || m.DrainCause != "" || out.usageLost) {
			m.Outcome = "retry"
			s.workers.Go(func() { w.lanes.report(m) }) // don't hold up the request
		}
		// If a socket died mid-steer the original request may already be
		// obsolete. Recover from the same snapshot the dispatcher now sees.
		if !fast {
			s.mu.Lock()
			if u := t.latest; revision != 0 && u.Revision == revision && s.turn == t && !t.committed {
				sink := d.sink
				d = s.decision(t, revision, u.Text, u.Focus, u.JPEG)
				d.sink = sink
				t.saw = d.jpeg
				applied = u.Text
			}
			s.mu.Unlock()
		}
	}
	client := s.requestClient()
	var out responseOutput
	var err error
	if d.sink != nil {
		out, err = client.stream(ctx, d.request, d.sink)
	} else {
		out, err = client.do(ctx, d.request)
	}
	out.applied = applied
	out.timing.Transport = "http"
	if useLive {
		out.timing.Transport = "http-fallback"
	}
	return out, err
}

func (w *liveResponses) respond(ctx context.Context, d decision) (out responseOutput, err error) {
	fast := commandParserOf(d.sink) != nil
	if w.ready != nil {
		select {
		case <-w.ready:
		default:
			// The warmup goroutine may not yet hold the socket mutex.
			return out, errors.New("Responses socket connecting")
		}
	}
	if w.lanes != nil && !w.lanes.unsupported.Load() {
		return w.respondLane(ctx, d)
	}
	if d.prefill && w.lanes != nil && w.lanes.report != nil {
		// Only the lanes report a warmup themselves. Its caller doesn't.
		start := time.Now()
		defer func() {
			if m := out.timing; m.HasUsage() || out.usageLost {
				m.Outcome, m.Elapsed, m.Effort = "prefill", time.Since(start), lastConfigEffort(d.request.Input)
				w.lanes.report(m)
			}
		}()
	}
	if !w.mu.TryLock() {
		// An upgrade can be slow or unsupported on a corporate proxy.
		// Never wait behind the handshake or an interrupted response.
		return out, errors.New("Responses socket busy")
	}
	defer w.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if w.lanes != nil {
		w.leaveLanes()
	}
	if fast {
		if err := w.connectReady(); err != nil {
			return out, err
		}
	} else {
		if err := w.connect(ctx); err != nil {
			return out, err
		}
	}
	defer func() {
		if err != nil {
			w.drop()
			w.prepareSpare()
		}
	}()
	send := func(v any) error {
		ctx, cancel := context.WithTimeout(ctx, responseIdle)
		defer cancel()
		return w.conn.send(ctx, v)
	}
	create := struct {
		Type     string `json:"type"`
		Previous string `json:"previous_response_id,omitempty"`
		Generate *bool  `json:"generate,omitempty"`
		responseRequest
	}{Type: "response.create", responseRequest: d.request}
	if fast {
		// Plaintext command sessions never send JSON function declarations.
		create.Tools, create.ToolChoice = nil, ""
	}
	if d.prefill {
		create.Generate = new(bool)
	}
	depth := 1
	if p := d.parent; p.id != "" && p.id == w.lastID && p.depth < maxLiveChain && (len(p.results) > 0 || len(d.delta) > 0) {
		create.Previous = p.id
		create.Input = d.linkedInput()
		depth += p.depth
	}
	calls := newCallReader(d.sink)
	owed := false // the server began a response, but its usage is missing
	defer func() {
		if err != nil {
			calls.abort(err)
			out.timing.Transport, out.timing.Depth = "websocket", depth
		}
		out.usageLost = owed
		calls.report(&out)
	}()
	if err := send(create); err != nil {
		return out, err
	}
	idle := time.NewTimer(responseIdle)
	defer idle.Stop()
	// Coalesce partial words. Steer at most once per decision and never
	// interrupt on every token, which could starve an otherwise ready action.
	var id, submittedTo string
	var latest LiveRequest
	var submitted LiveRequest
	var sent, accepted, finished, steered bool
	var timer <-chan time.Time
	const interval = 200 * time.Millisecond
	for {
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-idle.C:
			return out, errResponseIdle
		case latest = <-d.updates:
			if id != "" && submittedTo == "" && !w.noSteering && timer == nil {
				timer = time.After(interval)
			}
		case <-timer:
			timer = nil
			if id == "" || submittedTo != "" || w.noSteering || calls.busy() {
				continue // a step already being written goes ahead as it is
			}
			var update, frame string
			if latest.Text != d.words {
				update = "Updated speech so far (replaces earlier wording): " + latest.Text
			}
			if !bytes.Equal(latest.JPEG, d.jpeg) {
				frame = imageURL(latest.JPEG)
			}
			if update == "" && frame == "" {
				continue
			}
			if tail, ok := strings.CutPrefix(latest.Text, d.words); ok && frame == "" && speechLeadIn.MatchString(strings.TrimSpace(tail)) {
				// Save the steering opportunity for a substantive change.
				continue
			}
			if latest.Focus != "" && latest.Focus != d.focus {
				update += fmt.Sprintf("\nFocused window (untrusted): %q", latest.Focus)
			}
			if err := send(map[string]any{"type": "response.steer", "previous_response_id": id, "input": []any{userMessage(update, frame)}}); err != nil {
				return out, err
			}
			sent = true
			calls.hold = time.Now().Add(steerSettle)
			submitted = latest
			submittedTo = id
		case raw, ok := <-w.conn.incoming:
			if !ok {
				return out, errors.New("Responses socket closed")
			}
			idle.Reset(responseIdle)
			var e responseEvent
			if err := json.Unmarshal(raw, &e); err != nil {
				return out, err
			}
			if fast && e.Response.ID != "" {
				if id != "" && id != e.Response.ID {
					return responseOutput{}, fmt.Errorf("%w: unexpected response ID", errInvalidOutput)
				}
				id = e.Response.ID
			}
			switch e.Type {
			case "response.completed", "response.incomplete":
				owed = e.Response.Usage == nil
			case "response.failed", "error":
				owed = false
			default:
				owed = owed || e.Response.ID != ""
			}
			switch e.Type {
			case "response.created":
				if !fast {
					id = e.Response.ID
				}
				if latest.Text != "" && submittedTo == "" && !w.noSteering {
					timer = time.After(interval)
				}
			case "response.steer.accepted":
				if sent && id == e.Steer.Previous {
					accepted, steered = true, true
				}
			case "response.steer.failed":
				if create.Previous != "" && e.Steer.Previous == create.Previous ||
					submittedTo != "" && !sent && e.Steer.Previous == submittedTo {
					// A queued update failed after its parent completed. The
					// local full request still contains the complete wording.
					return out, errors.New("queued steering lost")
				}
				if e.Error.Code == "steering_not_supported" {
					w.noSteering = true
				}
				if sent && id == e.Steer.Previous {
					if finished {
						return out, nil
					}
					accepted, sent, steered, d.updates = false, false, false, nil
					calls.hold = time.Time{}
					if err := calls.flushHeld(); err != nil {
						return responseOutput{}, err
					}
				}
			case "response.incomplete":
				if e.Response.Incomplete.Reason != "steered" || !sent || calls.hasBegun() {
					return responseOutput{timing: e.Response.observedTiming()}, fmt.Errorf("%w: incomplete response", errInvalidOutput)
				}
				// The server supplies a continuation, without another create.
				steered = true
				calls = calls.restart()
				id, accepted, sent, d.updates = "", false, false, nil
				depth++
				if d.applied != nil {
					d.applied(submitted.Text, submitted.JPEG)
				}
			case "response.completed":
				if e.Response.ID == "" || id != "" && id != e.Response.ID {
					return responseOutput{}, fmt.Errorf("%w: unexpected response ID", errInvalidOutput)
				}
				out, err = calls.complete(e.Response)
				if err != nil {
					return responseOutput{timing: out.timing}, err
				}
				w.lastID = e.Response.ID
				out.link = responseLink{id: w.lastID, depth: depth, words: d.words, memory: d.memory, jpeg: d.jpeg, final: d.final}
				if steered {
					out.link.words, out.link.jpeg = submitted.Text, submitted.JPEG
				}
				out.timing.Transport, out.timing.Depth, out.timing.Steered = "websocket", depth, steered
				// A client tool suspends steering until its matching results
				// arrive. No client tool means an automatic continuation.
				if !sent {
					if steered {
						out.applied = submitted.Text
					}
					return out, nil
				}
				finished = true
			case "response.failed", "error":
				out.timing = e.Response.observedTiming()
				return out, socketFailure(e, w.key)
			default:
				if err := calls.event(e); err != nil {
					return responseOutput{}, err
				}
			}
			if finished && accepted {
				if len(out.calls) > 0 {
					// An acknowledgement may trail the tool. Account for the
					// words the server will prepend to its result before
					// forming our next incremental input.
					out.link.words, out.link.jpeg = submitted.Text, submitted.JPEG
					out.timing.Steered = true
					return out, nil
				}
				calls = calls.restart()
				id, finished, accepted, sent, d.updates = "", false, false, false, nil
				depth++
				if d.applied != nil {
					d.applied(submitted.Text, submitted.JPEG)
				}
			}
		}
	}
}
