package daemon

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/llm"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
	"github.com/ribeck18/omadive/internal/voice"
)

// Exercise IPC → daemon → real agent pumps with controlled media, a virtual
// clock and a provider that can rotate mid-request. No devices or API keys.
type testMic struct {
	mu  sync.Mutex
	tap func([]byte)
}

func (m *testMic) AudioTap(f func([]byte)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tap = f
}
func (m *testMic) feed(s string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tap != nil {
		m.tap([]byte(s))
	}
}

type testCapture struct {
	shot    screen.Shot
	stopped context.CancelCauseFunc
	closed  bool
}

func (*testCapture) Start(context.Context) error { return nil }
func (c *testCapture) Latest() *screen.Shot      { return &c.shot }
func (*testCapture) Frames() <-chan *screen.Shot { return nil }
func (*testCapture) Kick()                       {}
func (c *testCapture) Close() error              { c.closed = true; return nil }

type testProvider struct{ sessions []*testSession }

func (p *testProvider) Connect(_ context.Context, cfg stream.SessionConfig) (stream.Session, error) {
	s := &testSession{cfg: cfg, events: make(chan stream.Event, 8)}
	p.sessions = append(p.sessions, s)
	return s, nil
}

type testSession struct {
	cfg          stream.SessionConfig
	events       chan stream.Event
	audio        []string
	frames       int
	text, prompt string
	results      []string
	closed       bool
}

func (s *testSession) SendAudio(_ context.Context, pcm []byte) error {
	s.audio = append(s.audio, string(pcm))
	return nil
}
func (s *testSession) SendText(_ context.Context, text string) error { s.text = text; return nil }
func (s *testSession) SendFrame(context.Context, []byte) error       { s.frames++; return nil }
func (s *testSession) SendToolResult(_ context.Context, id, _, _ string, _ bool) error {
	s.results = append(s.results, id)
	return nil
}
func (s *testSession) UpdateContext(_ context.Context, prompt string) error {
	s.prompt = prompt
	return nil
}
func (s *testSession) Events() <-chan stream.Event { return s.events }
func (s *testSession) Close() error                { s.closed = true; return nil }

type directFixture struct {
	d        *Daemon
	m        testMic
	p        testProvider
	captures []*testCapture
}

func setupDirect(t *testing.T) *directFixture {
	t.Helper()
	cfg := config.Default()
	cfg.Provider = "openai"
	cfg.StopOnMouseMove = false
	d := &Daemon{cfg: cfg, server: &ipc.Server{}, dev: &input.Device{}, hands: &agent.Hands{}}
	f := &directFixture{d: d}
	d.direct = &directController{ctx: t.Context(), d: d, key: "test", provider: &f.p, model: cfg.ProviderModel(), newScreen: func(cancel context.CancelCauseFunc) screen.Stream {
		c := &testCapture{stopped: cancel}
		f.captures = append(f.captures, c)
		return c
	}}
	d.started.Store(true)
	d.direct.voiceReady(&f.m)
	t.Cleanup(d.direct.shutdown)
	return f
}

func (f *directFixture) command(t *testing.T, cmd, text string) {
	t.Helper()
	if reply := f.d.handle(ipc.Request{Cmd: cmd, Text: text}); !reply.OK {
		t.Fatal(reply.Error)
	}
	synctest.Wait()
}

func (f *directFixture) checkStopped(t *testing.T) {
	t.Helper()
	synctest.Wait()
	st := f.d.snapshot()
	if f.m.tap != nil || st.AlwaysLive || st.StreamConnected || st.StreamFPS != 0 || f.d.direct.current != nil {
		t.Fatalf("stream still active: %+v", st)
	}
	for _, s := range f.p.sessions {
		if !s.closed {
			t.Error("provider left open")
		}
	}
	for _, c := range f.captures {
		if !c.closed {
			t.Error("capture left open")
		}
	}
}

