package daemon

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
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
)

func TestHoldStopChordsAndParseComboSemantics(t *testing.T) {
	const defStop = "SUPER + CTRL + ESCAPE"

	tests := []struct {
		name     string
		stopBind string
		combo    string
		want     []string
		wantErr  bool
	}{
		// Disabled or non-keyboard stop shortcut -> no-op.
		{"disabled empty", "", "shift+w", nil, false},
		{"disabled whitespace", "   ", "alt", nil, false},
		{"switch bind", "switch:on:Lid Switch", "shift+w", nil, false},
		{"malformed trailing plus", "SUPER + CTRL + ", "shift+w", nil, false},
		{"malformed no trigger", "SUPER + CTRL", "shift+w", nil, false},

		// Ordinary non-modifier holds -> no-op.
		{"plain letter", defStop, "w", nil, false},
		{"plain space", defStop, "space", nil, false},
		{"plain escape", defStop, "escape", nil, false},
		{"plain xkb keycode", defStop, "code:25", nil, false}, // W
		{"caps lock not modifier", defStop, "caps_lock", nil, false},

		// Modifiers already present in BindStop -> no-op.
		{"ctrl already in stop", defStop, "ctrl+w", nil, false},
		{"ctrl_r already in stop", defStop, "ctrl_r+w", nil, false},
		{"control alias", defStop, "control+w", nil, false},
		{"super already in stop", defStop, "super+w", nil, false},
		{"super_r already in stop", defStop, "super_r+w", nil, false},
		{"cmd alias", defStop, "cmd+w", nil, false},
		{"both super and ctrl", defStop, "super+ctrl+a", nil, false},
		{"xkb left ctrl keycode", defStop, "code:37+w", nil, false},   // evdev 29
		{"xkb right ctrl keycode", defStop, "code:105+w", nil, false}, // evdev 97
		{"xkb left meta keycode", defStop, "code:133+w", nil, false},  // evdev 125
		{"ctrl plus literal plus", defStop, "ctrl++", nil, false},

		// Extra held modifiers -> narrowly scoped temporary chord(s).
		{"shift+w", defStop, "shift+w", []string{"SUPER + CTRL + SHIFT + ESCAPE"}, false},
		{"shift_r+w", defStop, "shift_r+w", []string{"SUPER + CTRL + SHIFT + ESCAPE"}, false},
		{"modifier after key", defStop, "w+shift", []string{"SUPER + CTRL + SHIFT + ESCAPE"}, false},
		{"deduped left+right shift", defStop, "shift_l+shift_r+w", []string{"SUPER + CTRL + SHIFT + ESCAPE"}, false},
		{"xkb left shift keycode", defStop, "code:50+w", []string{"SUPER + CTRL + SHIFT + ESCAPE"}, false},  // evdev 42
		{"xkb right shift keycode", defStop, "code:62+w", []string{"SUPER + CTRL + SHIFT + ESCAPE"}, false}, // evdev 54
		{"bare alt", defStop, "alt", []string{"SUPER + CTRL + ALT + ESCAPE"}, false},
		{"option alias", defStop, "option+w", []string{"SUPER + CTRL + ALT + ESCAPE"}, false},
		{"xkb left alt keycode", defStop, "code:64+w", []string{"SUPER + CTRL + ALT + ESCAPE"}, false}, // evdev 56
		{"shift+alt+w", defStop, "shift+alt+w", []string{"SUPER + CTRL + SHIFT + ALT + ESCAPE"}, false},
		{"super+ctrl+shift+alt", defStop, "super+ctrl+shift+alt+w", []string{"SUPER + CTRL + SHIFT + ALT + ESCAPE"}, false},

		// Right Alt / AltGr (evdev 100) covers both ALT (non-AltGr) and MOD5 (AltGr).
		{"alt_r", defStop, "alt_r+w", []string{"SUPER + CTRL + ALT + ESCAPE", "SUPER + CTRL + MOD5 + ESCAPE"}, false},
		{"altgr", defStop, "altgr+w", []string{"SUPER + CTRL + ALT + ESCAPE", "SUPER + CTRL + MOD5 + ESCAPE"}, false},
		{"xkb right alt keycode", defStop, "code:108+w", []string{"SUPER + CTRL + ALT + ESCAPE", "SUPER + CTRL + MOD5 + ESCAPE"}, false},
		{"shift+alt_r", defStop, "shift+alt_r+w", []string{"SUPER + CTRL + SHIFT + ALT + ESCAPE", "SUPER + CTRL + SHIFT + MOD5 + ESCAPE"}, false},
		{"alt+alt_r", defStop, "alt+alt_r+w", []string{"SUPER + CTRL + ALT + ESCAPE", "SUPER + CTRL + ALT + MOD5 + ESCAPE"}, false},

		// Custom d.cfg.BindStop variants.
		{"custom stop with shift no-op", "SUPER + SHIFT + ESCAPE", "shift+w", nil, false},
		{"custom stop with shift extra ctrl", "SUPER + SHIFT + ESCAPE", "ctrl+w", []string{"SUPER + SHIFT + CTRL + ESCAPE"}, false},
		{"custom stop MOD1 alias no-op", "MOD1 + F12", "option+w", nil, false},
		{"custom stop MOD1 alias extra super", "MOD1 + F12", "super+w", []string{"MOD1 + SUPER + F12"}, false},
		{"custom stop MOD1 with alt_r only adds MOD5", "MOD1 + F12", "alt_r+w", []string{"MOD1 + MOD5 + F12"}, false},
		{"custom stop MOD4+CONTROL aliases", "MOD4 + CONTROL + Escape", "super+ctrl+w", nil, false},
		{"custom stop MOD4+CONTROL extra shift", "MOD4 + CONTROL + Escape", "shift+w", []string{"MOD4 + CONTROL + SHIFT + Escape"}, false},
		{"custom stop preserves lowercase comma", "SUPER + CTRL + comma", "shift+w", []string{"SUPER + CTRL + SHIFT + comma"}, false},
		{"custom stop preserves xkb code trigger", "SUPER + CTRL + code:9", "alt", []string{"SUPER + CTRL + ALT + code:9"}, false},
		{"custom unmodified stop non-mod hold no-op", "F12", "w", nil, false},
		{"custom unmodified stop shift hold", "F12", "shift+w", []string{"SHIFT + F12"}, false},
		{"custom sided modifier trigger", "ALT + Alt_R", "shift+w", []string{"ALT + SHIFT + Alt_R"}, false},
		{"custom sided modifier in prefix", "SUPER_L + CTRL + ESCAPE", "shift+w", []string{"SUPER_L + CTRL + SHIFT + ESCAPE"}, false},
		{"custom sided modifier already covered", "SUPER_L + CTRL + ESCAPE", "super+w", nil, false},
		{"custom stop with all four mods", "SUPER + CTRL + SHIFT + ALT + ESCAPE", "shift+alt+w", nil, false},

		// Invalid hold combos propagate input.ParseCombo error.
		{"invalid combo", defStop, "not_a_real_key", nil, true},
		{"empty combo", defStop, "", nil, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := holdStopChords(tc.stopBind, tc.combo)
			if (err != nil) != tc.wantErr {
				t.Fatalf("holdStopChords(%q, %q) err=%v, wantErr=%v", tc.stopBind, tc.combo, err, tc.wantErr)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("holdStopChords(%q, %q) = %q, want %q", tc.stopBind, tc.combo, got, tc.want)
			}
		})
	}
}

