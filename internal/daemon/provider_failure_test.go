package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

type scriptedDirectProvider struct {
	mu          sync.Mutex
	connectErr  error
	connectHits int
	sessions    []*testSession
}

func (p *scriptedDirectProvider) Connect(_ context.Context, cfg stream.SessionConfig) (stream.Session, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.connectHits++
	if p.connectErr != nil {
		return nil, p.connectErr
	}
	s := &testSession{cfg: cfg, events: make(chan stream.Event, 16)}
	p.sessions = append(p.sessions, s)
	return s, nil
}

func (p *scriptedDirectProvider) setConnectErr(err error) {
	p.mu.Lock()
	p.connectErr = err
	p.mu.Unlock()
}

func (p *scriptedDirectProvider) stats() (hits int, sessions []*testSession) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.connectHits, slices.Clone(p.sessions)
}

type providerFunc func(context.Context, stream.SessionConfig) (stream.Session, error)

func (f providerFunc) Connect(ctx context.Context, cfg stream.SessionConfig) (stream.Session, error) {
	return f(ctx, cfg)
}

func rejected(detail string) error {
	return fmt.Errorf("%w: %s", stream.ErrProviderRejected, detail)
}

// Permanent rejections surface from continuous listening, never reconnect or
// leak the key, and a deliberate request recovers once the provider accepts.
func TestDirectContinuousOpenAIRejectionStopsWithoutReconnect(t *testing.T) {
	const secret = "sk-test-secret-do-not-leak"
	for _, tc := range []struct {
		name       string
		connectErr error // set on the first Connect
		runtimeErr error // delivered to the first session
		want       []string
	}{
		{"quota", nil, rejected("HTTP 429 insufficient_quota"), []string{"insufficient_quota", "billing"}},
		{"spend limit", nil, rejected("HTTP 429 api_key_spend_limit_exceeded"), []string{"spend limit", "budget"}},
		{"invalid key", nil, rejected("HTTP 401 invalid_api_key"), []string{"invalid_api_key", "omadive setup"}},
		{"model", nil, rejected("HTTP 404 model_not_found"), []string{"model_not_found", "openai_model"}},
		{"transcription spend limit", nil, errors.New("OpenAI transcription api_key_spend_limit_exceeded: private detail " + secret), []string{"spend limit", "budget"}},
		{"handshake 401", errors.New("stream handshake: HTTP 401 Unauthorized"), nil, []string{"HTTP 401", "omadive setup"}},
		{"handshake 402", errors.New("stream handshake: HTTP 402 Payment Required"), nil, []string{"HTTP 402", "billing"}},
		{"connect transcription spend limit", errors.New("OpenAI transcription api_key_spend_limit_exceeded: private detail " + secret), nil, []string{"spend limit", "budget"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupDirect(t)
				p := &scriptedDirectProvider{connectErr: tc.connectErr}
				f.d.direct.provider, f.d.direct.key = p, secret

				f.command(t, "live", "")
				if tc.runtimeErr != nil {
					_, sessions := p.stats()
					sessions[0].events <- stream.Event{Kind: stream.EventError, Err: tc.runtimeErr}
					synctest.Wait()
				}
				time.Sleep(5 * time.Minute)
				synctest.Wait()

				hits, sessions := p.stats()
				if hits != 1 {
					t.Fatalf("Connect called %d times, want 1", hits)
				}
				st := f.d.snapshot()
				if st.State != "error" || st.AlwaysLive || st.StreamConnected || st.StreamFPS != 0 {
					t.Fatalf("status after rejection: %+v", st)
				}
				for _, want := range tc.want {
					if !strings.Contains(st.Error, want) {
						t.Errorf("error %q missing %q", st.Error, want)
					}
				}
				for _, forbid := range []string{"Reconnecting:", "stream interrupted:", "private", secret} {
					if strings.Contains(st.Error, forbid) {
						t.Errorf("error %q must not contain %q", st.Error, forbid)
					}
				}
				if f.m.tap != nil || f.d.direct.current != nil {
					t.Fatal("listener left active")
				}
				for _, s := range sessions {
					if !s.closed {
						t.Error("rejected session was not closed")
					}
				}
				for _, c := range f.captures {
					if !c.closed {
						t.Error("capture was not closed")
					}
				}

				// Ambient audio never restarts a rejected listener.
				f.m.feed("ambient speech")
				time.Sleep(time.Minute)
				synctest.Wait()
				if h, _ := p.stats(); h != 1 {
					t.Fatalf("mic audio triggered reconnect: hits=%d", h)
				}

				// A deliberate request recovers once the provider accepts again.
				p.setConnectErr(nil)
				f.command(t, "ask", "click resume")
				hits, sessions = p.stats()
				if hits != 2 || sessions[len(sessions)-1].text != "click resume" {
					t.Fatalf("deliberate ask did not connect: hits=%d", hits)
				}
				sessions[len(sessions)-1].events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "d1", Args: []byte("{}")}
				synctest.Wait()
				if st := f.d.snapshot(); st.State != "idle" || st.Error != "" {
					t.Fatalf("ask did not recover to idle: %+v", st)
				}
				f.command(t, "live", "")
				if st := f.d.snapshot(); !st.AlwaysLive || !st.StreamConnected || st.Error != "" {
					t.Fatalf("live did not recover: %+v", st)
				}
				f.command(t, "stop", "")
				f.checkStopped(t)
			})
		})
	}
}

