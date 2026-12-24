package hypr

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	focusVerifyAttempts = 6
	focusVerifyInterval = 20 * time.Millisecond
)

// ActiveMonitors returns outputs that are enabled and have a non-empty name.
func ActiveMonitors(monitors []Monitor) []Monitor {
	out := make([]Monitor, 0, len(monitors))
	for _, m := range monitors {
		if m.Disabled || strings.TrimSpace(m.Name) == "" {
			continue
		}
		out = append(out, m)
	}
	return out
}

// ResolveMonitor resolves a monitor selector (exact/case-insensitive name,
// non-negative numeric ID, or direction left/right/up/down) against the actual
// active outputs before any Hyprland dispatch.
func ResolveMonitor(monitors []Monitor, target string) (Monitor, error) {
	active := ActiveMonitors(monitors)
	if len(active) == 0 {
		return Monitor{}, errors.New("no active monitors available")
	}
	raw := strings.TrimSpace(target)
	if raw == "" {
		return Monitor{}, fmt.Errorf("monitor target required (name, numeric ID, or direction left/right/up/down; active: %s)", monitorSummaryList(active))
	}

	// Exact name match first, then case-insensitive name match.
	for _, m := range active {
		if m.Name == raw {
			return m, nil
		}
	}
	for _, m := range active {
		if strings.EqualFold(m.Name, raw) {
			return m, nil
		}
	}

	// Non-negative numeric ID match.
	if isUnsignedInt(raw) {
		id, err := strconv.Atoi(raw)
		if err == nil {
			for _, m := range active {
				if m.ID == id {
					return m, nil
				}
			}
			return Monitor{}, fmt.Errorf("monitor ID %d not found (active: %s)", id, monitorSummaryList(active))
		}
	}

	// Direction relative to the one focused active monitor. A disabled or
	// disconnected focused output, or several focused outputs, leave no
	// trustworthy anchor, so refuse rather than guess.
	switch dir := strings.ToLower(raw); dir {
	case "left", "right", "up", "down":
		cur, ok := soleFocused(active)
		if !ok {
			return Monitor{}, fmt.Errorf("cannot resolve %s: exactly one active monitor must be focused (active: %s)", dir, monitorSummaryList(active))
		}
		next, ok := neighborMonitor(active, cur, dir)
		if !ok {
			return Monitor{}, fmt.Errorf("no active monitor %s of %s (active: %s)", dir, cur.Name, monitorSummaryList(active))
		}
		return next, nil
	}

	return Monitor{}, fmt.Errorf("unknown monitor %q (active: %s)", raw, monitorSummaryList(active))
}

type monRect struct {
	m              Monitor
	x0, y0, x1, y1 float64
	cx, cy         float64
	sized          bool
}

func rectOf(m Monitor) monRect {
	w, h := m.LogicalSize()
	if w < 0 {
		w = 0
	}
	if h < 0 {
		h = 0
	}
	x0, y0 := float64(m.X), float64(m.Y)
	return monRect{
		m: m, x0: x0, y0: y0, x1: x0 + w, y1: y0 + h,
		cx: x0 + w/2, cy: y0 + h/2,
		sized: w > 0 && h > 0,
	}
}

func intervalOverlap(a0, a1, b0, b1 float64) float64 {
	lo := math.Max(a0, b0)
	hi := math.Min(a1, b1)
	if hi <= lo {
		return 0
	}
	return hi - lo
}

