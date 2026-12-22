// Package hypr talks to the Hyprland IPC sockets.
package hypr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Client holds the socket paths for one Hyprland instance.
type Client struct {
	cmdSock string
	evtSock string
}

// New builds a Client from the environment.
func New() (*Client, error) {
	sig := os.Getenv("HYPRLAND_INSTANCE_SIGNATURE")
	if sig == "" {
		return nil, errors.New("hypr: HYPRLAND_INSTANCE_SIGNATURE not set (not running inside Hyprland)")
	}
	rt := os.Getenv("XDG_RUNTIME_DIR")
	if rt == "" {
		rt = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	return NewWithDir(filepath.Join(rt, "hypr", sig)), nil
}

// NewWithDir builds a Client for an explicit instance directory.
func NewWithDir(dir string) *Client {
	return &Client{cmdSock: filepath.Join(dir, ".socket.sock"), evtSock: filepath.Join(dir, ".socket2.sock")}
}

// Request sends one raw command and returns the full reply.
func (c *Client) Request(cmd string) ([]byte, error) {
	conn, err := net.DialTimeout("unix", c.cmdSock, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, cmd); err != nil {
		return nil, err
	}
	return io.ReadAll(conn)
}

// JSON runs "j/<cmd>" and decodes the reply into v.
func (c *Client) JSON(cmd string, v any) error {
	b, err := c.Request("j/" + cmd)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("hypr: decode %q: %w (reply %.80q)", cmd, err, b)
	}
	return nil
}

func okReply(what string, b []byte) error {
	if s := strings.TrimSpace(string(b)); s != "ok" {
		return fmt.Errorf("hypr: %s: %s", what, s)
	}
	return nil
}

// Dispatch runs a Lua dispatcher expression, e.g. "hl.dsp.cursor.move({x=1,y=2})".
func (c *Client) Dispatch(luaExpr string) error {
	b, err := c.Request("dispatch " + luaExpr)
	if err != nil {
		return err
	}
	return okReply("dispatch", b)
}

// ExecInEmptyWorkspace builds a launch dispatcher that targets the next
// empty workspace on the focused monitor when the new window opens.
func ExecInEmptyWorkspace(name string, args ...string) string {
	words := append([]string{name}, args...)
	for i, word := range words {
		words[i] = "'" + strings.ReplaceAll(word, "'", "'\"'\"'") + "'"
	}
	return fmt.Sprintf(`hl.dsp.exec_cmd(%q, { workspace = "emptynm" })`, strings.Join(words, " "))
}

// Eval runs Lua code in the compositor.
func (c *Client) Eval(lua string) error {
	b, err := c.Request("eval " + lua)
	if err != nil {
		return err
	}
	return okReply("eval", b)
}

// MoveCursor moves the cursor to global logical coordinates.
func (c *Client) MoveCursor(x, y float64) error {
	return c.Dispatch(fmt.Sprintf("hl.dsp.cursor.move({x=%d,y=%d})", round(x), round(y)))
}

// ClickUnmodified sends a single ordinary left click at the current pointer.
// Hyprland masks held modifiers for this event without releasing the user's
// push-to-talk keys or invoking a Super + mouse window-manager binding.
func (c *Client) ClickUnmodified() error {
	return c.Dispatch(`hl.dsp.send_shortcut({mods="",key="mouse:272"})`)
}

func round(f float64) int {
	if f < 0 {
		return int(f - 0.5)
	}
	return int(f + 0.5)
}

// CursorPos returns the cursor position in global logical coordinates.
func (c *Client) CursorPos() (x, y float64, err error) {
	var p struct{ X, Y float64 }
	if err = c.JSON("cursorpos", &p); err != nil {
		return
	}
	return p.X, p.Y, nil
}

// Monitor describes an output.
type Monitor struct {
	ID        int     `json:"id"`
	Name      string  `json:"name"`
	Width     int     `json:"width"`  // physical px
	Height    int     `json:"height"` // physical px
	Scale     float64 `json:"scale"`
	X         int     `json:"x"` // logical
	Y         int     `json:"y"`
	Focused   bool    `json:"focused"`
	Transform int     `json:"transform"`
}

// LogicalSize returns the size in logical coordinates (rotation aware).
func (m Monitor) LogicalSize() (w, h float64) {
	s := m.Scale
	if s <= 0 {
		s = 1
	}
	w, h = float64(m.Width)/s, float64(m.Height)/s
	if m.Transform&1 == 1 { // 90 / 270 (and flipped variants 5, 7)
		w, h = h, w
	}
	return
}

// Window describes a client window.
type Window struct {
	Address   string `json:"address"`
	Class     string `json:"class"`
	Title     string `json:"title"`
	At        [2]int `json:"at"`
	Size      [2]int `json:"size"`
	Workspace struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	} `json:"workspace"`
	Floating bool `json:"floating"`
	PID      int  `json:"pid"`
	Monitor  int  `json:"monitor"`
}

