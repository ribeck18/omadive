package agent

// actionStreamer pulls complete elements of the top-level "actions" array out
// of a tool call's arguments while they are still streaming, so each action
// can run the moment its JSON object closes instead of after the whole
// response arrives.
type actionStreamer struct {
	buf      []byte
	pos      int  // next byte to scan
	depth    int  // brace/bracket depth
	inStr    bool // inside a string
	esc      bool // previous byte was a backslash inside a string
	keyStart int  // start of the most recent depth-1 string (candidate key)
	lastKey  string
	inArr    bool // inside the depth-1 "actions" array
	elemAt   int  // start of the current element (depth 2 object), -1 if none
	emitted  int
}

func newActionStreamer() *actionStreamer { return &actionStreamer{keyStart: -1, elemAt: -1} }

// Feed appends a fragment and returns any newly completed action objects.
func (s *actionStreamer) Feed(frag string) [][]byte {
	s.buf = append(s.buf, frag...)
	var out [][]byte
	for ; s.pos < len(s.buf); s.pos++ {
		c := s.buf[s.pos]
		if s.inStr {
			switch {
			case s.esc:
				s.esc = false
			case c == '\\':
				s.esc = true
			case c == '"':
				s.inStr = false
				if s.depth == 1 && s.keyStart >= 0 {
					s.lastKey = string(s.buf[s.keyStart+1 : s.pos])
				}
			}
			continue
		}
		switch c {
		case '"':
			s.inStr = true
			if s.depth == 1 {
				s.keyStart = s.pos
			}
		case '{', '[':
			s.depth++
			if c == '[' && s.depth == 2 && s.lastKey == "actions" {
				s.inArr = true
			}
			if c == '{' && s.inArr && s.depth == 3 {
				s.elemAt = s.pos
			}
		case '}', ']':
			if c == '}' && s.inArr && s.depth == 3 && s.elemAt >= 0 {
				elem := make([]byte, s.pos+1-s.elemAt)
				copy(elem, s.buf[s.elemAt:s.pos+1])
				out = append(out, elem)
				s.emitted++
				s.elemAt = -1
			}
			if c == ']' && s.inArr && s.depth == 2 {
				s.inArr = false
			}
			s.depth--
		case ':', ',':
			if s.depth == 1 && c == ',' {
				s.lastKey = ""
			}
		}
	}
	return out
}

// Emitted is how many actions have been streamed so far.
func (s *actionStreamer) Emitted() int { return s.emitted }
