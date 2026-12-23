package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
)

type fastMockSession struct {
	*testSession
	mu        sync.Mutex
	fastModes []bool
	paused    []bool
	updates   []string
	continueN atomic.Int32
}

func (*fastMockSession) FastLoop() bool { return true }

func (s *fastMockSession) SetFastMode(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fastModes = append(s.fastModes, on)
}

func (s *fastMockSession) SetPaused(paused bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paused = append(s.paused, paused)
}

func (s *fastMockSession) UpdateContext(_ context.Context, prompt string) error {
	s.mu.Lock()
	s.updates = append(s.updates, prompt)
	s.mu.Unlock()
	return s.testSession.UpdateContext(context.Background(), prompt)
}

func (s *fastMockSession) Continue(context.Context) error {
	s.continueN.Add(1)
	return nil
}

type fastMockProvider struct {
	mu       sync.Mutex
	sessions []*fastMockSession
}

func (p *fastMockProvider) Connect(_ context.Context, cfg stream.SessionConfig) (stream.Session, error) {
	s := &fastMockSession{testSession: &testSession{cfg: cfg, events: make(chan stream.Event, 16)}}
	p.mu.Lock()
	p.sessions = append(p.sessions, s)
	p.mu.Unlock()
	return s, nil
}

func (p *fastMockProvider) list() []*fastMockSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.sessions)
}

type fakePointer struct {
	mu   sync.Mutex
	x, y float64
}

func (p *fakePointer) MoveCursor(x, y float64) error {
	p.mu.Lock()
	p.x, p.y = x, y
	p.mu.Unlock()
	return nil
}

func (p *fakePointer) CursorPos() (float64, float64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.x, p.y, nil
}

func (p *fakePointer) warpExternal(x, y float64) {
	p.mu.Lock()
	p.x, p.y = x, y
	p.mu.Unlock()
}

func setupFastDirect(t *testing.T, cfg config.Config) (*Daemon, *fastMockProvider, *testMic, *testCapture) {
	t.Helper()
	t.Setenv("OPENAI_API_KEY", "test-key")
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
		server:   &ipc.Server{},
		dev:      &input.Device{},
		shotOpts: screen.Options{MaxWidth: cfg.ShotWidth, MaxHeight: cfg.ShotHeight, Quality: cfg.ShotQuality},
		hands: &agent.Hands{
			Apps:    []agent.App{{Name: "Spotify", ID: "spotify.desktop"}},
			Catalog: &agent.Catalog{},
		},
	}
	d.direct = newDirectController(t.Context(), d)
	p := &fastMockProvider{}
	d.direct.provider = p
	d.direct.newScreen = func(cancel context.CancelCauseFunc) screen.Stream {
		capShot.stopped = cancel
		return capShot
	}
	d.direct.always = false
	d.started.Store(true)
	mic := &testMic{}
	d.direct.voiceReady(mic)
	t.Cleanup(d.direct.shutdown)
	return d, p, mic, capShot
}

