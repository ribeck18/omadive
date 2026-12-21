package agent

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
)

func TestParseStreamTool(t *testing.T) {
	for _, tc := range []struct{ name, args, op, value string }{
		{"type", `{"text":"hello","submit":true}`, "type", "hello\n"},
		{"type", `{"text":"  "}`, "type", "  "},
		{"type", `{"text":"a\r\nb\r","submit":true}`, "type", "a\nb\n"},
		{"key", `{"combo":"super+space"}`, "key", "super+space"},
		{"launch", `{"app":"Spotify"}`, "launch", "Spotify"},
		{"open_url", `{"url":"https://example.org"}`, "open_url", "https://example.org"},
		{"omarchy", `{"command":"theme list"}`, "omarchy", "theme list"},
		{"shell", `{"command":"pwd"}`, "shell", "pwd"},
		{"browser", `{"op":"elements"}`, "browser_elements", ""},
		{"browser", `{"op":"click","element":0}`, "browser_click", ""},
		{"browser", `{"op":"type","element":0,"text":"query","submit":true}`, "browser_type", "query"},
		{"browser", `{"op":"navigate","url":"example.org"}`, "browser_navigate", "example.org"},
		{"browser", `{"op":"eval","js":"document.title"}`, "browser_eval", "document.title"},
		{"reply", `{"text":"question"}`, "reply", "question"},
		{"done", `{"say":"completed"}`, "done", "completed"},
		{"done", `{}`, "done", ""},
		{"done", "", "done", ""},
	} {
		a, err := ParseStreamTool(tc.name, []byte(tc.args))
		if err != nil || a.Op != tc.op || a.Text+a.Keys+a.App+a.URL+a.Command+a.JS != tc.value {
			t.Errorf("%s(%s) = %+v, %v", tc.name, tc.args, a, err)
		}
		if tc.op == "browser_type" && (a.Element == nil || *a.Element != 0 || !a.Submit) {
			t.Errorf("missing element/submit: %+v", a)
		}
		if (tc.op == "browser_type" || tc.value == "hello\n") && !heldWhileSpeaking(a) {
			t.Errorf("submit not held during speech: %+v", a)
		}
	}
}

func TestRejectMalformedTools(t *testing.T) {
	for _, tc := range []struct{ name, args string }{
		{"click", `{"x":0}`},
		{"click", `{"x":null,"y":1}`},
		{"click", `{"x":-1,"y":2}`},
		{"click", `{"x":1,"y":1000.01}`},
		{"click", `{"x":1,"y":2,"button":"unknown"}`},
		{"click", `{"x":1,"y":2,"count":0}`},
		{"click", `{"x":1,"y":2,"count":4}`},
		{"click", `{"x":1,"y":2,"op":"shell"}`},
		{"click", `{"x":1,"y":2} {"x":3,"y":4}`},
		{"drag", `{"x1":0,"y1":1,"x2":1000}`},
		{"scroll", `{"dx":1,"dy":2,"x":3}`},
		{"scroll", `{"dx":1,"dy":-51}`},
		{"scroll", `{"dx":0,"dy":0}`},
		{"type", `{"submit":true}`},
		{"key", `{"combo":" "}`},
		{"browser", `{"op":"click"}`},
		{"browser", `{"op":"click","element":-1}`},
		{"browser", `{"op":"type","element":1}`},
		{"browser", `{"op":"shell","js":"pwd"}`},
		{"browser_eval", `{"js":"xyz"}`},
		{"done", `null`},
	} {
		if a, err := ParseStreamTool(tc.name, []byte(tc.args)); err == nil {
			t.Errorf("accepted %s(%s) as %+v", tc.name, tc.args, a)
		}
	}
}

type captureKeys struct {
	fakeKeys
	button        input.Button
	count, dx, dy int
}

func (k *captureKeys) Click(b input.Button, count int) error {
	k.button, k.count = b, count
	return nil
}

func (k *captureKeys) Scroll(dx, dy int) error {
	k.dx, k.dy = dx, dy
	return nil
}