func TestHoldStopLuaSafetyQuotingAndBounds(t *testing.T) {
	chords := []string{"SUPER + CTRL + SHIFT + ESCAPE"}
	exe := "/tmp/o'brien \"dir\"\\$(id)\nline\r\x00/omadive"
	id := nextHoldStopID()
	addLua := buildHoldStopAddLua(id, chords, holdStopCommand(exe), holdStopTimeoutMs(30*time.Second))
	removeLua := buildHoldStopRemoveLua(id)

	for name, script := range map[string]string{"add": addLua, "remove": removeLua} {
		if strings.ContainsAny(script, "\n\r\x00") {
			t.Errorf("%s lua must be single-line without control chars, got %q", name, script)
		}
		if strings.Contains(script, "hl.unbind") {
			t.Errorf("%s lua must never call broad hl.unbind: %q", name, script)
		}
		if strings.Contains(script, "ignore_mods") {
			t.Errorf("%s lua must never set ignore_mods: %q", name, script)
		}
		if strings.Contains(script, "o.bind") {
			t.Errorf("%s lua must use hl.bind handle directly, not o.bind: %q", name, script)
		}
		if strings.Contains(script, `hl.bind("ESCAPE"`) {
			t.Errorf("%s lua must never grab bare Escape: %q", name, script)
		}
	}
	if !strings.Contains(addLua, `hl.bind("SUPER + CTRL + SHIFT + ESCAPE", hl.dsp.exec_cmd(cmd))`) {
		t.Fatalf("add lua missing expected narrow hl.bind: %q", addLua)
	}
	if !strings.Contains(addLua, `timeout=32000, type="oneshot"`) {
		t.Fatalf("add lua missing expected oneshot crash timer: %q", addLua)
	}
	if !strings.Contains(addLua, `"HL.Keybind(expired)"`) || !strings.Contains(addLua, `"HL.Timer(expired)"`) {
		t.Fatalf("add lua missing expired handle guards: %q", addLua)
	}

	// Unique lifetime IDs across concurrent callers.
	const n = 64
	ids := make([]string, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(idx int) {
			defer wg.Done()
			ids[idx] = nextHoldStopID()
		}(i)
	}
	wg.Wait()
	seen := make(map[string]struct{}, n)
	for _, v := range ids {
		if v == "" {
			t.Fatal("empty lifetime ID")
		}
		if _, dup := seen[v]; dup {
			t.Fatalf("duplicate lifetime ID %q", v)
		}
		seen[v] = struct{}{}
	}

	// Timeout bounds and rounding.
	if got := holdStopTimeoutMs(0); got != 2000 {
		t.Errorf("timeout(0) = %d, want 2000", got)
	}
	if got := holdStopTimeoutMs(-5 * time.Second); got != 2000 {
		t.Errorf("timeout(-5s) = %d, want 2000", got)
	}
	if got := holdStopTimeoutMs(1500 * time.Microsecond); got != 2002 {
		t.Errorf("timeout(1.5ms) = %d, want 2002", got)
	}
	if got := holdStopTimeoutMs(30 * time.Second); got != 32000 {
		t.Errorf("timeout(30s) = %d, want 32000", got)
	}
	if got := holdStopTimeoutMs(24 * time.Hour); got != int(holdStopTimerMax/time.Millisecond) {
		t.Errorf("timeout(24h) = %d, want %d", got, int(holdStopTimerMax/time.Millisecond))
	}
}

