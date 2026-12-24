package daemon

import (
	"context"
	"encoding/json"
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

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
	"github.com/ribeck18/omadive/internal/voice"
)

type localTestMic struct {
	mu           sync.Mutex
	tap          func([]byte)
	tapCalls     int
	alwaysOn     bool
	alwaysOnHist []bool
	gen          uint64
}

func (m *localTestMic) AudioTap(fn func([]byte)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tapCalls++
	m.tap = fn
}

func (m *localTestMic) SetAlwaysOn(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.alwaysOnHist = append(m.alwaysOnHist, on)
	if on != m.alwaysOn {
		m.alwaysOn = on
		m.gen++
	}
}

func (m *localTestMic) ListenGen() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gen
}

func (m *localTestMic) feed(s string) {
	m.mu.Lock()
	tap := m.tap
	m.mu.Unlock()
	if tap != nil {
		tap([]byte(s))
	}
}

func (m *localTestMic) stats() (tapCalls int, alwaysOn bool, hist []bool, gen uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tapCalls, m.alwaysOn, slices.Clone(m.alwaysOnHist), m.gen
}

type sentTranscript struct {
	kind stream.EventKind
	text string
}

type openRouterMockSession struct {
	*fastMockSession
	trMu        sync.Mutex
	transcripts []sentTranscript
	onSend      func(kind stream.EventKind, text string)
}

func (s *openRouterMockSession) SendTranscript(ctx context.Context, kind stream.EventKind, text string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	s.trMu.Lock()
	s.transcripts = append(s.transcripts, sentTranscript{kind: kind, text: text})
	fn := s.onSend
	s.trMu.Unlock()
	if fn != nil {
		fn(kind, text)
	}
	return nil
}

func (s *openRouterMockSession) sent() []sentTranscript {
	s.trMu.Lock()
	defer s.trMu.Unlock()
	return slices.Clone(s.transcripts)
}

type openRouterMockProvider struct {
	mu         sync.Mutex
	connectErr error
	sessions   []*openRouterMockSession
	onConnect  func(*openRouterMockSession)
}

func (p *openRouterMockProvider) Connect(_ context.Context, cfg stream.SessionConfig) (stream.Session, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.connectErr != nil {
		return nil, p.connectErr
	}
	s := &openRouterMockSession{
		fastMockSession: &fastMockSession{
			testSession: &testSession{cfg: cfg, events: make(chan stream.Event, 16)},
		},
	}
	if p.onConnect != nil {
		p.onConnect(s)
	}
	p.sessions = append(p.sessions, s)
	return s, nil
}

func (p *openRouterMockProvider) list() []*openRouterMockSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.sessions)
}

func (p *openRouterMockProvider) setConnectErr(err error) {
	p.mu.Lock()
	p.connectErr = err
	p.mu.Unlock()
}

func setupOpenRouterDirect(t *testing.T, mutate func(*config.Config)) (*Daemon, *openRouterMockProvider, *localTestMic, *testCapture) {
	t.Helper()
	t.Setenv("OPENROUTER_API_KEY", "or-test-key")
	cfg := config.Default()
	cfg.Provider = "openrouter"
	cfg.STTProvider = "inworld"
	cfg.AlwaysOn = false
	cfg.AlwaysLive = false
	cfg.StopOnMouseMove = false
	if mutate != nil {
		mutate(&cfg)
	}
	capShot := &testCapture{shot: screen.Shot{
		JPEG:      []byte{0xff, 0xd8, 0xff, 0xd9},
		Width:     1280,
		Height:    800,
		Monitor:   hypr.Monitor{ID: 1, Name: "DP-1", Width: 2560, Height: 1600, Scale: 2, Focused: true},
		StartedAt: time.Now(),
		TakenAt:   time.Now(),
	}}
	d := &Daemon{
		cfg:      cfg,
		status:   ipc.Status{State: "idle", Provider: cfg.Provider, Model: cfg.ProviderModel(), Pill: pillOf(cfg)},
		server:   &ipc.Server{},
		dev:      &input.Device{},
		shotOpts: screen.Options{MaxWidth: cfg.ShotWidth, MaxHeight: cfg.ShotHeight, Quality: cfg.ShotQuality},
		hands: &agent.Hands{
			Apps:    []agent.App{{Name: "Spotify", ID: "spotify.desktop"}},
			Catalog: &agent.Catalog{},
		},
		watchFastPointers: func(context.Context) (<-chan struct{}, int, int) {
			return make(chan struct{}, 1), 1, 0
		},
	}
	d.direct = newDirectController(t.Context(), d)
	p := &openRouterMockProvider{}
	d.direct.provider = p
	d.direct.newScreen = func(cancel context.CancelCauseFunc) screen.Stream {
		capShot.stopped = cancel
		return capShot
	}
	d.started.Store(true)
	mic := &localTestMic{}
	t.Cleanup(d.direct.shutdown)
	return d, p, mic, capShot
}

