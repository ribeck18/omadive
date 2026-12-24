package grounding

import (
	"context"
	"errors"
	"image"
	"os/exec"
	"testing"
	"time"

	"github.com/ribeck18/omadive/internal/screen"
)

func TestContainsWholeWords(t *testing.T) {
	for _, c := range []struct {
		line, want string
		found      bool
	}{
		{" Showing 240 Results for your search", "results", true},
		{" (240 results)", "Results", true},
		{" Download complete.", "download  complete", true},
		{" Downloading", "Download", false},
		{" Download is complete", "Download complete", false},
		{" 99%", "100%", false},
		{" 100%", "100%", true},
	} {
		if got := containsWords(c.line, plainWords(c.want)); got != c.found {
			t.Errorf("%q in %q: %t", c.want, c.line, got)
		}
	}
	if Readable(" … ") || !Readable("OK") {
		t.Error("wrong readable text")
	}
}

func TestReaderRejectsUnusableInput(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := NewReader("Results").Find(ctx, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	for _, s := range []*screen.Shot{nil, {}, {JPEG: []byte("nope")}} {
		if found, err := NewReader("Results").Find(t.Context(), s); found || !errors.Is(err, ErrNotFound) {
			t.Fatal(found, err)
		}
	}
}

func TestReaderFindsWordsWhenTheyAppear(t *testing.T) {
	for _, bin := range []string{"magick", "tesseract"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("requires %s", bin)
		}
	}
	if err := exec.Command("magick", "-font", "Liberation-Sans", "label:test", "null:").Run(); err != nil {
		t.Skip("requires Liberation Sans")
	}
	page := func(back, front string, lines ...string) *screen.Shot {
		args := []string{"-size", "1280x800", "xc:" + back, "-font", "Liberation-Sans", "-fill", front, "-pointsize", "16"}
		for i, s := range lines {
			args = append(args, "-annotate", "+60+"+string(rune('1'+i))+"00", s)
		}
		return synthetic(t, args)
	}
	for _, c := range [][2]string{{"white", "#1f2328"}, {"#0d1117", "#e6edf3"}} {
		r := NewReader("240 results")
		for _, p := range []struct {
			shot *screen.Shot
			want bool
		}{
			{page(c[0], c[1], "Weekly plan", "Searching for a good answer"), false},
			{page(c[0], c[1], "Weekly plan", "Searching for a good answer"), false},
			{page(c[0], c[1], "Weekly plan", "Showing 240 Results for your search"), true},
			{page(c[0], c[1], "Weekly plan", "Showing 240 Results for your search"), true},
		} {
			if got, err := r.Find(t.Context(), p.shot); err != nil || got != p.want {
				t.Fatalf("on %s: %t %v, want %t", c[0], got, err, p.want)
			}
		}
		if len(r.read) == 0 {
			t.Fatal("unchanged lines are read every time")
		}
	}
	// Nothing left to read costs no recognition at all.
	blank := &screen.Shot{Pixels: image.NewRGBA(image.Rect(0, 0, 1280, 800)), Width: 1280, Height: 800}
	start := time.Now()
	if found, err := NewReader("Results").Find(t.Context(), blank); found || err != nil {
		t.Fatal(found, err)
	}
	t.Logf("blank screen in %s", time.Since(start))
}