func TestDirectPointerActions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, k := &fakePointer{}, &captureKeys{}
		h := Hands{FastMode: true, Pointer: p, Keys: k}
		shot := &screen.Shot{Width: 1280, Height: 800, Monitor: hypr.Monitor{
			Width: 5120, Height: 3200, Scale: 2, X: -2560, Y: 150,
		}}
		for _, tc := range []struct {
			name, args string
			x, y       float64
		}{
			{"click", `{"x":500,"y":250,"button":"right","count":2}`, -1280, 550},
			{"scroll", `{"dx":-3,"dy":4,"x":0,"y":0}`, -2560, 150},
			{"drag", `{"x1":100,"y1":200,"x2":1000,"y2":1000}`, -1, 1749},
		} {
			a, err := ParseStreamTool(tc.name, []byte(tc.args))
			if err != nil {
				t.Fatal(err)
			}
			if x, y, ok := PointerTarget(a, shot); !ok || x != tc.x || y != tc.y {
				t.Errorf("wrong target for %s: %f,%f", tc.name, x, y)
			}
			start := time.Now()
			if _, err := h.Exec(t.Context(), a, shot); err != nil {
				t.Fatal(err)
			}
			if elapsed := time.Since(start); elapsed >= 5*time.Millisecond {
				t.Errorf("%s took %v", tc.name, elapsed)
			}
			if x, y, _ := p.CursorPos(); x != tc.x || y != tc.y {
				t.Errorf("wrong pointer for %s: %f,%f", tc.name, x, y)
			}
		}
		if k.button != input.Right || k.count != 2 || k.dx != -3 || k.dy != 4 ||
			!slices.Equal(k.log, []string{"press", "release"}) {
			t.Fatalf("wrong button/count, scroll or drag events: %+v", k)
		}

		// Fast timing and coordinate space are independent.
		pixel, err := parseAction([]byte(`{"op":"click","x":640,"y":400}`))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Exec(t.Context(), pixel, shot); err != nil {
			t.Fatal(err)
		}
		if x, y, _ := p.CursorPos(); x != -1280 || y != 950 {
			t.Errorf("legacy action lost its pixel space: %f,%f", x, y)
		}
	})
}

type takebackPointer struct {
	fakePointer
	moves, stopAt int
	stop          context.CancelCauseFunc
}

func (p *takebackPointer) MoveCursor(x, y float64) error {
	p.moves++
	if p.moves == p.stopAt {
		p.stop(ErrUserMoved)
	}
	return p.fakePointer.MoveCursor(x, y)
}

func TestTakebackDuringMovement(t *testing.T) {
	for _, tc := range []struct {
		name, args string
		stopAt     int
		want       []string
	}{
		{"click", `{"x":500,"y":200}`, 1, nil},
		{"scroll", `{"dx":0,"dy":1,"x":30,"y":40}`, 1, nil},
		{"drag", `{"x1":0,"y1":0,"x2":999,"y2":999}`, 3, []string{"press", "release"}},
	} {
		ctx, cancel := context.WithCancelCause(t.Context())
		p := &takebackPointer{stopAt: tc.stopAt, stop: cancel}
		k := &fakeKeys{}
		h := Hands{FastMode: true, Pointer: p, Keys: k}
		a, err := ParseStreamTool(tc.name, []byte(tc.args))
		if err != nil {
			t.Fatal(err)
		}
		shot := &screen.Shot{Monitor: hypr.Monitor{Width: 800, Height: 600}}
		if _, err := h.Exec(ctx, a, shot); !errors.Is(err, ErrUserMoved) {
			t.Errorf("%s: expected takeback, got %v", tc.name, err)
		}
		cancel(nil)
		if p.moves != tc.stopAt || !slices.Equal(k.log, tc.want) {
			t.Errorf("%s: got %d moves and %v after takeback", tc.name, p.moves, k.log)
		}
	}
}

func BenchmarkParseStreamClick(b *testing.B) {
	args := []byte(`{"x":532,"y":903}`)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ParseStreamTool("click", args); err != nil {
			b.Fatal(err)
		}
	}
}

func TestHoldRiskyAliasesDuringSpeech(t *testing.T) {
	for _, key := range []string{"Del", "ctrl_l+w", "cmd+w", "code:36", "ctrl_r+shift+s", "w+Ctrl", "Return+a", "F4+alt_r", "super_r+q"} {
		if !heldWhileSpeaking(Action{Op: "key", Keys: key}) {
			t.Errorf("%q could commit while speaking", key)
		}
	}
	if !heldWhileSpeaking(Action{Op: "type", Text: "line\r"}) {
		t.Error("carriage return could commit while speaking")
	}
}

type failingRelease struct{ fakeKeys }

func (k *failingRelease) Release(input.Button) error { return errors.New("release failed") }

func TestDragReportsReleaseFailure(t *testing.T) {
	h := Hands{FastMode: true, Pointer: &fakePointer{}, Keys: &failingRelease{}}
	a, err := ParseStreamTool("drag", []byte(`{"x1":0,"y1":0,"x2":500,"y2":750}`))
	if err != nil {
		t.Fatal(err)
	}
	shot := &screen.Shot{Monitor: hypr.Monitor{Width: 800, Height: 600}}
	if _, err := h.Exec(t.Context(), a, shot); err == nil || err.Error() != "release failed" {
		t.Errorf("drag: %v", err)
	}
}

func TestCancelledWindowStarts(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	cancel(ErrUserMoved)
	h := Hands{Start: func(string, ...string) error {
		t.Fatal("started a detached program after takeback")
		return nil
	}}
	if err := h.focusBrowserWindow(ctx); !errors.Is(err, ErrUserMoved) {
		t.Fatal(err)
	}
	if err := h.startWindow(ctx, "", "xdg-open", "example.org"); !errors.Is(err, ErrUserMoved) {
		t.Fatal(err)
	}
}