func neighborMonitor(active []Monitor, cur Monitor, dir string) (Monitor, bool) {
	cr := rectOf(cur)
	type candidate struct {
		m          Monitor
		overlaps   bool
		primaryGap float64
		perpDist   float64
		centerDist float64
	}
	var best *candidate
	const edgeSlack = 2.0

	for _, m := range active {
		if m.Name == cur.Name && m.ID == cur.ID {
			continue
		}
		mr := rectOf(m)
		dx, dy := mr.cx-cr.cx, mr.cy-cr.cy

		var ok bool
		var primaryGap, perpDist float64
		var overlaps bool

		switch dir {
		case "left":
			if cr.sized && mr.sized {
				ok = mr.x1 <= cr.x0+edgeSlack || (dx < 0 && mr.x0 < cr.x0 && mr.x1 < cr.x1 && math.Abs(dx) > math.Abs(dy))
				primaryGap = math.Max(0, cr.x0-mr.x1)
				overlaps = intervalOverlap(cr.y0, cr.y1, mr.y0, mr.y1) > 0
			} else {
				ok = dx < 0 && math.Abs(dx) >= math.Abs(dy)
				primaryGap = -dx
				overlaps = dy == 0
			}
			perpDist = math.Abs(dy)
		case "right":
			if cr.sized && mr.sized {
				ok = mr.x0 >= cr.x1-edgeSlack || (dx > 0 && mr.x0 > cr.x0 && mr.x1 > cr.x1 && math.Abs(dx) > math.Abs(dy))
				primaryGap = math.Max(0, mr.x0-cr.x1)
				overlaps = intervalOverlap(cr.y0, cr.y1, mr.y0, mr.y1) > 0
			} else {
				ok = dx > 0 && math.Abs(dx) >= math.Abs(dy)
				primaryGap = dx
				overlaps = dy == 0
			}
			perpDist = math.Abs(dy)
		case "up":
			if cr.sized && mr.sized {
				ok = mr.y1 <= cr.y0+edgeSlack || (dy < 0 && mr.y0 < cr.y0 && mr.y1 < cr.y1 && math.Abs(dy) > math.Abs(dx))
				primaryGap = math.Max(0, cr.y0-mr.y1)
				overlaps = intervalOverlap(cr.x0, cr.x1, mr.x0, mr.x1) > 0
			} else {
				ok = dy < 0 && math.Abs(dy) >= math.Abs(dx)
				primaryGap = -dy
				overlaps = dx == 0
			}
			perpDist = math.Abs(dx)
		case "down":
			if cr.sized && mr.sized {
				ok = mr.y0 >= cr.y1-edgeSlack || (dy > 0 && mr.y0 > cr.y0 && mr.y1 > cr.y1 && math.Abs(dy) > math.Abs(dx))
				primaryGap = math.Max(0, mr.y0-cr.y1)
				overlaps = intervalOverlap(cr.x0, cr.x1, mr.x0, mr.x1) > 0
			} else {
				ok = dy > 0 && math.Abs(dy) >= math.Abs(dx)
				primaryGap = dy
				overlaps = dx == 0
			}
			perpDist = math.Abs(dx)
		}
		if !ok {
			continue
		}
		cand := candidate{
			m:          m,
			overlaps:   overlaps,
			primaryGap: primaryGap,
			perpDist:   perpDist,
			centerDist: math.Hypot(dx, dy),
		}
		if best == nil || betterNeighbor(cand, *best) {
			c := cand
			best = &c
		}
	}
	if best == nil {
		return Monitor{}, false
	}
	return best.m, true
}

func betterNeighbor(a, b struct {
	m          Monitor
	overlaps   bool
	primaryGap float64
	perpDist   float64
	centerDist float64
}) bool {
	if a.overlaps != b.overlaps {
		return a.overlaps
	}
	if math.Abs(a.primaryGap-b.primaryGap) > 1 {
		return a.primaryGap < b.primaryGap
	}
	if math.Abs(a.perpDist-b.perpDist) > 1 {
		return a.perpDist < b.perpDist
	}
	if math.Abs(a.centerDist-b.centerDist) > 1 {
		return a.centerDist < b.centerDist
	}
	if a.m.ID != b.m.ID {
		return a.m.ID < b.m.ID
	}
	return a.m.Name < b.m.Name
}

func isUnsignedInt(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func luaQuote(s string) string {
	var sb strings.Builder
	sb.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			sb.WriteString(`\\`)
		case '"':
			sb.WriteString(`\"`)
		case '\n':
			sb.WriteString(`\n`)
		case '\r':
			sb.WriteString(`\r`)
		case 0:
			sb.WriteString(`\0`)
		default:
			sb.WriteByte(s[i])
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

// FocusMonitorLua builds the Hyprland Lua dispatcher to focus an output by name.
func FocusMonitorLua(name string) string {
	return "hl.dsp.focus({monitor=" + luaQuote(name) + "})"
}

// FocusMonitorByName dispatches a monitor focus change for a validated output
// name, trying Hyprland's Lua dispatcher first and falling back to classic
// focusmonitor if the compositor rejects Lua syntax.
func (c *Client) FocusMonitorByName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, "\x00\r\n") {
		return fmt.Errorf("hypr: invalid monitor name %q", name)
	}
	err := c.Dispatch(FocusMonitorLua(name))
	if err == nil {
		return nil
	}
	// Only fall back to the classic dispatcher when Hyprland itself answered
	// with a non-ok reply (e.g. older Hyprland without Lua dispatchers).
	if strings.HasPrefix(err.Error(), "hypr: dispatch:") && !strings.ContainsAny(name, " \t") {
		if fallbackErr := c.Dispatch("focusmonitor " + name); fallbackErr == nil {
			return nil
		}
	}
	return err
}

