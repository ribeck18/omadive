package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

type fastAudioSetupMsg struct {
	Type    string `json:"type"`
	Audio   []byte `json:"audio"`
	Session struct {
		Type  string `json:"type"`
		Audio struct {
			Input struct {
				Transcription struct {
					Model string `json:"model"`
				} `json:"transcription"`
			} `json:"input"`
		} `json:"audio"`
	} `json:"session"`
}

type fastWSConn struct {
	t          *testing.T
	ctx        context.Context
	conn       *websocket.Conn
	model      string
	audioBytes atomic.Int64
	audioReady chan struct{}
	audioOnce  sync.Once
	closed     chan struct{}
	writeMu    sync.Mutex
}

func newFastWSConn(t *testing.T, ctx context.Context, conn *websocket.Conn, model string) *fastWSConn {
	c := &fastWSConn{
		t:          t,
		ctx:        ctx,
		conn:       conn,
		model:      model,
		audioReady: make(chan struct{}),
		closed:     make(chan struct{}),
	}
	go c.drain()
	return c
}

func (c *fastWSConn) drain() {
	defer close(c.closed)
	for {
		var msg fastAudioSetupMsg
		if err := wsjson.Read(c.ctx, c.conn, &msg); err != nil {
			return
		}
		if msg.Type == "input_audio_buffer.append" && len(msg.Audio) > 0 {
			c.audioBytes.Add(int64(len(msg.Audio)))
			c.audioOnce.Do(func() { close(c.audioReady) })
		}
	}
}

func (c *fastWSConn) send(t *testing.T, payload any) {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal ws event: %v", err)
	}
	c.writeMu.Lock()
	err = c.conn.Write(c.ctx, websocket.MessageText, b)
	c.writeMu.Unlock()
	if err != nil {
		t.Fatalf("write ws event (%s): %v", c.model, err)
	}
}

func (c *fastWSConn) waitAudio(t *testing.T) {
	t.Helper()
	select {
	case <-c.audioReady:
	case <-c.closed:
		t.Fatalf("audio socket (%s) closed before receiving PCM", c.model)
	case <-c.ctx.Done():
		t.Fatalf("timed out waiting for PCM on %s socket", c.model)
	}
}

type fastResponsesPayload struct {
	Model        string            `json:"model"`
	Instructions string            `json:"instructions"`
	Input        []json.RawMessage `json:"input"`
	Tools        []json.RawMessage `json:"tools"`
	Stream       bool              `json:"stream"`
}

// fastSSEReq is one model request held open by its HTTP handler. The test scripts
// the reply, but only the handler goroutine may touch the ResponseWriter: net/http
// reclaims it as soon as the handler returns, which a client cancel can cause at
// any moment. Tests therefore hand over encoded frames for serve to write.
type fastSSEReq struct {
	seq     int
	payload fastResponsesPayload
	rawBody string
	reqCtx  context.Context
	frames  chan []byte   // unbuffered; closed by the test to end the response
	gone    chan struct{} // closed once serve stops accepting frames
}

func (r *fastSSEReq) cancelled() <-chan struct{} { return r.reqCtx.Done() }

// serve writes frames until the test ends the response, the client cancels, or
// the harness shuts down. It must run on the handler goroutine.
func (r *fastSSEReq) serve(ctx context.Context, w http.ResponseWriter) {
	defer close(r.gone)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	rc := http.NewResponseController(w)
	for {
		select {
		case frame, ok := <-r.frames:
			if !ok {
				return
			}
			if _, err := w.Write(frame); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		case <-r.reqCtx.Done():
			return
		case <-ctx.Done():
			return
		}
	}
}

func (r *fastSSEReq) inputText() string {
	var parts []string
	for _, raw := range r.payload.Input {
		var v any
		if json.Unmarshal(raw, &v) == nil {
			collectFastInputText(v, &parts)
		}
	}
	return strings.Join(parts, "\n")
}

func collectFastInputText(v any, out *[]string) {
	switch x := v.(type) {
	case string:
		if strings.TrimSpace(x) != "" {
			*out = append(*out, x)
		}
	case []any:
		for _, item := range x {
			collectFastInputText(item, out)
		}
	case map[string]any:
		for k, val := range x {
			switch k {
			case "image_url", "encrypted_content", "type", "role", "status", "detail", "id":
				continue
			}
			collectFastInputText(val, out)
		}
	}
}