func TestDirectAlwaysListensOnStartup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t)
		f.d.direct.always = f.d.cfg.AlwaysLive
		f.d.direct.voiceReady(&f.m)
		f.m.feed("first")
		synctest.Wait()
		if len(f.p.sessions) != 1 {
			t.Fatal("listener failed to start with the microphone")
		}
		s := f.p.sessions[0]
		if !s.cfg.LiveTranscription || !slices.Equal(s.audio, []string{"first"}) || s.frames != 1 {
			t.Fatalf("audio=%q frames=%d", s.audio, s.frames)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if f.d.snapshot().StreamFPS != 1 {
			t.Fatal("no fps")
		}
		time.Sleep(5 * time.Minute)
		f.m.feed("follow-up")
		synctest.Wait()
		if !f.d.snapshot().StreamConnected || !slices.Equal(s.audio, []string{"first", "follow-up"}) {
			t.Fatal("idle listener stopped")
		}
		f.command(t, "stop", "")
		f.checkStopped(t)
	})
}

func TestDirectTypedWhilePausedDoesNotOpenMic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t)
		f.command(t, "ask", "find the settings button")
		s := f.p.sessions[0]
		f.m.feed("private")
		synctest.Wait()
		if s.text == "" || len(s.audio) > 0 || f.m.tap != nil {
			t.Fatal("typed request while paused should only send text and image")
		}
		f.d.direct.update("new shortcuts")
		synctest.Wait()
		if s.prompt != "new shortcuts" {
			t.Fatal("missing prompt refresh")
		}
		s.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "finish", Args: []byte("{}")}
		f.checkStopped(t)
		if !slices.Equal(s.results, []string{"finish"}) {
			t.Fatal("closed before sending result")
		}
		f.d.direct.key = ""
		f.command(t, "ask", "cancel")
		if len(f.p.sessions) != 1 {
			t.Fatal("stop called provider")
		}
	})
}

func TestDirectMemorySurvivesStop(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "test")
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t)
		c := newDirectController(t.Context(), f.d)
		f.d.direct.memory = c.memory
		f.command(t, "ask", "open the budget")
		f.command(t, "stop", "")
		f.command(t, "ask", "sort it")
		if len(f.p.sessions) != 2 || c.memory == nil || f.p.sessions[0].cfg.Memory != c.memory || f.p.sessions[1].cfg.Memory != c.memory {
			t.Fatal("a new session lost the earlier requests")
		}
		f.command(t, "stop", "")
		f.checkStopped(t)
	})
}

func TestTypedCommandsWithoutMicrophoneOrKeyboard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t)
		f.d.direct.mic = nil
		f.d.dev = nil
		f.d.hands.Keys = deviceOrNil(nil)
		f.command(t, "ask", "open example.com")
		s := f.p.sessions[0]
		if s.text != "open example.com" || s.cfg.LiveTranscription || f.m.tap != nil {
			t.Fatal("typed command failed to start without input devices")
		}
		s.events <- stream.Event{Kind: stream.EventToolCall, Name: "key", ID: "no-keyboard", Args: []byte(`{"combo":"Ctrl+L"}`)}
		synctest.Wait()
		if !slices.Equal(s.results, []string{"no-keyboard"}) || len(f.p.sessions) != 1 || !f.d.snapshot().StreamConnected {
			t.Fatal("input failure should return a tool result without restarting the listener")
		}
		s.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "done", Args: []byte("{}")}
		f.checkStopped(t)
	})
}

