package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/ribeck18/omadive/internal/cdp"
	"github.com/ribeck18/omadive/internal/clickbench"
)

//go:embed index.html
var page []byte

type browser struct {
	*cdp.Client
	tab     string
	cleanup func()
}

// launch creates an isolated browser. Only its own ephemeral DevTools port
// and embedded page are used, even if a desktop browser is already running.
func launch(ctx context.Context, seed uint32) (*browser, error) {
	dir, err := os.MkdirTemp("", "omadive-clickbench-")
	if err != nil {
		return nil, err
	}
	b := &browser{cleanup: func() { os.RemoveAll(dir) }}
	ok := false
	defer func() {
		if !ok {
			b.cleanup()
		}
	}()
	file := filepath.Join(dir, "index.html")
	if err := os.WriteFile(file, page, 0600); err != nil {
		return nil, err
	}
	target := (&url.URL{Scheme: "file", Path: file, RawQuery: fmt.Sprintf("auto&seed=%d", seed)}).String()
	profile := filepath.Join(dir, "profile")
	cmd := exec.Command("chromium", "--headless=new", "--user-data-dir="+profile,
		"--remote-debugging-port=0", "--no-first-run", "--no-default-browser-check",
		"--disable-background-networking", "--disable-component-update", "--disable-sync", "--disable-extensions",
		"--host-resolver-rules=MAP * ~NOTFOUND", "--window-size=1280,800", "--force-device-scale-factor=1",
		target)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "XDG_RUNTIME_DIR=" + dir}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	exited := make(chan struct{})
	go func() {
		cmd.Wait()
		close(exited)
	}()
	b.cleanup = func() {
		if b.Client != nil {
			b.Close()
		}
		select {
		case <-exited:
		default:
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-exited
		}
		os.RemoveAll(dir)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	retry := time.NewTicker(25 * time.Millisecond)
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("Chromium startup: %w", ctx.Err())
		case <-exited:
			return nil, fmt.Errorf("Chromium exited before startup: %.500s", stderr.String())
		case <-retry.C:
			if b.Client == nil {
				raw, err := os.ReadFile(filepath.Join(profile, "DevToolsActivePort"))
				if err != nil {
					continue
				}
				line, _, _ := strings.Cut(string(raw), "\n")
				port, err := strconv.Atoi(line)
				if err != nil || port < 1 || port > 65535 {
					continue
				}
				b.Client = cdp.New(port)
			}
			tabs, err := b.Tabs(ctx)
			if err != nil {
				continue
			}
			for _, tab := range tabs {
				if tab.URL != target {
					continue
				}
				if ready, err := b.Eval(ctx, tab.ID, "!!window.bench"); err == nil && ready == "true" {
					b.tab, ok = tab.ID, true
					return b, nil
				}
			}
		}
	}
}

func (b *browser) start(ctx context.Context, duration time.Duration) error {
	_, err := b.Eval(ctx, b.tab, fmt.Sprintf("window.bench.start(%d)", duration.Milliseconds()))
	return err
}

func (b *browser) score(ctx context.Context) ([]clickbench.Click, error) {
	raw, err := b.Eval(ctx, b.tab, "window.bench.score()")
	if err != nil {
		return nil, err
	}
	var clicks []clickbench.Click
	err = json.Unmarshal([]byte(raw), &clicks)
	return clicks, err
}