// A late microphone, or one that becomes ready mid-request, must not relaunch
// the listener or clear the surfaced error.
func TestDirectRejectionNoAutoRelaunchAroundVoiceReady(t *testing.T) {
	for _, tc := range []struct {
		name        string
		readyBefore bool // voiceReady arrives before the rejection
	}{{"mic ready mid-request", true}, {"mic ready after rejection", false}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupDirect(t)
				p := &scriptedDirectProvider{}
				f.d.direct.provider, f.d.direct.mic, f.d.direct.always = p, nil, true

				f.command(t, "ask", "click save") // not continuous: no mic yet
				_, sessions := p.stats()
				if tc.readyBefore {
					f.d.direct.voiceReady(&f.m)
					synctest.Wait()
				}
				sessions[0].events <- stream.Event{Kind: stream.EventError, Err: rejected("HTTP 429 api_key_spend_limit_exceeded")}
				synctest.Wait()
				if !tc.readyBefore {
					f.d.direct.voiceReady(&f.m)
				}
				time.Sleep(time.Minute)
				synctest.Wait()

				if h, _ := p.stats(); h != 1 {
					t.Fatalf("rejection relaunched the listener: hits=%d", h)
				}
				if st := f.d.snapshot(); st.State != "error" || st.AlwaysLive || st.StreamConnected || !strings.Contains(st.Error, "spend limit") {
					t.Fatalf("status: %+v", st)
				}
				f.command(t, "live", "") // the recorded mic makes a deliberate live work
				if h, _ := p.stats(); h != 2 || !f.d.snapshot().StreamConnected {
					t.Fatalf("deliberate live failed: hits=%d status=%+v", h, f.d.snapshot())
				}
				f.command(t, "stop", "")
				f.checkStopped(t)
			})
		})
	}
}