func TestHoldStopQuotingRoundTrip(t *testing.T) {
	nastyShell := "/tmp/o'brien \"quoted\" \\ $(uname) `id`; echo hi ]]/omadive"
	if shBin, err := exec.LookPath("sh"); err == nil {
		out, err := exec.Command(shBin, "-c", "printf '%s' "+quoteHoldStopShellArg(nastyShell)).Output()
		if err != nil {
			t.Fatalf("sh quoting round-trip failed: %v", err)
		}
		if string(out) != nastyShell {
			t.Fatalf("sh round-trip = %q, want %q", string(out), nastyShell)
		}
	}

	if luaBin, err := exec.LookPath("lua"); err == nil {
		nastyLua := nastyShell + "\nline2\r\t\x00a\x1b\x7f"
		quoted := quoteHoldStopLuaString(nastyLua)
		if strings.ContainsAny(quoted, "\n\r\x00") {
			t.Fatalf("lua literal contains raw control byte: %q", quoted)
		}
		out, err := exec.Command(luaBin, "-e", "io.write("+quoted+")").Output()
		if err != nil {
			t.Fatalf("lua quoting round-trip failed: %v", err)
		}
		if string(out) != nastyLua {
			t.Fatalf("lua round-trip = %q, want %q", string(out), nastyLua)
		}
	}
}

