package hypr

import (
	"context"
	"os"
	"testing"
	"time"
)

func TestBindCombo(t *testing.T) {
	tests := []struct {
		b    Bind
		want string
	}{
		{Bind{Modmask: 64 | 1, Key: "B"}, "SUPER+SHIFT+B"},
		{Bind{Modmask: 0, Key: "XF86AudioMute"}, "XF86AudioMute"},
		{Bind{Modmask: 64 | 4 | 8 | 1, Key: "SPACE"}, "SUPER+CTRL+ALT+SHIFT+SPACE"},
		{Bind{Modmask: 8, Key: "F4"}, "ALT+F4"},
		{Bind{Modmask: 64, Key: "SUPER + code:20"}, "SUPER+code:20"},
		{Bind{Modmask: 64, Keycode: 20}, "SUPER+code:20"},
	}
	for _, tt := range tests {
		if got := tt.b.Combo(); got != tt.want {
			t.Errorf("Combo(%+v)=%q want %q", tt.b, got, tt.want)
		}
	}
}

func TestLogicalSize(t *testing.T) {
	tests := []struct {
		m    Monitor
		w, h float64
	}{
		{Monitor{Width: 5120, Height: 2880, Scale: 2}, 2560, 1440},
		{Monitor{Width: 5120, Height: 2880, Scale: 2, Transform: 1}, 1440, 2560},
		{Monitor{Width: 1920, Height: 1080, Scale: 1, Transform: 2}, 1920, 1080},
		{Monitor{Width: 1920, Height: 1080}, 1920, 1080},
	}
	for _, tt := range tests {
		w, h := tt.m.LogicalSize()
		if w != tt.w || h != tt.h {
			t.Errorf("%+v: got %vx%v want %vx%v", tt.m, w, h, tt.w, tt.h)
		}
	}
}

func TestDecodeBindsAndMonitors(t *testing.T) {
	var binds []Bind
	js := `[{"locked":true,"mouse":false,"release":false,"repeat":true,"modmask":64,"key":"SPACE","description":"Launch","dispatcher":"HL.Dispatcher(global)","arg":"12","keycode":0}]`
	if err := decodeInto(js, &binds); err != nil || len(binds) != 1 {
		t.Fatal(err, binds)
	}
	b := binds[0]
	if !b.Locked || !b.Repeat || b.Release || b.Combo() != "SUPER+SPACE" || b.Arg != "12" {
		t.Errorf("bad bind %+v", b)
	}
	var ms []Monitor
	js = `[{"id":0,"name":"eDP-1","width":5120,"height":2880,"x":0,"y":0,"scale":2,"transform":0,"focused":true}]`
	if err := decodeInto(js, &ms); err != nil || ms[0].Name != "eDP-1" || ms[0].Scale != 2 || !ms[0].Focused {
		t.Fatal(err, ms)
	}
}

func TestDecodeActiveWindow(t *testing.T) {
	w, err := decodeActiveWindow([]byte("{}\n"))
	if err != nil || w != nil {
		t.Fatalf("empty: %v %v", w, err)
	}
	w, err = decodeActiveWindow([]byte(`{"address":"0x1","at":[0,30],"size":[1280,1410],"workspace":{"id":1,"name":"1"},"floating":false,"monitor":0,"class":"ghostty","title":"nvim","pid":42}`))
	if err != nil || w == nil || w.Class != "ghostty" || w.Size[1] != 1410 || w.Workspace.ID != 1 || w.PID != 42 {
		t.Fatalf("%+v %v", w, err)
	}
}

func TestParseEvent(t *testing.T) {
	ev, ok := ParseEvent("activewindow>>kitty,hello>>world")
	if !ok || ev.Name != "activewindow" || ev.Data != "kitty,hello>>world" {
		t.Errorf("%+v %v", ev, ok)
	}
	if _, ok := ParseEvent("garbage"); ok {
		t.Error("expected !ok")
	}
}

func live(t *testing.T) *Client {
	if os.Getenv("HYPRLAND_INSTANCE_SIGNATURE") == "" {
		t.Skip("not in Hyprland")
	}
	c, err := New()
	if err != nil {
		t.Skip(err)
	}
	return c
}

func TestLive(t *testing.T) {
	c := live(t)
	m, err := c.FocusedMonitor()
	if err != nil || m.Width == 0 {
		t.Fatal(m, err)
	}
	if _, err := c.Binds(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Clients(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ActiveWindow(); err != nil {
		t.Fatal(err)
	}
	x, y, err := c.CursorPos()
	if err != nil {
		t.Fatal(err)
	}
	// Move by a pixel and restore.
	if err := c.MoveCursor(x+1, y); err != nil {
		t.Fatal(err)
	}
	if err := c.MoveCursor(x, y); err != nil {
		t.Fatal(err)
	}
	x2, y2, _ := c.CursorPos()
	t.Logf("cursor %v,%v restored %v,%v", x, y, x2, y2)

	st := time.Now()
	for i := 0; i < 100; i++ {
		c.CursorPos()
	}
	t.Logf("cursorpos avg %v", time.Since(st)/100)
}

func TestLiveEvents(t *testing.T) {
	c := live(t)
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := c.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case _, ok := <-ch:
		for ok { // drain
			_, ok = <-ch
		}
	case <-time.After(2 * time.Second):
		t.Fatal("channel not closed after cancel")
	}
}
