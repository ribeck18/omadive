package daemon

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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
		Type  string
		Audio struct {
			Input struct{ Transcription struct{ Model string } }
		}
	}
}

type flowRequest struct {
	Instructions, Model string
	Tools               []stream.ToolDecl
	Input               []struct {
		Type, Output string
		CallID       string `json:"call_id"`
		Content      []struct {
			Text     string
			ImageURL string `json:"image_url"`
		}
	}
	respond chan string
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

	p.speak(more)
	p.call("4", "type", `{"text":"\nTuesday","submit":true}`, first+more, 3)
	p.next(first+more, 4).respond <- `{"status":"completed","output":[]}`
	p.audio()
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
	p.send(p.primary, `{"type":"conversation.item.input_audio_transcription.completed","item_id":"full","transcript":"A scratch note titled Copper Sky please with a line for Tuesday and a newline"}`)
	// Propose the same title under a new call ID. A call-ID cache alone cannot prevent it.
	p.call("repeat", "type", `{"text":"Copper Sky"}`, first+more, 4)
	r := p.next(first+more, 4)
	r.respond <- `{"status":"completed","output":[]}`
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
	t            *testing.T
	ctx          context.Context
	primary, asr *websocket.Conn
	images       [4][]byte
	prompt       string
	results      []string
	requests     chan flowRequest
	samples      int
}

func TestDirectOpenAIInFlightAtSpeechEnd(t *testing.T) {
	f := setupDirect(t)
	keys := &flowKeys{actions: make(chan string, 2)}
	f.d.hands.Keys = keys
	prompt := stream.SystemPrompt("", "")
	f.d.direct.update(prompt)
	p := startOpenAIFlow(t, f, prompt)
	p.speak("Can you")
	for f.d.snapshot().Transcript != "Can you" {
		select {
		case <-p.ctx.Done():
			t.Fatal("the introductory words did not reach the UI")
		case <-time.After(time.Millisecond):
		}
	}
	f.m.feed(strings.Repeat("aa", 1600))
	p.speak(" press Tab")
	const words = "Can you press Tab"
	first := p.next(words, 1)
	p.send(p.primary, `{"type":"input_audio_buffer.committed","item_id":"full"}`)
	p.send(p.primary, `{"type":"conversation.item.input_audio_transcription.completed","item_id":"full","transcript":"Can you press Tab"}`)
	for f.d.snapshot().State != "thinking" {
		select {
		case <-p.ctx.Done():
			t.Fatal("missing speech end")
		case <-time.After(time.Millisecond):
		}
	}
	first.respond <- `{"status":"completed","output":[{"type":"function_call","call_id":"tab","name":"key","arguments":"{\"combo\":\"Tab\"}"}]}`
	p.results = append(p.results, "tab")
	next := p.next(words, 2)
	if len(keys.actions) != 1 || <-keys.actions != "key Tab" {
		t.Fatal("expected exactly one Tab before the final continuation")
	}
	next.respond <- `{"status":"completed","output":[]}`
	if reply := f.d.handle(ipc.Request{Cmd: "stop"}); !reply.OK {
		t.Fatal(reply.Error)
	}
}