func (r *fastSSEReq) assertFastRequest(t *testing.T, wantPrompt string, wantSubstrings ...string) {
	t.Helper()
	if !r.payload.Stream {
		t.Fatalf("request #%d: expected stream=true, got body: %s", r.seq, r.rawBody)
	}
	if len(r.payload.Tools) != 0 {
		t.Fatalf("request #%d: expected no tools in fast loop, got %d tools", r.seq, len(r.payload.Tools))
	}
	text := r.inputText()
	if wantPrompt != "" && r.payload.Instructions != wantPrompt && !strings.Contains(text, wantPrompt) {
		t.Fatalf("request #%d: FastPrompt missing from both instructions (%d bytes) and developer input", r.seq, len(r.payload.Instructions))
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(text, want) {
			t.Fatalf("request #%d: input text missing %q;\nfull input text:\n%s", r.seq, want, text)
		}
	}
}

type fastSSEStream struct {
	req    *fastSSEReq
	respID string
	msgID  string
	buf    strings.Builder
	closed bool
}

func (r *fastSSEReq) openStream() *fastSSEStream {
	s := &fastSSEStream{
		req:    r,
		respID: fmt.Sprintf("resp_fast_%d", r.seq),
		msgID:  fmt.Sprintf("msg_fast_%d", r.seq),
	}
	s.emit("response.created", map[string]any{
		"type": "response.created",
		"response": map[string]any{
			"id":     s.respID,
			"status": "in_progress",
		},
	})
	s.emit("response.output_item.added", map[string]any{
		"type":         "response.output_item.added",
		"output_index": 0,
		"item": map[string]any{
			"id":      s.msgID,
			"type":    "message",
			"status":  "in_progress",
			"role":    "assistant",
			"content": []any{},
		},
	})
	s.emit("response.content_part.added", map[string]any{
		"type":          "response.content_part.added",
		"item_id":       s.msgID,
		"output_index":  0,
		"content_index": 0,
		"part": map[string]any{
			"type": "output_text",
			"text": "",
		},
	})
	return s
}

// emit hands one frame to the handler, or drops it if the handler has already
// returned, as a real server's late output would be after a client cancel.
func (s *fastSSEStream) emit(event string, payload any) {
	b, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	select {
	case s.req.frames <- fmt.Appendf(nil, "event: %s\ndata: %s\n\n", event, b):
	case <-s.req.gone:
	}
}

func (s *fastSSEStream) delta(chunk string) {
	s.buf.WriteString(chunk)
	s.emit("response.output_text.delta", map[string]any{
		"type":          "response.output_text.delta",
		"item_id":       s.msgID,
		"output_index":  0,
		"content_index": 0,
		"delta":         chunk,
	})
}

func (s *fastSSEStream) complete() {
	full := s.buf.String()
	s.emit("response.output_text.done", map[string]any{
		"type":          "response.output_text.done",
		"item_id":       s.msgID,
		"output_index":  0,
		"content_index": 0,
		"text":          full,
	})
	s.emit("response.content_part.done", map[string]any{
		"type":          "response.content_part.done",
		"item_id":       s.msgID,
		"output_index":  0,
		"content_index": 0,
		"part": map[string]any{
			"type": "output_text",
			"text": full,
		},
	})
	msgItem := map[string]any{
		"id":     s.msgID,
		"type":   "message",
		"status": "completed",
		"role":   "assistant",
		"content": []map[string]any{
			{"type": "output_text", "text": full},
		},
	}
	s.emit("response.output_item.done", map[string]any{
		"type":         "response.output_item.done",
		"output_index": 0,
		"item":         msgItem,
	})
	s.emit("response.completed", map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id":           s.respID,
			"status":       "completed",
			"service_tier": "default",
			"reasoning":    map[string]any{"effort": "low"},
			"output":       []any{msgItem},
		},
	})
	s.release()
}

// release ends the response without completing it; it is a no-op after complete.
func (s *fastSSEStream) release() {
	if s.closed {
		return
	}
	s.closed = true
	close(s.req.frames)
}

func (r *fastSSEReq) sendDeltas(deltas ...string) {
	s := r.openStream()
	for _, d := range deltas {
		s.delta(d)
	}
	s.complete()
}