// TestHoldStopOfflineLuaHarness executes the exact generated add/remove Lua
// chunks in an offline Lua interpreter with a mock Hyprland `hl` API that
// mirrors Hyprland 0.56/0.57 handle lifecycle, expired-handle traps, oneshot
// timers, and config reloads.
func TestHoldStopOfflineLuaHarness(t *testing.T) {
	luaBin, err := exec.LookPath("lua")
	if err != nil {
		t.Skip("lua interpreter not installed")
	}

	dir := t.TempDir()
	chunks := map[string]string{
		"add_normal.lua":   buildHoldStopAddLua("id_normal", []string{"SUPER + CTRL + SHIFT + ESCAPE"}, holdStopCommand("/tmp/o'brien \"dir\"\\$(id)/omadive"), 32000),
		"rem_normal.lua":   buildHoldStopRemoveLua("id_normal"),
		"add_crash.lua":    buildHoldStopAddLua("id_crash", []string{"SUPER + CTRL + ALT + ESCAPE"}, holdStopCommand("/usr/bin/omadive"), 5000),
		"rem_crash.lua":    buildHoldStopRemoveLua("id_crash"),
		"add_dead.lua":     buildHoldStopAddLua("id_dead", []string{"SUPER + CTRL + SHIFT + ESCAPE"}, holdStopCommand("/usr/bin/omadive"), 5000),
		"rem_dead.lua":     buildHoldStopRemoveLua("id_dead"),
		"add_ov1.lua":      buildHoldStopAddLua("id_ov1", []string{"SUPER + CTRL + SHIFT + ESCAPE"}, holdStopCommand("/usr/bin/omadive"), 5000),
		"rem_ov1.lua":      buildHoldStopRemoveLua("id_ov1"),
		"add_ov2.lua":      buildHoldStopAddLua("id_ov2", []string{"SUPER + CTRL + SHIFT + ESCAPE"}, holdStopCommand("/usr/bin/omadive"), 5000),
		"rem_ov2.lua":      buildHoldStopRemoveLua("id_ov2"),
		"add_ralt.lua":     buildHoldStopAddLua("id_ralt", []string{"SUPER + CTRL + ALT + ESCAPE", "SUPER + CTRL + MOD5 + ESCAPE"}, holdStopCommand("/usr/bin/omadive"), 7000),
		"rem_ralt.lua":     buildHoldStopRemoveLua("id_ralt"),
		"add_fallback.lua": buildHoldStopAddLua("id_fallback", []string{"SUPER + CTRL + SHIFT + ESCAPE"}, holdStopCommand("/usr/bin/omadive"), 5000),
		"rem_fallback.lua": buildHoldStopRemoveLua("id_fallback"),
	}
	for name, src := range chunks {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	harness := `
local dir = arg[1]
local function run(name)
  local chunk, err = loadfile(dir .. "/" .. name)
  assert(chunk, "syntax error in " .. name .. ": " .. tostring(err))
  return chunk()
end

local function new_env(opts)
  opts = opts or {}
  local binds = {}
  local timers = {}
  local unbind_called = false
  local next_id = 0

  local function make_bind_handle(rec)
    return setmetatable({}, {
      __tostring = function()
        if rec.expired then return "HL.Keybind(expired)" end
        return "HL.Keybind(0x" .. tostring(rec.id) .. ")"
      end,
      __index = function(_, k)
        if rec.expired then
          error("dereferenced expired HL.Keybind: " .. tostring(k))
        end
        if k == "remove" and not opts.no_remove then
          return function()
            rec.removed = true
            rec.expired = true
          end
        end
        if k == "set_enabled" then
          return function(_, v)
            rec.enabled = v
          end
        end
        return nil
      end,
    })
  end

  local function make_timer_handle(rec)
    return setmetatable({}, {
      __tostring = function()
        if rec.expired then return "HL.Timer(expired)" end
        return "HL.Timer(0x" .. tostring(rec.id) .. ")"
      end,
      __index = function(_, k)
        if rec.expired then
          error("dereferenced expired HL.Timer: " .. tostring(k))
        end
        if k == "set_enabled" then
          return function(_, v)
            rec.set_enabled_calls = rec.set_enabled_calls + 1
            if rec.in_callback then
              error("re-entrant set_enabled inside timer callback")
            end
            rec.enabled = v
          end
        end
        return nil
      end,
    })
  end

  _G.__omadive_hold_stop = nil
  _G.hl = {
    dsp = {
      exec_cmd = function(cmd)
        return { kind = "exec_cmd", cmd = cmd }
      end,
    },
    unbind = function()
      unbind_called = true
      error("hl.unbind must never be called")
    end,
    bind = function(keys, disp, bopts)
      assert(bopts == nil or not bopts.ignore_mods, "ignore_mods forbidden")
      next_id = next_id + 1
      if opts.fail_bind_on and next_id == opts.fail_bind_on then
        if opts.return_nil_bind then return nil end
        error("simulated hl.bind failure")
      end
      local rec = { id = next_id, keys = keys, disp = disp, enabled = true, removed = false, expired = false }
      binds[#binds + 1] = rec
      return make_bind_handle(rec)
    end,
    timer = function(cb, topts)
      assert(type(cb) == "function", "timer callback must be function")
      assert(type(topts) == "table" and topts.type == "oneshot" and topts.timeout > 0, "invalid timer opts")
      if opts.fail_timer then
        if opts.return_nil_timer then return nil end
        error("simulated hl.timer failure")
      end
      next_id = next_id + 1
      local rec = { id = next_id, cb = cb, timeout = topts.timeout, enabled = true, expired = false, set_enabled_calls = 0, in_callback = false }
      timers[#timers + 1] = rec
      return make_timer_handle(rec)
    end,
  }

  local function active_binds()
    local out = {}
    for _, b in ipairs(binds) do
      if not b.removed and b.enabled then out[#out + 1] = b end
    end
    return out
  end

  return {
    binds = binds,
    timers = timers,
    active_binds = active_binds,
    unbind_called = function() return unbind_called end,
  }
end

-- 1. Normal lifecycle: pre-existing user bind on same chord survives; quoting intact; cleanup is idempotent.
do
  local env = new_env()
  local user_bind = hl.bind("SUPER + CTRL + SHIFT + ESCAPE", hl.dsp.exec_cmd("user-app"))
  assert(user_bind ~= nil)
  run("add_normal.lua")
  assert(#env.active_binds() == 2)
  assert(env.binds[2].disp.cmd == "'/tmp/o'\\''brien \"dir\"\\$(id)/omadive' stop", "bad shell quote: " .. tostring(env.binds[2].disp.cmd))
  assert(#env.timers == 1 and env.timers[1].timeout == 32000 and env.timers[1].enabled)

  run("rem_normal.lua")
  assert(not env.binds[1].removed and env.binds[1].enabled, "user bind was affected!")
  assert(env.binds[2].removed, "temp bind not removed")
  assert(not env.timers[1].enabled, "timer not disabled on cleanup")
  assert(_G.__omadive_hold_stop["id_normal"] == nil, "registry entry leaked")

  run("rem_normal.lua")
  assert(not env.unbind_called())
end

-- 2. Crash expiration: oneshot timer fires independently, removes bind without re-entrant timer call, and later remove is no-op.
do
  local env = new_env()
  local user_bind = hl.bind("SUPER + CTRL + ALT + ESCAPE", hl.dsp.exec_cmd("user-alt"))
  assert(user_bind ~= nil)
  run("add_crash.lua")
  assert(#env.active_binds() == 2)
  local tm = env.timers[1]
  tm.in_callback = true
  tm.cb()
  tm.in_callback = false
  assert(tm.set_enabled_calls == 0, "timer called set_enabled from inside its own callback")
  assert(not env.binds[1].removed, "user bind affected by timer")
  assert(env.binds[2].removed, "temp bind not removed by crash timer")
  assert(_G.__omadive_hold_stop["id_crash"] == nil, "registry entry not cleared by timer")
  run("rem_crash.lua")
end

-- 3. Dead/expired HL.Keybind and HL.Timer handles are never dereferenced (Hyprland 0.56 guard).
do
  local env = new_env()
  run("add_dead.lua")
  env.binds[1].expired = true
  env.timers[1].expired = true
  run("rem_dead.lua")
  assert(_G.__omadive_hold_stop["id_dead"] == nil)

  local env2 = new_env()
  run("add_dead.lua")
  env2.binds[1].expired = true
  env2.timers[1].cb()
  assert(_G.__omadive_hold_stop["id_dead"] == nil)
end

-- 4. Config reload wipes _G: removeLua is a safe no-op.
do
  new_env()
  _G.__omadive_hold_stop = nil
  run("rem_normal.lua")
end

-- 5. Overlapping holds on identical chord have independent lifetime IDs and handles.
do
  local env = new_env()
  run("add_ov1.lua")
  run("add_ov2.lua")
  assert(#env.active_binds() == 2)
  run("rem_ov1.lua")
  assert(env.binds[1].removed and not env.binds[2].removed, "ov1 cleanup touched ov2!")
  assert(not env.timers[1].enabled and env.timers[2].enabled)
  run("rem_ov2.lua")
  assert(env.binds[2].removed and not env.timers[2].enabled)
end

-- 6. Right Alt / AltGr registers both ALT and MOD5 chords and removes both cleanly.
do
  local env = new_env()
  run("add_ralt.lua")
  assert(#env.active_binds() == 2)
  assert(env.binds[1].keys == "SUPER + CTRL + ALT + ESCAPE")
  assert(env.binds[2].keys == "SUPER + CTRL + MOD5 + ESCAPE")
  run("rem_ralt.lua")
  assert(env.binds[1].removed and env.binds[2].removed)
  assert(not env.timers[1].enabled)
end

-- 7. Partial failure rollback: hl.timer error/nil or 2nd hl.bind error removes already-created bind(s).
do
  local env = new_env({ fail_timer = true })
  local ok = pcall(run, "add_normal.lua")
  assert(not ok, "expected error when hl.timer throws")
  assert(#env.binds == 1 and env.binds[1].removed, "bind leaked after timer error")
  assert(_G.__omadive_hold_stop["id_normal"] == nil)

  local env2 = new_env({ fail_timer = true, return_nil_timer = true })
  local ok2 = pcall(run, "add_normal.lua")
  assert(not ok2, "expected error when hl.timer returns nil")
  assert(#env2.binds == 1 and env2.binds[1].removed, "bind leaked after nil timer")

  local env3 = new_env({ fail_bind_on = 2 })
  local ok3 = pcall(run, "add_ralt.lua")
  assert(not ok3, "expected error when 2nd hl.bind fails")
  assert(#env3.binds == 1 and env3.binds[1].removed, "1st bind leaked when 2nd bind failed")

  local env4 = new_env({ fail_bind_on = 1, return_nil_bind = true })
  local ok4 = pcall(run, "add_normal.lua")
  assert(not ok4, "expected error when hl.bind returns nil")
end

-- 8. Fallback when handle lacks :remove() uses :set_enabled(false).
do
  local env = new_env({ no_remove = true })
  run("add_fallback.lua")
  assert(env.binds[1].enabled)
  run("rem_fallback.lua")
  assert(not env.binds[1].enabled)
end
`
	harnessPath := filepath.Join(dir, "harness.lua")
	if err := os.WriteFile(harnessPath, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(luaBin, harnessPath, dir).CombinedOutput()
	if err != nil {
		t.Fatalf("offline Lua harness failed: %v\n%s", err, string(out))
	}
}

func startMockHyprSocket(t *testing.T, respond func(cmd string) string) (*hypr.Client, func() []string) {
	t.Helper()
	dir := t.TempDir()
	ln, err := net.Listen("unix", filepath.Join(dir, ".socket.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	var mu sync.Mutex
	var cmds []string
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 8192)
			n, _ := conn.Read(buf)
			cmd := string(buf[:n])
			mu.Lock()
			cmds = append(cmds, cmd)
			mu.Unlock()
			reply := "ok"
			if respond != nil {
				reply = respond(cmd)
			}
			_, _ = conn.Write([]byte(reply))
			conn.Close()
		}
	}()
	return hypr.NewWithDir(dir), func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), cmds...)
	}
}