// soleFocused returns the active output when exactly one active output is
// focused.
func soleFocused(active []Monitor) (Monitor, bool) {
	var cur Monitor
	n := 0
	for _, m := range active {
		if m.Focused {
			cur = m
			n++
		}
	}
	return cur, n == 1
}

func focusedNames(active []Monitor) string {
	var names []string
	for _, m := range active {
		if m.Focused {
			names = append(names, m.Name)
		}
	}
	return strings.Join(names, ", ")
}

// VerifyFocusedMonitor polls list until the output named wantName is the only
// focused active output or the bounded verification window / ctx expires.
func VerifyFocusedMonitor(ctx context.Context, list func() ([]Monitor, error), wantName string) (Monitor, error) {
	if err := context.Cause(ctx); err != nil {
		return Monitor{}, err
	}
	var lastFocused string
	var lastErr error
	for attempt := 0; attempt < focusVerifyAttempts; attempt++ {
		if err := context.Cause(ctx); err != nil {
			return Monitor{}, err
		}
		if attempt > 0 {
			t := time.NewTimer(focusVerifyInterval)
			select {
			case <-ctx.Done():
				t.Stop()
				return Monitor{}, context.Cause(ctx)
			case <-t.C:
			}
		}
		ms, err := list()
		if err != nil {
			lastErr = err
			continue
		}
		lastErr = nil
		active := ActiveMonitors(ms)
		if m, ok := soleFocused(active); ok && m.Name == wantName {
			return m, nil
		}
		lastFocused = focusedNames(active)
	}
	if lastErr != nil {
		return Monitor{}, fmt.Errorf("verify focused monitor %s: %w", wantName, lastErr)
	}
	if lastFocused != "" {
		return Monitor{}, fmt.Errorf("monitor focus verification failed: requested %s, focused is %s", wantName, lastFocused)
	}
	return Monitor{}, fmt.Errorf("monitor focus verification failed: %s is not focused", wantName)
}

// SwitchMonitor is the one monitor-switch routine: it validates target against
// the active outputs, reports changed=false without dispatching when the target
// is already the only focused output, otherwise dispatches focus and verifies
// that the target became the only focused output.
func SwitchMonitor(ctx context.Context, list func() ([]Monitor, error), focus func(ctx context.Context, name string) error, target string) (m Monitor, changed bool, err error) {
	if err := context.Cause(ctx); err != nil {
		return Monitor{}, false, err
	}
	ms, err := list()
	if err != nil {
		return Monitor{}, false, err
	}
	want, err := ResolveMonitor(ms, target)
	if err != nil {
		return Monitor{}, false, err
	}
	if cur, ok := soleFocused(ActiveMonitors(ms)); ok && cur.Name == want.Name {
		return cur, false, nil
	}
	if err := context.Cause(ctx); err != nil {
		return Monitor{}, false, err
	}
	if err := focus(ctx, want.Name); err != nil {
		return Monitor{}, false, err
	}
	got, err := VerifyFocusedMonitor(ctx, list, want.Name)
	if err != nil {
		return Monitor{}, false, err
	}
	return got, true, nil
}

// FormatMonitor returns a concise one-line description of one output.
func FormatMonitor(m Monitor) string {
	lw, lh := m.LogicalSize()
	scale := m.Scale
	if scale <= 0 {
		scale = 1
	}
	s := fmt.Sprintf("%d: %s %.0fx%.0f at %d,%d scale %s",
		m.ID, m.Name, lw, lh, m.X, m.Y, strconv.FormatFloat(scale, 'f', -1, 64))
	if m.Focused {
		s += " (focused)"
	}
	return s
}

// FormatMonitors formats active outputs, one per line.
func FormatMonitors(monitors []Monitor) string {
	active := ActiveMonitors(monitors)
	lines := make([]string, len(active))
	for i, m := range active {
		lines[i] = FormatMonitor(m)
	}
	return strings.Join(lines, "\n")
}

func monitorSummaryList(active []Monitor) string {
	parts := make([]string, len(active))
	for i, m := range active {
		parts[i] = fmt.Sprintf("%s (id %d)", m.Name, m.ID)
	}
	return strings.Join(parts, ", ")
}
