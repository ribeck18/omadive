package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/ribeck18/omadive/internal/cdp"
	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
	"github.com/ribeck18/omadive/internal/stream"
)

// Pointer positions the cursor (Hyprland).
type Pointer interface {
	MoveCursor(x, y float64) error
	CursorPos() (x, y float64, err error)
}

// Keyboard is the virtual input device.
type Keyboard interface {
	Click(b input.Button, count int) error
	Press(b input.Button) error
	Release(b input.Button) error
	Scroll(dx, dy int) error
	Combo(combo string) error
}

// pacedKeyboard is an optional Keyboard extension (matching *input.Device) that
// scopes cancellation and fast-mode pacing to a single action.
type pacedKeyboard interface {
	Commands(ctx context.Context, fast bool) Keyboard
}

// Runner starts external programs; swapped out in tests.
type Runner func(ctx context.Context, name string, args ...string) (string, error)

// Hands executes actions on the desktop.
type Hands struct {
	FastMode bool // direct stream: skip pointer and virtual input delays
	// FastPacing, when non-nil, reads whether pointer and virtual input delays
	// should be skipped (e.g. across config reloads). When nil, FastMode is used.
	FastPacing    func() bool
	Pointer       Pointer
	Keys          Keyboard
	TypeText      func(ctx context.Context, text string) error
	Browser       *cdp.Client
	Windows       func() ([]hypr.Window, error) // snapshot before requesting a new browser window
	FocusedWindow func() (*hypr.Window, error)  // checked between native browser navigation steps
	Catalog       *Catalog
	Apps          []App
	Run           Runner
	// Start launches a detached program (apps keep running after Omadive).
	Start func(name string, args ...string) error
	// NewWindowWorkspace reports whether new windows should use an empty workspace.
	NewWindowWorkspace func() bool
	// Monitors lists the compositor's outputs.
	Monitors func() ([]hypr.Monitor, error)
	// FocusMonitor dispatches focus to a validated monitor name.
	FocusMonitor func(ctx context.Context, name string) error
	// Draw displays a temporary click-through annotation or clears active ones.
	Draw func(ctx context.Context, spec DrawSpec) error
	// PauseSignal, when non-nil, returns a channel closed when execution is
	// paused. Timed holds and desktop actions abort immediately and release
	// any held inputs.
	PauseSignal func() <-chan struct{}
	// BeforeHold runs right before hold_key presses any key. If it returns a
	// non-nil cleanup, hold_key defers cleanup even on failure or cancellation.
	BeforeHold func(ctx context.Context, combo string, duration time.Duration) (cleanup func(), err error)

	mu       sync.Mutex
	expected [2]float64 // where Omadive last put the cursor (global logical)
	haveExp  bool
	moving   int    // pointer moves in flight (a glide takes a while)
	moves    uint64 // counts pointer moves, so a stale reading can be told apart
	tabID    string
	tabs     browserTabs
}

// Action is one element of act.actions.
type Action struct {
	Op        string   `json:"op"`
	X         *float64 `json:"x,omitempty"`
	Y         *float64 `json:"y,omitempty"`
	EndX      *float64 `json:"end_x,omitempty"`
	EndY      *float64 `json:"end_y,omitempty"`
	Text      string   `json:"text,omitempty"`
	Keys      string   `json:"keys,omitempty"`
	Direction string   `json:"direction,omitempty"`
	Amount    int      `json:"amount,omitempty"`
	Ms        int      `json:"ms,omitempty"`
	App       string   `json:"app,omitempty"`
	URL       string   `json:"url,omitempty"`
	Command   string   `json:"command,omitempty"`
	Element   *int     `json:"element,omitempty"`
	Submit    bool     `json:"submit,omitempty"`
	JS        string   `json:"js,omitempty"`

	// Only direct provider tools use the normalized coordinate space.
	// Classic actions keep their original image-pixel and wheel semantics.
	Normalized bool   `json:"-"`
	Label      string `json:"-"` // exact control name, resolved on the live desktop
	Icon       string `json:"-"` // visual description for a separate close-up check
	// The model's own estimate of a named control's center, 0..1000. Only
	// used when the label can't be located, and only after a close-up check.
	GuessX, GuessY *float64 `json:"-"`
	focusedOnly    bool
	browserWindow  *hypr.Window       // previously confirmed browser for this request
	typing         *stream.TextStream // text of a type call the model is still writing
	last           bool               // the model expects this to finish the request
	wait           *screenWait        // what to wait for, after the action if it is a click
	privateBrowser bool               // explicitly requested through Omarchy's --private flag
	Button         input.Button       `json:"-"`
	Count          int                `json:"-"`
	DX, DY         int                `json:"-"`
}

