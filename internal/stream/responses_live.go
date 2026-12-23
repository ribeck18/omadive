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
	conn       *socket
	incoming   <-chan []byte
	lastID     string
	retry      time.Time
	noSteering bool
}

func (w *liveResponses) connect(ctx context.Context) error {
	if w.conn != nil {
		return nil
	}
	if time.Now().Before(w.retry) {
		return errors.New("Responses socket cooling down")
	}
	conn, err := dialWithLifetime(ctx, w.ctx, w.url, http.Header{"Authorization": {"Bearer " + w.key}})
	if err != nil {
		if ctx.Err() == nil {
			w.retry = time.Now().Add(time.Minute)
		}
		return err
	}
	events := make(chan []byte, 32)
	w.conn, w.incoming = conn, events
	go func() {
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
	return nil
}

func (w *liveResponses) warm() {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.connect(w.ctx)
}

func (w *liveResponses) close() {
	if w.conn != nil {
		w.conn.Close()
		w.conn, w.incoming, w.lastID = nil, nil, ""
	}
}

type responseEvent struct {
	Type     string
	Response responseData
	Error    struct{ Code string }
	Steer    struct {
		Previous string `json:"previous_response_id"`
	}
}

// Rebuild from the local, bounded tool history periodically. A long
// utterance must not accrete every desktop frame in the model context.
const maxLiveChain = 6

type decision struct {
	request       responseRequest
	parent        responseLink
	delta         []any
	updates       <-chan LiveRequest
	words         string
	focus, window string
	jpeg          []byte
	prefill       bool
	final         bool
}

var errInvalidOutput = errors.New("invalid Responses output")

// HTTP is also used for typed-only sessions, private endpoints, and when
// a proxy rejects the upgrade. Only complete, validated proposals leave
// this function, so a transport retry cannot repeat a desktop action.
func (s *openAISession) infer(ctx context.Context, t *desktopTurn, revision uint64, d decision) (responseOutput, error) {
	var applied string
	if w := s.live; w != nil && d.words != "" {
		out, err := w.respond(ctx, d)
		if err == nil || ctx.Err() != nil || errors.Is(err, errInvalidOutput) {
			return out, err
		}
		// If a socket died mid-steer the original request may already be
		// obsolete. Recover from the same snapshot the dispatcher now sees.
		s.mu.Lock()
		if u := t.latest; revision != 0 && u.Revision == revision && s.turn == t && !t.committed {
			d = s.decision(t, revision, u.Text, u.Focus, u.JPEG)
			applied = u.Text
		}
		s.mu.Unlock()
	}
	out, err := s.client.do(ctx, d.request)
	out.applied = applied
	out.timing.Transport = "http"
	if s.live != nil && d.words != "" {
		out.timing.Transport = "http-fallback"
	}
	return out, err
}

func (w *liveResponses) respond(ctx context.Context, d decision) (out responseOutput, err error) {
	if w.ready != nil {
		select {
		case <-w.ready:
		default:
			// The warmup goroutine may not yet hold the socket mutex.
			return out, errors.New("Responses socket connecting")
		}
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
	if err := w.connect(ctx); err != nil {
		return out, err
	}
	defer func() {
		if err != nil {
			w.close()
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	create := struct {
		Type     string `json:"type"`
		Previous string `json:"previous_response_id,omitempty"`
		Generate *bool  `json:"generate,omitempty"`
		responseRequest
	}{Type: "response.create", responseRequest: d.request}
	if d.prefill {
		create.Generate = new(bool)
	}
	depth := 1
	if p := d.parent; p.id != "" && p.id == w.lastID && p.depth < maxLiveChain {
		create.Previous = p.id
		create.Input = append(p.results, d.delta...)
		depth += p.depth
	}
	if err := w.conn.send(ctx, create); err != nil {
		return out, err
	}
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
		case latest = <-d.updates:
			if id != "" && submittedTo == "" && !w.noSteering && timer == nil {
				timer = time.After(interval)
			}
		case <-timer:
			timer = nil
			if id == "" || submittedTo != "" || w.noSteering {
				continue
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
			if err := w.conn.send(ctx, map[string]any{"type": "response.steer", "previous_response_id": id, "input": []any{userMessage(update, frame)}}); err != nil {
				return out, err
			}
			sent = true
			submitted = latest
			submittedTo = id
		case raw, ok := <-w.incoming:
			if !ok {
				return out, errors.New("Responses socket closed")
			}
			var e responseEvent
			if err := json.Unmarshal(raw, &e); err != nil {
				return out, err
			}
			switch e.Type {
			case "response.created":
				id = e.Response.ID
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
				}
			case "response.incomplete":
				if e.Response.Incomplete.Reason != "steered" || !sent {
					return responseOutput{}, fmt.Errorf("%w: incomplete response", errInvalidOutput)
				}
				// The server supplies a continuation, without another create.
				steered = true
				id, accepted, sent, d.updates = "", false, false, nil
				depth++
			case "response.completed":
				if e.Response.ID == "" || id != "" && id != e.Response.ID {
					return responseOutput{}, fmt.Errorf("%w: unexpected response ID", errInvalidOutput)
				}
				out, err = e.Response.validated()
				if err != nil {
					return responseOutput{}, fmt.Errorf("%w: %w", errInvalidOutput, err)
				}
				w.lastID = e.Response.ID
				out.link = responseLink{id: w.lastID, depth: depth, words: d.words, jpeg: d.jpeg, final: d.final}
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
				return out, errors.New("Responses socket request failed")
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
				id, finished, accepted, sent, d.updates = "", false, false, false, nil
				depth++
			}
		}
	}
}
