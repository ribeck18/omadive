package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/ipc"
	"github.com/ribeck18/omadive/internal/screen"
)

type fakeHyprCursor struct {
	dir string
	ln  net.Listener

	mu         sync.Mutex
	x, y       float64
	moves      int
	lastMoveAt time.Time
}

func startFakeHyprCursor(t *testing.T) *fakeHyprCursor {
	t.Helper()
	dir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(dir, ".socket.sock"))
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeHyprCursor{dir: dir, ln: ln}
	done := make(chan struct{})
	go func() {
		defer close(done)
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
				f.mu.Lock()
				x, y := f.x, f.y
				f.mu.Unlock()
				fmt.Fprintf(conn, `{"x":%.2f,"y":%.2f}`, x, y)
			case strings.Contains(cmd, "cursor.move("):
				var mx, my float64
				if _, err := fmt.Sscanf(cmd, "dispatch hl.dsp.cursor.move({x=%f,y=%f})", &mx, &my); err == nil {
					f.mu.Lock()
					f.x, f.y = mx, my
					f.moves++
					f.lastMoveAt = time.Now()
					f.mu.Unlock()
				}
				_, _ = conn.Write([]byte("ok"))
			default:
				_, _ = conn.Write([]byte("ok"))
			}
			conn.Close()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		<-done
	})
	return f
}

func (f *fakeHyprCursor) resetMoves() (int, time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, at := f.moves, f.lastMoveAt
	f.moves = 0
	return n, at
}

type daemonPacedKeys struct {
	mu      sync.Mutex
	fasts   []bool
	clickAt time.Time
	presses int
	rels    int
}

func (k *daemonPacedKeys) Commands(_ context.Context, fast bool) agent.Keyboard {
	k.mu.Lock()
	k.fasts = append(k.fasts, fast)
	k.mu.Unlock()
	return k
}

func (k *daemonPacedKeys) Click(input.Button, int) error {
	k.mu.Lock()
	k.clickAt = time.Now()
	k.mu.Unlock()
	return nil
}

func (k *daemonPacedKeys) Press(input.Button) error {
	k.mu.Lock()
	k.presses++
	k.mu.Unlock()
	return nil
}

func (k *daemonPacedKeys) Release(input.Button) error {
	k.mu.Lock()
	k.rels++
	k.mu.Unlock()
	return nil
}

func (k *daemonPacedKeys) Scroll(int, int) error { return nil }
func (k *daemonPacedKeys) Combo(string) error    { return nil }

func (k *daemonPacedKeys) takeFasts() []bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := slices.Clone(k.fasts)
	k.fasts = nil
	return out
}

func (k *daemonPacedKeys) lastClickAt() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.clickAt
}

func testDaemonShot() *screen.Shot {
	return &screen.Shot{
		Width:   1000,
		Height:  1000,
		Monitor: hypr.Monitor{Width: 1000, Height: 1000, Scale: 1},
	}
}

func f64(v float64) *float64 { return &v }