// A rejected request is never buffered for replay, with or without a handle.
func TestDirectRejectionDoesNotReplayRequestOrResumeHandle(t *testing.T) {
	t.Run("buffered request after connect rejection", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := setupDirect(t)
			p := &scriptedDirectProvider{connectErr: errors.New("stream handshake: HTTP 401 Unauthorized")}
			f.d.direct.provider, f.d.direct.always = p, true

			f.command(t, "ask", "send the email now")
			time.Sleep(time.Minute)
			synctest.Wait()
			if h, _ := p.stats(); h != 1 || f.d.snapshot().State != "error" {
				t.Fatalf("hits=%d status=%+v", h, f.d.snapshot())
			}
			p.setConnectErr(nil)
			f.command(t, "live", "")
			if _, sessions := p.stats(); len(sessions) != 1 || sessions[0].text != "" {
				t.Fatalf("buffered request was replayed: %+v", sessions)
			}
			f.command(t, "stop", "")
			f.checkStopped(t)
		})
	})

	t.Run("resume handle", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := setupDirect(t)
			p := &scriptedDirectProvider{}
			f.d.direct.provider, f.d.direct.always = p, false

			f.command(t, "ask", "open inbox")
			_, sessions := p.stats()
			sessions[0].events <- stream.Event{Kind: stream.EventResume, ResumeHandle: "resume-tok"}
			sessions[0].events <- stream.Event{Kind: stream.EventError, Err: rejected("HTTP 404 model_not_found")}
			synctest.Wait()
			time.Sleep(time.Minute)
			synctest.Wait()
			if h, _ := p.stats(); h != 1 {
				t.Fatalf("rejection retried with resume handle: hits=%d", h)
			}
			if st := f.d.snapshot(); st.State != "error" || strings.Contains(st.Error, "stream interrupted:") {
				t.Fatalf("status: %+v", st)
			}
		})
	})
}

// An audio stall while a rejected session closes must neither mask the
// rejection nor relaunch the listener.
func TestDirectRejectionAudioStallDoesNotMaskOrRelaunch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := setupDirect(t)
		var hits atomic.Int32
		var first *testSession
		f.d.direct.provider = providerFunc(func(_ context.Context, cfg stream.SessionConfig) (stream.Session, error) {
			hits.Add(1)
			first = &testSession{cfg: cfg, events: make(chan stream.Event, 16)}
			return &stallOnCloseSession{testSession: first, onClose: func() {
				for range 450 {
					f.m.feed("audio")
				}
			}}, nil
		})

		f.command(t, "live", "")
		first.events <- stream.Event{Kind: stream.EventError, Err: rejected("HTTP 429 insufficient_quota")}
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		if h := hits.Load(); h != 1 {
			t.Fatalf("Connect hits=%d, want 1", h)
		}
		if st := f.d.snapshot(); st.State != "error" || st.AlwaysLive || !strings.Contains(st.Error, "billing") {
			t.Fatalf("status: %+v", st)
		}
	})
}

type stallOnCloseSession struct {
	*testSession
	onClose func()
}

func (s *stallOnCloseSession) Close() error {
	s.onClose()
	return s.testSession.Close()
}

// Transient failures, and other providers, keep reconnecting.
func TestDirectTransientAndNonOpenAIErrorsStillReconnect(t *testing.T) {
	for _, tc := range []struct {
		name       string
		provider   string
		connectErr error
		runtimeErr error
	}{
		{"network", "openai", nil, errors.New("network down")},
		{"responses 429 rate limit", "openai", nil, errors.New("OpenAI Responses failed: HTTP 429 rate_limit_exceeded")},
		{"handshake 503", "openai", errors.New("stream handshake: HTTP 503 Service Unavailable"), nil},
		{"handshake 429", "openai", errors.New("stream handshake: HTTP 429 Too Many Requests"), nil},
		{"other provider 401", "gemini", errors.New("stream handshake: HTTP 401 Unauthorized"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := setupDirect(t)
				f.d.cfg.Provider = tc.provider
				p := &scriptedDirectProvider{connectErr: tc.connectErr}
				f.d.direct.provider = p

				f.command(t, "live", "")
				if tc.runtimeErr != nil {
					_, sessions := p.stats()
					sessions[0].events <- stream.Event{Kind: stream.EventError, Err: tc.runtimeErr}
					synctest.Wait()
				}
				if st := f.d.snapshot(); !st.AlwaysLive || !strings.HasPrefix(st.Error, "Reconnecting: ") {
					t.Fatalf("should be reconnecting: %+v", st)
				}
				p.setConnectErr(nil)
				time.Sleep(time.Second)
				synctest.Wait()
				if h, _ := p.stats(); h != 2 || !f.d.snapshot().StreamConnected || f.d.snapshot().Error != "" {
					t.Fatalf("did not reconnect cleanly: hits=%d status=%+v", h, f.d.snapshot())
				}
				f.command(t, "stop", "")
				f.checkStopped(t)
			})
		})
	}
}