// Monitors lists outputs.
func (c *Client) Monitors() ([]Monitor, error) {
	var m []Monitor
	err := c.JSON("monitors", &m)
	return m, err
}

// FocusedMonitor returns the focused output (first one if none flagged).
func (c *Client) FocusedMonitor() (Monitor, error) {
	ms, err := c.Monitors()
	if err != nil {
		return Monitor{}, err
	}
	if len(ms) == 0 {
		return Monitor{}, errors.New("hypr: no monitors")
	}
	for _, m := range ms {
		if m.Focused {
			return m, nil
		}
	}
	return ms[0], nil
}

// ActiveWindow returns the focused window, or nil when none.
func (c *Client) ActiveWindow() (*Window, error) {
	b, err := c.Request("j/activewindow")
	if err != nil {
		return nil, err
	}
	return decodeActiveWindow(b)
}

func decodeActiveWindow(b []byte) (*Window, error) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("{}")) || bytes.Equal(b, []byte("null")) {
		return nil, nil
	}
	var w Window
	if err := json.Unmarshal(b, &w); err != nil {
		return nil, fmt.Errorf("hypr: decode activewindow: %w", err)
	}
	if w.Address == "" {
		return nil, nil
	}
	return &w, nil
}

// Clients lists windows.
func (c *Client) Clients() ([]Window, error) {
	var w []Window
	err := c.JSON("clients", &w)
	return w, err
}

// Bind is one registered keybind.
type Bind struct {
	Modmask     int    `json:"modmask"`
	Key         string `json:"key"`
	Keycode     int    `json:"keycode"`
	Description string `json:"description"`
	Dispatcher  string `json:"dispatcher"`
	Arg         string `json:"arg"`
	Release     bool   `json:"release"`
	Mouse       bool   `json:"mouse"`
	Locked      bool   `json:"locked"`
	Repeat      bool   `json:"repeat"`
}

// Modifiers returns the canonical Hyprland names for a binding's mask.
func (b Bind) Modifiers() []string {
	var parts []string
	if b.Modmask&64 != 0 {
		parts = append(parts, "SUPER")
	}
	if b.Modmask&4 != 0 {
		parts = append(parts, "CTRL")
	}
	if b.Modmask&8 != 0 {
		parts = append(parts, "ALT")
	}
	if b.Modmask&1 != 0 {
		parts = append(parts, "SHIFT")
	}
	return parts
}

// Combo formats the bind as e.g. "SUPER+SHIFT+B".
func (b Bind) Combo() string {
	key := b.Key
	// Lua code: bindings can report the entire display chord or only
	// the separate XKB keycode. The mask already supplies the modifiers.
	if i := strings.LastIndex(key, " + "); i >= 0 {
		key = key[i+3:]
	}
	if key == "" && b.Keycode > 0 {
		key = fmt.Sprintf("code:%d", b.Keycode)
	}
	return strings.Join(append(b.Modifiers(), key), "+")
}

// Binds lists registered keybinds.
func (c *Client) Binds() ([]Bind, error) {
	var b []Bind
	err := c.JSON("binds", &b)
	return b, err
}

// Event is one socket2 event.
type Event struct{ Name, Data string }

// ParseEvent parses "NAME>>DATA".
func ParseEvent(line string) (Event, bool) {
	name, data, ok := strings.Cut(line, ">>")
	if !ok {
		return Event{}, false
	}
	return Event{Name: name, Data: data}, true
}

// Events streams compositor events, reconnecting with backoff. The channel is
// closed when ctx ends.
func (c *Client) Events(ctx context.Context) (<-chan Event, error) {
	// Fail fast if the first connection can't be made.
	conn, err := net.DialTimeout("unix", c.evtSock, 2*time.Second)
	if err != nil {
		return nil, err
	}
	out := make(chan Event, 64)
	go func() {
		defer close(out)
		backoff := 100 * time.Millisecond
		for {
			if conn != nil {
				start := time.Now()
				c.readEvents(ctx, conn, out)
				conn.Close()
				conn = nil
				if time.Since(start) > 5*time.Second {
					backoff = 100 * time.Millisecond
				}
			}
			if ctx.Err() != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 3*time.Second {
				backoff *= 2
			}
			nc, err := net.DialTimeout("unix", c.evtSock, 2*time.Second)
			if err == nil {
				conn = nc
			}
		}
	}()
	return out, nil
}

func (c *Client) readEvents(ctx context.Context, conn net.Conn, out chan<- Event) {
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			conn.Close()
		case <-stop:
		}
	}()
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 4096)
	for {
		n, err := conn.Read(tmp)
		buf = append(buf, tmp[:n]...)
		for {
			i := bytes.IndexByte(buf, '\n')
			if i < 0 {
				break
			}
			if ev, ok := ParseEvent(string(buf[:i])); ok {
				select {
				case out <- ev:
				case <-ctx.Done():
					return
				}
			}
			buf = buf[i+1:]
		}
		if err != nil {
			return
		}
	}
}

func decodeInto(s string, v any) error { return json.Unmarshal([]byte(s), v) }
