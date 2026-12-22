// Command clickbench measures closed-loop, vision-guided clicks on an isolated
// Chromium page. The default detector is local. Remote providers are opt-in.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ribeck18/omadive/internal/agent"
	"github.com/ribeck18/omadive/internal/clickbench"
	"github.com/ribeck18/omadive/internal/config"
	"github.com/ribeck18/omadive/internal/input"
	"github.com/ribeck18/omadive/internal/stream"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	providers := flag.String("provider", "local", "comma-separated local, local-openai, gemini or openai (remote modes send grid JPEGs and incur API usage)")
	delay := flag.Duration("local-delay", 0, "extra decision latency for local controls only, e.g. 300ms")
	duration := flag.Duration("duration", time.Minute, "measurement window per provider")
	fps := flag.Float64("fps", 5, "maximum screenshots per second, subject to provider limits")
	seed := flag.Uint64("seed", uint64(rand.Uint32()), "32-bit target sequence seed")
	csv := flag.String("csv", "", "write per-click <provider>.csv logs in this directory")
	goal := flag.Float64("min-cpm", 150, "fail below this many confirmed hits per minute")
	flag.Parse()
	if flag.NArg() != 0 || *duration < time.Second || *duration > 10*time.Minute || *seed > math.MaxUint32 ||
		!(*fps >= 0.1 && *fps <= 30) || !(*goal >= 0 && *goal < math.MaxFloat64) {
		return errors.New("expected duration 1s..10m, fps 0.1..30, 32-bit seed and nonnegative min-cpm")
	}
	names := strings.Split(*providers, ",")
	seen := map[string]bool{}
	for _, name := range names {
		if seen[name] || (name != "local" && name != "local-openai" && name != "gemini" && name != "openai") {
			return fmt.Errorf("invalid or duplicate provider %q", name)
		}
		seen[name] = true
	}
	if *delay < 0 || *delay > time.Second || (*delay != 0 && (seen["openai"] || seen["gemini"])) {
		return errors.New("-local-delay accepts 0..1s for local controls only")
	}
	if *csv != "" {
		if err := os.MkdirAll(*csv, 0700); err != nil {
			return err
		}
		// Catch reused log paths before starting any billable sessions.
		for _, name := range names {
			path := filepath.Join(*csv, name+".csv")
			if _, err := os.Lstat(path); err == nil {
				return fmt.Errorf("log %q already exists", path)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	fmt.Printf("15×15  Chromium CDP  duration %s each  seed %d  goal %.1f hits/min\n", *duration, *seed, *goal)
	if *delay > 0 {
		fmt.Printf("Local detector adds %s per decision\n", *delay)
	}
	var failures []error
	for _, name := range names {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rate := stream.FrameRate(name, *fps)
		result, err := measure(ctx, name, uint32(*seed), *duration, rate, *delay)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", name, err))
			continue
		}
		fmt.Printf("%-12s %g FPS cap  %s\n", name, rate, result)
		if result.CPM < *goal {
			failures = append(failures, fmt.Errorf("%s: below %.1f hits/min", name, *goal))
		}
		if *csv != "" {
			file, err := os.OpenFile(filepath.Join(*csv, name+".csv"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err == nil {
				err = errors.Join(result.WriteCSV(file, name), file.Close())
			}
			if err != nil {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}

func measure(ctx context.Context, name string, seed uint32, duration time.Duration, fps float64, delay time.Duration) (clickbench.Result, error) {
	var empty clickbench.Result
	opts := stream.SessionConfig{
		SystemPrompt: "Use only the click tool. Coordinates are 0..1000 independently on each axis across the entire image, from top left.",
	}
	for _, tool := range stream.Tools() {
		if tool.Name == "click" {
			opts.Tools = append(opts.Tools, tool)
		}
	}
	var provider stream.Provider
	if name == "local" || name == "local-openai" {
		if name == "local" {
			server := clickbench.NewDetector(delay)
			defer server.Close()
			provider = stream.Gemini{URL: server.URL}
		} else {
			server := clickbench.NewOpenAIDetector(delay)
			defer server.Close()
			provider = stream.OpenAI{ResponsesURL: server.URL}
		}
		opts.APIKey, opts.Model = "local", "loopback-lime-detector"
	} else {
		cfg, err := config.Load()
		if err != nil {
			return empty, err
		}
		cfg.Provider = name
		provider, err = stream.NewProvider(name)
		if err != nil {
			return empty, err
		}
		opts.APIKey, opts.Model = cfg.ResolveProviderKey(), cfg.ProviderModel()
		opts.OpenAIFastMode = name == "openai" && cfg.OpenAIFastMode
		if opts.APIKey == "" {
			return empty, errors.New("no provider API key configured")
		}
	}
	b, err := launch(ctx, seed)
	if err != nil {
		return empty, err
	}
	defer b.cleanup()
	session, err := provider.Connect(ctx, opts)
	if err != nil {
		return empty, err
	}
	defer session.Close()
	fmt.Printf("%-12s running %s\n", name, opts.Model)
	if err := b.start(ctx, duration); err != nil {
		return empty, err
	}
	runCtx, stop := context.WithTimeout(ctx, duration)
	defer stop()
	view := &viewport{b: b, gap: time.Duration(math.Ceil(float64(time.Second) / fps))}
	if err := view.Start(runCtx); err != nil {
		return empty, err
	}
	instruction := make(chan string, 1)
	instruction <- clickbench.Instruction
	var timings []clickbench.Timing
	loop := agent.StreamSession{
		Session: session, Screen: view, Hands: &agent.Hands{Pointer: view, Keys: view, FastMode: true},
		Text: instruction, FrameInterval: view.gap,
		Allow: func(a agent.Action) bool {
			return a.Op == "click" && a.Button == input.Left && a.Count == 1
		},
		OnTiming: func(t agent.StreamTiming) {
			if t.Name == "click" && t.Err == nil {
				timings = append(timings, clickbench.Timing{FrameSent: t.FrameSent, Received: t.Received, Executed: t.Executed})
			}
		},
	}
	err = loop.Run(runCtx)
	captureErr := view.Close()
	if runCtx.Err() != context.DeadlineExceeded {
		return empty, errors.Join(err, captureErr)
	}
	clicks, err := b.score(ctx)
	if err != nil {
		return empty, err
	}
	return clickbench.Summarize(duration, clicks, timings), nil
}
