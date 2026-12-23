//go:build linux

package waylandbench

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/input"
)

// About 3000 characters, the length of a 500-word story.
var story = strings.TrimSpace(strings.Repeat(
	"Mara's lamp went out at 9:45; the harbour (all 3 docks!) fell silent...\n"+
		"“Who's there?” she whispered — nobody answered. Café Übermut, 20% off & $5 tea?\n"+
		"\tAAbbCC aa  bb {x: [1, 2]} <a@b.c> #7 *bold* ~/tmp|cat `ls` \\ ^_^ 日本語 ok.\n", 13))

// Chromium's key events hold 16 bits per character, so emoji only survive in
// the terminal. That is the same with wtype.
const emoji = "😀🚀"

// TestWaylandTyping types into a page and a terminal on the private display
// and compares every character with what arrived.
func TestWaylandTyping(t *testing.T) {
	benchmarkDuration(t)
	_, browser, id := desktopPage(t, standard, "testdata/typing.html", "")
	chars := len([]rune(story))
	perChar := func(d time.Duration, chars int) string {
		return fmt.Sprintf("%.2f ms/char, %d characters in %s", float64(d.Microseconds())/1000/float64(chars), chars, d.Round(time.Millisecond))
	}
	for _, field := range []string{"area", "rich"} {
		t.Run(field, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			read := func() string {
				raw, err := browser.Eval(ctx, id, "read()")
				if err != nil {
					t.Fatal(err)
				}
				var got string
				if json.Unmarshal([]byte(raw), &got) != nil {
					got = raw
				}
				return got
			}
			for range 3 {
				if _, err := browser.Eval(ctx, id, fmt.Sprintf("show(%q)", field)); err != nil {
					t.Fatal(err)
				}
				begin := time.Now()
				if err := input.TypeText(ctx, story); err != nil {
					t.Fatal(err)
				}
				typed := time.Since(begin)
				settleTyped(read, chars)
				t.Logf("%s, all visible after %s", perChar(typed, chars), time.Since(begin).Round(time.Millisecond))
				compareTyped(t, story, read())
			}
		})
	}
	t.Run("wtype", func(t *testing.T) {
		if _, err := exec.LookPath("wtype"); err != nil {
			t.Skip("wtype not installed")
		}
		if _, err := browser.Eval(t.Context(), id, `show("area")`); err != nil {
			t.Fatal(err)
		}
		sample := string([]rune(strings.ReplaceAll(story, "\n", " "))[:600]) // it is slow
		begin := time.Now()
		if err := exec.Command("wtype", sample).Run(); err != nil {
			t.Fatal(err)
		}
		t.Log("previous method: ", perChar(time.Since(begin), len([]rune(sample))))
		for name, typeText := range map[string]func() error{
			"wtype":            exec.Command("wtype", emoji).Run,
			"virtual keyboard": func() error { return input.TypeText(t.Context(), emoji) },
		} {
			time.Sleep(300 * time.Millisecond)
			if _, err := browser.Eval(t.Context(), id, `show("area")`); err != nil {
				t.Fatal(err)
			}
			if err := typeText(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(300 * time.Millisecond)
			got, err := browser.Eval(t.Context(), id, "read()")
			t.Logf("emoji in Chromium through %s: %s %v", name, got, err)
		}
	})
	t.Run("terminal", func(t *testing.T) {
		if _, err := exec.LookPath("foot"); err != nil {
			t.Skip("foot not installed")
		}
		dir := os.Getenv("XDG_RUNTIME_DIR")
		out := filepath.Join(dir, "typed")
		// Raw mode, so the terminal's line editing can't alter the text.
		script := fmt.Sprintf("stty raw -echo; : > %s.ready; exec cat > %s", out, out)
		startPrivateProgram(t, dir, []string{"WAYLAND_DISPLAY=" + os.Getenv("WAYLAND_DISPLAY"), "LC_ALL=C.UTF-8", "TERM=foot"},
			"foot", "--fullscreen", "sh", "-c", script)
		waitFor(t, "foot", func() bool { _, err := os.Stat(out + ".ready"); return err == nil })
		time.Sleep(500 * time.Millisecond) // focus follows the mapped window
		begin := time.Now()
		if err := input.TypeText(t.Context(), story+emoji); err != nil {
			t.Fatal(err)
		}
		t.Log(perChar(time.Since(begin), chars+2))
		read := func() string {
			b, _ := os.ReadFile(out)
			return strings.ReplaceAll(string(b), "\r", "\n")
		}
		settleTyped(read, chars+2)
		compareTyped(t, story+emoji, read())
	})
}

// settleTyped waits for the whole text, or until nothing more arrives.
func settleTyped(read func() string, chars int) {
	last, since := -1, time.Now()
	for time.Since(since) < 2*time.Second {
		n := len([]rune(read()))
		if n >= chars {
			return
		}
		if n != last {
			last, since = n, time.Now()
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func compareTyped(t *testing.T, want, got string) {
	t.Helper()
	a, b := []rune(want), []rune(got)
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			t.Fatalf("character %d of %d: typed %q, received %q", i, len(a), string(a[max(0, i-10):min(len(a), i+10)]), string(b[max(0, i-10):min(len(b), i+10)]))
		}
	}
	if len(a) != len(b) {
		t.Fatalf("typed %d characters, received %d", len(a), len(b))
	}
}