func TestHoldStopDaemonLifecycleAndFailures(t *testing.T) {
	t.Run("no-op cases send zero IPC", func(t *testing.T) {
		hc, cmds := startMockHyprSocket(t, nil)

		// Nil daemon.
		var nilD *Daemon
		if cleanup, err := nilD.protectStopDuringHold(t.Context(), "shift+w", time.Second); cleanup != nil || err != nil {
			t.Fatalf("nil daemon: cleanup=%v err=%v", cleanup != nil, err)
		}

		// Disabled BindStop.
		disabled := &Daemon{cfg: config.Config{BindStop: ""}, hypr: hc}
		if cleanup, err := disabled.protectStopDuringHold(t.Context(), "shift+w", time.Second); cleanup != nil || err != nil {
			t.Fatalf("disabled stop: cleanup=%v err=%v", cleanup != nil, err)
		}

		// Non-modifier holds and already-covered modifiers.
		d := &Daemon{cfg: config.Config{BindStop: "SUPER + CTRL + ESCAPE"}, exe: "/usr/bin/omadive", hypr: hc}
		for _, combo := range []string{"w", "space", "ctrl+w", "super+w", "super+ctrl+a", "code:37+w"} {
			if cleanup, err := d.protectStopDuringHold(t.Context(), combo, time.Second); cleanup != nil || err != nil {
				t.Fatalf("combo %q: cleanup=%v err=%v", combo, cleanup != nil, err)
			}
		}

		// Nil hypr client.
		noHypr := &Daemon{cfg: config.Config{BindStop: "SUPER + CTRL + ESCAPE"}}
		if cleanup, err := noHypr.protectStopDuringHold(t.Context(), "shift+w", time.Second); cleanup != nil || err != nil {
			t.Fatalf("nil hypr: cleanup=%v err=%v", cleanup != nil, err)
		}

		// Invalid combo returns error without touching Hyprland.
		if cleanup, err := d.protectStopDuringHold(t.Context(), "bogus_key", time.Second); cleanup != nil || err == nil {
			t.Fatalf("bogus combo: cleanup=%v err=%v", cleanup != nil, err)
		}

		// Already cancelled context returns cause without touching Hyprland.
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(agent.ErrPaused)
		if cleanup, err := d.protectStopDuringHold(ctx, "shift+w", time.Second); cleanup != nil || !errors.Is(err, agent.ErrPaused) {
			t.Fatalf("cancelled ctx: cleanup=%v err=%v", cleanup != nil, err)
		}

		if got := cmds(); len(got) != 0 {
			t.Fatalf("expected 0 Hyprland IPC calls, got %d: %q", len(got), got)
		}
	})

	t.Run("registers temporary handle and idempotently removes only its own ID", func(t *testing.T) {
		hc, cmds := startMockHyprSocket(t, nil)
		d := &Daemon{
			cfg:  config.Config{BindStop: "SUPER + CTRL + ESCAPE"},
			exe:  "/tmp/o'brien/omadive",
			hypr: hc,
		}
		cleanup, err := d.protectStopDuringHold(t.Context(), "shift+w", 30*time.Second)
		if err != nil || cleanup == nil {
			t.Fatalf("protectStopDuringHold: cleanup=%v err=%v", cleanup != nil, err)
		}
		cleanup()
		cleanup() // idempotent

		got := cmds()
		if len(got) != 2 {
			t.Fatalf("expected 2 evals (add + single remove), got %d: %q", len(got), got)
		}
		if !strings.HasPrefix(got[0], "eval ") || !strings.HasPrefix(got[1], "eval ") {
			t.Fatalf("expected eval commands, got %q", got)
		}
		if strings.Contains(got[0], "hl.unbind") || strings.Contains(got[1], "hl.unbind") {
			t.Fatalf("must never emit hl.unbind: %q", got)
		}
		if strings.Contains(got[0], "ignore_mods") {
			t.Fatalf("must never emit ignore_mods: %q", got[0])
		}
		if !strings.Contains(got[0], `hl.bind("SUPER + CTRL + SHIFT + ESCAPE"`) {
			t.Fatalf("missing narrow temporary bind: %q", got[0])
		}
		if !strings.Contains(got[0], `timeout=32000, type="oneshot"`) {
			t.Fatalf("missing crash expiration timer: %q", got[0])
		}
		if !strings.Contains(got[1], `entry.cleanup`) {
			t.Fatalf("cleanup eval should invoke entry handle cleanup: %q", got[1])
		}
	})

	t.Run("eval error fails closed without leaking", func(t *testing.T) {
		hc, cmds := startMockHyprSocket(t, func(string) string { return "lua error" })
		d := &Daemon{
			cfg:  config.Config{BindStop: "SUPER + CTRL + ESCAPE"},
			exe:  "/usr/bin/omadive",
			hypr: hc,
		}
		cleanup, err := d.protectStopDuringHold(t.Context(), "alt", 10*time.Second)
		if err == nil || cleanup != nil {
			t.Fatalf("expected error and nil cleanup, got cleanup=%v err=%v", cleanup != nil, err)
		}
		if got := cmds(); len(got) != 1 {
			t.Fatalf("expected 1 eval call, got %d", len(got))
		}
	})

	t.Run("cancellation during eval cleans up immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		calls := 0
		hc, cmds := startMockHyprSocket(t, func(string) string {
			calls++
			if calls == 1 {
				cancel(agent.ErrPaused)
			}
			return "ok"
		})
		d := &Daemon{
			cfg:  config.Config{BindStop: "SUPER + CTRL + ESCAPE"},
			exe:  "/usr/bin/omadive",
			hypr: hc,
		}
		cleanup, err := d.protectStopDuringHold(ctx, "shift+w", 5*time.Second)
		if !errors.Is(err, agent.ErrPaused) || cleanup != nil {
			t.Fatalf("got cleanup=%v err=%v, want nil and ErrPaused", cleanup != nil, err)
		}
		if got := cmds(); len(got) != 2 {
			t.Fatalf("expected add + immediate cleanup evals, got %d: %q", len(got), got)
		}
	})
}