type fastScreen struct {
	frames chan *screen.Shot
	latest atomic.Pointer[screen.Shot]
	seq    atomic.Int64
}

func newFastScreen() *fastScreen {
	fs := &fastScreen{frames: make(chan *screen.Shot, 16)}
	fs.latest.Store(fs.makeShot())
	return fs
}

func (fs *fastScreen) makeShot() *screen.Shot {
	n := fs.seq.Add(1)
	img := image.NewGray(image.Rect(0, 0, 16, 16))
	for i := range img.Pix {
		img.Pix[i] = byte((int(n)*37 + i*13) & 0xff)
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, nil)
	now := time.Now()
	return &screen.Shot{
		JPEG:      buf.Bytes(),
		Width:     1280,
		Height:    720,
		Monitor:   hypr.Monitor{X: 0, Y: 0, Width: 2560, Height: 1440, Scale: 2},
		StartedAt: now,
		TakenAt:   now,
	}
}

func (fs *fastScreen) Start(context.Context) error { return nil }
func (fs *fastScreen) Close() error                { return nil }
func (fs *fastScreen) Latest() *screen.Shot        { return fs.latest.Load() }
func (fs *fastScreen) Frames() <-chan *screen.Shot { return fs.frames }
func (fs *fastScreen) Kick() {
	shot := fs.makeShot()
	fs.latest.Store(shot)
	select {
	case fs.frames <- shot:
	default:
	}
}

type comboGate struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

// fastKeys wraps fakeKeys (reused from agent_test.go) with channel notifications,
// deterministic blocking gates, and scripted failure injection.
type fastKeys struct {
	fakeKeys
	ctx    context.Context
	events chan string

	ctrlMu sync.Mutex
	gates  map[string]*comboGate
	fails  map[string][]error
}

func newFastKeys(ctx context.Context) *fastKeys {
	return &fastKeys{
		ctx:    ctx,
		events: make(chan string, 64),
		gates:  make(map[string]*comboGate),
		fails:  make(map[string][]error),
	}
}

func (k *fastKeys) gate(combo string) (entered <-chan struct{}, release chan struct{}) {
	g := &comboGate{entered: make(chan struct{}), release: make(chan struct{})}
	k.ctrlMu.Lock()
	k.gates[combo] = g
	k.ctrlMu.Unlock()
	return g.entered, g.release
}

func (k *fastKeys) failOnce(combo string, err error) {
	k.ctrlMu.Lock()
	k.fails[combo] = append(k.fails[combo], err)
	k.ctrlMu.Unlock()
}

func (k *fastKeys) Combo(combo string) error {
	k.ctrlMu.Lock()
	if errs := k.fails[combo]; len(errs) > 0 {
		err := errs[0]
		k.fails[combo] = errs[1:]
		k.ctrlMu.Unlock()
		return err
	}
	g := k.gates[combo]
	if g != nil {
		delete(k.gates, combo)
	}
	k.ctrlMu.Unlock()
	if g != nil {
		g.once.Do(func() { close(g.entered) })
		select {
		case <-g.release:
		case <-k.ctx.Done():
			return k.ctx.Err()
		}
	}
	if err := k.fakeKeys.Combo(combo); err != nil {
		return err
	}
	k.events <- "combo " + combo
	return nil
}

func (k *fastKeys) Click(b input.Button, n int) error {
	if err := k.fakeKeys.Click(b, n); err != nil {
		return err
	}
	k.events <- fmt.Sprintf("click%d", n)
	return nil
}

func (k *fastKeys) snapshot() []string {
	k.fakeKeys.mu.Lock()
	defer k.fakeKeys.mu.Unlock()
	return slices.Clone(k.fakeKeys.log)
}

type typeGate struct{ entered, aborted chan struct{} }

