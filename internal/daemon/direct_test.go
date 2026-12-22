package daemon

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
	"github.com/ribeck18/omadive/internal/voice"
)

// Exercise IPC → daemon → real agent pumps with controlled media, a virtual
// clock and a provider that can rotate mid-request. No devices or API keys.
type testMic struct{ tap func([]byte) }

func (m *testMic) AudioTap(f func([]byte))            { m.tap = f }
func (m *testMic) AudioTapWithPreRoll(f func([]byte)) { m.tap = f; f([]byte("pre-roll")) }
func (m *testMic) feed(s string) {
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
func (s *testSession) StartTurn(context.Context) error {
	s.audio = append(s.audio, "start")
	return nil
}
func (s *testSession) EndTurn(context.Context) error                 { s.audio = append(s.audio, "end"); return nil }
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

func setupDirect(t *testing.T, follow int) *directFixture {
	t.Helper()
	cfg := config.Default()
	cfg.Provider = "openai"
	cfg.FollowUpSeconds = follow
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

func TestDirectPTTOrdersPreRollAndReleaseDuringDial(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t, 2)
		if len(f.p.sessions) != 0 || f.m.tap != nil {
			t.Fatal("idle mic shared")
		}
		if !f.d.handle(ipc.Request{Cmd: "ptt_start"}).OK {
			t.Fatal("PTT rejected")
		}
		f.m.feed("held")
		f.command(t, "ptt_stop", "")
		f.m.feed("follow up")
		synctest.Wait()
		s := f.p.sessions[0]
		if !s.cfg.ManualPTT || !slices.Equal(s.audio, []string{"start", "pre-roll", "held", "end", "follow up"}) || s.frames != 1 {
			t.Fatalf("manual=%v audio=%q frames=%d", s.cfg.ManualPTT, s.audio, s.frames)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if f.d.snapshot().StreamFPS != 1 {
			t.Fatal("no fps")
		}
		s.events <- stream.Event{Kind: stream.EventTranscript, Text: "next"}
		synctest.Wait()
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		if !f.d.snapshot().StreamConnected {
			t.Fatal("follow-up cut short")
		}
		time.Sleep(time.Second)
		f.checkStopped(t)
	})
}

func TestDirectLocalStopAndUnsharedMic(t *testing.T) {
	for _, trigger := range []string{"ptt", "typed"} {
		t.Run(trigger, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupDirect(t, 0)
				if trigger == "ptt" {
					f.command(t, "ptt_start", "")
					f.command(t, "ptt_stop", "")
				} else {
					f.command(t, "ask", "find the settings button")
				}
				s := f.p.sessions[0]
				if f.m.tap == nil {
					t.Fatal("local stop unavailable")
				}
				f.m.feed("private")
				synctest.Wait()
				if slices.Contains(s.audio, "private") {
					t.Fatal("unexpected mic upload")
				}
				if trigger == "typed" && (s.text == "" || len(s.audio) > 0) {
					t.Fatal("typed request should only send text and image")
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
		})
	}
}

func TestDirectRotationAndTakeback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t, 20)
		f.command(t, "live", "")
		f.command(t, "ptt_start", "")
		f.command(t, "ptt_stop", "")
		first := f.p.sessions[0]
		first.events <- stream.Event{Kind: stream.EventGoAway, ResumeHandle: "rotate"}
		synctest.Wait()
		if len(f.p.sessions) != 2 {
			t.Fatalf("%d sessions", len(f.p.sessions))
		}
		next := f.p.sessions[1]
		if !first.closed || next.cfg.ManualPTT || next.cfg.ResumeHandle != "rotate" || next.frames != 1 || len(next.audio) > 0 {
			t.Fatal("rotation lost VAD, replayed input, or omitted the screen")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if !f.d.snapshot().AlwaysLive {
			t.Fatal("always-live timed out")
		}
		f.d.direct.current.cancel(agent.ErrUserMoved)
		f.checkStopped(t)
		time.Sleep(time.Minute)
		if len(f.p.sessions) != 2 {
			t.Fatal("reconnected after physical takeback")
		}
	})
}

func TestDirectStopDoesNotReconnect(t *testing.T) {
	for _, trigger := range []string{"compositor", "escape", "spoken", "network"} {
		t.Run(trigger, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupDirect(t, 20)
				f.command(t, "live", "")
				s := f.p.sessions[0]
				switch trigger {
				case "compositor":
					f.captures[0].stopped(screen.ErrCaptureStopped)
				case "escape":
					f.command(t, "stop", "")
				case "spoken":
					s.events <- stream.Event{Kind: stream.EventTranscript, Text: "stop"}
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
			})
		})
	}
}