type holdStopFakeKeyboard struct {
	mu     sync.Mutex
	events []string
	onHold func(ctx context.Context, combo string, d time.Duration) error
}

func (k *holdStopFakeKeyboard) record(s string) {
	k.mu.Lock()
	k.events = append(k.events, s)
	k.mu.Unlock()
}

func (k *holdStopFakeKeyboard) Click(input.Button, int) error { return nil }
func (k *holdStopFakeKeyboard) Press(input.Button) error      { return nil }
func (k *holdStopFakeKeyboard) Release(input.Button) error    { return nil }
func (k *holdStopFakeKeyboard) Scroll(int, int) error         { return nil }
func (k *holdStopFakeKeyboard) Combo(string) error            { return nil }

func (k *holdStopFakeKeyboard) HoldCombo(ctx context.Context, combo string, d time.Duration) error {
	k.record("hold:" + combo)
	var err error
	if k.onHold != nil {
		err = k.onHold(ctx, combo, d)
	}
	k.record("release:" + combo)
	return err
}

func TestHoldStopHandsIntegrationOrdering(t *testing.T) {
	var mu sync.Mutex
	var trace []string
	record := func(s string) {
		mu.Lock()
		trace = append(trace, s)
		mu.Unlock()
	}

	hc, _ := startMockHyprSocket(t, func(cmd string) string {
		if strings.Contains(cmd, "hl.bind(") {
			record("hypr:add")
		} else {
			record("hypr:remove")
		}
		return "ok"
	})

	kb := &holdStopFakeKeyboard{
		onHold: func(ctx context.Context, combo string, _ time.Duration) error {
			record("kb:hold:" + combo)
			<-ctx.Done()
			return context.Cause(ctx)
		},
	}

	d := &Daemon{
		cfg:   config.Config{BindStop: "SUPER + CTRL + ESCAPE"},
		exe:   "/usr/bin/omadive",
		hypr:  hc,
		hands: &agent.Hands{Keys: kb},
	}
	d.hands.BeforeHold = d.protectStopDuringHold

	paused := make(chan struct{})
	d.hands.PauseSignal = func() <-chan struct{} { return paused }
	go func() {
		time.Sleep(15 * time.Millisecond)
		close(paused)
	}()

	_, err := d.hands.Exec(t.Context(), agent.Action{Op: "hold_key", Keys: "shift+w", Ms: 5000}, nil)
	if !errors.Is(err, agent.ErrPaused) {
		t.Fatalf("got %v, want ErrPaused", err)
	}

	mu.Lock()
	got := append([]string(nil), trace...)
	mu.Unlock()
	want := []string{"hypr:add", "kb:hold:shift+w", "hypr:remove"}
	if !slices.Equal(got, want) {
		t.Fatalf("trace = %v, want %v", got, want)
	}
	if kbGot := strings.Join(kb.events, ","); kbGot != "hold:shift+w,release:shift+w" {
		t.Fatalf("keyboard events = %q", kbGot)
	}
}
