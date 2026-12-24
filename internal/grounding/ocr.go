package grounding

import (
	"bytes"
	"context"
	"image"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// An exact match of the whole label is already strong evidence, so accept
// words Tesseract is unsure about. Below this it is mostly reading noise.
const minConfidence = 30

type row struct {
	text        string
	weak        bool // a word was read with too little confidence to trust
	cut         bool // a misread shape overlaps this slot, so its text may be incomplete
	left, right int
}

// One Tesseract process suffices for a simple dialog. On a dense inbox,
// process independent batches in parallel and require all of them to finish.
// A missing batch could conceal another match. share is how many boxes justify
// another process.
func recognize(ctx context.Context, img *image.Gray, boxes []image.Rectangle, share int) ([]row, error) {
	if len(boxes) > 256 {
		return nil, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	workers := min(4, runtime.GOMAXPROCS(0), (len(boxes)+share-1)/share)
	rows := make([]row, len(boxes))
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			start, end := i*len(boxes)/workers, (i+1)*len(boxes)/workers
			errs[i] = readBatch(ctx, atlas(img, boxes[start:end]), rows[start:end])
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return rows, nil
}

func readBatch(ctx context.Context, pgm []byte, rows []row) error {
	// Only pass pixels over stdin. Keep credentials and untrusted screen text
	// out of the arguments, environment and error output.
	cmd := exec.CommandContext(ctx, "tesseract", "stdin", "stdout", "-l", "eng", "--psm", "6", "tsv")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "OMP_THREAD_LIMIT=1"}
	cmd.Stdin = bytes.NewReader(pgm)
	out, err := cmd.Output()
	if err != nil {
		return ErrUnavailable
	}
	return parseWords(out, rows)
}

// Tesseract TSV level 5 contains individual words. The y interval of each
// word must fit entirely within one atlas slot. Icons and borders are often
// misread as one tall character across several slots. Distrust only the slots
// it touches rather than discarding every label on the screen.
func parseWords(tsv []byte, rows []row) error {
	for line := range strings.Lines(string(tsv)) {
		fields := strings.SplitN(strings.TrimSpace(line), "\t", 12)
		if fields[0] != "5" {
			continue
		}
		if len(fields) != 12 {
			return ErrNotFound
		}
		x, ex := strconv.Atoi(fields[6])
		y, ey := strconv.Atoi(fields[7])
		w, ew := strconv.Atoi(fields[8])
		h, eh := strconv.Atoi(fields[9])
		conf, ec := strconv.ParseFloat(fields[10], 64)
		if ex != nil || ey != nil || ew != nil || eh != nil || ec != nil || x < 0 || w <= 0 ||
			y < 0 || h <= 0 || y >= len(rows)*slot {
			return ErrNotFound
		}
		if first, last := y/slot, (y+h-1)/slot; first != last {
			for i := first; i <= min(last, len(rows)-1); i++ {
				rows[i].cut = true
			}
			continue
		}
		r := &rows[y/slot]
		if r.text == "" {
			r.left = x
		}
		r.left, r.right = min(r.left, x), max(r.right, x+w)
		r.text += " " + fields[11]
		r.weak = r.weak || !(conf >= minConfidence && conf <= 100)
	}
	return nil
}

// Require an exact match across every recognized word in a slot, so e.g.
// "Send later" cannot match "Send". Even a weak duplicate is ambiguous.
func match(rows []row, boxes []image.Rectangle, label string) (image.Rectangle, error) {
	found := -1
	for i, r := range rows {
		if normalize(r.text) == label {
			if found != -1 {
				return image.Rectangle{}, ErrAmbiguous
			}
			found = i
		}
	}
	if found == -1 || rows[found].weak || rows[found].cut {
		return image.Rectangle{}, ErrNotFound
	}
	// If OCR omitted part of a line, even an exact match is unsafe.
	if (rows[found].right-rows[found].left)*4 < labelWidth(boxes[found])*3 {
		return image.Rectangle{}, ErrNotFound
	}
	return boxes[found], nil
}