func startOpenAIFlow(t *testing.T, f *directFixture, prompt string) *flowServer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	p := &flowServer{t: t, ctx: ctx, prompt: prompt, requests: make(chan flowRequest, 1)}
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
	var first atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v1/responses" {
			var r flowRequest
			if err := json.NewDecoder(req.Body).Decode(&r); err != nil {
				t.Error(err)
				return
			}
			r.respond = make(chan string, 1)
			select {
			case p.requests <- r:
			case <-ctx.Done():
				return
			}
			select {
			case data := <-r.respond:
				fmt.Fprint(w, data)
			case <-ctx.Done():
			case <-req.Context().Done():
			}
			return
		}
		if req.URL.Query().Get("intent") != "transcription" {
			t.Error("expected transcription-only WebSocket")
		}
		c, err := websocket.Accept(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		c.SetReadLimit(1 << 20)
		ch := main
		if first.Swap(true) {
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
	f.d.direct.provider = stream.OpenAI{URL: server.URL, ResponsesURL: server.URL + "/v1/responses"}
	connect := func(ch chan *websocket.Conn) *websocket.Conn {
		t.Helper()
		select {
		case c := <-ch:
			m := p.read(c)
			if m.Type != "session.update" {
				t.Fatalf("expected configuration, got %q", m.Type)
			}
			model := m.Session.Audio.Input.Transcription.Model
			if m.Session.Type != "transcription" || ch == main && model != "gpt-transcribe" || ch == side && model != "gpt-live-transcribe" {
				t.Fatal("unexpected audio setup", model)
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
	p.audio()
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

func (p *flowServer) audio() {
	m := p.read(p.primary)
	if m.Type != "input_audio_buffer.append" {
		p.t.Fatalf("unexpected audio event %s", m.Type)
	}
	p.samples += len(m.Audio) / 2
}

func (p *flowServer) next(speech string, wantFrame int) flowRequest {
	p.t.Helper()
	var r flowRequest
	select {
	case r = <-p.requests:
	case <-p.ctx.Done():
		p.t.Fatal("missing Terra decision")
	}
	if r.Model != "gpt-6.1-terra" || r.Instructions != p.prompt || len(r.Tools) != len(stream.DesktopTools("openai")) {
		p.t.Fatal("missing model, instructions or tools")
	}
	var text string
	images, outputs := 0, 0
	for _, item := range r.Input {
		if item.Type == "function_call_output" {
			if outputs >= len(p.results) || item.CallID != p.results[outputs] || item.Output == "" || strings.HasPrefix(item.Output, "ERROR") {
				p.t.Fatalf("unexpected tool result %s: %s", item.CallID, item.Output)
			}
			outputs++
		}
		for _, part := range item.Content {
			if part.ImageURL != "" {
				if part.ImageURL != "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(p.images[wantFrame-1]) {
					p.t.Fatalf("expected frame %d", wantFrame)
				}
				images++
			}
			text += part.Text
		}
	}
	if images != 1 || !strings.Contains(text, speech) || outputs != len(p.results) {
		p.t.Fatalf("expected %d results and one frame, got %d results and %d frames, text %s", len(p.results), outputs, images, text)
	}
	return r
}

func (p *flowServer) call(id, name, args, speech string, wantFrame int) {
	p.t.Helper()
	r := p.next(speech, wantFrame)
	p.results = append(p.results, id)
	r.call(id, name, args)
}

func (r flowRequest) call(id, name, args string) {
	r.respond <- fmt.Sprintf(`{"status":"completed","output":[{"type":"function_call","call_id":%q,"name":%q,"arguments":%q}]}`, id, name, args)
}

// Hold the first desktop write open until the second decision has actually
// reached the model. A loop that merely buffers audio until the write ends
// cannot pass. No browser or mail-specific speech recognition is involved.
func TestDirectOpenAIPlansWhileActing(t *testing.T) {
	f := setupDirect(t)
	started, release := make(chan struct{}), make(chan struct{})
	opened := make(chan string, 2)
	f.d.hands.TypeText = func(ctx context.Context, text string) error {
		if text != "Mercury" {
			t.Errorf("unexpected typed text %q", text)
		}
		close(started)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			return nil
		}
	}
	f.d.hands.Start = func(name string, args ...string) error {
		opened <- name + " " + strings.Join(args, " ")
		return nil
	}
	prompt := stream.SystemPrompt("", "")
	f.d.direct.update(prompt)
	p := startOpenAIFlow(t, f, prompt)
	const first = "Type Mercury"
	const more = " and open https://project.example.org"
	p.speak(first)
	p.call("title", "type", `{"text":"Mercury"}`, first, 1)
	select {
	case <-started:
	case <-p.ctx.Done():
		t.Fatal("desktop write never started")
	}
	f.m.feed(strings.Repeat("aa", 1600))
	p.audio()
	p.speak(more)
	// No orphaned call or imaginary success while typing is blocked.
	p.results = nil
	ahead := p.next(first+more, 1)
	body, _ := json.Marshal(ahead.Input)
	if !bytes.Contains(body, []byte("Action in progress")) || !bytes.Contains(body, []byte("Mercury")) {
		t.Fatal("planner missed the ongoing action")
	}
	ahead.call("site", "open_url", `{"url":"https://project.example.org"}`)
	select {
	case <-opened:
		t.Fatal("proposal overtook its dependency")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	p.results = []string{"title", "site"}
	r := p.next(first+more, 3)
	if len(opened) != 1 || <-opened != "xdg-open https://project.example.org" {
		t.Fatal("did not use the prepared next action exactly once")
	}
	r.respond <- `{"status":"completed","output":[]}`
	if reply := f.d.handle(ipc.Request{Cmd: "stop"}); !reply.OK {
		t.Fatal(reply.Error)
	}
}