// The remaining tests drive the real OpenAI session against local servers.
func newRealOpenAIDaemon(t *testing.T, srv *httptest.Server, secret string) (*Daemon, *flowKeys, *atomic.Int32) {
	t.Helper()
	t.Setenv("OPENAI_API_KEY", secret)
	cfg := config.Default()
	cfg.Provider, cfg.AlwaysLive = "openai", false
	keys := &flowKeys{actions: make(chan string, 8)}
	d := &Daemon{
		cfg: cfg, server: &ipc.Server{}, hands: &agent.Hands{Keys: keys, Catalog: &agent.Catalog{}},
		watchFastPointers: func(context.Context) (<-chan struct{}, int, int) { return make(chan struct{}, 1), 1, 0 },
	}
	openai := stream.OpenAI{URL: "ws" + strings.TrimPrefix(srv.URL, "http") + "/v1/realtime", ResponsesURL: srv.URL + "/v1/responses"}
	var connects atomic.Int32
	d.direct = newDirectController(t.Context(), d)
	d.direct.provider = providerFunc(func(ctx context.Context, scfg stream.SessionConfig) (stream.Session, error) {
		connects.Add(1)
		return openai.Connect(ctx, scfg)
	})
	d.direct.newScreen = func(context.CancelCauseFunc) screen.Stream {
		return &testCapture{shot: screen.Shot{
			JPEG: []byte{0xff, 0xd8, 0xff, 0xd9}, Width: 1280, Height: 800, StartedAt: time.Now(), TakenAt: time.Now(),
			Monitor: hypr.Monitor{ID: 1, Name: "DP-1", Width: 2560, Height: 1600, Scale: 2, Focused: true},
		}}
	}
	d.setPrompts("SUPER+B — Browser")
	d.started.Store(true)
	d.direct.voiceReady(&testMic{})
	t.Cleanup(d.direct.shutdown)
	return d, keys, &connects
}