func TestDirectRotationAndTakeback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t)
		f.command(t, "live", "")
		first := f.p.sessions[0]
		first.events <- stream.Event{Kind: stream.EventGoAway, ResumeHandle: "rotate"}
		synctest.Wait()
		if len(f.p.sessions) != 2 {
			t.Fatalf("%d sessions", len(f.p.sessions))
		}
		next := f.p.sessions[1]
		if !first.closed || next.cfg.ResumeHandle != "rotate" || next.frames != 1 || len(next.audio) > 0 {
			t.Fatal("rotation lost VAD, replayed input, or omitted the screen")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if !f.d.snapshot().AlwaysLive {
			t.Fatal("always-live timed out")
		}
		f.d.direct.current.cancel(agent.ErrUserMoved)
		synctest.Wait()
		if len(f.p.sessions) != 3 || !next.closed || !f.d.snapshot().StreamConnected {
			t.Fatal("takeback should cancel the task and resume listening")
		}
		s := f.p.sessions[2]
		s.events <- stream.Event{Kind: stream.EventTranscript, Text: "stop", Final: true}
		synctest.Wait()
		if len(f.p.sessions) != 4 || !s.closed || !f.d.snapshot().StreamConnected {
			t.Fatal("spoken cancellation should return to listening")
		}
		f.command(t, "stop", "")
		f.checkStopped(t)
	})
}

func TestDirectStopDoesNotReconnect(t *testing.T) {
	for _, trigger := range []string{"compositor", "escape", "typed", "network"} {
		t.Run(trigger, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupDirect(t)
				f.command(t, "live", "")
				s := f.p.sessions[0]
				switch trigger {
				case "compositor":
					f.captures[0].stopped(screen.ErrCaptureStopped)
				case "escape":
					f.command(t, "stop", "")
				case "typed":
					f.command(t, "ask", "stop")
				case "network":
					s.events <- stream.Event{Kind: stream.EventError, Err: errors.New("network down")}
					synctest.Wait()
					f.command(t, "stop", "")
				}
				f.checkStopped(t)
				time.Sleep(20 * time.Second)
				if len(f.p.sessions) != 1 {
					t.Fatal("unexpected reconnect")
				}
				if trigger == "compositor" {
					f.command(t, "live", "")
					if len(f.p.sessions) != 2 || !f.d.snapshot().StreamConnected {
						t.Fatal("could not resume after capture was stopped")
					}
					f.command(t, "stop", "")
					f.checkStopped(t)
				}
			})
		})
	}
}

func TestDirectReconnectAfterLostSpeechAndLongOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t)
		f.command(t, "live", "")
		s := f.p.sessions[0]
		s.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "partial"}
		s.events <- stream.Event{Kind: stream.EventResume, ResumeHandle: "incomplete"}
		synctest.Wait()
		f.m.feed("partial")
		synctest.Wait()
		for i := 0; i < 8; i++ {
			s.events <- stream.Event{Kind: stream.EventError, Err: errors.New("lost socket")}
			synctest.Wait()
			for range 500 {
				f.m.feed("stale")
			}
			if st := f.d.snapshot(); !st.AlwaysLive || st.StreamConnected || st.Error == "" {
				t.Fatalf("outage status %+v", st)
			}
			time.Sleep(17 * time.Second)
			synctest.Wait()
			if len(f.p.sessions) != i+2 {
				t.Fatalf("listener failed to reconnect on attempt %d", i)
			}
			s = f.p.sessions[i+1]
			if s.cfg.ResumeHandle != "" || len(s.audio) > 0 || !f.d.snapshot().StreamConnected || !f.d.direct.current.ready {
				t.Fatal("resumed incomplete request or disabled listener")
			}
		}
		f.m.feed("fresh")
		synctest.Wait()
		if !slices.Equal(s.audio, []string{"fresh"}) {
			t.Fatal("missing fresh audio", s.audio)
		}
		f.command(t, "stop", "")
		f.checkStopped(t)
	})
}

func TestDirectTypedFollowUpOnWarmSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t)
		f.command(t, "live", "")
		f.command(t, "ask", "read the screen")
		s := f.p.sessions[0]
		if s.text != "read the screen" {
			t.Fatal("typed request missed warm connection")
		}
		s.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "end"}
		synctest.Wait()
		f.m.feed("next")
		synctest.Wait()
		if len(f.p.sessions) != 1 || !slices.Equal(s.audio, []string{"next"}) {
			t.Fatal("expected follow-up on existing socket")
		}
		f.command(t, "stop", "")
		f.checkStopped(t)
	})
}