func TestDirectFastLoopProductionConfig(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.Default()
		cfg.Provider = "openai"
		cfg.DesktopContext = "Prefer Firefox for docs."
		d, p, _, _ := setupFastDirect(t, cfg)
		cat, err := agent.ParseCatalog([]byte(`[{"route":"omarchy theme set","args":"<name>","summary":"Switch theme"}]`))
		if err != nil {
			t.Fatal(err)
		}
		d.hands.Catalog = cat
		d.watchFastPointers = func(context.Context) (<-chan struct{}, int, int) {
			return make(chan struct{}, 1), 1, 0
		}
		const cheats = "SUPER+B — Browser"
		d.setPrompts(cheats)
		if !d.direct.fastLoop {
			t.Fatal("newDirectController must enable fastLoop for OpenAI")
		}
		wantPrompt := stream.FastPrompt(cheats, cat.FastPrompt(), cfg.DesktopContext)
		if d.direct.prompt != wantPrompt {
			t.Fatalf("preloaded prompt mismatch:\ngot:\n%s\nwant:\n%s", d.direct.prompt, wantPrompt)
		}

		if rep := d.handle(ipc.Request{Cmd: "ask", Text: "click save"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		sessions := p.list()
		if len(sessions) != 1 {
			t.Fatalf("got %d sessions, want 1", len(sessions))
		}
		s := sessions[0]
		if len(s.cfg.Tools) != 0 {
			t.Fatalf("production fast session must not pass JSON tools, got %d", len(s.cfg.Tools))
		}
		if s.cfg.SystemPrompt != wantPrompt {
			t.Fatal("session did not receive preloaded FastPrompt")
		}
		if s.cfg.OpenAIFastMode {
			t.Fatal("openai_fast_mode must default false")
		}
		if s.cfg.ParseCommand == nil {
			t.Fatal("missing ParseCommand")
		}
		if ev, err := s.cfg.ParseCommand("key ctrl+l"); err != nil || ev.Name != "key" {
			t.Fatalf("ParseCommand failed: %+v, %v", ev, err)
		}
		if s.cfg.LocalCommand == nil {
			t.Fatal("missing LocalCommand")
		}
		if ev, ok := s.cfg.LocalCommand("open Spotify"); !ok || ev.Name != "launch" {
			t.Fatalf("LocalCommand app match failed: %+v, %v", ev, ok)
		}
		if _, ok := s.cfg.LocalCommand("read the screen"); ok {
			t.Fatal("LocalCommand matched non-local request")
		}
		// Default capture interval is ~30fps (33.3ms <= 50ms).
		if fi := d.direct.current.loop.FrameInterval; fi <= 0 || fi > 50*time.Millisecond {
			t.Fatalf("FrameInterval = %s, want <= 50ms (~30fps)", fi)
		}

		s.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "d1", Args: []byte("{}")}
		synctest.Wait()

		// Respect explicit user override of stream_fps_max.
		d.mu.Lock()
		d.cfg.StreamFPSMax = 8
		d.mu.Unlock()
		if rep := d.handle(ipc.Request{Cmd: "ask", Text: "check rate"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		wantInterval := time.Duration(float64(time.Second) / 8)
		if got := d.direct.current.loop.FrameInterval; got != wantInterval {
			t.Fatalf("override FrameInterval = %s, want %s", got, wantInterval)
		}
		p.list()[1].events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "d2", Args: []byte("{}")}
		synctest.Wait()
	})
}

