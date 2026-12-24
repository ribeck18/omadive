// Package ipc implements Omadive's control protocol: newline-delimited JSON over a
// unix socket at $XDG_RUNTIME_DIR/omadive/control.sock. See docs/PROTOCOL.md.
package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const Version = 1

// Request is one client command.
type Request struct {
	V           int    `json:"v"`
	Cmd         string `json:"cmd"`
	Text        string `json:"text,omitempty"`
	Enabled     *bool  `json:"enabled,omitempty"`
	Annotations bool   `json:"annotations,omitempty"`
}

// Reply answers a Request.
type Reply struct {
	OK      bool    `json:"ok"`
	Error   string  `json:"error,omitempty"`
	Version string  `json:"version,omitempty"`
	Status  *Status `json:"status,omitempty"`
	Enabled *bool   `json:"enabled,omitempty"`
}

// Status is the daemon's public state.
type Status struct {
	State           string  `json:"state"`
	Ready           bool    `json:"ready"`
	Model           string  `json:"model"`
	STT             string  `json:"stt,omitempty"`
	Provider        string  `json:"provider"`
	AlwaysLive      bool    `json:"always_live"`      // continuous mic and screen sharing enabled
	StreamConnected bool    `json:"stream_connected"` // direct provider session established
	StreamFPS       float64 `json:"stream_fps"`       // recent frame send rate, zero on a static screen
	Transcript      string  `json:"transcript"`
	Reply           string  `json:"reply"`
	Error           string  `json:"error"`
	Step            int     `json:"step"`
	Since           int64   `json:"since"`
	AlwaysOn        bool    `json:"always_on"` // OpenRouter listening enabled
	Hearing         bool    `json:"hearing"`   // speech in progress
	Pill            Pill    `json:"pill"`
	Usage           *Usage  `json:"usage,omitempty"` // OpenAI only
}

