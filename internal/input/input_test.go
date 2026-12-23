package input

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
)

func TestParseCombo(t *testing.T) {
	tests := []struct {
		in      string
		want    []uint16
		wantErr bool
	}{
		{"super+space", []uint16{125, 57}, false},
		{"SUPER+SPACE", []uint16{125, 57}, false},
		{"ctrl+shift+t", []uint16{29, 42, 20}, false},
		{"alt+F4", []uint16{56, 62}, false},
		{"Return", []uint16{28}, false},
		{"t+ctrl", []uint16{29, 20}, false}, // modifiers moved first
		{"super_r+a", []uint16{126, 30}, false},
		{"ctrl+minus", []uint16{29, 12}, false},
		{"ctrl+-", []uint16{29, 12}, false},
		{"ctrl+=", []uint16{29, 13}, false},
		{"super+grave", []uint16{125, 41}, false},
		{"super+`", []uint16{125, 41}, false},
		{"ctrl+[", []uint16{29, 26}, false},
		{"super+Page_Up", []uint16{125, 104}, false},
		{"PageDown", []uint16{109}, false},
		{"F24", []uint16{194}, false},
		{"F13", []uint16{183}, false},
		{"F11", []uint16{87}, false},
		{"XF86AudioRaiseVolume", []uint16{115}, false},
		{"XF86MonBrightnessDown", []uint16{224}, false},
		{"ALT+Alt_R", []uint16{keyLeftAlt, keyRightAlt}, false},
		{"XF86Calculator", []uint16{140}, false},
		{"XF86Display", []uint16{227}, false},
		{"XF86Eject", []uint16{161}, false},
		{"XF86KbdLightOnOff", []uint16{228}, false},
		{"XF86KbdBrightnessDown", []uint16{229}, false},
		{"XF86KbdBrightnessUp", []uint16{230}, false},
		{"XF86TouchpadToggle", []uint16{0x212}, false},
		{"XF86TouchpadOn", []uint16{0x213}, false},
		{"XF86TouchpadOff", []uint16{0x214}, false},
		{"super+code:10", []uint16{125, 2}, false},
		{"super+1", []uint16{125, 2}, false},
		{"super+0", []uint16{125, 11}, false},
		{"super+BackSpace", []uint16{125, 14}, false},
		{"ctrl++", []uint16{29, 78}, false},
		{"", nil, true},
		{"super+nonsense", nil, true},
		{"code:abc", nil, true},
	}
	for _, tt := range tests {
		got, err := ParseCombo(tt.in)
		if (err != nil) != tt.wantErr || (!tt.wantErr && !reflect.DeepEqual(got, tt.want)) {
			t.Errorf("ParseCombo(%q)=%v,%v want %v err=%v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestLettersAndDigitsComplete(t *testing.T) {
	// qwerty row sanity plus every letter present and unique
	seen := map[uint16]string{}
	for c := 'a'; c <= 'z'; c++ {
		code, err := KeyCode(string(c))
		if err != nil {
			t.Fatal(err)
		}
		if p, dup := seen[code]; dup {
			t.Fatalf("%c duplicates %s", c, p)
		}
		seen[code] = string(c)
	}
	if c, _ := KeyCode("a"); c != 30 {
		t.Error("a")
	}
	if c, _ := KeyCode("m"); c != 50 {
		t.Error("m")
	}
}

func TestWtypeArgs(t *testing.T) {
	tests := []struct {
		in   string
		want [][]string
	}{
		{"hello", [][]string{{"--", "hello"}}},
		{"-x", [][]string{{"--", "-x"}}},
		{"a\nb", [][]string{{"a", "-k", "Return", "b"}}},
		{"a\n\nb\n", [][]string{{"a", "-k", "Return", "-k", "Return", "b", "-k", "Return"}}},
		{"a\n-b", [][]string{{"a", "-k", "Return"}, {"--", "-b"}}},
		{"", nil},
	}
	for _, tt := range tests {
		if got := wtypeArgs(tt.in); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("wtypeArgs(%q)=%q want %q", tt.in, got, tt.want)
		}
	}
}

func TestSetupStructSize(t *testing.T) {
	var s uinputSetup
	if sz := sizeofSetup(s); sz != 92 {
		t.Errorf("uinput_setup size %d", sz)
	}
	if sz := sizeofEvent(inputEvent{}); sz != 24 {
		t.Errorf("input_event size %d", sz)
	}
}

func TestDevicesListed(t *testing.T) {
	if !devicesListed([]byte(`{"mice":[{"name":"omadive-virtual-input"}]}`)) || devicesListed([]byte(`{"mice":[]}`)) {
		t.Error("devicesListed")
	}
}

func TestLiveDevice(t *testing.T) {
	if os.Getenv("HYPRLAND_INSTANCE_SIGNATURE") == "" || os.Getenv("WAYLAND_DISPLAY") == "" {
		t.Skip("no Wayland session")
	}
	if f, err := os.OpenFile("/dev/uinput", os.O_WRONLY, 0); err != nil {
		t.Skipf("/dev/uinput not accessible: %v", err)
	} else {
		f.Close()
	}
	c, err := hypr.New()
	if err != nil {
		t.Skip(err)
	}
	pre, _ := c.Request("j/devices")
	daemonDevice := devicesListed(pre) // a running Omadive daemon owns one already
	st := time.Now()
	d, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("Open took %v", time.Since(st))
	b, _ := c.Request("j/devices")
	if !devicesListed(b) {
		t.Error("device not in j/devices after Open")
	}
	// Smoke test with F24 only if unbound.
	binds, err := c.Binds()
	if err != nil {
		t.Fatal(err)
	}
	f24 := false
	for _, bd := range binds {
		if strings.EqualFold(bd.Key, "F24") {
			f24 = true
		}
	}
	if !f24 {
		if err := d.Combo("F24"); err != nil {
			t.Error(err)
		}
	} else {
		t.Log("F24 is bound; skipping key smoke test")
	}
	if err := d.Close(); err != nil {
		t.Error(err)
	}
	if err := d.Close(); err != nil {
		t.Error("second Close:", err)
	}
	time.Sleep(100 * time.Millisecond)
	b, _ = c.Request("j/devices")
	if devicesListed(b) && !daemonDevice {
		t.Error("device still listed after Close")
	}
}

func TestTypeTextNoWtype(t *testing.T) {
	// Neither a compositor nor wtype, whatever this machine has.
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("PATH", t.TempDir())
	if err := TypeText(context.Background(), "x"); err == nil {
		t.Error("expected error without a virtual keyboard and wtype")
	}
}