func TestDirectTriggerSafeguards(t *testing.T) {
	for _, test := range []string{"disabled wake", "missing key release", "connection lost during speech", "long utterance", "unsolicited output", "warm follow-up"} {
		t.Run(test, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupDirect(t, 2)
				switch test {
				case "disabled wake":
					f.d.onVoice(voice.Event{Type: voice.WakeDetected})
					synctest.Wait()
					if len(f.p.sessions) != 0 {
						t.Fatal("late wake started a new connection")
					}
				case "missing key release":
					f.command(t, "ptt_start", "")
					time.Sleep(maxUtterance + time.Second)
				case "connection lost during speech":
					f.command(t, "live", "")
					s := f.p.sessions[0]
					s.events <- stream.Event{Kind: stream.EventSpeechStart}
					synctest.Wait()
					f.m.feed("never")
					s.events <- stream.Event{Kind: stream.EventError, Err: errors.New("lost socket")}
					synctest.Wait()
					f.m.feed("delete this")
					time.Sleep(time.Second)
					if len(f.p.sessions) > 1 {
						t.Fatal("partial utterance handed to a new session")
					}
				case "long utterance":
					f.d.status.Wake = true
					f.d.onVoice(voice.Event{Type: voice.WakeDetected})
					synctest.Wait()
					s := f.p.sessions[0]
					s.events <- stream.Event{Kind: stream.EventSpeechStart}
					time.Sleep(4 * time.Second)
					if !f.d.snapshot().StreamConnected {
						t.Fatal("timed out during speech")
					}
					s.events <- stream.Event{Kind: stream.EventSpeechEnd}
					time.Sleep(3 * time.Second)
				case "unsolicited output":
					f.command(t, "ptt_start", "")
					f.command(t, "ptt_stop", "")
					s := f.p.sessions[0]
					s.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "end"}
					synctest.Wait()
					for range 3 {
						time.Sleep(time.Second)
						s.events <- stream.Event{Kind: stream.EventReply, Text: "still here"}
					}
				case "warm follow-up":
					f.command(t, "live", "")
					f.command(t, "ask", "read the screen")
					s := f.p.sessions[0]
					if s.text != "read the screen" {
						t.Fatal("typed request missed warm connection")
					}
					s.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "end"}
					synctest.Wait()
					f.command(t, "ptt_start", "")
					f.command(t, "ptt_stop", "")
					if len(f.p.sessions) != 1 || !slices.Equal(s.audio, []string{"start", "pre-roll", "end"}) {
						t.Fatal("expected follow-up on existing socket")
					}
					f.command(t, "stop", "")
				}
				f.checkStopped(t)
			})
		})
	}
}

func TestDirectStartupStop(t *testing.T) {
	d := &Daemon{}
	d.direct = &directController{d: d, always: true}
	if reply := d.handle(ipc.Request{Cmd: "stop"}); !reply.OK || d.direct.always {
		t.Fatal("stop during startup must disable pending live mode")
	}
}

func TestDirectSilentTurnHandsBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t, 20)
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
			f := setupDirect(t, 0)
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

func (s liveTestSession) FinalizeSpeech(_ context.Context, id, progress string) error {
	s.p.progress = id + " " + progress
	return nil
}

func TestDirectOpenAIInterleavesInputUntilRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t, 0)
		p := &liveTestProvider{testProvider: &f.p}
		f.d.direct.provider = p
		var launches []string
		f.d.hands.Start = func(name string, args ...string) error {
			launches = append(launches, name+" "+strings.Join(args, " "))
			return nil
		}
		f.command(t, "ptt_start", "")
		f.m.feed("open")
		synctest.Wait()
		s := f.p.sessions[0]
		if !s.cfg.LiveTranscription || !s.cfg.ManualPTT || !f.d.direct.current.loop.GroundClicks {
			t.Fatal("OpenAI desktop capabilities missing")
		}
		s.events <- stream.Event{Kind: stream.EventLiveTranscript, Turn: 1, Text: "My inbox, please"}
		synctest.Wait()
		time.Sleep(240 * time.Millisecond)
		synctest.Wait()
		if !slices.Equal(launches, []string{"xdg-open https://mail.google.com"}) || f.d.snapshot().Transcript != "My inbox, please" || p.progress != "" {
			t.Fatalf("expected action and live caption before release, got %v, %q, %q", launches, f.d.snapshot().Transcript, p.progress)
		}
		f.m.feed("and tell me what is on screen")
		f.command(t, "ptt_stop", "")
		s.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "a", Turn: 1}
		time.Sleep(400 * time.Millisecond)
		synctest.Wait()
		if !strings.HasPrefix(p.progress, "a 1 live actions succeeded, 0 failed.") || !slices.Equal(s.results, []string{"open"}) || !slices.Equal(s.audio, []string{"start", "pre-roll", "open", "and tell me what is on screen", "end"}) {
			t.Fatal("missing audio or progress", s.audio, p.progress)
		}
		s.events <- stream.Event{Kind: stream.EventTurnEnd}
		f.checkStopped(t)
	})
}

func TestOpenAIUsesDesktopContextForTypedAndLiveInstructions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t, 0)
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