// Summary is a short human description for the UI.
func (a Action) Summary() string {
	switch a.Op {
	case "click":
		if name := firstNonEmpty(a.Label, a.Icon); name != "" {
			return "click " + clip(name, 60)
		}
	case "type":
		return "type " + clip(a.Text, 40)
	case "key":
		if a.Count > 1 {
			return fmt.Sprintf("%s ×%d", a.Keys, a.Count)
		}
		return a.Keys
	case "hold_key":
		return fmt.Sprintf("hold %s (%d ms)", strings.TrimSpace(a.Keys), a.Ms)
	case "hold_button":
		return fmt.Sprintf("hold %s button (%d ms)", buttonName(a.Button), a.Ms)
	case "monitors":
		return "list monitors"
	case "monitor":
		if t := strings.TrimSpace(a.Text); t != "" {
			return "focus monitor " + clip(t, 40)
		}
		return "focus monitor"
	case "draw":
		if strings.EqualFold(strings.TrimSpace(a.Text), "clear") {
			return "clear drawings"
		}
		if s := strings.TrimSpace(a.Text); s != "" {
			return "draw " + clip(s, 30)
		}
		return "draw"
	case "launch":
		return "open " + a.App
	case "browser_new_window":
		if a.URL == "" {
			return "new browser window"
		}
		return "new browser window at " + a.URL
	case "open_url", "browser_navigate":
		return a.URL
	case "omarchy", "shell":
		return clip(a.Command, 50)
	case "scroll":
		if a.Normalized {
			return fmt.Sprintf("scroll %d,%d", a.DX, a.DY)
		}
		return "scroll " + a.Direction
	case "wait":
		if w := a.wait; w != nil {
			// The words themselves could be read back off the screen.
			return "wait for " + map[string]string{"settled": "the screen to settle", "change": "a change", "text": "text"}[w.mode] +
				map[bool]string{true: seconds(w.max)}[w.mode == "time"]
		}
		return fmt.Sprintf("wait %d ms", a.Ms)
	case "browser_click", "browser_type":
		if a.Element != nil {
			return fmt.Sprintf("%s #%d", a.Op, *a.Element)
		}
	}
	if a.X != nil && a.Y != nil {
		return fmt.Sprintf("%s %.0f,%.0f", a.Op, *a.X, *a.Y)
	}
	return a.Op
}

// settle is how long the screen typically needs after an op before a
// screenshot is worth taking.
func settle(op string) time.Duration {
	switch op {
	case "launch":
		return 900 * time.Millisecond
	case "open_url", "browser_navigate", "browser_new_window":
		return 1000 * time.Millisecond
	case "omarchy":
		return 500 * time.Millisecond
	case "key", "hold_key", "monitor":
		return 300 * time.Millisecond
	case "click", "double_click", "right_click", "middle_click", "browser_click", "browser_type", "drag", "hold_button":
		return 250 * time.Millisecond
	case "scroll":
		return 200 * time.Millisecond
	case "type":
		return 120 * time.Millisecond
	}
	return 0
}

// Exec runs one action against the current screenshot's coordinate space.
// It returns a short result for the model.
func (h *Hands) Exec(ctx context.Context, a Action, shot *screen.Shot) (string, error) {
	return h.exec(ctx, a, shot, nil)
}

func (h *Hands) fastMode() bool {
	if h.FastPacing != nil {
		return h.FastPacing()
	}
	return h.FastMode
}