func TestOpenRouterDirectSessionConfigAndFastLoopWiring(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, p, mic, _ := setupOpenRouterDirect(t, func(c *config.Config) {
			c.BaseURL = "https://router.example/api/v1"
			c.Model = "deepseek/deepseek-v4.1-flash-1214"
			c.DeepModel = "anthropic/claude-sonnet-4.5"
			c.Reasoning = "none"
			c.DeepEffort = "high"
			c.ProviderSort = "throughput"
			c.ProviderOrder = []string{"deepinfra", "together"}
			c.STTProvider = "inworld"
			c.OpenAIFastMode = true // must NEVER propagate to OpenRouter
			c.AlwaysOn = false
			c.AlwaysLive = true // OpenRouter startup must read AlwaysOn, not AlwaysLive
		})
		d.setPrompts("SUPER+B — Browser")
		if !d.direct.fastLoop {
			t.Fatal("OpenRouter must enable fastLoop")
		}
		if d.direct.always {
			t.Fatal("OpenRouter startup must use cfg.AlwaysOn, not cfg.AlwaysLive")
		}
		if d.usage != nil || d.snapshot().Usage != nil {
			t.Fatal("OpenAI usage meter must not be attached to OpenRouter")
		}
		d.direct.voiceReady(mic)
		synctest.Wait()
		if len(p.list()) != 0 {
			t.Fatal("always_on=false started listening on startup")
		}

		// First typed request wires all OpenRouter SessionConfig fields cleanly.
		if rep := d.handle(ipc.Request{Cmd: "ask", Text: "click save"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		sessions := p.list()
		if len(sessions) != 1 {
			t.Fatalf("got %d sessions, want 1", len(sessions))
		}
		s1 := sessions[0]
		if s1.cfg.BaseURL != "https://router.example/api/v1" ||
			s1.cfg.Model != "deepseek/deepseek-v4.1-flash-1214" ||
			s1.cfg.DeepModel != "anthropic/claude-sonnet-4.5" ||
			s1.cfg.Reasoning != "none" ||
			s1.cfg.DeepReasoning != "high" ||
			s1.cfg.ProviderSort != "throughput" ||
			s1.cfg.STTProvider != "inworld" ||
			!slices.Equal(s1.cfg.ProviderOrder, []string{"deepinfra", "together"}) {
			t.Fatalf("unexpected OpenRouter SessionConfig: %+v", s1.cfg)
		}
		if s1.cfg.RoutingID == "" || len(s1.cfg.RoutingID) < 16 {
			t.Fatalf("missing opaque RoutingID: %q", s1.cfg.RoutingID)
		}
		if s1.cfg.OpenAIFastMode {
			t.Fatal("OpenAIFastMode leaked to OpenRouter")
		}
		if s1.cfg.LiveTranscription {
			t.Fatal("typed-only OpenRouter request must not enable LiveTranscription")
		}
		if len(s1.cfg.Tools) != 0 || s1.cfg.ParseCommand == nil || s1.cfg.LocalCommand == nil {
			t.Fatal("OpenRouter must use plain-command fast loop without JSON tools")
		}
		if !d.direct.current.loop.GroundClicks {
			t.Fatal("OpenRouter must enable GroundClicks")
		}
		s1.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "d1", Args: []byte("{}")}
		synctest.Wait()

		// Second session keeps the exact same stable daemon-lifetime RoutingID.
		if rep := d.handle(ipc.Request{Cmd: "ask", Text: "click next"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		s2 := p.list()[1]
		if s2.cfg.RoutingID != s1.cfg.RoutingID {
			t.Fatalf("RoutingID changed across sessions: %q -> %q", s1.cfg.RoutingID, s2.cfg.RoutingID)
		}
		s2.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "d2", Args: []byte("{}")}
		synctest.Wait()
	})
}