type fastSpeechHarness struct {
	t      *testing.T
	ctx    context.Context
	cancel context.CancelCauseFunc

	prompt string
	apps   []App

	server     *httptest.Server
	primary    *fastWSConn
	liveConns  chan *fastWSConn
	requests   chan *fastSSEReq
	reqCount   atomic.Int32
	autoAnswer atomic.Bool // when true, unexpected extra requests answer "done\n" so tests fail cleanly instead of timing out
	extraReqs  []string
	extraMu    sync.Mutex

	screen  *fastScreen
	ptr     fakePointer
	keys    *fastKeys
	audio   chan AudioChunk
	text    chan string
	updates chan string

	typeMu      sync.Mutex
	typedPieces []string
	typedCh     chan string
	typeGate    *typeGate

	runnerMu sync.Mutex
	starts   []string
	runs     []string
	startsCh chan string
	runsCh   chan string

	streamCh   chan stream.Event
	timingsCh  chan StreamTiming
	doneCh     chan struct{}
	doneCount  atomic.Int32
	decisionCh chan stream.DecisionTiming

	session stream.Session
	runDone chan error
	stopped bool
}

func newFastSpeechHarness(t *testing.T, liveTranscription bool) *fastSpeechHarness {
	t.Helper()
	ctx, cancel := context.WithCancelCause(t.Context())
	h := &fastSpeechHarness{
		t:          t,
		ctx:        ctx,
		cancel:     cancel,
		prompt:     stream.FastPrompt("", "", ""),
		apps:       []App{{ID: "example.desktop", Name: "Example"}},
		liveConns:  make(chan *fastWSConn, 16),
		requests:   make(chan *fastSSEReq, 16),
		screen:     newFastScreen(),
		keys:       newFastKeys(ctx),
		audio:      make(chan AudioChunk, 32),
		text:       make(chan string, 8),
		updates:    make(chan string, 4),
		typedCh:    make(chan string, 64),
		startsCh:   make(chan string, 32),
		runsCh:     make(chan string, 32),
		streamCh:   make(chan stream.Event, 256),
		timingsCh:  make(chan StreamTiming, 64),
		doneCh:     make(chan struct{}, 16),
		decisionCh: make(chan stream.DecisionTiming, 32),
		runDone:    make(chan error, 1),
	}

	primaryCh := make(chan *fastWSConn, 1)
	h.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("missing or bad Authorization header: %q", r.Header.Get("Authorization"))
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v1/responses" {
			if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				t.Errorf("unexpected Responses request %s %q", r.Method, r.Header.Get("Content-Type"))
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return
			}
			var payload fastResponsesPayload
			if err := json.Unmarshal(body, &payload); err != nil {
				t.Errorf("decode Responses request: %v", err)
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			seq := int(h.reqCount.Add(1))
			req := &fastSSEReq{
				seq:     seq,
				payload: payload,
				rawBody: string(body),
				reqCtx:  r.Context(),
				frames:  make(chan []byte),
				gone:    make(chan struct{}),
			}
			if h.autoAnswer.Load() {
				h.extraMu.Lock()
				h.extraReqs = append(h.extraReqs, req.inputText())
				h.extraMu.Unlock()
				go req.sendDeltas("done\n")
				req.serve(ctx, w)
				return
			}
			select {
			case h.requests <- req:
			case <-r.Context().Done():
				return
			case <-ctx.Done():
				return
			}
			req.serve(ctx, w)
			return
		}

		if !liveTranscription || r.URL.Query().Get("intent") != "transcription" {
			t.Errorf("unexpected WebSocket path/query: %s", r.URL.String())
			http.Error(w, "unexpected ws", http.StatusBadRequest)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		conn.SetReadLimit(1 << 20)
		var setup fastAudioSetupMsg
		if err := wsjson.Read(ctx, conn, &setup); err != nil {
			conn.CloseNow()
			return
		}
		if setup.Type != "session.update" || setup.Session.Type != "transcription" {
			t.Errorf("unexpected transcription setup: %+v", setup)
			conn.CloseNow()
			return
		}
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.updated"}`)); err != nil {
			conn.CloseNow()
			return
		}
		model := setup.Session.Audio.Input.Transcription.Model
		ws := newFastWSConn(t, ctx, conn, model)
		switch model {
		case "gpt-transcribe":
			select {
			case primaryCh <- ws:
			case <-ctx.Done():
				conn.CloseNow()
				return
			}
		case "gpt-live-transcribe":
			select {
			case h.liveConns <- ws:
			case <-ctx.Done():
				conn.CloseNow()
				return
			}
		default:
			t.Errorf("unexpected transcription model %q", model)
			conn.CloseNow()
			return
		}
		select {
		case <-ws.closed:
		case <-ctx.Done():
			conn.CloseNow()
		}
	}))

	apps := h.apps
	sess, err := (stream.OpenAI{
		URL:          h.server.URL,
		ResponsesURL: h.server.URL + "/v1/responses",
	}).Connect(ctx, stream.SessionConfig{
		APIKey:            "test-key",
		SystemPrompt:      h.prompt,
		LiveTranscription: liveTranscription,
		ParseCommand:      ParseFastCommand,
		LocalCommand: func(text string) (stream.Event, bool) {
			return LocalFastCommand(text, apps)
		},
		OnDecision: func(m stream.DecisionTiming) {
			select {
			case h.decisionCh <- m:
			default:
			}
		},
	})
	if err != nil {
		h.server.Close()
		cancel(nil)
		t.Fatalf("OpenAI.Connect failed: %v", err)
	}
	h.session = sess
	if liveTranscription {
		h.primary = streamRead(t, primaryCh)
	}

	firstFrame := make(chan struct{}, 1)
	hands := &Hands{
		FastMode: true,
		Pointer:  &h.ptr,
		Keys:     h.keys,
		Apps:     h.apps,
		TypeText: func(tctx context.Context, s string) error {
			if err := context.Cause(tctx); err != nil {
				return err
			}
			h.typeMu.Lock()
			g := h.typeGate
			if g != nil {
				h.typeGate = nil
			}
			h.typeMu.Unlock()
			if g != nil {
				close(g.entered)
				<-tctx.Done() // also ends with the harness
				close(g.aborted)
				return context.Cause(tctx)
			}
			h.typeMu.Lock()
			h.typedPieces = append(h.typedPieces, s)
			h.typeMu.Unlock()
			h.typedCh <- s
			return nil
		},
		Start: func(name string, args ...string) error {
			cmd := strings.TrimSpace(name + " " + strings.Join(args, " "))
			h.runnerMu.Lock()
			h.starts = append(h.starts, cmd)
			h.runnerMu.Unlock()
			h.startsCh <- cmd
			return nil
		},
		Run: func(rctx context.Context, name string, args ...string) (string, error) {
			if err := context.Cause(rctx); err != nil {
				return "", err
			}
			cmd := strings.TrimSpace(name + " " + strings.Join(args, " "))
			h.runnerMu.Lock()
			h.runs = append(h.runs, cmd)
			h.runnerMu.Unlock()
			h.runsCh <- cmd
			return "ok\n", nil
		},
	}

	loop := &StreamSession{
		Session:       sess,
		Screen:        h.screen,
		Hands:         hands,
		Audio:         h.audio,
		Text:          h.text,
		Updates:       h.updates,
		FrameInterval: 20 * time.Millisecond,
		GroundClicks:  true,
		FocusedWindow: func() (*hypr.Window, error) {
			return &hypr.Window{Address: "fake-editor", Class: "editor", Title: "Scratch", Size: [2]int{1280, 720}}, nil
		},
		CaptureLabel: func(context.Context, hypr.Monitor) (*screen.Shot, error) {
			t.Error("unexpected CaptureLabel call in fake-desktop test")
			return nil, fmt.Errorf("unexpected CaptureLabel")
		},
		OnFrame: func(*screen.Shot) {
			select {
			case firstFrame <- struct{}{}:
			default:
			}
		},
		OnStream: func(e stream.Event) {
			select {
			case h.streamCh <- e:
			default:
			}
		},
		OnTiming: func(tm StreamTiming) {
			select {
			case h.timingsCh <- tm:
			default:
			}
		},
		OnEvent: func(e Event) {
			if e.Kind == "done" {
				h.doneCount.Add(1)
				select {
				case h.doneCh <- struct{}{}:
				default:
				}
			}
		},
	}

	go func() {
		h.runDone <- loop.Run(ctx)
		close(h.runDone)
	}()
	t.Cleanup(func() { h.stop() })
	streamRead(t, firstFrame)
	return h
}

