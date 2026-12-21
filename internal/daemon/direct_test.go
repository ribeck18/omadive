package daemon

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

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