func (h *Hands) exec(ctx context.Context, a Action, shot *screen.Shot, afterHover func() error) (string, error) {
	ctx, stop := h.actionContext(ctx)
	defer stop()
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	fast := h.fastMode()
	keys := h.Keys
	switch dev := keys.(type) {
	case *input.Device:
		keys = dev.Commands(ctx, fast)
	case pacedKeyboard:
		keys = dev.Commands(ctx, fast)
	}
	switch a.Op {
	case "click", "double_click", "right_click", "middle_click", "move":
		if err := h.moveAndCheck(ctx, a, shot, afterHover); err != nil {
			return "", err
		}
		if a.Op == "move" {
			return "ok", nil
		}
		btn, n := a.Button, max(1, a.Count)
		switch a.Op {
		case "double_click":
			n = 2
		case "right_click":
			btn = input.Right
		case "middle_click":
			btn = input.Middle
		}
		if !fast {
			sleepCtx(ctx, 12*time.Millisecond) // let the pointer-enter reach the app
			if err := context.Cause(ctx); err != nil {
				return "", err
			}
		}
		return "ok", keys.Click(btn, n)

	case "drag":
		return "ok", h.drag(ctx, keys, a, shot, fast)

	case "scroll":
		if a.X != nil && a.Y != nil {
			if err := h.moveTo(ctx, a, shot); err != nil {
				return "", err
			}
		}
		if a.Normalized {
			if c, ok := keys.(input.Commands); ok {
				notches := max(1, a.DX, -a.DX, a.DY, -a.DY)
				keys = c.PaceScroll(min(20*time.Millisecond, 400*time.Millisecond/time.Duration(notches)))
			}
			return "ok", keys.Scroll(a.DX, a.DY)
		}
		n := a.Amount
		if n <= 0 {
			n = 5
		}
		if n > 50 {
			n = 50
		}
		dx, dy := 0, 0
		switch a.Direction {
		case "up":
			dy = -n
		case "left":
			dx = -n
		case "right":
			dx = n
		default:
			dy = n
		}
		return "ok", keys.Scroll(dx, dy)

	case "type":
		if a.Text == "" {
			return "ok", nil
		}
		return "ok", h.TypeText(ctx, a.Text)

	case "key":
		combo := strings.TrimSpace(a.Keys)
		if combo == "" {
			combo = strings.TrimSpace(a.Text)
		}
		if combo == "" {
			return "", fmt.Errorf("key needs keys")
		}
		return "ok", keys.Combo(combo)

	case "hold_key":
		return h.holdKey(ctx, keys, a)

	case "hold_button":
		return h.holdButton(ctx, keys, a, shot)

	case "monitors":
		return h.listMonitors(ctx)

	case "monitor":
		return h.switchMonitor(ctx, a)

	case "draw":
		return h.draw(ctx, a, shot)

	case "wait":
		ms := a.Ms
		if ms <= 0 {
			ms = 300
		}
		if ms > 10000 {
			ms = 10000
		}
		sleepCtx(ctx, time.Duration(ms)*time.Millisecond)
		return "ok", context.Cause(ctx)

	case "launch":
		return h.launch(ctx, a.App, a.focusedOnly)

	case "browser_new_window":
		return h.newBrowserWindow(ctx, a)

	case "open_url", "browser_navigate":
		if a.Op == "browser_navigate" && a.focusedOnly {
			return h.navigateFocused(ctx, a, keys, h.TypeText)
		}
		return h.openURL(ctx, a.URL, a.Op == "browser_navigate")

	case "omarchy":
		if h.Catalog == nil {
			return "", fmt.Errorf("omarchy commands unavailable")
		}
		argv, err := h.Catalog.Resolve(a.Command)
		if err != nil {
			return "", err
		}
		cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		out, err := h.Run(cctx, argv[0], argv[1:]...)
		return "ok " + clip(strings.TrimSpace(out), 300), err

	case "shell":
		if err := shellAllowed(a.Command); err != nil {
			return "", err
		}
		cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		// A login shell would reload credentials from the user's profile.
		out, err := h.Run(cctx, "bash", "-c", a.Command)
		return clip(strings.TrimSpace(out), 2000), err

	case "clipboard":
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		cmd := exec.CommandContext(cctx, "wl-copy", "--")
		cmd.Env = CommandEnv()
		cmd.Stdin = strings.NewReader(a.Text)
		return "ok", cmd.Run()

	case "browser_elements", "browser_click", "browser_type", "browser_eval":
		return h.browser(ctx, a)
	}
	return "", fmt.Errorf("unknown op %q", a.Op)
}