func TestOpenRouterVoiceStopKeepsListening(t *testing.T) {
	d := &Daemon{server: &ipc.Server{}, status: ipc.Status{AlwaysOn: true}}
	d.started.Store(true)
	ctx, cancel := context.WithCancelCause(t.Context())
	d.taskCancel = cancel
	d.onVoice(voice.Event{Type: voice.Heard, Text: "stop"})
	if ctx.Err() == nil || !d.snapshot().AlwaysOn {
		t.Fatal("voice stop should stop this command only")
	}
	if !d.handle(ipc.Request{Cmd: "stop"}).OK || d.snapshot().AlwaysOn {
		t.Fatal("stop should pause listening")
	}
	d.onVoice(voice.Event{Type: voice.Heard, Text: "late command"})
	if d.snapshot().State != "idle" {
		t.Fatal("accepted a queued command after stop")
	}
	if !d.handle(ipc.Request{Cmd: "live"}).OK || !d.snapshot().AlwaysOn {
		t.Fatal("live should resume listening")
	}
}

func TestOpenRouterFirstPartialReachesDesktopModel(t *testing.T) {
	paths := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths <- r.URL.Path
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"wait\\n\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	d := &Daemon{cfg: config.Default(), server: &ipc.Server{}, status: ipc.Status{AlwaysOn: true}, llm: llm.New(srv.URL, "fake"), hypr: hypr.NewWithDir(t.TempDir())}
	d.cfg.Provider = "openrouter"
	d.agent = &agent.Agent{
		LLM: d.llm, Settings: agent.Settings{Model: "fake", Live: true},
		Hands: &agent.Hands{},
		Shoot: func(context.Context) (*screen.Shot, error) {
			return &screen.Shot{Width: 100, Height: 100, StartedAt: time.Now()}, nil
		},
	}
	defer d.stopAll()
	d.onVoice(voice.Event{Type: voice.Hearing, Value: 1})
	d.onVoice(voice.Event{Type: voice.Partial, Text: "Go"})
	s := d.currentLive("ambient")
	if s == nil {
		t.Fatal("first words did not start a live request")
	}
	select {
	case path := <-paths:
		if path != "/chat/completions" {
			t.Fatal("extra decision step before desktop action", path)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first partial did not reach the desktop model")
	}
	d.onVoice(voice.Event{Type: voice.Heard, Text: "stop"})
	select {
	case <-s.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("spoken stop failed to cancel live session")
	}
}

func TestDirectStartupStop(t *testing.T) {
	d := &Daemon{}
	d.direct = &directController{d: d, always: true}
	if reply := d.handle(ipc.Request{Cmd: "stop"}); !reply.OK || d.direct.always {
		t.Fatal("stop during startup must disable pending live mode")
	}
	on := true
	if reply := d.handle(ipc.Request{Cmd: "live", Enabled: &on}); !reply.OK || !d.direct.always {
		t.Fatal("resume during startup must restore pending live mode")
	}
}

func TestDirectPauseBeforeMicReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t)
		f.d.direct.mic = nil
		f.command(t, "live", "")
		f.command(t, "stop", "")
		f.d.direct.voiceReady(&f.m)
		f.checkStopped(t)
		f.d.direct.mic = nil
		f.command(t, "live", "")
		f.d.direct.voiceReady(&f.m)
		synctest.Wait()
		if len(f.p.sessions) != 1 || !f.d.snapshot().StreamConnected {
			t.Fatal("live on lost during startup")
		}
		f.command(t, "stop", "")
		f.checkStopped(t)
	})
}

func TestDirectSilentTurnHandsBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t)
		f.command(t, "live", "")
		s := f.p.sessions[0]
		s.events <- stream.Event{Kind: stream.EventSpeechStart}
		s.events <- stream.Event{Kind: stream.EventSpeechEnd}
		s.events <- stream.Event{Kind: stream.EventTurnEnd}
		synctest.Wait()
		st := f.d.snapshot()
		if st.State != "idle" || !st.StreamConnected || !f.d.direct.current.ready {
			t.Fatal("silent turn failed to return control")
		}
		f.command(t, "stop", "")
	})
}

// Real loopback WebSockets exercise the handoff between the driver, daemon
// and dispatcher's recent-call guard, including a replay after rotation.
func TestDirectWebSocketResume(t *testing.T) {
	for _, rotation := range []string{"goAway", "disconnect"} {
		t.Run(rotation, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			peers := make(chan *websocket.Conn, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				c, err := websocket.Accept(w, req, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.CloseNow()
				select {
				case peers <- c:
				case <-ctx.Done():
					return
				}
				<-ctx.Done()
			}))
			defer server.Close()
			defer cancel()
			f := setupDirect(t)
			f.d.cfg.Provider = "gemini"
			f.d.direct.model = "gemini-4-live"
			f.d.direct.provider = stream.Gemini{URL: "ws" + strings.TrimPrefix(server.URL, "http")}
			var typed []string
			f.d.hands.TypeText = func(_ context.Context, s string) error { typed = append(typed, s); return nil }

			var peer *websocket.Conn
			send := func(data string) {
				t.Helper()
				if err := peer.Write(ctx, websocket.MessageText, []byte(data)); err != nil {
					t.Fatal(err)
				}
			}
			expect := func(want string) {
				t.Helper()
				_, data, err := peer.Read(ctx)
				if err != nil || !strings.Contains(string(data), want) {
					t.Fatalf("expected %q, got %s (%v)", want, data, err)
				}
			}
			connect := func(want string) {
				t.Helper()
				select {
				case peer = <-peers:
				case <-ctx.Done():
					t.Fatalf("connection timed out, status %+v", f.d.snapshot())
				}
				expect(want)
				send(`{"setupComplete":{}}`)
				expect(`"video"`)
			}
			if !f.d.handle(ipc.Request{Cmd: "ask", Text: "write an example"}).OK {
				t.Fatal("ask failed")
			}
			f.d.direct.mu.Lock()
			run := f.d.direct.current
			f.d.direct.mu.Unlock()
			connect(`"sessionResumption":{}`)
			expect("write an example")
			const call = `{"toolCall":{"functionCalls":[{"id":"one","name":"type","args":{"text":"once"}}]}}`
			send(call)
			expect(`"scheduling":"SILENT"`)
			send(`{"sessionResumptionUpdate":{"resumable":true,"newHandle":"example-token"}}`)
			if rotation == "goAway" {
				send(`{"goAway":{}}`)
			} else {
				peer.CloseNow()
			}
			connect(`"handle":"example-token"`)
			send(call)
			send(`{"toolCall":{"functionCalls":[{"id":"two","name":"done","args":{}}]}}`)
			expect(`"id":"two"`)
			select {
			case <-run.finished:
			case <-ctx.Done():
				t.Fatal("session did not finish")
			}
			if !slices.Equal(typed, []string{"once"}) {
				t.Fatalf("action replayed: %q", typed)
			}
		})
	}
}

// Exercise the same capability check and explicit handoff as the real
// OpenAI session, with the clock, microphone and desktop all private.
type liveTestProvider struct {
	*testProvider
	progress string
}

type liveTestSession struct {
	*testSession
	p *liveTestProvider
}

func (p *liveTestProvider) Connect(ctx context.Context, cfg stream.SessionConfig) (stream.Session, error) {
	s, err := p.testProvider.Connect(ctx, cfg)
	if err != nil || !cfg.LiveTranscription {
		return s, err
	}
	return liveTestSession{s.(*testSession), p}, nil
}