func TestOpenRouterStatusMirroringAndRawSTTValues(t *testing.T) {
	// Verify raw STT values for OpenRouter vs legacy eng.Provider() for OpenAI.
	for _, stt := range []string{"inworld", "local", "deepgram"} {
		cfg := config.Default()
		cfg.Provider = "openrouter"
		cfg.STTProvider = stt
		if got := statusSTT(cfg, nil); got != stt {
			t.Fatalf("OpenRouter statusSTT(%q) = %q, want exact %q", stt, got, stt)
		}
	}
	eng, err := voice.New(voice.Config{ModelsDir: t.TempDir(), NoLocalASR: true, STTProvider: "direct"})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	openaiCfg := config.Default()
	openaiCfg.Provider = "openai"
	if got := statusSTT(openaiCfg, eng); got != "direct (PCM)" {
		t.Fatalf("OpenAI statusSTT = %q, want %q", got, "direct (PCM)")
	}

	// Verify AlwaysLive and AlwaysOn mirror across startup, live, always_on, and stop.
	synctest.Test(t, func(t *testing.T) {
		d, p, mic, _ := setupOpenRouterDirect(t, func(c *config.Config) {
			c.AlwaysOn = true
			c.STTProvider = "inworld"
		})
		d.direct.voiceReady(mic)
		synctest.Wait()

		st := d.snapshot()
		if !st.AlwaysLive || !st.AlwaysOn || !st.StreamConnected || st.Usage != nil {
			t.Fatalf("startup listening status = %+v", st)
		}
		if !p.list()[0].cfg.LiveTranscription {
			t.Fatal("continuous Inworld must set LiveTranscription=true")
		}
		mic.feed("pcm-chunk")
		synctest.Wait()
		if !slices.Equal(p.list()[0].audio, []string{"pcm-chunk"}) {
			t.Fatalf("continuous Inworld audio = %q, want [pcm-chunk]", p.list()[0].audio)
		}

		// Stop disables both always_live and always_on.
		if rep := d.handle(ipc.Request{Cmd: "stop"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		st = d.snapshot()
		if st.AlwaysLive || st.AlwaysOn || st.StreamConnected || st.StreamFPS != 0 {
			t.Fatalf("after stop status = %+v", st)
		}

		// Typed request while paused never enables AudioTap or LiveTranscription.
		if rep := d.handle(ipc.Request{Cmd: "ask", Text: "check screen"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		sTyped := p.list()[1]
		mic.feed("private-audio")
		synctest.Wait()
		if sTyped.cfg.LiveTranscription || len(sTyped.audio) != 0 {
			t.Fatalf("typed paused Inworld sent audio or enabled LiveTranscription: live=%t audio=%q", sTyped.cfg.LiveTranscription, sTyped.audio)
		}
		st = d.snapshot()
		if st.AlwaysLive || st.AlwaysOn || !st.StreamConnected {
			t.Fatalf("typed paused status = %+v", st)
		}
		sTyped.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "d1", Args: []byte("{}")}
		synctest.Wait()

		// always_on alias turns listening back on and mirrors both fields.
		on := true
		if rep := d.handle(ipc.Request{Cmd: "always_on", Enabled: &on}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		st = d.snapshot()
		if !st.AlwaysLive || !st.AlwaysOn || !st.StreamConnected {
			t.Fatalf("after always_on status = %+v", st)
		}
		if rep := d.handle(ipc.Request{Cmd: "stop"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
	})
}

func TestOpenRouterLocalAndDeepgramTranscriptForwardingNoPCM(t *testing.T) {
	for _, stt := range []string{"local", "deepgram"} {
		t.Run(stt, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, p, mic, _ := setupOpenRouterDirect(t, func(c *config.Config) {
					c.STTProvider = stt
					c.AlwaysOn = false
					c.LiveLoop = true
				})
				d.direct.voiceReady(mic)
				synctest.Wait()

				// Paused typed request never calls AudioTap or SetAlwaysOn(true).
				if rep := d.handle(ipc.Request{Cmd: "ask", Text: "typed while paused"}); !rep.OK {
					t.Fatal(rep.Error)
				}
				synctest.Wait()
				tapCalls, alwaysOn, _, _ := mic.stats()
				if tapCalls != 0 || alwaysOn {
					t.Fatalf("paused typed touched mic: tapCalls=%d alwaysOn=%t", tapCalls, alwaysOn)
				}
				s0 := p.list()[0]
				if s0.cfg.LiveTranscription || len(s0.audio) != 0 || s0.cfg.STTProvider != stt {
					t.Fatalf("paused typed session cfg=%+v audio=%q", s0.cfg, s0.audio)
				}
				s0.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "d0", Args: []byte("{}")}
				synctest.Wait()

				// Turn live listening on -> SetAlwaysOn(true), still zero AudioTap / PCM.
				if rep := d.handle(ipc.Request{Cmd: "live"}); !rep.OK {
					t.Fatal(rep.Error)
				}
				synctest.Wait()
				s1 := p.list()[1]
				tapCalls, alwaysOn, _, gen := mic.stats()
				if tapCalls != 0 || !alwaysOn || s1.cfg.LiveTranscription || len(s1.audio) != 0 {
					t.Fatalf("local continuous state: tapCalls=%d alwaysOn=%t liveTx=%t audio=%q", tapCalls, alwaysOn, s1.cfg.LiveTranscription, s1.audio)
				}

				// Speech start -> partials -> final transcript.
				d.onVoice(voice.Event{Type: voice.Hearing, Value: 1, Gen: gen})
				if !d.snapshot().Hearing {
					t.Fatal("Hearing(1) did not set status.Hearing")
				}
				d.onVoice(voice.Event{Type: voice.Partial, Text: "open", Gen: gen})
				d.onVoice(voice.Event{Type: voice.Partial, Text: "open settings", Gen: gen})
				d.onVoice(voice.Event{Type: voice.Heard, Text: "open settings", Gen: gen})
				if d.snapshot().Hearing {
					t.Fatal("Heard did not clear status.Hearing")
				}

				// Discarded speech via Hearing(0).
				d.onVoice(voice.Event{Type: voice.Hearing, Value: 1, Gen: gen})
				d.onVoice(voice.Event{Type: voice.Hearing, Value: 0, Gen: gen})
				if d.snapshot().Hearing {
					t.Fatal("Hearing(0) did not clear status.Hearing")
				}

				// Empty Heard also discards via EventSpeechEnd.
				d.onVoice(voice.Event{Type: voice.Hearing, Value: 1, Gen: gen})
				d.onVoice(voice.Event{Type: voice.Heard, Text: "   ", Gen: gen})

				want := []sentTranscript{
					{stream.EventSpeechStart, ""},
					{stream.EventLiveTranscript, "open"},
					{stream.EventLiveTranscript, "open settings"},
					{stream.EventTranscript, "open settings"},
					{stream.EventSpeechStart, ""},
					{stream.EventSpeechEnd, ""},
					{stream.EventSpeechStart, ""},
					{stream.EventSpeechEnd, ""},
				}
				if got := s1.sent(); !slices.Equal(got, want) {
					t.Fatalf("sent transcripts =\n%v\nwant:\n%v", got, want)
				}

				// Stop turns local voice engine off cleanly.
				if rep := d.handle(ipc.Request{Cmd: "stop"}); !rep.OK {
					t.Fatal(rep.Error)
				}
				synctest.Wait()
				tapCalls, alwaysOn, _, _ = mic.stats()
				if tapCalls != 0 || alwaysOn {
					t.Fatalf("after stop: tapCalls=%d alwaysOn=%t", tapCalls, alwaysOn)
				}
			})
		})
	}
}

func TestOpenRouterLiveLoopFalseSuppressesPartialExecutionOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, p, mic, _ := setupOpenRouterDirect(t, func(c *config.Config) {
			c.STTProvider = "local"
			c.AlwaysOn = true
			c.LiveLoop = false
		})
		d.direct.voiceReady(mic)
		synctest.Wait()

		s := p.list()[0]
		_, _, _, gen := mic.stats()
		d.onVoice(voice.Event{Type: voice.Hearing, Value: 1, Gen: gen})
		d.onVoice(voice.Event{Type: voice.Partial, Text: "open firefox", Gen: gen})
		if got := d.snapshot().Transcript; got != "open firefox" {
			t.Fatalf("live_loop=false did not caption partial, transcript=%q", got)
		}
		// Partial must NOT be sent as EventLiveTranscript to the session.
		if got := s.sent(); !slices.Equal(got, []sentTranscript{{stream.EventSpeechStart, ""}}) {
			t.Fatalf("live_loop=false forwarded partial to session: %+v", got)
		}

		// Final Heard still commits via EventTranscript on the same fast loop.
		d.onVoice(voice.Event{Type: voice.Heard, Text: "open firefox", Gen: gen})
		want := []sentTranscript{
			{stream.EventSpeechStart, ""},
			{stream.EventTranscript, "open firefox"},
		}
		if got := s.sent(); !slices.Equal(got, want) {
			t.Fatalf("sent = %+v, want %+v", got, want)
		}
		if rep := d.handle(ipc.Request{Cmd: "stop"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
	})
}

func TestOpenRouterLocalStaleEventsDiscardedAcrossStopTypedAndReconnect(t *testing.T) {
	t.Run("after stop and warm typed switch", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d, p, mic, _ := setupOpenRouterDirect(t, func(c *config.Config) {
				c.STTProvider = "local"
				c.AlwaysOn = true
				c.LiveLoop = false // exercise UI caption path too
			})
			d.direct.voiceReady(mic)
			synctest.Wait()
			s := p.list()[0]
			_, _, _, oldGen := mic.stats()

			// Warm typed request cycles ListenGen so stale buffered events from oldGen are dropped.
			if rep := d.handle(ipc.Request{Cmd: "ask", Text: "click save"}); !rep.OK {
				t.Fatal(rep.Error)
			}
			synctest.Wait()
			_, _, _, newGen := mic.stats()
			if newGen <= oldGen {
				t.Fatalf("warm typed did not advance ListenGen: %d -> %d", oldGen, newGen)
			}

			// Stale events from oldGen must NEVER call SendTranscript or overwrite Transcript/Hearing.
			d.onVoice(voice.Event{Type: voice.Hearing, Value: 1, Gen: oldGen})
			d.onVoice(voice.Event{Type: voice.Partial, Text: "stale caption", Gen: oldGen})
			d.onVoice(voice.Event{Type: voice.Heard, Text: "stale final", Gen: oldGen})
			if len(s.sent()) != 0 {
				t.Fatalf("stale oldGen events leaked to session: %+v", s.sent())
			}
			if st := d.snapshot(); st.Transcript != "click save" || st.Hearing {
				t.Fatalf("stale oldGen events mutated status: %+v", st)
			}

			// Fresh speech on newGen works immediately.
			d.onVoice(voice.Event{Type: voice.Hearing, Value: 1, Gen: newGen})
			d.onVoice(voice.Event{Type: voice.Heard, Text: "actually cancel", Gen: newGen})
			if len(s.sent()) != 2 || s.sent()[1].text != "actually cancel" {
				t.Fatalf("fresh newGen speech not delivered: %+v", s.sent())
			}

			// Stop and verify late events on newGen are ignored and never mutate status.
			if rep := d.handle(ipc.Request{Cmd: "stop"}); !rep.OK {
				t.Fatal(rep.Error)
			}
			synctest.Wait()
			d.onVoice(voice.Event{Type: voice.Hearing, Value: 1, Gen: newGen})
			d.onVoice(voice.Event{Type: voice.Partial, Text: "after stop", Gen: newGen})
			d.onVoice(voice.Event{Type: voice.Heard, Text: "after stop", Gen: newGen})
			if len(s.sent()) != 2 {
				t.Fatalf("post-stop events leaked: %+v", s.sent())
			}
			if st := d.snapshot(); st.Hearing || st.Transcript == "after stop" {
				t.Fatalf("post-stop events mutated status: %+v", st)
			}
		})
	})

	t.Run("mid-utterance typed replacement and reconnect", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			d, p, mic, _ := setupOpenRouterDirect(t, func(c *config.Config) {
				c.STTProvider = "local"
				c.AlwaysOn = true
				c.LiveLoop = true
			})
			d.direct.voiceReady(mic)
			synctest.Wait()
			s1 := p.list()[0]
			_, _, _, gen1 := mic.stats()

			// Start speaking, then interrupt with a typed command mid-utterance.
			d.onVoice(voice.Event{Type: voice.Hearing, Value: 1, Gen: gen1})
			d.onVoice(voice.Event{Type: voice.Partial, Text: "old words", Gen: gen1})
			if rep := d.handle(ipc.Request{Cmd: "ask", Text: "typed wins"}); !rep.OK {
				t.Fatal(rep.Error)
			}
			synctest.Wait()
			if len(p.list()) != 2 {
				t.Fatalf("mid-utterance typed should replace session cleanly, got %d", len(p.list()))
			}
			s2 := p.list()[1]
			// Stale partials/finals from gen1 (and orphan without Hearing) must not leak to s2.
			d.onVoice(voice.Event{Type: voice.Partial, Text: "old words continued", Gen: gen1})
			d.onVoice(voice.Event{Type: voice.Heard, Text: "old words final", Gen: gen1})
			d.onVoice(voice.Event{Type: voice.Heard, Text: "orphan without hearing"})
			if len(s2.sent()) != 0 {
				t.Fatalf("stale events leaked into replacement session: %+v", s2.sent())
			}
			if st := d.snapshot(); st.Transcript != "typed wins" || st.Hearing {
				t.Fatalf("stale events overwrote typed replacement status: %+v", st)
			}

			// Transient session error disables local voice during backoff, then re-enables on reconnect.
			_, _, _, gen2 := mic.stats()
			p.setConnectErr(errors.New("temporary outage"))
			s2.events <- stream.Event{Kind: stream.EventError, Err: errors.New("lost connection")}
			synctest.Wait()
			if _, alwaysOn, _, _ := mic.stats(); alwaysOn {
				t.Fatal("local voice stayed enabled during reconnect backoff")
			}
			// Late event during outage is dropped.
			d.onVoice(voice.Event{Type: voice.Hearing, Value: 1, Gen: gen2})
			d.onVoice(voice.Event{Type: voice.Heard, Text: "during outage", Gen: gen2})

			p.setConnectErr(nil)
			time.Sleep(time.Second)
			synctest.Wait()
			if len(p.list()) != 3 {
				t.Fatalf("did not reconnect: %d sessions", len(p.list()))
			}
			s3 := p.list()[2]
			tapCalls, alwaysOn, _, gen3 := mic.stats()
			if tapCalls != 0 || !alwaysOn || gen3 <= gen2 {
				t.Fatalf("after reconnect: tapCalls=%d alwaysOn=%t gen=%d->%d", tapCalls, alwaysOn, gen2, gen3)
			}
			// Stale gen2 event dropped, fresh gen3 event delivered.
			d.onVoice(voice.Event{Type: voice.Hearing, Value: 1, Gen: gen2})
			d.onVoice(voice.Event{Type: voice.Heard, Text: "stale gen2", Gen: gen2})
			if len(s3.sent()) != 0 {
				t.Fatalf("stale gen2 leaked after reconnect: %+v", s3.sent())
			}
			d.onVoice(voice.Event{Type: voice.Hearing, Value: 1, Gen: gen3})
			d.onVoice(voice.Event{Type: voice.Heard, Text: "fresh after reconnect", Gen: gen3})
			if got := s3.sent(); len(got) != 2 || got[1].text != "fresh after reconnect" {
				t.Fatalf("fresh gen3 not delivered: %+v", got)
			}
			_ = s1
			if rep := d.handle(ipc.Request{Cmd: "stop"}); !rep.OK {
				t.Fatal(rep.Error)
			}
			synctest.Wait()
		})
	})
}

