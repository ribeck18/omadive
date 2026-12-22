package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/jpeg"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

type flowKeys struct {
	agent.Keyboard
	actions chan string
}

func (k *flowKeys) Combo(combo string) error {
	k.actions <- "key " + combo
	return nil
}

type flowCapture struct {
	testCapture
	frames chan *screen.Shot
	next   [][]byte
}

func (c *flowCapture) Frames() <-chan *screen.Shot { return c.frames }
func (c *flowCapture) Kick() {
	if len(c.next) == 0 {
		return
	}
	s := c.shot
	s.JPEG, c.next = c.next[0], c.next[1:]
	s.StartedAt, s.TakenAt = time.Now(), time.Now()
	c.frames <- &s
}

type flowMessage struct {
	Type    string
	Audio   []byte
	Session struct {
		Instructions string
		Tools        []stream.ToolDecl
	}
	Item struct {
		Type, Output string
		CallID       string `json:"call_id"`
		Content      []struct {
			Text     string
			ImageURL string `json:"image_url"`
		}
	}
	Response struct {
		Metadata     map[string]string
		Conversation string
	}
}

// Drive the real daemon, audio pumps, two OpenAI sockets and desktop executor.
// Only the devices and the remote model are simulated. The VAD commits once
// the model has seen the results of both parts of the evolving request.
func TestDirectOpenAIFlowWhileSpeaking(t *testing.T) {
	f := setupDirect(t)
	keys := &flowKeys{actions: make(chan string, 8)}
	f.d.hands.Keys = keys
	f.d.hands.TypeText = func(_ context.Context, s string) error {
		keys.actions <- "type " + s
		return nil
	}
	var binds []hypr.Bind
	for _, mask := range []int{65, 68, 69, 72, 73} {
		for key := 'A'; key <= 'Z'; key++ {
			binds = append(binds, hypr.Bind{Key: string(key), Modmask: mask, Description: fmt.Sprintf("Workspace shortcut %d", len(binds))})
		}
	}
	binds = append(binds, hypr.Bind{Key: "N", Modmask: 64, Description: "New scratch note"})
	prompt := stream.SystemPrompt(agent.Cheatsheet(binds), "theme list — List installed themes")
	f.d.direct.update(prompt)

	p := startOpenAIFlow(t, f, prompt)
	f.d.direct.mu.Lock()
	run := f.d.direct.current
	f.d.direct.mu.Unlock()
	feed := func() {
		f.d.direct.mu.Lock()
		f.m.feed(strings.Repeat("aa", 1600))
		f.d.direct.mu.Unlock()
	}
	const first = "A scratch note titled Copper Sky please"
	const more = " with a line for Tuesday and a newline"
	p.speak(first)
	p.call("1", "key", `{"combo":"SUPER+N"}`, first, 1)
	// Audio must keep flowing while the model consumes the changed desktop.
	feed()
	p.call("2", "type", `{"text":"Copper Sky"}`, first, 2)
	p.call("3", "done", `{}`, first, 3)
	p.until("function_call_output")
	p.speak(more)
	p.call("4", "type", `{"text":"\nTuesday","submit":true}`, first+more, 3)
	p.call("5", "done", `{}`, first+more, 4)
	p.until("function_call_output")
	if p.samples < 4800 {
		t.Fatal("microphone audio did not reach the primary session while working")
	}
	for _, want := range []string{"key SUPER+N", "type Copper Sky", "type \nTuesday\n"} {
		select {
		case got := <-keys.actions:
			if got != want {
				t.Fatalf("desktop action %q, want %q", got, want)
			}
		default:
			t.Fatalf("%q missing before speech end", want)
		}
	}
	p.send(p.primary, `{"type":"input_audio_buffer.committed","item_id":"full"}`)
	// The final model sees the full audio and mistakenly proposes repeating
	// the title under a new call ID. A call-ID cache alone cannot prevent it.
	p.call("repeat", "type", `{"text":"Copper Sky"}`, "", 4)
	if r := p.until("response.create").Response; r.Metadata["omadive_live"] != "" || r.Conversation == "none" {
		t.Fatal("final audio did not continue the same conversation")
	}
	p.send(p.primary, `{"type":"response.created","response":{"id":"final"}}`)
	p.send(p.primary, `{"type":"response.done","response":{"id":"final","status":"completed","output":[]}}`)
	for f.d.snapshot().State != "idle" {
		select {
		case <-p.ctx.Done():
			t.Fatalf("session did not complete, status %+v", f.d.snapshot())
		case <-time.After(time.Millisecond):
		}
	}
	if got := f.d.snapshot(); got.Error != "" || !got.StreamConnected || !got.AlwaysLive {
		t.Fatalf("session failed to return to listening: %+v", got)
	}
	if reply := f.d.handle(ipc.Request{Cmd: "stop"}); !reply.OK {
		t.Fatal(reply.Error)
	}
	select {
	case <-run.finished:
	case <-p.ctx.Done():
		t.Fatal("stop failed to end session")
	}
	if len(keys.actions) != 0 {
		t.Fatalf("repeated action %q", <-keys.actions)
	}
}

type flowServer struct {
	t                  *testing.T
	ctx                context.Context
	primary, asr       *websocket.Conn
	images             [4][]byte
	result, transcript string
	frame, samples     int
	revision           uint64
}