func (s liveTestSession) RespondLive(_ context.Context, req stream.LiveRequest) error {
	e := stream.Event{Kind: stream.EventToolCall, Live: req.Revision, ID: "yield", Name: "done", Args: []byte("{}")}
	if req.Revision == 1 && req.Text == "My inbox, please" {
		e.ID, e.Name, e.Args = "open", "open_url", []byte(`{"url":"mail.google.com"}`)
	}
	s.events <- e
	s.events <- stream.Event{Kind: stream.EventTurnEnd, Live: req.Revision}
	return nil
}

func (s liveTestSession) FinalizeSpeech(_ context.Context, id, progress, _ string) error {
	s.p.progress = id + " " + progress
	return nil
}

func TestDirectOpenAIInterleavesInputWithAutomaticSpeech(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t)
		p := &liveTestProvider{testProvider: &f.p}
		f.d.direct.provider = p
		var launches []string
		f.d.hands.Start = func(name string, args ...string) error {
			launches = append(launches, name+" "+strings.Join(args, " "))
			return nil
		}
		f.command(t, "live", "")
		f.m.feed("open")
		synctest.Wait()
		s := f.p.sessions[0]
		if !s.cfg.LiveTranscription || !f.d.direct.current.loop.GroundClicks {
			t.Fatal("OpenAI desktop capabilities missing")
		}
		s.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "a"}
		s.events <- stream.Event{Kind: stream.EventLiveTranscript, ID: "a", Text: "My inbox, please"}
		synctest.Wait()
		if !slices.Equal(launches, []string{"xdg-open https://mail.google.com"}) || f.d.snapshot().Transcript != "My inbox, please" || p.progress != "" {
			t.Fatalf("expected action and live caption before speech end, got %v, %q, %q", launches, f.d.snapshot().Transcript, p.progress)
		}
		f.m.feed("and tell me what is on screen")
		s.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "a"}
		time.Sleep(400 * time.Millisecond)
		synctest.Wait()
		if !strings.HasPrefix(p.progress, "a 1 live actions succeeded, 0 failed.") || !slices.Equal(s.results, []string{"open"}) || !slices.Equal(s.audio, []string{"open", "and tell me what is on screen"}) {
			t.Fatal("missing audio or progress", s.audio, p.progress)
		}
		s.events <- stream.Event{Kind: stream.EventTurnEnd}
		synctest.Wait()
		f.command(t, "stop", "")
		f.checkStopped(t)
	})
}

func TestOpenAIUsesDesktopContextForTypedAndLiveInstructions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t)
		f.d.hands.Apps = []agent.App{{Name: "Mail", ID: "mail.desktop"}}
		f.d.hands.Catalog = &agent.Catalog{}
		f.d.agent = &agent.Agent{}
		f.d.cfg.DesktopContext = "Mail lives in my work browser profile."
		f.d.setPrompts("SUPER+SHIFT+B — Browser")
		f.command(t, "ask", "open Mail")
		if len(f.p.sessions) != 1 || f.p.sessions[0].text != "open Mail" {
			t.Fatal("typed command bypassed the model")
		}
		s := f.p.sessions[0]
		if !strings.Contains(s.cfg.SystemPrompt, f.d.cfg.DesktopContext) || !strings.Contains(s.cfg.SystemPrompt, "SUPER+SHIFT+B") {
			t.Fatal("missing settings at session creation")
		}
		f.d.setPrompts("SUPER+B — Browser")
		synctest.Wait()
		if !strings.Contains(s.prompt, "SUPER+B") || strings.Contains(s.prompt, "SUPER+SHIFT+B") || !strings.Contains(s.prompt, f.d.cfg.DesktopContext) {
			t.Fatal("context lost when bindings refreshed")
		}
		s.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "finish", Args: []byte("{}")}
		f.checkStopped(t)
	})
}