func (h *fastSpeechHarness) stop() {
	if h.stopped {
		return
	}
	h.stopped = true
	h.cancel(nil)
	_ = h.session.Close()
	select {
	case <-h.runDone:
	case <-time.After(3 * time.Second):
		h.t.Errorf("StreamSession.Run did not exit on shutdown")
	}
	h.server.Close()
}

func (h *fastSpeechHarness) feedAudio() {
	h.audio <- AudioChunk{PCM: bytes.Repeat([]byte{1, 0}, 800)}
}

func (h *fastSpeechHarness) waitStreamEvent(t *testing.T, desc string, match func(stream.Event) bool) stream.Event {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case e := <-h.streamCh:
			if e.Kind == stream.EventError {
				t.Fatalf("unexpected stream error while waiting for %s: %v", desc, e.Err)
			}
			if match(e) {
				return e
			}
		case err := <-h.runDone:
			t.Fatalf("StreamSession exited early while waiting for %s: %v", desc, err)
		case <-deadline:
			t.Fatalf("timed out waiting for stream event: %s", desc)
		}
	}
}

func (h *fastSpeechHarness) startSpeech(t *testing.T, id string) (*fastWSConn, stream.Event) {
	t.Helper()
	h.feedAudio()
	h.primary.waitAudio(t)
	h.primary.send(t, map[string]any{
		"type":    "input_audio_buffer.speech_started",
		"item_id": id,
	})
	ev := h.waitStreamEvent(t, "EventSpeechStart "+id, func(e stream.Event) bool {
		return e.Kind == stream.EventSpeechStart && e.ID == id
	})
	live := streamRead(t, h.liveConns)
	h.feedAudio()
	live.waitAudio(t)
	return live, ev
}

