package grounding

import (
	"fmt"
	"image"
	"slices"
	"strings"
)

// Locate connected runs of high-contrast edges. Close small horizontal gaps
// between letters and neighboring words but leave surrounding borders alone.
func candidates(img *image.Gray, n int) []image.Rectangle {
	return labelSized(textLines(img, 1536), n)
}

// textLines returns nothing if there are more than limit separate shapes.
func textLines(img *image.Gray, limit int) []image.Rectangle {
	w, h := img.Rect.Dx(), img.Rect.Dy()
	mask := make([]byte, w*h)
	for y := 1; y < h-1; y++ {
		last := -8
		p := img.Pix[y*img.Stride:]
		for x := 1; x < w-1; x++ {
			if d := int(p[x]) - int(p[x+1]); d > -42 && d < 42 {
				if v := int(p[x]) - int(p[x+img.Stride]); v > -42 && v < 42 {
					continue
				}
			}
			if x-last > 6 {
				last = x - 1
			}
			for last < x {
				last++
				mask[y*w+last] = 1
			}
		}
	}
	var boxes []image.Rectangle
	var queue, next []int
	deltas := [...]int{-1, 1, -w - 1, -w, -w + 1, w - 1, w, w + 1}
	for idx, marked := range mask {
		if marked == 0 {
			continue
		}
		mask[idx] = 0
		queue = append(queue[:0], idx)
		x, y := idx%w, idx/w
		b := image.Rect(x, y, x+1, y+1)
		// Keep only the current and next frontier, even on a dense photo.
		size := 0
		for len(queue) > 0 {
			size += len(queue)
			for _, i := range queue {
				x, y := i%w, i/w
				b.Min.X = min(x, b.Min.X)
				b.Min.Y = min(y, b.Min.Y)
				b.Max.X = max(x+1, b.Max.X)
				b.Max.Y = max(y+1, b.Max.Y)
				for _, delta := range deltas {
					if mask[i+delta] != 0 {
						mask[i+delta] = 0
						next = append(next, i+delta)
					}
				}
			}
			queue, next = next, queue[:0]
		}
		if b.Dy() < 4 || b.Dy() > 52 || size*5 < b.Dx()*b.Dy() {
			continue
		}
		boxes = append(boxes, b)
		if len(boxes) > limit {
			// Never silently truncate the search and miss duplicate labels.
			return nil
		}
	}
	return joinWords(boxes)
}

func joinWords(boxes []image.Rectangle) []image.Rectangle {
	// At larger font sizes a space can exceed the fixed six-pixel gap
	// above. Join words on the same baseline before filtering by length,
	// so "Send later" cannot turn into an isolated "Send".
	slices.SortFunc(boxes, func(a, b image.Rectangle) int { return a.Min.X - b.Min.X })
	rows := boxes[:0]
next:
	for _, b := range boxes {
		for i, a := range rows {
			gap := b.Min.X - a.Max.X
			h := min(a.Dy(), b.Dy())
			overlap := min(a.Max.Y, b.Max.Y) - max(a.Min.Y, b.Min.Y)
			if gap >= 0 && gap*3 <= 2*h && overlap*3 >= 2*max(a.Dy(), b.Dy()) {
				rows[i] = a.Union(b)
				continue next
			}
		}
		rows = append(rows, b)
	}
	return rows
}

func labelSized(rows []image.Rectangle, n int) []image.Rectangle {
	out := rows[:0]
	for _, b := range rows {
		// Allow narrow glyphs and up to one extra character of padding.
		// Long unrelated phrases dominate recognition time in a busy inbox.
		if b.Dx()*5 >= n*b.Dy() && b.Dx() <= (n+1)*b.Dy() {
			out = append(out, b.Inset(-1))
		}
	}
	return out
}

// Repeated inbox rows often contain identical crops. Read each only once
// but preserve multiplicity so the same label still counts as ambiguous.
func distinct(img *image.Gray, boxes []image.Rectangle) ([]image.Rectangle, map[image.Rectangle]bool) {
	seen := make(map[string]image.Rectangle, len(boxes))
	duplicates := make(map[image.Rectangle]bool)
	out := boxes[:0]
	for _, b := range boxes {
		var key strings.Builder
		key.Grow(b.Dx()*b.Dy() + 4)
		key.WriteRune(rune(b.Dx()))
		for y := b.Min.Y; y < b.Max.Y; y++ {
			start := y*img.Stride + b.Min.X
			key.Write(img.Pix[start : start+b.Dx()])
		}
		if prev, ok := seen[key.String()]; ok {
			duplicates[prev] = true
			continue
		}
		seen[key.String()] = b
		out = append(out, b)
	}
	return out, duplicates
}

// Group probable text fragments and normalize them to black text on white.
// Feeding a single compact page makes small or inverted labels readable and
// avoids OCR over unrelated graphics and long blocks of text.
const (
	slot       = 58
	textHeight = 36
)

func labelWidth(b image.Rectangle) int {
	return textHeight * b.Dx() / b.Dy()
}

func atlas(img *image.Gray, boxes []image.Rectangle) []byte {
	width := 0
	for _, b := range boxes {
		width = max(width, labelWidth(b)+24)
	}
	height := slot * len(boxes)
	header := fmt.Sprintf("P5\n%d %d\n255\n", width, height)
	pgm := make([]byte, len(header)+width*height)
	copy(pgm, header)
	pixels := pgm[len(header):]
	for i := range pixels {
		pixels[i] = 255
	}
	for i, b := range boxes {
		drawLabel(img, b, pixels[(slot*i+(slot-textHeight)/2)*width+12:], width)
	}
	return pgm
}

// Stretch each label independently, using the border brightness to infer
// polarity. Bilinear interpolation keeps thin strokes on downscaled captures.
func drawLabel(img *image.Gray, b image.Rectangle, dst []byte, stride int) {
	w := labelWidth(b)
	low, high, border := 255, 0, 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			p := int(img.Pix[y*img.Stride+x])
			low = min(low, p)
			high = max(high, p)
			if y == b.Min.Y || y == b.Max.Y-1 {
				border += p
			}
		}
	}
	dark := border < (low+high)*b.Dx()
	// Use 8 fractional bits. Clamp just inside the final pixel so both
	// neighbors of the interpolated sample remain in bounds.
	xMax, yMax := (b.Dx()-1)*256, (b.Dy()-1)*256
	for y := range textHeight {
		yy := min(y*yMax/(textHeight-1), yMax-1)
		fy := yy % 256
		p := img.Pix[(b.Min.Y+yy/256)*img.Stride+b.Min.X:]
		for x := range w {
			xx := min(x*xMax/(w-1), xMax-1)
			fx := xx % 256
			k := xx / 256
			top := int(p[k])*(256-fx) + int(p[k+1])*fx
			k += img.Stride
			bottom := int(p[k])*(256-fx) + int(p[k+1])*fx
			lum := (top*(256-fy) + bottom*fy) >> 16
			v := 255 * (lum - low) / max(1, high-low)
			if dark {
				v = 255 - v
			}
			dst[y*stride+x] = byte(v)
		}
	}
}
