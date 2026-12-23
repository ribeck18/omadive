package grounding

import (
	"context"
	"hash/maphash"
	"image"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ribeck18/omadive/internal/screen"
)

// Reader looks for the same words on a series of captures. Unlike Locate it
// accepts them inside a longer line and anywhere they appear, because nothing
// is going to be pressed. Lines it has already read are skipped, so only the
// first look at a busy screen is slow. Not safe for concurrent use.
type Reader struct {
	want  string
	runes int
	seed  maphash.Seed
	read  map[uint64]bool
}

func NewReader(text string) *Reader {
	want := plainWords(text)
	return &Reader{want: want, runes: utf8.RuneCountInString(want), seed: maphash.MakeSeed(), read: map[uint64]bool{}}
}

// Lines recognized in one go. Progress is kept between them, so a screen that
// takes longer than one lookup may is still read completely in the end.
const readBatchLines = 64

// Find reports whether the words can be read on the shot.
func (r *Reader) Find(ctx context.Context, shot *screen.Shot) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if shot == nil || r.want == "" {
		return false, ErrNotFound
	}
	gray := luminance(shot)
	if gray == nil {
		return false, ErrNotFound
	}
	if len(r.read) > 1<<14 {
		clear(r.read) // an animation can produce new shapes forever
	}
	var boxes []image.Rectangle
	var keys []uint64
	fresh := map[uint64]bool{}
	for _, b := range textLines(gray, 8192) {
		// Allow narrow glyphs. A line can be longer than the words.
		if b.Dx()*5 < r.runes*b.Dy() {
			continue
		}
		b = b.Inset(-1)
		key := r.key(gray, b)
		if r.read[key] || fresh[key] {
			continue
		}
		fresh[key] = true
		boxes, keys = append(boxes, b), append(keys, key)
	}
	for start := 0; start < len(boxes); start += readBatchLines {
		end := min(start+readBatchLines, len(boxes))
		rows, err := recognize(ctx, gray, boxes[start:end], readBatchLines/4)
		if err != nil {
			return false, err
		}
		for i, row := range rows {
			if containsWords(row.text, r.want) {
				return true, nil
			}
			if !row.cut { // a misread neighbor may have hidden some of its text
				r.read[keys[start+i]] = true
			}
		}
	}
	return false, nil
}

func (r *Reader) key(img *image.Gray, b image.Rectangle) uint64 {
	var h maphash.Hash
	h.SetSeed(r.seed)
	h.WriteByte(byte(b.Dx()))
	h.WriteByte(byte(b.Dx() >> 8))
	for y := b.Min.Y; y < b.Max.Y; y++ {
		start := y*img.Stride + b.Min.X
		h.Write(img.Pix[start : start+b.Dx()])
	}
	return h.Sum64()
}

// plainWords drops case and the punctuation around words, so "Results" is
// found in "(240 results)".
func plainWords(s string) string {
	words := strings.Fields(strings.ToLower(s))
	for i, w := range words {
		words[i] = strings.TrimFunc(w, func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsNumber(c) })
	}
	return strings.Join(slices.DeleteFunc(words, func(w string) bool { return w == "" }), " ")
}

// containsWords only matches whole words, so "Download" doesn't match
// "Downloading".
func containsWords(text, want string) bool {
	return strings.Contains(" "+plainWords(text)+" ", " "+want+" ")
}

// Readable reports whether text has anything a Reader could look for.
func Readable(text string) bool { return plainWords(text) != "" }