func (h *Hands) drag(ctx context.Context, keys Keyboard, a Action, shot *screen.Shot, fast bool) (err error) {
	if a.EndX == nil || a.EndY == nil {
		return fmt.Errorf("drag needs end_x and end_y")
	}
	if err := h.moveTo(ctx, a, shot); err != nil {
		return err
	}
	if err := keys.Press(input.Left); err != nil {
		return err
	}
	defer func() {
		if releaseErr := keys.Release(input.Left); err == nil {
			err = releaseErr
		}
	}()
	sx, sy := a.global(shot, *a.X, *a.Y)
	ex, ey := a.global(shot, *a.EndX, *a.EndY)
	if fast {
		// uinput and Hyprland use different queues. Let the press
		// arrive before the first warp, then send all motion directly.
		sleepCtx(ctx, time.Millisecond)
	}
	const steps = 12
	for i := 1; i <= steps; i++ {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		t := float64(i) / steps
		if err := h.setCursorCtx(ctx, sx+(ex-sx)*t, sy+(ey-sy)*t); err != nil {
			return err
		}
		if !fast {
			sleepCtx(ctx, 12*time.Millisecond)
		}
	}
	return context.Cause(ctx)
}

// PointerTarget is where a pointer action will put the cursor, in global
// logical coordinates (for drags, where the drag ends).
func PointerTarget(a Action, shot *screen.Shot) (float64, float64, bool) {
	x, y := a.X, a.Y
	switch a.Op {
	case "click", "double_click", "right_click", "middle_click", "move", "scroll", "hold_button":
	case "drag":
		x, y = a.EndX, a.EndY
	default:
		return 0, 0, false
	}
	if x == nil || y == nil || shot == nil {
		return 0, 0, false
	}
	gx, gy := a.global(shot, *x, *y)
	return gx, gy, true
}

func (a Action) global(shot *screen.Shot, x, y float64) (float64, float64) {
	if a.Normalized {
		return shot.ToGlobalNorm(x, y)
	}
	return shot.ToGlobal(clampF(x, shot.Width), clampF(y, shot.Height))
}

func (h *Hands) moveTo(ctx context.Context, a Action, shot *screen.Shot) error {
	return h.moveAndCheck(ctx, a, shot, nil)
}

// contextPointer is an optional Pointer extension that cancels an in-flight
// glide immediately when ctx ends (e.g. user mouse takeover).
type contextPointer interface {
	MoveCursorContext(ctx context.Context, x, y float64) error
}

// The overlay draws a second cursor into screenshots. Keep that drawing
// away from the label during the last on-screen check after a real warp.
type deferredCursor interface {
	MoveUnpublished(x, y float64) error
	// Approach starts drawing the pointer toward a likely target and stops
	// just short of it, leaving the control visible to a capture.
	Approach(x, y, clearance float64)
	// ShowPosition finishes the drawn move and returns how long it takes.
	ShowPosition(x, y float64) time.Duration
}

var errCursorMiss = errors.New("cursor did not reach the requested target")

func (h *Hands) pointerMove(ctx context.Context) func(x, y float64) error {
	if cp, ok := h.Pointer.(contextPointer); ok {
		return func(x, y float64) error { return cp.MoveCursorContext(ctx, x, y) }
	}
	return h.Pointer.MoveCursor
}