func TestConfigReloadFastModeAndPointerSpeed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", dir)
		writeCfg := func(fastMode bool, speed, desktopCtx string) {
			t.Helper()
			c := config.Default()
			c.Provider = "openai"
			c.OpenAIFastMode = fastMode
			c.PointerSpeed = speed
			c.DesktopContext = desktopCtx
			if err := config.Save(c); err != nil {
				t.Fatal(err)
			}
		}
		writeCfg(false, "normal", "Use Firefox.")

		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		d, p, _, _ := setupFastDirect(t, cfg)
		d.watchFastPointers = func(context.Context) (<-chan struct{}, int, int) {
			return make(chan struct{}, 1), 1, 0
		}
		d.setPrompts("SUPER+B — Browser")

		if rep := d.handle(ipc.Request{Cmd: "live"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		s := p.list()[0]

		// Reload openai_fast_mode=true and pointer_speed="instant" without changing prompt inputs.
		writeCfg(true, "instant", "Use Firefox.")
		if rep := d.handle(ipc.Request{Cmd: "config_reload"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()

		d.mu.Lock()
		gotFast, gotSpeed := d.cfg.OpenAIFastMode, d.cfg.PointerSpeedName()
		d.mu.Unlock()
		if !gotFast || gotSpeed != "instant" {
			t.Fatalf("reloaded cfg: fast=%t speed=%q", gotFast, gotSpeed)
		}
		s.mu.Lock()
		modes := slices.Clone(s.fastModes)
		updates := slices.Clone(s.updates)
		s.mu.Unlock()
		if len(modes) == 0 || !modes[len(modes)-1] {
			t.Fatalf("active session did not receive SetFastMode(true): %v", modes)
		}
		if len(updates) != 0 {
			t.Fatalf("prompt prefix churned when only fast mode/pointer speed changed: %v", updates)
		}

		// Concurrent reloads updating openai_fast_mode=false and desktop_context remain race-free.
		writeCfg(false, "slow", "Use Chromium.")
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = d.handle(ipc.Request{Cmd: "config_reload"})
			}()
		}
		wg.Wait()
		synctest.Wait()

		s.mu.Lock()
		modes = slices.Clone(s.fastModes)
		updates = slices.Clone(s.updates)
		s.mu.Unlock()
		if modes[len(modes)-1] {
			t.Fatalf("SetFastMode(false) not applied: %v", modes)
		}
		if len(updates) == 0 || !strings.Contains(updates[len(updates)-1], "Use Chromium.") {
			t.Fatalf("DesktopContext update missing: %v", updates)
		}

		if rep := d.handle(ipc.Request{Cmd: "stop"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
	})
}

func TestFastSessionArmsPointerFromTaskStartAndPausesCleanly(t *testing.T) {
	// Keep the real unix socket accept goroutine outside the synctest bubble.
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	ln, err := net.Listen("unix", filepath.Join(dir, ".socket.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var cursorShown atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 512)
			n, _ := conn.Read(buf)
			if strings.Contains(string(buf[:n]), "invisible=false") {
				cursorShown.Add(1)
			}
			_, _ = conn.Write([]byte("ok"))
			conn.Close()
		}
	}()

	synctest.Test(t, func(t *testing.T) {
		cfg := config.Default()
		cfg.Provider = "openai"
		cfg.StopOnMouseMove = false // fast sessions must still arm!
		d, p, _, _ := setupFastDirect(t, cfg)

		var watchMu sync.Mutex
		var armedCount int
		var activeWatch atomic.Int32
		var currentMoved chan struct{}
		d.watchFastPointers = func(ctx context.Context) (<-chan struct{}, int, int) {
			ch := make(chan struct{}, 1)
			watchMu.Lock()
			armedCount++
			currentMoved = ch
			watchMu.Unlock()
			activeWatch.Add(1)
			go func() {
				<-ctx.Done()
				activeWatch.Add(-1)
			}()
			return ch, 1, 0
		}

		d.hypr = hypr.NewWithDir(dir)
		mon := hypr.Monitor{ID: 1, Name: "DP-1", Width: 2560, Height: 1600, Scale: 2, Focused: true}
		d.focusedMon = func() (hypr.Monitor, error) { return mon, nil }
		var freshCalls atomic.Int32
		d.snapshotJPEGFn = func(context.Context, hypr.Monitor, screen.Options) (*screen.Shot, error) {
			freshCalls.Add(1)
			return &screen.Shot{
				JPEG: []byte{0xff, 0xd8, 0x01, 0xff, 0xd9}, Width: 1280, Height: 800,
				Monitor: mon, StartedAt: time.Now(), TakenAt: time.Now(),
			}, nil
		}

		// 1. Start idle always-live listening: pointer watcher must NOT be armed while idle.
		if rep := d.handle(ipc.Request{Cmd: "live"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		if activeWatch.Load() != 0 {
			t.Fatal("pointer watcher armed during idle listening")
		}
		if st := d.snapshot(); st.State != "idle" {
			t.Fatalf("idle state = %q", st.State)
		}
		// A defensive pause callback while idle must never enter paused state.
		d.direct.current.loop.OnPause(true)
		if st := d.snapshot(); st.State != "idle" {
			t.Fatalf("idle listening entered %q on pause", st.State)
		}

		// 2. Warm typed request must arm physical pointer activity immediately even with stop_on_mouse_move=false.
		if rep := d.handle(ipc.Request{Cmd: "ask", Text: "do something"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		if activeWatch.Load() != 1 {
			t.Fatalf("pointer watcher not armed at warm typed task start: active=%d", activeWatch.Load())
		}

		// Pretend cursor was hidden during driving; moving mouse must pause, restore cursor, and keep task.
		d.cursorMu.Lock()
		d.cursorHidden = true
		d.driving = true
		d.cursorMu.Unlock()

		watchMu.Lock()
		moved := currentMoved
		watchMu.Unlock()
		moved <- struct{}{}
		synctest.Wait()

		if st := d.snapshot(); st.State != "paused" || !st.StreamConnected {
			t.Fatalf("expected paused state keeping session, got %+v", st)
		}
		if cursorShown.Load() == 0 {
			t.Fatal("OnPause(true) did not release/show real cursor")
		}
		if activeWatch.Load() != 1 {
			t.Fatal("pointer watcher disarmed during pause")
		}

		// Repeated activity at +1s resets the 2s stillness timer so task stays paused past 2s.
		time.Sleep(time.Second)
		synctest.Wait()
		moved <- struct{}{}
		synctest.Wait()
		time.Sleep(1500 * time.Millisecond)
		synctest.Wait()
		if st := d.snapshot(); st.State != "paused" {
			t.Fatalf("resumed too early after repeated activity: state=%q", st.State)
		}

		// After 2s of stillness from the last move, task resumes with a FreshFrame snapshot.
		time.Sleep(600 * time.Millisecond)
		synctest.Wait()
		if st := d.snapshot(); st.State != "thinking" {
			t.Fatalf("did not resume to thinking after 2s stillness: state=%q", st.State)
		}
		if freshCalls.Load() == 0 {
			t.Fatal("FreshFrame was not called on pause resume")
		}

		// Finishing the task disarms pointer watch and returns to idle listening.
		s := p.list()[0]
		s.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "fin1", Args: []byte("{}")}
		synctest.Wait()
		if activeWatch.Load() != 0 || d.snapshot().State != "idle" {
			t.Fatalf("after task end: activeWatch=%d state=%q", activeWatch.Load(), d.snapshot().State)
		}

		// 3. Spoken task start arms watcher immediately; done disarms it.
		s.events <- stream.Event{Kind: stream.EventSpeechStart, ID: "sp1"}
		synctest.Wait()
		if activeWatch.Load() != 1 {
			t.Fatalf("pointer watcher not armed on speech start: active=%d", activeWatch.Load())
		}
		s.events <- stream.Event{Kind: stream.EventSpeechEnd, ID: "sp1"}
		s.events <- stream.Event{Kind: stream.EventTurnEnd}
		synctest.Wait()
		if activeWatch.Load() != 0 || d.snapshot().State != "idle" {
			t.Fatalf("after spoken task end: activeWatch=%d state=%q", activeWatch.Load(), d.snapshot().State)
		}

		if rep := d.handle(ipc.Request{Cmd: "stop"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
	})
}

func TestFastSessionColdTypedArmsImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.Default()
		cfg.Provider = "openai"
		cfg.StopOnMouseMove = false
		d, p, _, _ := setupFastDirect(t, cfg)

		var activeWatch atomic.Int32
		d.watchFastPointers = func(ctx context.Context) (<-chan struct{}, int, int) {
			activeWatch.Add(1)
			go func() {
				<-ctx.Done()
				activeWatch.Add(-1)
			}()
			return make(chan struct{}, 1), 1, 0
		}
		if rep := d.handle(ipc.Request{Cmd: "ask", Text: "cold typed request"}); !rep.OK {
			t.Fatal(rep.Error)
		}
		synctest.Wait()
		if activeWatch.Load() != 1 {
			t.Fatalf("cold typed fast task did not arm pointer watch: active=%d", activeWatch.Load())
		}
		p.list()[0].events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "d1", Args: []byte("{}")}
		synctest.Wait()
		if activeWatch.Load() != 0 {
			t.Fatalf("pointer watch leaked after cold typed task finished: active=%d", activeWatch.Load())
		}
	})
}

func TestCapturePointAndFreshFrameValidation(t *testing.T) {
	monA := hypr.Monitor{ID: 1, Name: "DP-1", Width: 2560, Height: 1600, Scale: 2, Focused: true}
	monB := hypr.Monitor{ID: 2, Name: "eDP-1", Width: 1920, Height: 1080, Scale: 1, Focused: false}

	opts := screen.Options{MaxWidth: 1280, MaxHeight: 800, Quality: 70}
	var currentMon hypr.Monitor
	var focusCalls int
	var snapCalls int
	var snapOpts screen.Options
	var onSnap func(hypr.Monitor)

	d := &Daemon{
		shotOpts: opts,
		focusedMon: func() (hypr.Monitor, error) {
			focusCalls++
			return currentMon, nil
		},
		snapshotJPEGFn: func(_ context.Context, mon hypr.Monitor, opt screen.Options) (*screen.Shot, error) {
			snapCalls++
			snapOpts = opt
			if onSnap != nil {
				onSnap(mon)
			}
			return &screen.Shot{
				JPEG: []byte{0xff, 0xd8, 0xff, 0xd9}, Width: 1280, Height: 800,
				Monitor: mon, StartedAt: time.Now(), TakenAt: time.Now(),
			}, nil
		},
	}
	r := &directRun{directController: &directController{d: d}}

	// CapturePoint succeeds when monitor stays focused and uses d.shotOpts.
	currentMon = monA
	shot, err := r.capturePoint(t.Context(), monA)
	if err != nil || shot.Monitor != monA || snapOpts != opts {
		t.Fatalf("capturePoint ok case: shot=%+v opts=%+v err=%v", shot, snapOpts, err)
	}

	// CapturePoint rejects mismatched focus before capture without calling SnapshotJPEG.
	snapCalls = 0
	currentMon = monB
	if _, err := r.capturePoint(t.Context(), monA); err == nil || snapCalls != 0 {
		t.Fatalf("capturePoint pre-mismatch: err=%v snapCalls=%d", err, snapCalls)
	}

	// CapturePoint rejects focus change during capture.
	currentMon = monA
	onSnap = func(hypr.Monitor) { currentMon = monB }
	if _, err := r.capturePoint(t.Context(), monA); err == nil {
		t.Fatal("capturePoint accepted shot taken across monitor focus change")
	}
	onSnap = nil

	// FreshFrame captures current focused monitor with d.shotOpts.
	currentMon = monA
	shot, err = r.freshFrame(t.Context())
	if err != nil || shot.Monitor != monA || snapOpts != opts {
		t.Fatalf("freshFrame ok case: shot=%+v opts=%+v err=%v", shot, snapOpts, err)
	}

	// FreshFrame retries once if monitor switches mid-capture and returns the new monitor.
	switched := false
	currentMon = monA
	onSnap = func(hypr.Monitor) {
		if !switched {
			switched = true
			currentMon = monB
		}
	}
	shot, err = r.freshFrame(t.Context())
	if err != nil || shot.Monitor != monB {
		t.Fatalf("freshFrame monitor switch retry: shot=%+v err=%v", shot, err)
	}

	// FreshFrame fails if focus keeps bouncing on both attempts.
	onSnap = func(m hypr.Monitor) {
		if m == monA {
			currentMon = monB
		} else {
			currentMon = monA
		}
	}
	if _, err := r.freshFrame(t.Context()); err == nil {
		t.Fatal("freshFrame accepted unstable monitor focus")
	}
}

func TestTypedIdleMeterDuringWaitAndPause(t *testing.T) {
	t.Run("hung typed request still times out at 30s", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := config.Default()
			cfg.Provider = "openai"
			d, _, _, _ := setupFastDirect(t, cfg)
			d.watchFastPointers = func(context.Context) (<-chan struct{}, int, int) {
				return make(chan struct{}, 1), 1, 0
			}
			if rep := d.handle(ipc.Request{Cmd: "ask", Text: "hang"}); !rep.OK {
				t.Fatal(rep.Error)
			}
			synctest.Wait()
			time.Sleep(31 * time.Second)
			synctest.Wait()
			if d.direct.current != nil || d.snapshot().State != "idle" {
				t.Fatalf("hung typed request did not time out: state=%q", d.snapshot().State)
			}
		})
	})

	t.Run("intentional wait up to 1h does not trip 30s idle meter", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := config.Default()
			cfg.Provider = "openai"
			d, p, _, _ := setupFastDirect(t, cfg)
			d.watchFastPointers = func(context.Context) (<-chan struct{}, int, int) {
				return make(chan struct{}, 1), 1, 0
			}
			if rep := d.handle(ipc.Request{Cmd: "ask", Text: "wait 45 minutes"}); !rep.OK {
				t.Fatal(rep.Error)
			}
			synctest.Wait()
			s := p.list()[0]
			s.events <- stream.Event{
				Kind: stream.EventToolCall, Name: "wait", ID: "w1",
				Args: []byte(`{"mode":"time","max_seconds":2700}`),
			}
			// Advance 45 minutes of virtual time; the typed task must stay alive.
			time.Sleep(45*time.Minute + 5*time.Second)
			synctest.Wait()
			if d.direct.current == nil || !d.snapshot().StreamConnected {
				t.Fatalf("intentional 45m wait was killed by idle meter: %+v", d.snapshot())
			}
			s.events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "d1", Args: []byte("{}")}
			synctest.Wait()
			if d.direct.current != nil || d.snapshot().State != "idle" {
				t.Fatalf("task did not finish cleanly after wait: %+v", d.snapshot())
			}
		})
	})

	t.Run("paused typed request does not trip 30s idle meter", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg := config.Default()
			cfg.Provider = "openai"
			d, p, _, _ := setupFastDirect(t, cfg)
			mon := hypr.Monitor{ID: 1, Name: "DP-1", Width: 2560, Height: 1600, Scale: 2, Focused: true}
			d.focusedMon = func() (hypr.Monitor, error) { return mon, nil }
			d.snapshotJPEGFn = func(context.Context, hypr.Monitor, screen.Options) (*screen.Shot, error) {
				return &screen.Shot{
					JPEG: []byte{0xff, 0xd8, 0x02, 0xff, 0xd9}, Width: 1280, Height: 800,
					Monitor: mon, StartedAt: time.Now(), TakenAt: time.Now(),
				}, nil
			}
			moved := make(chan struct{}, 1)
			d.watchFastPointers = func(context.Context) (<-chan struct{}, int, int) {
				return moved, 1, 0
			}
			if rep := d.handle(ipc.Request{Cmd: "ask", Text: "rename file"}); !rep.OK {
				t.Fatal(rep.Error)
			}
			synctest.Wait()

			// Keep user active (paused) for 90 seconds (> 30s idle timeout).
			for range 90 {
				moved <- struct{}{}
				time.Sleep(time.Second)
				synctest.Wait()
			}
			if d.direct.current == nil || d.snapshot().State != "paused" {
				t.Fatalf("paused typed request died or unpaused: %+v", d.snapshot())
			}

			// Stop moving for 2s -> resumes, then finishes cleanly.
			time.Sleep(2100 * time.Millisecond)
			synctest.Wait()
			if d.direct.current == nil || d.snapshot().State != "thinking" {
				t.Fatalf("did not resume after long pause: %+v", d.snapshot())
			}
			p.list()[0].events <- stream.Event{Kind: stream.EventToolCall, Name: "done", ID: "d1", Args: []byte("{}")}
			synctest.Wait()
			if d.direct.current != nil {
				t.Fatal("task still active after done")
			}
		})
	})
}