func TestCursorReloadUpdatesHandsAndPointerPacingLive(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	saveCfg := func(fastCursor bool) config.Config {
		t.Helper()
		c := config.Default()
		c.Provider = "openai"
		c.FastCursor = fastCursor
		c.CursorGlideMs = 40
		c.PointerSpeed = "normal"
		if err := config.Save(c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	cfg := saveCfg(true)

	hc := startFakeHyprCursor(t)
	kb := &daemonPacedKeys{}
	d := &Daemon{
		cfg:    cfg,
		server: &ipc.Server{},
		hypr:   hypr.NewWithDir(hc.dir),
	}
	d.glide = &glidePointer{d: d, h: d.hypr}
	d.hands = &agent.Hands{
		Pointer:    d.glide,
		FastMode:   cfg.Direct() && cfg.FastCursor,
		FastPacing: d.fastPacing,
		Keys:       kb,
	}
	d.started.Store(true)

	shot := testDaemonShot()
	clickA := agent.Action{Op: "click", X: f64(600), Y: f64(400)}
	clickB := agent.Action{Op: "click", X: f64(100), Y: f64(100)}
	keyAct := agent.Action{Op: "key", Keys: "ctrl+l"}

	// Startup fast_cursor=true: single warp + fast uinput Commands.
	if _, err := d.hands.Exec(t.Context(), clickA, shot); err != nil {
		t.Fatal(err)
	}
	if _, err := d.hands.Exec(t.Context(), keyAct, shot); err != nil {
		t.Fatal(err)
	}
	moves, _ := hc.resetMoves()
	if moves != 1 {
		t.Fatalf("startup fast_cursor=true sent %d cursor moves, want 1 warp", moves)
	}
	if got := kb.takeFasts(); !slices.Equal(got, []bool{true, true}) {
		t.Fatalf("startup fast_cursor=true Commands fast = %v, want [true true]", got)
	}

	// Reload fast_cursor=false: cursor glides and uinput pacing switches to slow,
	// without mutating the startup FastMode bool.
	saveCfg(false)
	if rep := d.handle(ipc.Request{Cmd: "config_reload"}); !rep.OK {
		t.Fatalf("config_reload(false): %+v", rep)
	}
	if !d.hands.FastMode {
		t.Fatal("config_reload unexpectedly mutated d.hands.FastMode")
	}
	if d.fastPacing() {
		t.Fatal("d.fastPacing() still true after reloading fast_cursor=false")
	}
	if _, err := d.hands.Exec(t.Context(), clickB, shot); err != nil {
		t.Fatal(err)
	}
	if _, err := d.hands.Exec(t.Context(), keyAct, shot); err != nil {
		t.Fatal(err)
	}
	moves, lastMoveAt := hc.resetMoves()
	if moves < 2 {
		t.Fatalf("reloaded fast_cursor=false sent %d cursor moves, want animated glide (>=2)", moves)
	}
	if got := kb.takeFasts(); !slices.Equal(got, []bool{false, false}) {
		t.Fatalf("reloaded fast_cursor=false Commands fast = %v, want [false false]", got)
	}
	if gap := kb.lastClickAt().Sub(lastMoveAt); gap < 10*time.Millisecond {
		t.Fatalf("reloaded fast_cursor=false click fired only %s after move, expected ~12ms settle", gap)
	}

	// Reload fast_cursor=true again: single warp and fast uinput pacing return.
	saveCfg(true)
	if rep := d.handle(ipc.Request{Cmd: "config_reload"}); !rep.OK {
		t.Fatalf("config_reload(true): %+v", rep)
	}
	if !d.fastPacing() {
		t.Fatal("d.fastPacing() still false after reloading fast_cursor=true")
	}
	if _, err := d.hands.Exec(t.Context(), clickA, shot); err != nil {
		t.Fatal(err)
	}
	if _, err := d.hands.Exec(t.Context(), keyAct, shot); err != nil {
		t.Fatal(err)
	}
	moves, _ = hc.resetMoves()
	if moves != 1 {
		t.Fatalf("reloaded fast_cursor=true sent %d cursor moves, want 1 warp", moves)
	}
	if got := kb.takeFasts(); !slices.Equal(got, []bool{true, true}) {
		t.Fatalf("reloaded fast_cursor=true Commands fast = %v, want [true true]", got)
	}
}

func TestCursorReloadUpdatesOpenRouterFastPacing(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	c := config.Default()
	c.Provider = "openrouter"
	c.FastCursor = false
	c.CursorGlideMs = 40
	c.PointerSpeed = "normal"
	if err := config.Save(c); err != nil {
		t.Fatal(err)
	}

	hc := startFakeHyprCursor(t)
	kb := &daemonPacedKeys{}
	d := &Daemon{
		cfg:    c,
		server: &ipc.Server{},
		hypr:   hypr.NewWithDir(hc.dir),
	}
	d.glide = &glidePointer{d: d, h: d.hypr}
	d.hands = &agent.Hands{
		Pointer:    d.glide,
		FastMode:   c.Direct() && c.FastCursor,
		FastPacing: d.fastPacing,
		Keys:       kb,
	}
	d.started.Store(true)

	// Starts with fast_cursor=false: animated glide and non-fast pacing.
	if d.fastPacing() {
		t.Fatal("OpenRouter daemon enabled fast pacing while fast_cursor=false")
	}
	shot := testDaemonShot()
	click := agent.Action{Op: "click", X: f64(600), Y: f64(400)}
	if _, err := d.hands.Exec(t.Context(), click, shot); err != nil {
		t.Fatal(err)
	}
	if _, err := d.hands.Exec(t.Context(), agent.Action{Op: "key", Keys: "ctrl+l"}, shot); err != nil {
		t.Fatal(err)
	}
	moves, lastMoveAt := hc.resetMoves()
	if moves < 2 {
		t.Fatalf("OpenRouter daemon with fast_cursor=false sent %d cursor moves, want animated glide (>=2)", moves)
	}
	if got := kb.takeFasts(); !slices.Equal(got, []bool{false, false}) {
		t.Fatalf("OpenRouter Commands fast = %v, want [false false]", got)
	}
	if gap := kb.lastClickAt().Sub(lastMoveAt); gap < 10*time.Millisecond {
		t.Fatalf("OpenRouter click fired only %s after move, expected ~12ms settle", gap)
	}

	// Reload config with fast_cursor=true: OpenRouter uses the same direct fast
	// loop and picks up fast_cursor live without adopting a pending provider switch.
	c.FastCursor = true
	c.Provider = "openai"
	if err := config.Save(c); err != nil {
		t.Fatal(err)
	}
	if rep := d.handle(ipc.Request{Cmd: "config_reload"}); !rep.OK {
		t.Fatalf("config_reload: %+v", rep)
	}
	if !d.fastPacing() {
		t.Fatal("OpenRouter daemon did not enable fast pacing after config_reload")
	}
	d.mu.Lock()
	gotProvider := d.cfg.Provider
	d.mu.Unlock()
	if gotProvider != "openrouter" {
		t.Fatalf("provider changed during config_reload: got %q, want openrouter", gotProvider)
	}

	if _, err := d.hands.Exec(t.Context(), click, shot); err != nil {
		t.Fatal(err)
	}
	if _, err := d.hands.Exec(t.Context(), agent.Action{Op: "key", Keys: "ctrl+l"}, shot); err != nil {
		t.Fatal(err)
	}
	moves, _ = hc.resetMoves()
	if moves != 1 {
		t.Fatalf("OpenRouter daemon with reloaded fast_cursor=true sent %d cursor moves, want 1 warp", moves)
	}
	if got := kb.takeFasts(); !slices.Equal(got, []bool{true, true}) {
		t.Fatalf("reloaded OpenRouter Commands fast = %v, want [true true]", got)
	}
}

func TestCursorReloadConcurrentExecNoRaceOrLockInversion(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	saveCfg := func(fastCursor bool, speed string) config.Config {
		c := config.Default()
		c.Provider = "openai"
		c.FastCursor = fastCursor
		c.CursorGlideMs = 16
		c.PointerSpeed = speed
		if err := config.Save(c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	cfg := saveCfg(true, "fast")

	hc := startFakeHyprCursor(t)
	hcPeer := startFakeHyprCursor(t)
	kb := &daemonPacedKeys{}
	d := &Daemon{
		cfg:    cfg,
		server: &ipc.Server{},
		hypr:   hypr.NewWithDir(hc.dir),
	}
	d.glide = &glidePointer{d: d, h: d.hypr}
	peerGlide := &glidePointer{d: d, h: hypr.NewWithDir(hcPeer.dir)}
	d.hands = &agent.Hands{
		Pointer:    d.glide,
		FastMode:   cfg.Direct() && cfg.FastCursor,
		FastPacing: d.fastPacing,
		Keys:       kb,
	}
	d.started.Store(true)

	shot := testDaemonShot()
	stop := make(chan struct{})
	var wg sync.WaitGroup

	// Reload loop toggling fast_cursor and pointer_speed atomically.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			fast := i%2 == 0
			speed := "fast"
			if i%3 == 0 {
				speed = "instant"
			}
			saveCfg(fast, speed)
			if rep := d.handle(ipc.Request{Cmd: "config_reload"}); !rep.OK {
				t.Errorf("config_reload %d: %+v", i, rep)
				return
			}
		}
		close(stop)
	}()

	// Action executor loop exercising click, key, and drag with live pacing accessor.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			x := float64(100 + (i%5)*100)
			if _, err := d.hands.Exec(t.Context(), agent.Action{Op: "key", Keys: "Return"}, shot); err != nil {
				t.Errorf("key exec: %v", err)
				return
			}
			if _, err := d.hands.Exec(t.Context(), agent.Action{Op: "click", X: f64(x), Y: f64(200)}, shot); err != nil {
				t.Errorf("click exec: %v", err)
				return
			}
			if i%3 == 0 {
				if _, err := d.hands.Exec(t.Context(), agent.Action{Op: "drag", X: f64(100), Y: f64(100), EndX: f64(220), EndY: f64(220)}, shot); err != nil {
					t.Errorf("drag exec: %v", err)
					return
				}
			}
			if i%4 == 0 {
				cause := errors.New("canceled")
				cctx, cancel := context.WithCancelCause(t.Context())
				cancel(cause)
				if _, err := d.hands.Exec(cctx, agent.Action{Op: "drag", X: f64(100), Y: f64(100), EndX: f64(300), EndY: f64(300)}, shot); !errors.Is(err, cause) {
					t.Errorf("canceled drag err = %v, want %v", err, cause)
					return
				}
			}
		}
	}()

	// Direct pointer motion loop exercising glidePointer alongside Hands and reloads.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if err := peerGlide.MoveCursorContext(t.Context(), float64(50+(i%6)*80), 300); err != nil {
				t.Errorf("MoveCursorContext: %v", err)
				return
			}
		}
	}()

	wg.Wait()
	if !d.hands.FastMode {
		t.Fatal("d.hands.FastMode was unexpectedly mutated")
	}
}