func TestOpenRouterSpokenStopKeepsListening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d, p, mic, _ := setupOpenRouterDirect(t, func(c *config.Config) {
			c.STTProvider = "local"
			c.AlwaysOn = true
		})
		p.onConnect = func(s *openRouterMockSession) {
			s.onSend = func(kind stream.EventKind, text string) {
				if kind == stream.EventTranscript {
					s.events <- stream.Event{Kind: stream.EventTranscript, Text: text, Final: true}
				}
			}
		}
		d.direct.voiceReady(mic)
		synctest.Wait()
		_, _, _, gen := mic.stats()
		d.onVoice(voice.Event{Type: voice.Hearing, Value: 1, Gen: gen})
		d.onVoice(voice.Event{Type: voice.Heard, Text: "stop", Gen: gen})
		synctest.Wait()

		// Spoken stop restarts listening, mirroring OpenAI UX.
		if len(p.list()) != 2 {
			t.Fatalf("expected listener restart after spoken stop, got %d sessions", len(p.list()))
		}
		st := d.snapshot()
		if !st.AlwaysLive || !st.AlwaysOn || !st.StreamConnected {
			t.Fatalf("spoken stop did not keep listening: %+v", st)
		}

		// Explicit stop disables listening.
		if rep := d.handle(ipc.Request{Cmd: "stop"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		if st := d.snapshot(); st.AlwaysLive || st.AlwaysOn || st.StreamConnected {
			t.Fatalf("explicit stop did not disable listening: %+v", st)
		}
	})
}