func waitFor(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func (d *Daemon) settled(state string) bool {
	d.direct.mu.Lock()
	cur := d.direct.current
	d.direct.mu.Unlock()
	return cur == nil && d.snapshot().State == state
}

func TestDirectOpenAIResponsesSpendLimitStopsAndRecovers(t *testing.T) {
	const secret = "sk-real-flow-spend-secret"
	var blocked atomic.Bool
	var wsDials, responses atomic.Int32
	blocked.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/realtime":
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			var msg flowMessage
			if wsjson.Read(r.Context(), c, &msg) != nil {
				return
			}
			if msg.Session.Audio.Input.Transcription.Model == "gpt-transcribe" {
				wsDials.Add(1)
			}
			_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"type":"session.updated"}`))
			<-r.Context().Done()
		case "/v1/responses":
			responses.Add(1)
			if blocked.Load() {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprintf(w, `{"error":{"code":"api_key_spend_limit_exceeded","type":"requests","message":"private detail %s"}}`, secret)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"type":"response.created","response":{"id":"r1"}}`+"\n\n")
			fmt.Fprint(w, `data: {"type":"response.output_text.delta","delta":"key Tab\ndone\n"}`+"\n\n")
			fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"r1","status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"key Tab\ndone\n"}]}]}}`+"\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	d, keys, connects := newRealOpenAIDaemon(t, srv, secret)
	live := func() bool {
		st := d.snapshot()
		return st.AlwaysLive && st.StreamConnected && st.State == "idle" && st.Error == ""
	}

	if rep := d.handle(ipc.Request{Cmd: "live"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	waitFor(t, "stream connected", live)
	if rep := d.handle(ipc.Request{Cmd: "ask", Text: "press tab"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	waitFor(t, "rejection", func() bool { return d.settled("error") })

	time.Sleep(350 * time.Millisecond) // past the 250ms reconnect interval
	if c, w, r := connects.Load(), wsDials.Load(), responses.Load(); c != 1 || w != 1 || r != 1 {
		t.Fatalf("connects=%d dials=%d responses=%d, want 1 each", c, w, r)
	}
	st := d.snapshot()
	if st.AlwaysLive || st.StreamConnected {
		t.Fatalf("status: %+v", st)
	}
	for _, want := range []string{"api_key_spend_limit_exceeded", "spend limit", "budget"} {
		if !strings.Contains(st.Error, want) {
			t.Errorf("error %q missing %q", st.Error, want)
		}
	}
	for _, forbid := range []string{"omadive setup", "private", secret} {
		if strings.Contains(st.Error, forbid) {
			t.Errorf("error %q must not contain %q", st.Error, forbid)
		}
	}

	blocked.Store(false)
	if rep := d.handle(ipc.Request{Cmd: "ask", Text: "press tab"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	select {
	case act := <-keys.actions:
		if act != "key Tab" {
			t.Fatalf("action = %q", act)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("ask did not run after recovery: %+v", d.snapshot())
	}
	waitFor(t, "idle", func() bool { return d.settled("idle") && d.snapshot().Error == "" })
	if rep := d.handle(ipc.Request{Cmd: "live"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	waitFor(t, "live recovered", live)
}

func TestDirectOpenAITranscriptionSpendLimitStopsAndRecovers(t *testing.T) {
	const secret = "sk-transcribe-spend-secret"
	for _, midSession := range []bool{false, true} {
		t.Run(fmt.Sprintf("mid-session=%t", midSession), func(t *testing.T) {
			var blocked atomic.Bool
			var dials atomic.Int32
			reject := make(chan struct{})
			blocked.Store(true)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer c.CloseNow()
				var msg flowMessage
				if wsjson.Read(r.Context(), c, &msg) != nil {
					return
				}
				primary := msg.Session.Audio.Input.Transcription.Model == "gpt-transcribe"
				if primary {
					dials.Add(1)
				}
				fail := fmt.Sprintf(`{"type":"error","error":{"code":"api_key_spend_limit_exceeded","message":"private body %s"}}`, secret)
				if !midSession && blocked.Load() {
					_ = c.Write(r.Context(), websocket.MessageText, []byte(fail))
					return
				}
				_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"type":"session.updated"}`))
				if midSession && primary && blocked.Load() {
					select {
					case <-reject:
						_ = c.Write(r.Context(), websocket.MessageText, []byte(fail))
						return
					case <-r.Context().Done():
					}
				}
				<-r.Context().Done()
			}))
			defer srv.Close()
			d, _, connects := newRealOpenAIDaemon(t, srv, secret)
			live := func() bool {
				st := d.snapshot()
				return st.AlwaysLive && st.StreamConnected && st.State == "idle" && st.Error == ""
			}

			if rep := d.handle(ipc.Request{Cmd: "live"}); !rep.OK {
				t.Fatal(rep.Error)
			}
			if midSession {
				waitFor(t, "connected", live)
				close(reject)
			}
			waitFor(t, "rejection", func() bool { return d.settled("error") })
			time.Sleep(350 * time.Millisecond)
			if c, n := connects.Load(), dials.Load(); c != 1 || n != 1 {
				t.Fatalf("connects=%d dials=%d, want 1 each", c, n)
			}
			st := d.snapshot()
			if st.AlwaysLive || !strings.Contains(st.Error, "api_key_spend_limit_exceeded") || !strings.Contains(st.Error, "spend limit") {
				t.Fatalf("status: %+v", st)
			}
			for _, forbid := range []string{"omadive setup", "private", secret} {
				if strings.Contains(st.Error, forbid) {
					t.Fatalf("error %q must not contain %q", st.Error, forbid)
				}
			}

			blocked.Store(false)
			if rep := d.handle(ipc.Request{Cmd: "live"}); !rep.OK {
				t.Fatal(rep.Error)
			}
			waitFor(t, "live recovered", live)
		})
	}
}