func (h *fastSpeechHarness) speakPartial(t *testing.T, live *fastWSConn, id, delta, wantCumulative string) {
	t.Helper()
	live.send(t, map[string]any{
		"type":    "conversation.item.input_audio_transcription.delta",
		"item_id": "asr_" + id,
		"delta":   delta,
	})
	h.waitStreamEvent(t, fmt.Sprintf("EventLiveTranscript %q", wantCumulative), func(e stream.Event) bool {
		return e.Kind == stream.EventLiveTranscript && e.ID == id && e.Text == wantCumulative
	})
}

func (h *fastSpeechHarness) stopTalking(t *testing.T, id string) {
	t.Helper()
	h.primary.send(t, map[string]any{
		"type":    "input_audio_buffer.committed",
		"item_id": id,
	})
	h.waitStreamEvent(t, "EventSpeechEnd "+id, func(e stream.Event) bool {
		return e.Kind == stream.EventSpeechEnd && e.ID == id
	})
}

func (h *fastSpeechHarness) sendFinal(t *testing.T, id, transcript string) {
	t.Helper()
	h.primary.send(t, map[string]any{
		"type":       "conversation.item.input_audio_transcription.completed",
		"item_id":    id,
		"transcript": transcript,
	})
	h.waitStreamEvent(t, fmt.Sprintf("final EventTranscript %q", transcript), func(e stream.Event) bool {
		return e.Kind == stream.EventTranscript && e.ID == id && e.Final
	})
}

// sendCorrection sends a final transcript that contradicts stale, a call already
// queued. By the time the transcript is visible, that call must be invalid.
func (h *fastSpeechHarness) sendCorrection(t *testing.T, id, transcript string, stale stream.Event) {
	t.Helper()
	h.sendFinal(t, id, transcript)
	select {
	case <-stale.Invalidated:
	default:
		t.Fatalf("final %q was published while queued %s call %s could still start", transcript, stale.Name, stale.Args)
	}
}

// waitActions waits until n key and type calls have been carried out or refused.
func (h *fastSpeechHarness) waitActions(t *testing.T, n int) {
	t.Helper()
	for range n {
		for {
			tm := streamRead(t, h.timingsCh)
			if tm.Name != "key" && tm.Name != "type" {
				continue
			}
			if tm.Err != nil {
				t.Fatalf("%s failed: %v", tm.Name, tm.Err)
			}
			break
		}
	}
}

// nextReqFor returns the next request that asks for words. A look at an older
// wording may precede it, but only if the session has given up on that one.
// The fast loop keeps a response in flight when its caption is the same words
// as the final transcript, so such a caption, passed in same, is accepted as
// well. Pass it only when stream.SameWords holds. Any other request that does
// not mention words must be cancelled before the next one is considered.
func (h *fastSpeechHarness) nextReqFor(t *testing.T, words string, same ...string) *fastSSEReq {
	t.Helper()
	for {
		req := h.nextSSEReq(t)
		in := req.inputText()
		if strings.Contains(in, words) {
			return req
		}
		for _, w := range same {
			if stream.SameWords(w, words) && strings.Contains(in, w) {
				return req
			}
		}
		streamRead(t, req.cancelled())
	}
}