func (h *Hands) moveAndCheck(ctx context.Context, a Action, shot *screen.Shot, afterHover func() error) error {
	if h.Pointer == nil {
		return fmt.Errorf("pointer unavailable")
	}
	if a.X == nil || a.Y == nil {
		return fmt.Errorf("needs x and y")
	}
	if shot == nil {
		return fmt.Errorf("no screenshot to map coordinates")
	}
	gx, gy := a.global(shot, *a.X, *a.Y)
	move := h.pointerMove(ctx)
	if quiet, ok := h.Pointer.(deferredCursor); ok && afterHover != nil {
		move = quiet.MoveUnpublished
	}
	if err := h.trackCursor(gx, gy, move); err != nil {
		return err
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if afterHover != nil {
		if err := afterHover(); err != nil {
			return err
		}
	}
	if a.Op == "click" || a.Op == "double_click" || a.Op == "right_click" || a.Op == "middle_click" {
		// Hyprland and uinput use different queues. Read the compositor's
		// actual logical position after the warp and before any press.
		x, y, err := h.Pointer.CursorPos()
		if err != nil || !(math.Abs(x-gx) <= 1 && math.Abs(y-gy) <= 1) {
			return errCursorMiss
		}
	}
	// A user can take the pointer back while a move is in flight.
	return context.Cause(ctx)
}

func (h *Hands) setCursor(x, y float64) error {
	return h.trackCursor(x, y, h.Pointer.MoveCursor)
}

func (h *Hands) setCursorCtx(ctx context.Context, x, y float64) error {
	return h.trackCursor(x, y, h.pointerMove(ctx))
}

func (h *Hands) trackCursor(x, y float64, move func(float64, float64) error) error {
	h.mu.Lock()
	h.expected = [2]float64{x, y}
	h.haveExp = true
	h.moving++
	h.moves++
	h.mu.Unlock()
	err := move(x, y)
	h.mu.Lock()
	h.moving--
	h.mu.Unlock()
	return err
}

// settled returns the move counter when no move of Omadive's is in flight.
func (h *Hands) settled() (uint64, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.moves, h.moving == 0
}

// Rebaseline records the cursor's current position as expected (after
// actions that may legitimately warp it, e.g. switching workspaces). It does
// nothing while Omadive is moving the cursor itself.
func (h *Hands) Rebaseline() {
	if h.Pointer == nil {
		return
	}
	gen, ok := h.settled()
	if !ok {
		return
	}
	x, y, err := h.Pointer.CursorPos()
	if err != nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.moving > 0 || h.moves != gen {
		return // a move started meanwhile: the reading is stale
	}
	h.expected = [2]float64{x, y}
	h.haveExp = true
}

// UserMoved reports whether the cursor is far from where Omadive left it.
// It is always false while Omadive is moving the cursor itself.
func (h *Hands) UserMoved(threshold float64) bool {
	gen, ok := h.settled()
	if !ok {
		return false
	}
	x, y, err := h.Pointer.CursorPos()
	if err != nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.haveExp || h.moving > 0 || h.moves != gen {
		return false
	}
	return math.Hypot(x-h.expected[0], y-h.expected[1]) > threshold
}

func clampF(v float64, max int) float64 {
	if v < 0 {
		return 0
	}
	if m := float64(max - 1); v > m {
		return m
	}
	return v
}

func (h *Hands) launch(ctx context.Context, name string, exact bool) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("launch needs app")
	}
	app, score := FindApp(h.Apps, name)
	if exact && score < 0.95 {
		// Do not silently turn a service or generic category into an
		// unrelated application whose desktop keywords happen to match.
		if score > 0 {
			return "", fmt.Errorf("no exact desktop app %q. A possible match is %q. Use its name only if intended, or use browser for web services", name, app.Name)
		}
		return "", fmt.Errorf("no installed desktop app named %q. For web services use browser or open_url", name)
	}
	if score < 0.6 {
		return "", fmt.Errorf("no installed app matches %q", name)
	}
	if err := h.startWindow(ctx, app.WindowPattern(), "uwsm-app", "--", app.ID); err != nil {
		return "", err
	}
	return "opened " + app.Name, nil
}

// startWindow applies placement to the launch command. The focus branch of
// omarchy-launch-or-focus can still reuse a window on any workspace.
func (h *Hands) startWindow(ctx context.Context, windowPattern, name string, args ...string) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	inNewWorkspace := h.NewWindowWorkspace != nil && h.NewWindowWorkspace()
	if inNewWorkspace {
		if name == "uwsm-app" {
			// A scope keeps the app in the process tree matched by Hyprland's
			// exec rule. A systemd service starts it in a separate process tree.
			args = append([]string{"-t", "scope"}, args...)
		}
		args = []string{"dispatch", hypr.ExecInEmptyWorkspace(name, args...)}
		name = "hyprctl"
	}
	if windowPattern != "" {
		args = append([]string{windowPattern, "--", name}, args...)
		name = "omarchy-launch-or-focus"
	}
	if inNewWorkspace {
		out, err := h.Run(ctx, name, args...)
		if err != nil {
			return fmt.Errorf("open in new workspace: %w: %s", err, strings.TrimSpace(out))
		}
		if reply := strings.TrimSpace(out); reply != "ok" && (reply != "" || windowPattern == "") {
			return fmt.Errorf("open in new workspace: unexpected Hyprland reply %q", reply)
		}
		return nil
	}
	return h.Start(name, args...)
}

func normalizeURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("open_url needs url")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("bad url %q", raw)
	}
	return u.String(), nil
}

func (h *Hands) openURL(ctx context.Context, raw string, sameTab bool) (string, error) {
	target, err := browserDestination(raw)
	if err != nil {
		return "", err
	}
	if sameTab && h.Browser != nil && h.Browser.Available(ctx) {
		if t, err := h.Browser.ActiveTab(ctx); err == nil && t != nil {
			h.tabID = t.ID
			return "navigated", h.Browser.Navigate(ctx, t.ID, target)
		}
	}
	if result, found, err := h.reuseBrowserTab(ctx, target); found || err != nil {
		return result, err
	}
	if h.Browser != nil && h.Browser.Available(ctx) {
		bctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		tab, err := h.Browser.NewTab(bctx, target)
		// NewTab can create a tab even when its reply is lost. An external
		// launch here would open the same destination a second time.
		if err != nil {
			return "", fmt.Errorf("tab creation unconfirmed, check the browser before retrying: %w", err)
		}
		if tab == nil || tab.ID == "" {
			return "", fmt.Errorf("tab creation returned no ID, check the browser before retrying")
		}
		h.tabID = tab.ID
		h.tabs.rememberTarget(target, tab.ID)
		return "opened in a new tab", h.Browser.Activate(bctx, tab.ID)
	}
	if err := h.openBrowserURL(ctx, target); err != nil {
		return "", err
	}
	return "opened", nil
}

func (h *Hands) activeTab(ctx context.Context, focusedOnly bool) (string, error) {
	if h.Browser == nil || !h.Browser.Available(ctx) {
		return "", fmt.Errorf("browser DevTools unavailable, use click, key or type")
	}
	if focusedOnly {
		t, err := h.Browser.FocusedTab(ctx)
		if err != nil {
			return "", err
		}
		return t.ID, nil
	}
	if t, err := h.Browser.ActiveTab(ctx); err == nil && t != nil {
		h.tabID = t.ID
		return t.ID, nil
	}
	if h.tabID != "" {
		return h.tabID, nil
	}
	return "", fmt.Errorf("no browser tab")
}

func (h *Hands) browser(ctx context.Context, a Action) (string, error) {
	bctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	tab, err := h.activeTab(bctx, a.focusedOnly)
	if err != nil {
		return "", err
	}
	switch a.Op {
	case "browser_elements":
		els, err := h.Browser.Elements(bctx, tab, 120)
		if err != nil {
			return "", err
		}
		var sb strings.Builder
		for _, e := range els {
			fmt.Fprintf(&sb, "[%d] %s %q", e.Index, firstNonEmpty(e.Role, e.Tag), clip(e.Name, 70))
			if e.Href != "" {
				sb.WriteString(" -> " + clip(e.Href, 60))
			}
			sb.WriteByte('\n')
		}
		return sb.String(), nil
	case "browser_click":
		if a.Element == nil {
			return "", fmt.Errorf("browser_click needs element")
		}
		return "ok", h.Browser.ClickElement(bctx, tab, *a.Element)
	case "browser_type":
		if a.Element == nil {
			return "", fmt.Errorf("browser_type needs element")
		}
		return "ok", h.Browser.TypeInto(bctx, tab, *a.Element, a.Text, a.Submit)
	case "browser_eval":
		out, err := h.Browser.Eval(bctx, tab, a.JS)
		return clip(out, 2000), err
	}
	return "", fmt.Errorf("unknown browser op")
}

// shellAllowed blocks a few commands that should never run unattended.
func shellAllowed(cmd string) error {
	c := " " + strings.ToLower(cmd) + " "
	for _, bad := range []string{" sudo ", " su ", "rm -rf /", "rm -rf ~", "mkfs", "dd if=", ":(){", "shutdown", "reboot", "poweroff", "> /dev/sd", "chmod -r 777 /"} {
		if strings.Contains(c, bad) {
			return fmt.Errorf("blocked shell command")
		}
	}
	if strings.TrimSpace(cmd) == "" {
		return fmt.Errorf("shell needs command")
	}
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// parseAction decodes one streamed action.
func parseAction(b []byte) (Action, error) {
	var a Action
	err := json.Unmarshal(b, &a)
	return a, err
}