func TestPointerActivityFallbackIgnoresOwnMotionAndAutoWarp(t *testing.T) {
	// Keep the real unix socket accept goroutine outside the synctest bubble.
	ptr := &fakePointer{x: 100, y: 100}
	dir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(dir, ".socket.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 512)
			n, _ := conn.Read(buf)
			cmd := string(buf[:n])
			switch {
			case strings.Contains(cmd, "cursorpos"):
				x, y, _ := ptr.CursorPos()
				fmt.Fprintf(conn, `{"x":%.0f,"y":%.0f}`, x, y)
			case strings.Contains(cmd, "activewindow"):
				_, _ = conn.Write([]byte(`{"address":"0x1","at":[100,50],"size":[800,600]}`))
			case strings.Contains(cmd, "monitors"):
				_, _ = conn.Write([]byte(`[{"id":1,"name":"DP-1","width":1920,"height":1080,"scale":1,"x":0,"y":0,"focused":true}]`))
			default:
				_, _ = conn.Write([]byte("ok"))
			}
			conn.Close()
		}
	}()

	synctest.Test(t, func(t *testing.T) {
		d := &Daemon{
			hypr:  hypr.NewWithDir(dir),
			hands: &agent.Hands{Pointer: ptr},
			watchFastPointers: func(context.Context) (<-chan struct{}, int, int) {
				// Simulate unreadable evdev -> triggers cursor fallback.
				return make(chan struct{}, 1), 0, 1
			},
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		act := d.watchPointerActivity(ctx)
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()

		// 1. Omadive's own MoveCursor must NOT trigger pointer activity.
		x200, y200 := 200.0, 200.0
		if _, err := d.hands.Exec(ctx, agent.Action{Op: "move", X: &x200, Y: &y200}, &screen.Shot{
			Width: 1920, Height: 1080, Monitor: hypr.Monitor{Width: 1920, Height: 1080, Scale: 1},
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		select {
		case <-act:
			t.Fatal("Omadive's own cursor move triggered fallback pointer activity")
		default:
		}

		// 2. Compositor auto-warp to window center (500, 350) must NOT trigger.
		ptr.warpExternal(500, 350)
		time.Sleep(250 * time.Millisecond)
		synctest.Wait()
		select {
		case <-act:
			t.Fatal("Hyprland auto-warp to window center triggered fallback pointer activity")
		default:
		}

		// 3. Genuine user movement far from expected and not at warp target triggers.
		ptr.warpExternal(700, 400)
		time.Sleep(200 * time.Millisecond)
		synctest.Wait()
		select {
		case <-act:
		default:
			t.Fatal("real cursor move not reported by fallback")
		}

		// 4. Slow tail follow-up (>8px within active window) also triggers.
		ptr.warpExternal(715, 400)
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		select {
		case <-act:
		default:
			t.Fatal("fallback slow tail move not reported")
		}
	})
}

func TestOpenRouterStopOnMouseMovePreserved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		moved := make(chan struct{}, 1)
		var usedLegacy, usedFast atomic.Bool
		d := &Daemon{
			hands: &agent.Hands{},
			watchPointers: func(context.Context) (<-chan struct{}, int, int) {
				usedLegacy.Store(true)
				return moved, 1, 0
			},
			watchFastPointers: func(context.Context) (<-chan struct{}, int, int) {
				usedFast.Store(true)
				return make(chan struct{}, 1), 1, 0
			},
		}
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		done := make(chan struct{})
		go func() {
			defer close(done)
			d.watchMouse(ctx, cancel)
		}()
		synctest.Wait()
		moved <- struct{}{}
		synctest.Wait()
		<-done
		if !errors.Is(context.Cause(ctx), agent.ErrUserMoved) {
			t.Fatalf("cause = %v, want ErrUserMoved", context.Cause(ctx))
		}
		if !usedLegacy.Load() || usedFast.Load() {
			t.Fatalf("watchMouse used legacy=%t fast=%t", usedLegacy.Load(), usedFast.Load())
		}
	})
}