func (h *fastSpeechHarness) nextSSEReq(t *testing.T) *fastSSEReq {
	t.Helper()
	select {
	case req := <-h.requests:
		return req
	case err := <-h.runDone:
		t.Fatalf("StreamSession exited before SSE request arrived: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for Responses SSE request (total seen so far: %d)", h.reqCount.Load())
	}
	panic("unreachable")
}

func (h *fastSpeechHarness) waitKey(t *testing.T, wantCombo string) {
	t.Helper()
	want := "combo " + wantCombo
	got := streamRead(t, h.keys.events)
	if got != want {
		t.Fatalf("desktop key %q, want %q", got, want)
	}
}

func (h *fastSpeechHarness) waitTyped(t *testing.T, want string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		got := h.typedText()
		if got == want {
			return
		}
		if len(got) > len(want) || !strings.HasPrefix(want, got) {
			t.Fatalf("typed text %q diverged from expected %q", got, want)
		}
		select {
		case <-h.typedCh:
		case err := <-h.runDone:
			t.Fatalf("StreamSession exited before typing %q (got %q): %v", want, h.typedText(), err)
		case <-deadline:
			t.Fatalf("timed out waiting for typed text %q (got %q)", want, h.typedText())
		}
	}
}

func (h *fastSpeechHarness) waitStart(t *testing.T, want string) {
	t.Helper()
	got := streamRead(t, h.startsCh)
	if got != want {
		t.Fatalf("fake Start runner got %q, want %q", got, want)
	}
}

func (h *fastSpeechHarness) waitTiming(t *testing.T, name string) StreamTiming {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case tm := <-h.timingsCh:
			if tm.Name == name {
				return tm
			}
		case err := <-h.runDone:
			t.Fatalf("StreamSession exited before timing %q: %v", name, err)
		case <-deadline:
			t.Fatalf("timed out waiting for StreamTiming %q", name)
		}
	}
}

func (h *fastSpeechHarness) waitDecision(t *testing.T) stream.DecisionTiming {
	t.Helper()
	select {
	case m := <-h.decisionCh:
		return m
	case err := <-h.runDone:
		t.Fatalf("StreamSession exited before OnDecision: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for OnDecision (requests=%d)", h.reqCount.Load())
	}
	panic("unreachable")
}

func (h *fastSpeechHarness) waitDone(t *testing.T) {
	t.Helper()
	select {
	case <-h.doneCh:
	case err := <-h.runDone:
		t.Fatalf("StreamSession exited before done event: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for done event (requests=%d keys=%v typed=%q starts=%v)",
			h.reqCount.Load(), h.keys.snapshot(), h.typedText(), h.startsSnapshot())
	}
}

func (h *fastSpeechHarness) assertNoPhantomDone(t *testing.T, stage string) {
	t.Helper()
	if n := h.doneCount.Load(); n != 0 {
		t.Fatalf("phantom done emitted %s (count=%d)", stage, n)
	}
}

// blockNextType holds the next TypeText call in flight until it is cancelled.
func (h *fastSpeechHarness) blockNextType() (entered, aborted <-chan struct{}) {
	g := &typeGate{entered: make(chan struct{}), aborted: make(chan struct{})}
	h.typeMu.Lock()
	h.typeGate = g
	h.typeMu.Unlock()
	return g.entered, g.aborted
}

func (h *fastSpeechHarness) typedText() string {
	h.typeMu.Lock()
	defer h.typeMu.Unlock()
	return strings.Join(h.typedPieces, "")
}

func (h *fastSpeechHarness) startsSnapshot() []string {
	h.runnerMu.Lock()
	defer h.runnerMu.Unlock()
	return slices.Clone(h.starts)
}

func (h *fastSpeechHarness) runsSnapshot() []string {
	h.runnerMu.Lock()
	defer h.runnerMu.Unlock()
	return slices.Clone(h.runs)
}

func (h *fastSpeechHarness) extraRequestsSnapshot() []string {
	h.extraMu.Lock()
	defer h.extraMu.Unlock()
	return slices.Clone(h.extraReqs)
}
