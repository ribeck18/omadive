package main

import (
	"bytes"
	"context"
	"image/jpeg"
	"os/exec"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/clickbench"
)

func TestGrid(t *testing.T) {
	if _, err := exec.LookPath("chromium"); err != nil || testing.Short() {
		t.Skip("headless Chromium integration test")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	b, err := launch(ctx, 86)
	if err != nil {
		t.Fatal(err)
	}
	defer b.cleanup()
	if err := b.start(ctx, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	frame := func() (float64, float64) {
		t.Helper()
		data, err := b.CaptureJPEG(ctx, b.tab, 70)
		if err != nil {
			t.Fatal(err)
		}
		img, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		x, y, err := clickbench.Detect(data)
		if err != nil {
			t.Fatal(err)
		}
		return float64(x*img.Width) / 1000, float64(y*img.Height) / 1000
	}
	assertGrid := func() {
		t.Helper()
		raw, err := b.Eval(ctx, b.tab, `[document.querySelectorAll("#grid button").length, document.querySelectorAll("[aria-pressed=true]").length]`)
		if err != nil || raw != "[225,1]" {
			t.Fatalf("grid = %s, %v", raw, err)
		}
	}
	click := func(x, y float64) {
		t.Helper()
		if err := b.ClickAt(ctx, b.tab, x, y); err != nil {
			t.Fatal(err)
		}
		assertGrid()
	}
	assertGrid()
	x, y := frame()
	click(1, 1)
	if u, v := frame(); x != u || y != v {
		t.Fatal("miss moved the target")
	}
	click(x, y)
	u, v := frame()
	if x == u && y == v {
		t.Fatal("hit did not move the target")
	}
	click(u, v)
	clicks, err := b.score(ctx)
	if err != nil || len(clicks) != 3 || clicks[0].Hit || !clicks[1].Hit || !clicks[2].Hit {
		t.Fatalf("score = %v, error %v", clicks, err)
	}
}

func TestLoopback(t *testing.T) {
	if _, err := exec.LookPath("chromium"); err != nil || testing.Short() {
		t.Skip("headless Chromium integration test")
	}
	for _, name := range []string{"local", "local-openai"} {
		t.Run(name, func(t *testing.T) {
			result, err := measure(t.Context(), name, 20261221, 2*time.Second, 5, 0)
			if err != nil {
				t.Fatal(err)
			}
			// Check that the full dispatcher continues after the first tool.
			// Throughput is measured by the longer benchmark, not a CI timer.
			if result.Hits < 2 || result.Hits != result.Attempts {
				t.Fatal(result)
			}
		})
	}
}