func startOpenAIFlow(t *testing.T, f *directFixture, prompt string) *flowServer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	p := &flowServer{t: t, ctx: ctx}
	// Distinct, full-size JPEGs catch accidental use of a small preview budget.
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range p.images {
		img := image.NewGray(image.Rect(0, 0, 800, 480))
		for j := range img.Pix {
			img.Pix[j] = byte(rng.Uint32())
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, nil); err != nil {
			t.Fatal(err)
		}
		p.images[i] = buf.Bytes()
	}
	f.d.direct.newScreen = func(context.CancelCauseFunc) screen.Stream {
		c := &flowCapture{frames: make(chan *screen.Shot, len(p.images)), next: p.images[1:]}
		c.shot = screen.Shot{JPEG: p.images[0], Width: 800, Height: 480, StartedAt: time.Now(), TakenAt: time.Now()}
		return c
	}

	main, side := make(chan *websocket.Conn, 1), make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c, err := websocket.Accept(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		c.SetReadLimit(1 << 20)
		ch := main
		if req.URL.Query().Get("intent") == "transcription" {
			ch = side
		}
		select {
		case ch <- c:
			<-ctx.Done()
		case <-ctx.Done():
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(cancel)
	f.d.direct.provider = stream.OpenAI{URL: server.URL}
	connect := func(ch chan *websocket.Conn) *websocket.Conn {
		t.Helper()
		select {
		case c := <-ch:
			m := p.read(c)
			if m.Type != "session.update" {
				t.Fatalf("expected configuration, got %q", m.Type)
			}
			if ch == main && (m.Session.Instructions != prompt || len(m.Session.Tools) != len(stream.DesktopTools("openai"))) {
				t.Fatal("primary missing shortcuts, command catalog or desktop tools")
			}
			p.send(c, `{"type":"session.updated"}`)
			return c
		case <-ctx.Done():
			t.Fatalf("connect timed out, status %+v", f.d.snapshot())
			return nil
		}
	}
	if reply := f.d.handle(ipc.Request{Cmd: "live"}); !reply.OK {
		t.Fatal(reply.Error)
	}
	p.primary = connect(main)
	f.d.direct.mu.Lock()
	f.m.feed(strings.Repeat("aa", 1600))
	f.d.direct.mu.Unlock()
	p.until("input_audio_buffer.append")
	p.send(p.primary, `{"type":"input_audio_buffer.speech_started","item_id":"full","audio_start_ms":0}`)
	p.asr = connect(side)
	return p
}

func (p *flowServer) read(c *websocket.Conn) flowMessage {
	p.t.Helper()
	var m flowMessage
	if err := wsjson.Read(p.ctx, c, &m); err != nil {
		p.t.Fatal(err)
	}
	return m
}

func (p *flowServer) send(c *websocket.Conn, msg string) {
	p.t.Helper()
	if err := c.Write(p.ctx, websocket.MessageText, []byte(msg)); err != nil {
		p.t.Fatal(err)
	}
}

func (p *flowServer) speak(words string) {
	p.t.Helper()
	for samples := 0; samples < 2400; {
		m := p.read(p.asr)
		if m.Type != "input_audio_buffer.append" || len(m.Audio) == 0 {
			p.t.Fatalf("missing microphone audio, got %q", m.Type)
		}
		samples += len(m.Audio) / 2
	}
	p.send(p.asr, fmt.Sprintf(`{"type":"conversation.item.input_audio_transcription.delta","item_id":"audio","delta":%q}`, words))
}

func (p *flowServer) until(want string) flowMessage {
	p.t.Helper()
	for {
		m := p.read(p.primary)
		switch m.Type {
		case "input_audio_buffer.append":
			p.samples += len(m.Audio) / 2
			if want == m.Type {
				return m
			}
		case "conversation.item.create":
			for _, part := range m.Item.Content {
				if part.ImageURL != "" {
					if p.frame >= len(p.images) || part.ImageURL != "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(p.images[p.frame]) {
						p.t.Fatalf("unexpected desktop frame %d", p.frame)
					}
					p.frame++
				} else {
					p.transcript = part.Text
				}
			}
			if m.Item.Type == "function_call_output" {
				if m.Item.CallID != p.result || m.Item.Output == "" || strings.HasPrefix(m.Item.Output, "ERROR") {
					p.t.Fatalf("expected result for %q, got %q: %s", p.result, m.Item.CallID, m.Item.Output)
				}
				p.result = ""
				if want == "function_call_output" {
					return m
				}
			}
		case "response.create", "input_audio_buffer.commit":
			if m.Type != want || p.result != "" {
				p.t.Fatalf("expected %s, got %s with pending output %q", want, m.Type, p.result)
			}
			return m
		}
	}
}

func (p *flowServer) call(id, name, args, speech string, wantFrame int) {
	p.t.Helper()
	r := p.until("response.create").Response
	rev := r.Metadata["omadive_live"]
	if r.Conversation == "none" || p.frame != wantFrame || !strings.Contains(p.transcript, speech) {
		p.t.Fatalf("call %s: revision %q, conversation %q, frames %d, instruction %q", id, rev, r.Conversation, p.frame, p.transcript)
	}
	p.result = id
	header := fmt.Sprintf(`"id":"r%s"`, id)
	if speech != "" {
		n, err := strconv.ParseUint(rev, 10, 64)
		if err != nil || n <= p.revision {
			p.t.Fatalf("expected live revision after %d, got %q", p.revision, rev)
		}
		p.revision = n
		header += fmt.Sprintf(`,"metadata":{"omadive_live":%q}`, rev)
	} else if rev != "" {
		p.t.Fatalf("still live after speech end, revision %q", rev)
	}
	p.send(p.primary, `{"type":"response.created","response":{`+header+`}}`)
	p.send(p.primary, fmt.Sprintf(`{"type":"response.done","response":{%s,"status":"completed","output":[{"type":"function_call","call_id":%q,"name":%q,"arguments":%q}]}}`, header, id, name, args))
}
