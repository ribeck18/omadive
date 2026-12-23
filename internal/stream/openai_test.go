package stream

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type openAIRequest struct {
	Type    string
	Session struct {
		Type, Instructions string
		Audio              struct {
			Input struct {
				Format struct {
					Type string
					Rate int
				}
				VAD           json.RawMessage `json:"turn_detection"`
				Transcription struct {
					Model, Delay string
					Languages    []string
				}
			}
			Output json.RawMessage
		}
		Tools []ToolDecl
	}
	Audio []byte
}

type postedRequest struct {
	body      string
	respond   chan string
	cancelled <-chan struct{}
}

type openAIPeer struct {
	t    *testing.T
	ctx  context.Context
	conn *websocket.Conn
	Session
	setup    openAIRequest
	live     <-chan *openAIPeer
	requests <-chan postedRequest
	spares   <-chan *websocket.Conn // later connections to the same endpoint
}

func (p *openAIPeer) next() postedRequest {
	p.t.Helper()
	select {
	case req := <-p.requests:
		return req
	case <-p.ctx.Done():
		p.t.Fatal("missing Responses request")
		return postedRequest{}
	}
}

func connectOpenAITest(t *testing.T, cfg SessionConfig, ack string) (*openAIPeer, error) {
	t.Helper()
	return connectOpenAITransport(t, cfg, ack, nil)
}

func connectOpenAITransport(t *testing.T, cfg SessionConfig, ack string, upgrade http.HandlerFunc) (*openAIPeer, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)

	cfg.APIKey = "test-key"
	ready := make(chan *openAIPeer, 1)
	live := make(chan *openAIPeer, 3)
	requests := make(chan postedRequest, 8)
	var connected atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("missing authorization")
		}
		if r.URL.Path == "/v1/responses" {
			if upgrade != nil && r.Method == http.MethodGet {
				upgrade(w, r)
				return
			}
			if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" {
				t.Error("bad Responses headers")
			}
			b, err := io.ReadAll(r.Body)
			if err != nil {
				return
			}
			req := postedRequest{string(b), make(chan string, 1), r.Context().Done()}
			select {
			case requests <- req:
			case <-ctx.Done():
				return
			}
			select {
			case <-r.Context().Done():
			case <-ctx.Done():
			case body := <-req.respond:
				io.WriteString(w, body)
			}
			return
		}
		if !cfg.LiveTranscription || r.URL.Query().Get("intent") != "transcription" || r.URL.Query().Has("model") {
			t.Error("unexpected audio connection")
		}
		// Decide before replying. The next connection can follow immediately.
		later := connected.Swap(true)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		peer := &openAIPeer{t: t, ctx: ctx, conn: conn, live: live, requests: requests}
		if later {
			live <- peer
			return
		}
		if err := wsjson.Read(ctx, conn, &peer.setup); err != nil {
			t.Error(err)
		}
		if err := conn.Write(ctx, websocket.MessageText, []byte(ack)); err != nil {
			t.Error(err)
		}
		ready <- peer
	}))
	t.Cleanup(server.Close)
	t.Cleanup(cancel)
	endpoint := server.URL + "/v1/responses"
	if upgrade != nil {
		endpoint = "ws" + strings.TrimPrefix(endpoint, "http")
	}
	session, err := (OpenAI{URL: server.URL, ResponsesURL: endpoint}).Connect(ctx, cfg)
	peer := &openAIPeer{t: t, ctx: ctx, requests: requests}
	if cfg.LiveTranscription {
		select {
		case peer = <-ready:
			t.Cleanup(func() { peer.conn.CloseNow() })
		case <-ctx.Done():
			t.Fatal("setup timed out", err)
		}
	}
	peer.Session = session
	if session != nil {
		t.Cleanup(func() { session.Close() })
	}
	return peer, err
}

func newOpenAIPeer(t *testing.T, cfg SessionConfig) *openAIPeer {
	t.Helper()
	p, err := connectOpenAITest(t, cfg, liveAck)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LiveTranscription {
		s := p.setup.Session
		if s.Type != "transcription" || s.Audio.Input.Transcription.Model != "gpt-transcribe" || s.Audio.Output != nil || len(s.Tools) != 0 || s.Instructions != "" {
			t.Fatalf("expected transcription-only session, got %+v", s)
		}
	}
	return p
}

func (p *openAIPeer) send(msg string) {
	p.t.Helper()
	p.must(p.conn.Write(p.ctx, websocket.MessageText, []byte(msg)))
}

func (p *openAIPeer) must(err error) {
	p.t.Helper()
	if err != nil {
		p.t.Fatal(err)
	}
}

func (p *openAIPeer) read(kind string) openAIRequest {
	p.t.Helper()
	var v openAIRequest
	p.must(wsjson.Read(p.ctx, p.conn, &v))
	if v.Type != kind {
		p.t.Fatalf("expected %s, got %s", kind, v.Type)
	}
	return v
}

func (p *openAIPeer) event(kind EventKind) Event {
	p.t.Helper()
	select {
	case e := <-p.Events():
		if e.Kind != kind {
			p.t.Fatalf("expected event kind %d, got %+v", kind, e)
		}
		return e
	case <-p.ctx.Done():
		p.t.Fatalf("timed out waiting for event kind %d", kind)
		return Event{}
	}
}

func TestOpenAIErrors(t *testing.T) {
	if _, err := (OpenAI{}).Connect(t.Context(), SessionConfig{}); err == nil {
		t.Fatal("accepted empty key")
	}
	bad := `{"type":"error","error":{"code":"invalid_request_error","message":"rejected test-key"}}`
	_, err := connectOpenAITest(t, SessionConfig{LiveTranscription: true}, bad)
	if err == nil || strings.Contains(err.Error(), "test-key") || !strings.Contains(err.Error(), "invalid_request_error") {
		t.Fatalf("expected redaction: %v", err)
	}
}
func TestOpenAIResampleAcrossOddChunks(t *testing.T) {
	samples := func(data ...int16) []byte {
		var buf []byte
		for _, v := range data {
			buf = binary.LittleEndian.AppendUint16(buf, uint16(v))
		}
		return buf
	}
	src := samples(-6, -3, 0, 3, 6, 9)
	want := samples(-6, -5, -3, -1, 1, 3, 5, 7, 9)
	for cut := 0; cut <= len(src); cut += 2 {
		var p pcm24
		got := append(p.resample(src[:cut]), p.resample(src[cut:])...)
		if !bytes.Equal(got, want) {
			t.Fatalf("split at byte %d: got %x want %x", cut, got, want)
		}
	}
}
