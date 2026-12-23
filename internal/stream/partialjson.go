package stream

import (
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// textField decodes the string value of the top-level "text" member while
// its JSON object is still arriving. Deltas may split anywhere, including
// inside an escape or between the halves of a surrogate pair. It does not
// validate. The complete arguments are parsed again when they are done.
type textField struct {
	depth     int
	expectKey bool
	match     bool // the last top-level key was "text"

	inString, key, target bool
	name                  strings.Builder
	esc                   []byte
	high                  rune // first half of a surrogate pair
}

// feed returns the text decoded from the next piece of the object.
func (f *textField) feed(delta string) string {
	var out strings.Builder
	dst := func() *strings.Builder {
		switch {
		case f.key:
			return &f.name
		case f.target:
			return &out
		}
		return nil
	}
	flush := func() {
		if f.high != 0 {
			f.high = 0
			if b := dst(); b != nil {
				b.WriteRune(utf8.RuneError)
			}
		}
	}
	for i := range len(delta) {
		c := delta[i]
		if !f.inString {
			switch c {
			case '"':
				f.inString = true
				f.key = f.depth == 1 && f.expectKey
				f.target = f.depth == 1 && !f.key && f.match
				f.name.Reset()
			case '{', '[':
				f.depth++
				f.expectKey = f.depth == 1 && c == '{'
			case '}', ']':
				f.depth--
			case ':':
				if f.depth == 1 {
					f.expectKey = false
				}
			case ',':
				if f.depth == 1 {
					f.expectKey, f.match = true, false
				}
			}
			continue
		}
		if len(f.esc) == 0 {
			switch c {
			case '\\':
				f.esc = append(f.esc, c)
			case '"':
				flush()
				f.inString = false
				f.match = f.key && f.name.String() == "text"
			default:
				flush()
				if b := dst(); b != nil {
					b.WriteByte(c)
				}
			}
			continue
		}
		f.esc = append(f.esc, c)
		r := rune(c)
		if f.esc[1] == 'u' {
			if len(f.esc) < 6 {
				continue
			}
			n, _ := strconv.ParseUint(string(f.esc[2:]), 16, 16)
			r = rune(n)
		} else {
			switch c {
			case 'n':
				r = '\n'
			case 't':
				r = '\t'
			case 'r':
				r = '\r'
			case 'b':
				r = '\b'
			case 'f':
				r = '\f'
			}
		}
		f.esc = f.esc[:0]
		if f.high != 0 {
			if pair := utf16.DecodeRune(f.high, r); pair != utf8.RuneError {
				f.high, r = 0, pair
			} else {
				flush()
			}
		}
		if r >= 0xD800 && r < 0xDC00 {
			f.high = r
			continue
		}
		if b := dst(); b != nil {
			b.WriteRune(r) // a lone second half becomes U+FFFD
		}
	}
	return out.String()
}