func TestDirectProductionFastLoopEndToEnd(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("OPENAI_API_KEY", "test-key")

	var reqCount atomic.Int32
	var mu sync.Mutex
	var tiers []string
	var sawTools int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		var body struct {
			ServiceTier  string            `json:"service_tier"`
			Instructions string            `json:"instructions"`
			Tools        []json.RawMessage `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		tiers = append(tiers, body.ServiceTier)
		sawTools += len(body.Tools)
		mu.Unlock()
		reqCount.Add(1)

		w.Header().Set("Content-Type", "text/event-stream")
		writeSSE := func(ev string) {
			fmt.Fprintf(w, "data: %s\n\n", ev)
			w.(http.Flusher).Flush()
		}
		writeSSE(`{"type":"response.created","response":{"id":"r1"}}`)
		writeSSE(`{"type":"response.output_text.delta","delta":"key Tab\ndone\n"}`)
		writeSSE(`{"type":"response.completed","response":{"id":"r1","status":"completed","service_tier":"default","output":[{"type":"message","content":[{"type":"output_text","text":"key Tab\ndone\n"}]}]}}`)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.Provider = "openai"
	cfg.AlwaysLive = false
	cfg.StopOnMouseMove = false
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}

	keys := &flowKeys{actions: make(chan string, 8)}
	var opened []string
	var openMu sync.Mutex
	d := &Daemon{
		cfg:      cfg,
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
	d.direct.provider = stream.OpenAI{ResponsesURL: srv.URL + "/v1/responses"}
	d.direct.newScreen = func(context.CancelCauseFunc) screen.Stream {
		return &testCapture{shot: screen.Shot{
			JPEG: []byte{0xff, 0xd8, 0xff, 0xd9}, Width: 1280, Height: 800,
			StartedAt: time.Now(), TakenAt: time.Now(),
		}}
	}
	d.setPrompts("SUPER+B — Browser")
	d.started.Store(true)
	t.Cleanup(d.direct.shutdown)

	waitIdle := func() {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			d.direct.mu.Lock()
			cur := d.direct.current
			d.direct.mu.Unlock()
			if cur == nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("run did not finish, status=%+v", d.snapshot())
	}

	// 1. Local fast command runs without calling /v1/responses.
	if rep := d.handle(ipc.Request{Cmd: "ask", Text: "open github.com"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	waitIdle()
	if reqCount.Load() != 0 {
		t.Fatalf("local command hit Responses API %d times", reqCount.Load())
	}
	openMu.Lock()
	gotOpened := slices.Clone(opened)
	openMu.Unlock()
	if !slices.Equal(gotOpened, []string{"xdg-open https://github.com"}) {
		t.Fatalf("local open = %q", gotOpened)
	}

	// 2. Model command uses plain-text fast loop with no JSON tools and default tier.
	if rep := d.handle(ipc.Request{Cmd: "ask", Text: "press tab"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	waitIdle()
	select {
	case got := <-keys.actions:
		if got != "key Tab" {
			t.Fatalf("action = %q, want key Tab", got)
		}
	default:
		t.Fatal("expected key Tab action")
	}

	// 3. Reload openai_fast_mode=true and verify next request sends service_tier="fast".
	cfg.OpenAIFastMode = true
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if rep := d.handle(ipc.Request{Cmd: "config_reload"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	if rep := d.handle(ipc.Request{Cmd: "ask", Text: "press tab again"}); !rep.OK {
		t.Fatal(rep.Error)
	}
	waitIdle()
	<-keys.actions

	mu.Lock()
	defer mu.Unlock()
	if sawTools != 0 {
		t.Fatalf("fast loop sent %d JSON tools, want 0", sawTools)
	}
	if !slices.Equal(tiers, []string{"", "fast"}) {
		t.Fatalf("service tiers = %q, want [\"\" \"fast\"]", tiers)
	}
}

func TestConfigReloadErrorPropagates(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	cfgPath := config.Path()
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`pointer_speed = "invalid"`), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{cfg: config.Default(), server: &ipc.Server{}}
	d.started.Store(true)
	if rep := d.handle(ipc.Request{Cmd: "config_reload"}); rep.OK || !strings.Contains(rep.Error, "pointer_speed") {
		t.Fatalf("expected pointer_speed validation error, got %+v", rep)
	}
}

func TestProtectStopDuringHold(t *testing.T) {
	dir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(dir, ".socket.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mu sync.Mutex
	var evals []string
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 4096)
			n, _ := conn.Read(buf)
			mu.Lock()
			evals = append(evals, string(buf[:n]))
			mu.Unlock()
			_, _ = conn.Write([]byte("ok"))
			conn.Close()
		}
	}()

	d := &Daemon{
		cfg:  config.Config{BindStop: "SUPER + CTRL + ESCAPE"},
		exe:  "/usr/bin/omadive",
		hypr: hypr.NewWithDir(dir),
	}

	// Non-modifier or already-included modifiers need no shadow bind.
	for _, combo := range []string{"w", "ctrl+c", "super+ctrl+a"} {
		cleanup, err := d.protectStopDuringHold(t.Context(), combo, time.Second)
		if err != nil || cleanup != nil {
			t.Fatalf("combo %q: cleanup=%v err=%v", combo, cleanup != nil, err)
		}
	}
	mu.Lock()
	if len(evals) != 0 {
		t.Fatalf("unexpected Hyprland evals: %q", evals)
	}
	mu.Unlock()

	// Holding SHIFT adds a shadow bind and cleanup unbinds it.
	cleanup, err := d.protectStopDuringHold(t.Context(), "shift+w", time.Second)
	if err != nil || cleanup == nil {
		t.Fatalf("shift+w: cleanup=%v err=%v", cleanup != nil, err)
	}
	cleanup()
	cleanup() // idempotent

	mu.Lock()
	defer mu.Unlock()
	if len(evals) != 2 {
		t.Fatalf("expected bind+unbind evals, got %d: %q", len(evals), evals)
	}
	if !strings.Contains(evals[0], `o.bind("SHIFT + SUPER + CTRL + ESCAPE"`) {
		t.Fatalf("missing shadow stop bind: %q", evals[0])
	}
	if !strings.Contains(evals[1], `pcall(hl.unbind, "SHIFT + SUPER + CTRL + ESCAPE")`) {
		t.Fatalf("missing shadow stop unbind: %q", evals[1])
	}
}