func TestOpenRouterPermanentRejectionStopsWithoutReconnect(t *testing.T) {
	const secret = "sk-or-secret-never-leak"
	synctest.Test(t, func(t *testing.T) {
		d, p, mic, _ := setupOpenRouterDirect(t, func(c *config.Config) {
			c.STTProvider = "inworld"
			c.AlwaysOn = true
		})
		d.direct.key = secret
		p.setConnectErr(errors.New("stream handshake: HTTP 402 Payment Required " + secret))
		d.direct.voiceReady(mic)
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()

		st := d.snapshot()
		if st.State != "error" || st.AlwaysLive || st.AlwaysOn || st.StreamConnected {
			t.Fatalf("status after 402 rejection = %+v", st)
		}
		if strings.Contains(st.Error, secret) || !strings.Contains(st.Error, "credits") {
			t.Fatalf("unexpected error text: %q", st.Error)
		}
		if len(p.list()) != 0 {
			t.Fatal("unexpected session after connect rejection")
		}
		p.setConnectErr(nil)
		if rep := d.handle(ipc.Request{Cmd: "live"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		if st := d.snapshot(); !st.AlwaysLive || !st.AlwaysOn || !st.StreamConnected || st.Error != "" {
			t.Fatalf("did not recover on deliberate live: %+v", st)
		}
		if rep := d.handle(ipc.Request{Cmd: "stop"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
	})
}

func TestProgressDecidedRelaunchedIsImmediateDue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := new(progress)
		p.frame([]byte{1, 2, 3})

		// Non-relaunched low-effort escalate on a still screen is an idle wait (due == zero).
		p.decided(stream.DecisionTiming{
			Outcome: "completed",
			Effort:  "low",
			Calls:   []string{"escalate"},
		})
		time.Sleep(40 * time.Second)
		now := time.Now()
		if act := p.activity(now); !act.Equal(now) {
			t.Fatalf("non-relaunched low-effort escalate treated as due: activity=%v want now=%v", act, now)
		}

		// Relaunched OpenRouter explicit escalate at low effort must be immediately due.
		p.decided(stream.DecisionTiming{
			Outcome:    "completed",
			Effort:     "low",
			Calls:      []string{"escalate"},
			Relaunched: true,
		})
		dueAt := time.Now()
		time.Sleep(35 * time.Second)
		if act := p.activity(time.Now()); !act.Equal(dueAt) {
			t.Fatalf("relaunched escalate did not stay immediately due: activity=%v want %v", act, dueAt)
		}
	})
}

func TestOpenRouterNoDuplicateOnHeardLog(t *testing.T) {
	out := captureLog(t)
	synctest.Test(t, func(t *testing.T) {
		d, p, mic, _ := setupOpenRouterDirect(t, func(c *config.Config) {
			c.STTProvider = "local"
			c.AlwaysOn = false
		})
		d.direct.voiceReady(mic)
		if rep := d.handle(ipc.Request{Cmd: "ask", Text: "open calendar"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		s := p.list()[0]
		s.cfg.OnHeard(stream.Heard{Text: "open calendar", Typed: true})
		s.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "d1", Args: []byte("{}")}
		synctest.Wait()
	})
	if got := strings.Count(out.String(), `stream openrouter heard `); got != 1 {
		t.Fatalf("expected exactly 1 heard log line, got %d:\n%s", got, out.String())
	}
}

func TestOpenRouterFastLoopEndToEnd(t *testing.T) {
	var (
		mu          sync.Mutex
		sessionIDs  []string
		sorts       []string
		sawTools    int
		responsesN  atomic.Int32
		inworldHits atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/key":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"data":{"label":"test"}}`))
		case "/api/v1/responses":
			var body struct {
				Model     string            `json:"model"`
				SessionID string            `json:"session_id"`
				Tools     []json.RawMessage `json:"tools"`
				Provider  *struct {
					Sort string `json:"sort"`
				} `json:"provider"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			sessionIDs = append(sessionIDs, body.SessionID)
			if body.Provider != nil {
				sorts = append(sorts, body.Provider.Sort)
			}
			sawTools += len(body.Tools)
			mu.Unlock()
			responsesN.Add(1)

			w.Header().Set("Content-Type", "text/event-stream")
			writeSSE := func(ev string) {
				fmt.Fprintf(w, "data: %s\n\n", ev)
				w.(http.Flusher).Flush()
			}
			writeSSE(`{"type":"response.created","response":{"id":"or-r1"}}`)
			writeSSE(`{"type":"response.output_text.delta","delta":"key Tab\ndone\n"}`)
			writeSSE(`{"type":"response.completed","response":{"id":"or-r1","status":"completed","model":"deepseek/deepseek-v4.1-flash-1214","provider":"DeepInfra","usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110,"cost":0.00012},"output":[{"type":"message","content":[{"type":"output_text","text":"key Tab\ndone\n"}]}]}}`)
		default:
			inworldHits.Add(1)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("OPENROUTER_API_KEY", "or-test-key")
	cfg := config.Default()
	cfg.Provider = "openrouter"
	cfg.BaseURL = srv.URL + "/api/v1"
	cfg.STTProvider = "local"
	cfg.AlwaysOn = false
	cfg.StopOnMouseMove = false

	keys := &flowKeys{actions: make(chan string, 8)}
	var opened []string
	var openMu sync.Mutex
	d := &Daemon{
		cfg:      cfg,
		status:   ipc.Status{State: "idle", Provider: cfg.Provider, Model: cfg.ProviderModel()},
		server:   &ipc.Server{},
		shotOpts: screen.Options{MaxWidth: cfg.ShotWidth, MaxHeight: cfg.ShotHeight, Quality: cfg.ShotQuality},
		hands: &agent.Hands{
			Keys: keys,
			Apps: []agent.App{{Name: "Spotify", ID: "spotify.desktop"}},
			Start: func(name string, args ...string) error {
				openMu.Lock()
				opened = append(opened, name+" "+strings.Join(args, " "))
				openMu.Unlock()
				return nil
			},
			Catalog: &agent.Catalog{},
		},
		watchFastPointers: func(context.Context) (<-chan struct{}, int, int) {
			return make(chan struct{}, 1), 1, 0
		},
	}
	d.direct = newDirectController(t.Context(), d)
	d.direct.newScreen = func(context.CancelCauseFunc) screen.Stream {
		return &testCapture{shot: screen.Shot{
			JPEG: []byte{0xff, 0xd8, 0xff, 0xd9}, Width: 1280, Height: 800,
			StartedAt: time.Now(), TakenAt: time.Now(),
		}}
	}
	d.setPrompts("SUPER+B — Browser")
	d.started.Store(true)
	mic := &localTestMic{}
	d.direct.voiceReady(mic)
	t.Cleanup(d.direct.shutdown)

	waitSettled := func() {
		t.Helper()
		waitFor(t, "settled", func() bool {
			d.direct.mu.Lock()
			cur := d.direct.current
			d.direct.mu.Unlock()
			return cur == nil
		})
	}

	// 1. Local fast command executes without hitting OpenRouter /responses.
	if rep := d.handle(ipc.Request{Cmd: "ask", Text: "open github.com"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	waitSettled()
	if responsesN.Load() != 0 {
		t.Fatalf("local command hit OpenRouter /responses %d times", responsesN.Load())
	}
	openMu.Lock()
	gotOpened := slices.Clone(opened)
	openMu.Unlock()
	if !slices.Equal(gotOpened, []string{"xdg-open https://github.com"}) {
		t.Fatalf("local open = %q", gotOpened)
	}

	// 2. Typed model command uses real stream.OpenRouter fast loop.
	if rep := d.handle(ipc.Request{Cmd: "ask", Text: "press tab"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	waitSettled()
	select {
	case got := <-keys.actions:
		if got != "key Tab" {
			t.Fatalf("typed action = %q, want key Tab", got)
		}
	default:
		t.Fatal("missing key Tab action from typed request")
	}

	// 3. Continuous local STT executes via TranscriptSender on real stream.OpenRouter without AudioTap.
	if rep := d.handle(ipc.Request{Cmd: "live"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	waitFor(t, "connected local listener", func() bool {
		st := d.snapshot()
		return st.StreamConnected && st.AlwaysLive && st.AlwaysOn && st.State == "idle"
	})
	tapCalls, alwaysOn, _, gen := mic.stats()
	if tapCalls != 0 || !alwaysOn {
		t.Fatalf("local listener mic state: tapCalls=%d alwaysOn=%t", tapCalls, alwaysOn)
	}
	d.onVoice(voice.Event{Type: voice.Hearing, Value: 1, Gen: gen})
	d.onVoice(voice.Event{Type: voice.Partial, Text: "press tab", Gen: gen})
	d.onVoice(voice.Event{Type: voice.Heard, Text: "press tab", Gen: gen})
	select {
	case got := <-keys.actions:
		if got != "key Tab" {
			t.Fatalf("spoken action = %q, want key Tab", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("spoken request timed out, status=%+v", d.snapshot())
	}
	waitFor(t, "return to idle", func() bool { return d.snapshot().State == "idle" })
	if rep := d.handle(ipc.Request{Cmd: "stop"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	waitSettled()

	mu.Lock()
	defer mu.Unlock()
	if sawTools != 0 {
		t.Fatalf("OpenRouter fast loop sent %d JSON tools", sawTools)
	}
	if inworldHits.Load() != 0 {
		t.Fatalf("unexpected non-responses/non-key hits: %d", inworldHits.Load())
	}
	if len(sessionIDs) < 2 || sessionIDs[0] == "" || sessionIDs[0] != sessionIDs[1] {
		t.Fatalf("OpenRouter sticky session_id not stable: %q", sessionIDs)
	}
	if len(sorts) < 2 || sorts[0] != "latency" {
		t.Fatalf("OpenRouter provider.sort = %q", sorts)
	}
	if d.snapshot().Usage != nil {
		t.Fatal("OpenRouter status unexpectedly exposed OpenAI usage")
	}
}
