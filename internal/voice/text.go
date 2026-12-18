package voice

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// levelFromRMS maps an RMS amplitude (full scale 1.0) to 0..1 on a dB scale
// (-60 dBFS -> 0, -10 dBFS -> 1).
func levelFromRMS(rms float64) float64 {
	if rms <= 1e-6 {
		return 0
	}
	db := 20 * math.Log10(rms)
	v := (db + 60) / 50
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func rmsOf(s []float32) float64 {
	if len(s) == 0 {
		return 0
	}
	var sum float64
	for _, v := range s {
		sum += float64(v) * float64(v)
	}
	return math.Sqrt(sum / float64(len(s)))
}

// knownVariants lists, per wake word, the spellings an ASR model may produce
// for it, the word itself first. A space means two spoken words (it also
// matches a hyphen). The keyword spotter gets a line for each non-plural one.
var knownVariants = map[string][]string{
	// "oma-dive": OH-muh-dive.
	"omadive": {"omadive", "oma dive", "omma dive", "ohma dive", "ohmadive", "omadives"},
	"benson":  {"benson", "bensen", "ben son", "benzon", "bensons"},
}

// wakeVariants returns spellings an ASR model may produce for the wake word.
func wakeVariants(word string) []string {
	w := strings.ToLower(strings.TrimSpace(word))
	if w == "" {
		return nil
	}
	if vs, ok := knownVariants[w]; ok {
		return vs
	}
	return []string{w}
}

func wakeRegexp(word string) *regexp.Regexp {
	vs := wakeVariants(word)
	if len(vs) == 0 {
		return nil
	}
	parts := make([]string, len(vs))
	for i, v := range vs {
		parts[i] = strings.ReplaceAll(regexp.QuoteMeta(v), " ", `[\s-]+`)
	}
	// Optional greeting, then the wake word within the first few words.
	return regexp.MustCompile(`(?i)^(?:\W*\b\w+\b){0,2}?\W*\b(?:` + strings.Join(parts, "|") + `)\b[\s,.:;!?\-]*`)
}

// StripWake removes the wake word (and anything spoken before it within the
// first three words, e.g. "hey") plus following punctuation from text.
// If the wake word is not found the text is returned trimmed.
func StripWake(text, wakeWord string) string {
	text = strings.TrimSpace(text)
	re := wakeRegexp(wakeWord)
	if re != nil {
		if loc := re.FindStringIndex(text); loc != nil {
			text = text[loc[1]:]
		}
	}
	return strings.TrimLeftFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || r == ',' || r == '.' || r == ';' || r == ':' || r == '-'
	})
}

// bpePieces tokenizes word (upper-cased, with the sentencepiece "▁" prefix)
// into vocab pieces by greedy longest match. Returns nil if impossible.
func bpePieces(word string, vocab map[string]bool) []string {
	rs := []rune("▁" + strings.ToUpper(word))
	var out []string
	for i := 0; i < len(rs); {
		found := false
		for j := len(rs); j > i; j-- {
			if p := string(rs[i:j]); vocab[p] {
				out = append(out, p)
				i = j
				found = true
				break
			}
		}
		if !found {
			return nil
		}
	}
	return out
}

// KeywordLines derives keyword-spotter lines for word given the model's
// vocabulary: the greedy longest-match tokenization of the word and of each
// plausible alternative spelling (see wakeVariants), de-duplicated.
func KeywordLines(word string, vocab map[string]bool, boost, threshold float32) []string {
	label := strings.ToUpper(strings.TrimSpace(word))
	if label == "" {
		return nil
	}
	seen := map[string]bool{}
	var lines []string
	for i, v := range wakeVariants(word) {
		if i > 0 && strings.HasSuffix(v, "s") {
			continue // plural: a strict superset of the keyword anyway
		}
		p := bpePieces(strings.ReplaceAll(v, " ", ""), vocab)
		if v != strings.ReplaceAll(v, " ", "") {
			// "ben son" is spoken as two words: second word gets its own boundary.
			parts := strings.Fields(v)
			p = nil
			for _, w := range parts {
				pp := bpePieces(w, vocab)
				if pp == nil {
					p = nil
					break
				}
				p = append(p, pp...)
			}
		}
		if p == nil {
			continue
		}
		k := strings.Join(p, " ")
		if seen[k] {
			continue
		}
		seen[k] = true
		lines = append(lines, formatKW(k, label, boost, threshold))
	}
	return lines
}

func formatKW(tokens, label string, boost, threshold float32) string {
	return tokens + " :" + ftoa(boost) + " #" + ftoa(threshold) + " @" + label
}

func ftoa(f float32) string {
	return strings.TrimRight(strings.TrimRight(strconv.FormatFloat(float64(f), 'f', 3, 32), "0"), ".")
}

func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			c := 1
			if ra[i-1] == rb[j-1] {
				c = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+c)
		}
		prev = cur
	}
	return prev[len(rb)]
}

// StripWakeStrict is like StripWake but also reports whether the wake word
// was found: exactly (known spellings) or fuzzily (edit distance <= 2 on one
// of the first three words, e.g. "Venson", "Benzin").
func StripWakeStrict(text, wakeWord string) (string, bool) {
	text = strings.TrimSpace(text)
	if re := wakeRegexp(wakeWord); re != nil {
		if loc := re.FindStringIndex(text); loc != nil {
			return StripWake(text, wakeWord), true
		}
	}
	w := strings.ToLower(strings.TrimSpace(wakeWord))
	if len(w) < 5 {
		return text, false
	}
	idx := wordSpans(text)
	rest := func(end int) string {
		return strings.TrimLeftFunc(text[end:], func(r rune) bool {
			return unicode.IsSpace(r) || strings.ContainsRune(",.;:!?-", r)
		})
	}
	for i, sp := range idx {
		if i >= 3 {
			break
		}
		word := strings.ToLower(text[sp[0]:sp[1]])
		if levenshtein(word, w) <= 2 {
			return rest(sp[1]), true
		}
		// The wake word heard as two words: "Oma dive", "Omma Dive".
		if i+1 < len(idx) {
			next := strings.ToLower(text[idx[i+1][0]:idx[i+1][1]])
			gap := strings.TrimSpace(text[sp[1]:idx[i+1][0]])
			if gap == "" && len(word) >= 2 && len(next) >= 2 && levenshtein(word+next, w) <= 1 {
				return rest(idx[i+1][1]), true
			}
		}
	}
	return text, false
}

func wordSpans(s string) [][2]int {
	var out [][2]int
	start := -1
	for i, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '\'' {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			out = append(out, [2]int{start, i})
			start = -1
		}
	}
	if start >= 0 {
		out = append(out, [2]int{start, len(s)})
	}
	return out
}
