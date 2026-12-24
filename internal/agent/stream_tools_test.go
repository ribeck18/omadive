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
		if tc.op == "key" && a.Count != 0 {
			t.Errorf("ordinary key count = %d, want 0 (%+v)", a.Count, a)
		}
	}
}

func TestParseStreamToolKeyCount(t *testing.T) {
	for _, tc := range []struct {
		args      string
		wantCombo string
		wantCount int
		wantLast  bool
	}{
		{`{"combo":"Right"}`, "Right", 0, false},
		{`{"combo":"+"}`, "+", 0, false},
		{`{"combo":"ctrl++"}`, "ctrl++", 0, false},
		{`{"combo":"ctrl + a"}`, "ctrl + a", 0, false},
		{`{"combo":"synthetic"}`, "synthetic", 0, false},
		{`{"combo":"Right","count":1}`, "Right", 1, false},
		{`{"combo":"Right","count":64}`, "Right", 64, false},
		{`{"combo":"Shift+Left","count":12}`, "Shift+Left", 12, false},
		{`{"combo":"Right","count":100}`, "Right", 100, false},
		{`{"combo":"ctrl++","count":3}`, "ctrl++", 3, false},
		{`{"combo":"ctrl + a","count":12}`, "ctrl + a", 12, false},
		{`{"combo":"Right","count":12,"last":true}`, "Right", 12, true},
	} {
		a, err := ParseStreamTool("key", []byte(tc.args))
		if err != nil {
			t.Errorf("key(%s): unexpected error: %v", tc.args, err)
			continue
		}
		if a.Op != "key" || a.Keys != tc.wantCombo || a.Count != tc.wantCount || a.last != tc.wantLast {
			t.Errorf("key(%s) = %+v (last=%t), want combo=%q count=%d last=%t", tc.args, a, a.last, tc.wantCombo, tc.wantCount, tc.wantLast)
		}
	}

	for _, tc := range []struct{ name, args string }{
		{"key", `{"combo":"Right","count":0}`},
		{"key", `{"combo":"Right","count":-1}`},
		{"key", `{"combo":"Right","count":101}`},
		{"key", `{"combo":"Right","count":99999999999999999999999}`},
		{"key", `{"combo":"Right","count":null}`},
		{"key", `{"combo":"Right","count":1.5}`},
		{"key", `{"combo":"Right","count":1.0}`},
		{"key", `{"combo":"Right","count":1e2}`},
		{"key", `{"combo":"Right","count":"5"}`},
		{"key", `{"combo":"Right","count":true}`},
		{"key", `{"combo":"Right","count":[5]}`},
		{"key", `{"combo":"Right","count":{}}`},
		{"key", `{"combo":"Right","count":5,"extra":1}`},
		{"key", `{"combo":"Right","app":"Firefox"}`},
		{"key", `{"combo":"bogus","count":5}`},
		{"key", `{"combo":"ctrl+bogus","count":5}`},
		{"key", `{"combo":"a b","count":2}`},
		{"key", `{"combo":"Right\n","count":2}`},
		{"key", `{"combo":"Right\x00","count":2}`},
		{"key", `{"combo":""}`},
		{"key", `{"combo":" ","count":2}`},
		{"key", `{"count":5}`},
		// count must stay strictly on key (and click's existing 1..3), never other tools.
		{"launch", `{"app":"Spotify","count":2}`},
		{"open_url", `{"url":"https://example.org","count":2}`},
		{"omarchy", `{"command":"theme list","count":2}`},
		{"shell", `{"command":"pwd","count":2}`},
		{"reply", `{"text":"hi","count":2}`},
		{"done", `{"say":"ok","count":2}`},
		{"type", `{"text":"hi","count":2}`},
		{"hold_key", `{"combo":"w","ms":100,"count":2}`},
		{"move", `{"x":10,"y":20,"count":2}`},
		{"scroll", `{"dx":0,"dy":5,"count":2}`},
	} {
		if a, err := ParseStreamTool(tc.name, []byte(tc.args)); err == nil {
			t.Errorf("accepted %s(%s) as %+v", tc.name, tc.args, a)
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
	if err := h.openBrowserURL(ctx, "https://example.org"); !errors.Is(err, ErrUserMoved) {
		t.Fatal(err)
	}
	if err := h.startWindow(ctx, "", "xdg-open", "example.org"); !errors.Is(err, ErrUserMoved) {
		t.Fatal(err)
	}
}
