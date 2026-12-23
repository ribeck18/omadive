package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/hypr"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/screen"
)

// TestLiveDrive types into a throwaway terminal window through the real
// uinput device and wtype, exactly like the agent does. It touches the live
// desktop, so it only runs with OMADIVE_LIVE_INPUT=1.
func TestLiveDrive(t *testing.T) {
	if os.Getenv("OMADIVE_LIVE_INPUT") != "1" {
		t.Skip("set OMADIVE_LIVE_INPUT=1 to drive the real desktop")
	}
	h, err := hypr.New()
	if err != nil {
		t.Skip(err)
	}
	prev, _ := h.ActiveWindow()
	px, py, _ := h.CursorPos()
	dev, err := input.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()

	out := filepath.Join(t.TempDir(), "typed.txt")
	title := "omadive-live-test"
	cmd := exec.Command("foot", "-T", title, "-a", title, "sh", "-c", `IFS= read -r line; printf '%s' "$line" > "$0"`, out)
	if err := cmd.Start(); err != nil {
		t.Skip("foot:", err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = h.MoveCursor(px, py)
		if prev != nil {
			_ = h.Dispatch(`hl.dsp.focus({window="address:` + prev.Address + `"})`)
		}
	}()

	var win *hypr.Window
	for i := 0; i < 50 && win == nil; i++ {
		time.Sleep(100 * time.Millisecond)
		ws, _ := h.Clients()
		for i := range ws {
			if ws[i].Title == title || ws[i].Class == title {
				win = &ws[i]
			}
		}
	}
	if win == nil {
		t.Fatal("test window never appeared")
	}
	mon, err := h.FocusedMonitor()
	if err != nil {
		t.Fatal(err)
	}
	shot, err := screen.Capture(context.Background(), mon, screen.Options{})
	if err != nil {
		t.Fatal(err)
	}
	hands := &Hands{Pointer: h, Keys: dev, TypeText: input.TypeText, Run: RunCommand}
	// Click the middle of the test window (in screenshot pixels) to focus it.
	cx, cy := shot.FromGlobal(float64(win.At[0]+win.Size[0]/2), float64(win.At[1]+win.Size[1]/2))
	ctx := context.Background()
	if _, err := hands.Exec(ctx, Action{Op: "click", X: &cx, Y: &cy}, shot); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if aw, _ := h.ActiveWindow(); aw == nil || aw.Address != win.Address {
		t.Fatalf("click did not focus the test window (focused: %+v)", aw)
	}
	t0 := time.Now()
	if _, err := hands.Exec(ctx, Action{Op: "type", Text: "Hello Omadive! 123 ~/path"}, shot); err != nil {
		t.Fatal(err)
	}
	if _, err := hands.Exec(ctx, Action{Op: "key", Keys: "Return"}, shot); err != nil {
		t.Fatal(err)
	}
	var got []byte
	for i := 0; i < 30; i++ {
		time.Sleep(50 * time.Millisecond)
		if got, _ = os.ReadFile(out); len(got) > 0 {
			break
		}
	}
	t.Logf("typed + Return landed in %s", time.Since(t0).Round(time.Millisecond))
	if strings.TrimSpace(string(got)) != "Hello Omadive! 123 ~/path" {
		t.Fatalf("terminal received %q", got)
	}
}