// Usage estimates OpenAI charges in USD since the daemon started.
type Usage struct {
	SessionUSD       float64 `json:"session_usd"`
	ActivePerMin     float64 `json:"active_per_min"` // unavailable (zero) while active_seconds is zero
	ActiveSeconds    float64 `json:"active_seconds"` // while a task was running
	SessionSeconds   float64 `json:"session_seconds"`
	InputTokens      int64   `json:"input_tokens"` // includes cached and cache_write
	CachedTokens     int64   `json:"cached_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	CanceledUSD      float64 `json:"canceled_usd"` // part of session_usd
	SpeechUSD        float64 `json:"speech_usd"`   // part of session_usd
	Decisions        int     `json:"decisions"`
	Incomplete       bool    `json:"incomplete"` // some charges are unknown, so amounts are too low
	Missing          int     `json:"missing"`    // reports without a known charge
	Effort           string  `json:"effort"`     // of the last completed decision, empty if unknown
	Tier             string  `json:"tier"`
}

// Pill is the floating on-screen companion's appearance (from config.toml).
type Pill struct {
	Enabled   bool   `json:"enabled"`
	Character string `json:"character"` // pill | raindrop | octagon | dots
	Palette   string `json:"palette"`   // aurora | iris | signal | ember | bloom | moss | mono
	Position  string `json:"position"`  // bottom-center | bottom-left | bottom-right | top-center | top-left | top-right
}

// Annotation is a temporary click-through drawing shown on one monitor.
// Coordinates are global logical (Hyprland layout) coordinates.
type Annotation struct {
	ID      string  `json:"id,omitempty"`
	Monitor string  `json:"monitor,omitempty"`
	Shape   string  `json:"shape"` // line | arrow | box | circle | clear | expire
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	EndX    float64 `json:"end_x"`
	EndY    float64 `json:"end_y"`
	Ms      int     `json:"ms,omitempty"`
}

// Event is pushed to subscribers.
type Event struct {
	Type    string  `json:"type"`
	Status  *Status `json:"status,omitempty"`
	Value   float64 `json:"value,omitempty"`
	Text    string  `json:"text,omitempty"`
	Final   bool    `json:"final,omitempty"`
	Op      string  `json:"op,omitempty"`
	Summary string  `json:"summary,omitempty"`
	Message string  `json:"message,omitempty"`
	// cursor and action events: global logical (Hyprland layout) coordinates
	X          *float64    `json:"x,omitempty"`
	Y          *float64    `json:"y,omitempty"`
	Ms         int         `json:"ms,omitempty"` // cursor: glide duration
	Annotation *Annotation `json:"annotation,omitempty"`
}

// SocketPath returns the control socket location.
func SocketPath() string {
	if p := os.Getenv("OMADIVE_SOCKET"); p != "" {
		return p
	}
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = filepath.Join(os.TempDir(), fmt.Sprintf("omadive-%d", os.Getuid()))
	}
	return filepath.Join(dir, "omadive", "control.sock")
}

// Handler answers one request. It must be fast; long work runs asynchronously.
type Handler func(req Request) Reply

type subscriber struct {
	conn        net.Conn
	annotations bool
}

// Server accepts control connections and fans events out to subscribers.
type Server struct {
	handler  Handler
	snapshot func() Status
	ln       net.Listener

	mu           sync.Mutex
	closed       bool
	subs         map[chan []byte]subscriber
	onDisconnect []func(remaining int)
}

// Subscribers is the number of connected event subscribers (bar plugin, omadive watch).
func (s *Server) Subscribers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.subs)
}

// AnnotationSubscribers is the number of connected subscribers that advertised
// support for rendering temporary screen annotations.
func (s *Server) AnnotationSubscribers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, sub := range s.subs {
		if sub.annotations {
			n++
		}
	}
	return n
}

// OnDisconnect registers a callback invoked whenever an event subscriber
// disconnects, receiving the number of subscribers still connected.
func (s *Server) OnDisconnect(fn func(remaining int)) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	s.onDisconnect = append(s.onDisconnect, fn)
	s.mu.Unlock()
}

// Listen creates the socket (removing a stale one) and starts serving.
func Listen(path string, h Handler, snapshot func() Status) (*Server, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if c, err := net.DialTimeout("unix", path, 200*time.Millisecond); err == nil {
		c.Close()
		return nil, errors.New("omadive daemon already running")
	}
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(path, 0o600)
	s := &Server{handler: h, snapshot: snapshot, ln: ln, subs: map[chan []byte]subscriber{}}
	go s.accept()
	return s, nil
}

func (s *Server) Close() error {
	var err error
	if s.ln != nil {
		err = s.ln.Close()
	}
	s.mu.Lock()
	s.closed = true
	conns := make([]net.Conn, 0, len(s.subs))
	for _, sub := range s.subs {
		if sub.conn != nil {
			conns = append(conns, sub.conn)
		}
	}
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	return err
}

// Publish sends an event to every subscriber without blocking; slow
// subscribers drop events (status is resent on every change anyway).
func (s *Server) Publish(ev Event) {
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	b = append(b, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.subs {
		select {
		case ch <- b:
		default:
		}
	}
}

func (s *Server) accept() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.serve(c)
	}
}

func (s *Server) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, err := r.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	var req Request
	if err := json.Unmarshal(line, &req); err != nil {
		writeJSON(c, Reply{OK: false, Error: "bad request: " + err.Error()})
		return
	}
	if req.Cmd == "subscribe" {
		s.subscribe(c, r, req.Annotations)
		return
	}
	writeJSON(c, s.handler(req))
}

func (s *Server) subscribe(c net.Conn, r *bufio.Reader, annotations bool) {
	ch := make(chan []byte, 256)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if s.subs == nil {
		s.subs = map[chan []byte]subscriber{}
	}
	s.subs[ch] = subscriber{conn: c, annotations: annotations}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.subs, ch)
		remaining := len(s.subs)
		hooks := append(([]func(int))(nil), s.onDisconnect...)
		s.mu.Unlock()
		for _, fn := range hooks {
			fn(remaining)
		}
	}()
	writeJSON(c, Reply{OK: true})
	st := s.snapshot()
	writeJSON(c, Event{Type: "status", Status: &st})

	// Detect client hang-up.
	done := make(chan struct{})
	go func() {
		buf := make([]byte, 512)
		for {
			if _, err := r.Read(buf); err != nil {
				close(done)
				return
			}
		}
	}()
	for {
		select {
		case b := <-ch:
			_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
			if _, err := c.Write(b); err != nil {
				return
			}
		case <-done:
			return
		}
	}
}

func writeJSON(c net.Conn, v any) {
	b, _ := json.Marshal(v)
	b = append(b, '\n')
	_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, _ = c.Write(b)
}

// Call sends one request and returns the reply.
func Call(ctx context.Context, req Request) (Reply, error) {
	req.V = Version
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", SocketPath())
	if err != nil {
		return Reply{}, fmt.Errorf("omadive daemon not running: %w", err)
	}
	defer c.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(dl)
	}
	b, _ := json.Marshal(req)
	if _, err := c.Write(append(b, '\n')); err != nil {
		return Reply{}, err
	}
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		return Reply{}, err
	}
	var rep Reply
	if err := json.Unmarshal(line, &rep); err != nil {
		return Reply{}, err
	}
	if !rep.OK && rep.Error != "" {
		return rep, errors.New(rep.Error)
	}
	return rep, nil
}

// Subscribe streams events until ctx ends or the connection drops.
func Subscribe(ctx context.Context, fn func(Event)) error {
	return subscribe(ctx, Request{V: Version, Cmd: "subscribe"}, fn)
}

// SubscribeAnnotations streams events and advertises annotation rendering support.
func SubscribeAnnotations(ctx context.Context, fn func(Event)) error {
	return subscribe(ctx, Request{V: Version, Cmd: "subscribe", Annotations: true}, fn)
}

func subscribe(ctx context.Context, req Request, fn func(Event)) error {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", SocketPath())
	if err != nil {
		return fmt.Errorf("omadive daemon not running: %w", err)
	}
	defer c.Close()
	go func() { <-ctx.Done(); c.Close() }()
	b, _ := json.Marshal(req)
	if _, err := c.Write(append(b, '\n')); err != nil {
		return err
	}
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	first := true
	for sc.Scan() {
		if first { // the {"ok":true} ack
			first = false
			continue
		}
		var ev Event
		if json.Unmarshal(sc.Bytes(), &ev) == nil {
			fn(ev)
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	return sc.Err()
}
