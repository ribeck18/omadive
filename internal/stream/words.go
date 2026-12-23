package stream

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

var numberWords = map[string]string{"zero": "0", "one": "1", "two": "2", "three": "3", "four": "4", "five": "5",
	"six": "6", "seven": "7", "eight": "8", "nine": "9", "ten": "10"}

type spokenWord struct {
	text string // without capitals or the punctuation around it
	end  int    // offset of the text after this word
}

func spokenWords(s string) []spokenWord {
	var out []spokenWord
	for at := 0; at < len(s); {
		start := strings.IndexFunc(s[at:], func(r rune) bool { return !unicode.IsSpace(r) })
		if start < 0 {
			break
		}
		start += at
		end := len(s)
		if n := strings.IndexFunc(s[start:], unicode.IsSpace); n >= 0 {
			end = start + n
		}
		w := strings.TrimRight(strings.TrimLeft(strings.ToLower(s[start:end]), "\"'“‘"), ",.!?;:…\"'”’")
		if n := numberWords[w]; n != "" {
			w = n
		}
		if w != "" {
			out = append(out, spokenWord{w, end})
		}
		at = end
	}
	return out
}

// WordsAfter returns what follows the words of said in now, and whether now
// still begins with them. Capitals and sentence punctuation around words
// don't count, because the two transcribers format independently. Anything
// inside a word does, e.g. 1.5 and 15, F1 and F12, or a dot in an address.
func WordsAfter(said, now string) (string, bool) {
	return wordsAfter(said, now, func(a, b string) bool { return a == b })
}

func wordsAfter(said, now string, same func(a, b string) bool) (string, bool) {
	a, b := spokenWords(said), spokenWords(now)
	if tail, ok := follows(a, b, now, same); ok {
		return tail, true
	}
	// One transcriber writes "five hundred", the other "500".
	return follows(joinNumbers(a), joinNumbers(b), now, same)
}

var smallNumbers = map[string]int{"eleven": 11, "twelve": 12, "thirteen": 13, "fourteen": 14, "fifteen": 15,
	"sixteen": 16, "seventeen": 17, "eighteen": 18, "nineteen": 19}

var tens = map[string]int{"twenty": 20, "thirty": 30, "forty": 40, "fifty": 50, "sixty": 60, "seventy": 70,
	"eighty": 80, "ninety": 90}

// below100 reads a number up to 99 at the start of words. It returns how many
// words that took, zero if there is none.
func below100(words []spokenWord) (n, used int) {
	if len(words) == 0 {
		return 0, 0
	}
	w := words[0].text
	if n, ok := smallNumbers[w]; ok {
		return n, 1
	}
	if n, ok := tens[w]; ok {
		if len(words) > 1 && len(words[1].text) == 1 && words[1].text >= "1" && words[1].text <= "9" {
			return n + int(words[1].text[0]-'0'), 2
		}
		return n, 1
	}
	if ten, one, ok := strings.Cut(w, "-"); ok && tens[ten] != 0 {
		if d := numberWords[one]; len(d) == 1 && d != "0" {
			return tens[ten] + int(d[0]-'0'), 1
		}
	}
	if n, err := strconv.Atoi(w); err == nil && n >= 0 && n < 100 && strconv.Itoa(n) == w {
		return n, 1
	}
	return 0, 0
}

func below1000(words []spokenWord) (n, used int) {
	n, used = below100(words)
	if used == 0 || n == 0 || used == len(words) || words[used].text != "hundred" {
		return n, used
	}
	n, used = n*100, used+1
	next := used
	if next < len(words) && words[next].text == "and" {
		next++
	}
	if rest, more := below100(words[next:]); more != 0 && rest != 0 {
		n, used = n+rest, next+more
	}
	return n, used
}

// Words that transcribers confuse or leave out, and that never decide what a
// step does. Leave out those that can, such as on, off, to and from.
var fillers = map[string]bool{"a": true, "an": true, "the": true, "of": true, "about": true, "and": true, "then": true,
	"that": true, "so": true, "please": true, "um": true, "uh": true}

func withoutFillers(words []spokenWord) []spokenWord {
	return slices.DeleteFunc(words, func(w spokenWord) bool { return fillers[w.text] })
}

var groupedNumber = regexp.MustCompile(`^\d{1,3}(?:,\d{3})+$`)

// joinNumbers writes spelled-out numbers up to the hundred thousands as digits.
func joinNumbers(words []spokenWord) []spokenWord {
	var out []spokenWord
	for i := 0; i < len(words); {
		n, used := below1000(words[i:])
		if used == 0 {
			w := words[i]
			if groupedNumber.MatchString(w.text) {
				w.text = strings.ReplaceAll(w.text, ",", "")
			}
			out = append(out, w)
			i++
			continue
		}
		if i+used < len(words) && n != 0 && words[i+used].text == "thousand" {
			n, used = n*1000, used+1
			if rest, more := below1000(words[i+used:]); more != 0 && rest != 0 {
				n, used = n+rest, used+more
			}
		}
		out = append(out, spokenWord{strconv.Itoa(n), words[i+used-1].end})
		i += used
	}
	return out
}

func follows(a, b []spokenWord, now string, same func(a, b string) bool) (string, bool) {
	if len(a) == 0 || len(a) > len(b) {
		return "", false
	}
	for i := range a {
		if !same(a[i].text, b[i].text) {
			return "", false
		}
	}
	return strings.TrimSpace(now[b[len(a)-1].end:]), true
}

// SameWords reports whether nothing was added or changed.
func SameWords(live, final string) bool {
	tail, ok := WordsAfter(live, final)
	return ok && len(spokenWords(tail)) == 0
}

// soundsLike tolerates the small disagreements between the live and final
// transcriber, such as dog and dogs. Short words and numbers must match.
func soundsLike(a, b string) bool {
	if a == b {
		return true
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	if len(a) < 3 || len(b) < 4 || len(b)-len(a) > 2 || strings.ContainsAny(a+b, "0123456789./@:_-'’") {
		return false
	}
	if strings.HasPrefix(b, a) {
		return true
	}
	if len(a) != len(b) {
		return false
	}
	diff := 0
	for i := range len(a) {
		if a[i] != b[i] {
			diff++
		}
	}
	return diff == 1
}

// An explicit change of mind, wherever it falls. A plain "actually" or "wait"
// often just adds detail, and the model hears it with the next decision anyway.
var retraction = regexp.MustCompile(`(?i)\b(?:scratch that|i meant|no,? instead|cancel that|never ?mind|forget (?:it|that)|actually,? just|(?:actually|no),? (?:no|don['’]?t|do not|stop|cancel|never))\b`)

// Spoken self-corrections that start the words added after a request: "no wait
// don't", "wait, don't", "actually, make that Down", "no, Jake", "sorry, Jake",
// "I mean Jake" or a bare "stop". They count only at the start of the new words,
// after at most a connective or two, so "and make him brave" and a literal
// "no wait for me" later in dictated text never match.
var spokenCorrection = regexp.MustCompile(`(?i)^(?:[\s,.;:!?—-]|\b(?:and|then|so|oh|um|uh|well|okay|ok|hmm)\b)*` +
	`(?:(?:actually|no|wait|oh|sorry|oops|whoops|hold on)\b[\s,.;:!?—-]*(?:(?:no|wait|actually)\b[\s,.;:!?—-]*)*` +
	`(?:no|don['’]?t|do not|stop|cancel|never|not|instead|make that|change (?:that|it)|i mean|scratch|forget)\b` +
	`|(?:no|sorry|oops|whoops)\s*,\s*\S` +
	`|i mean\b` +
	`|stop(?: (?:that|it))?[\s.!?]*$)`)

// notWord picks the word a "not X, Y" correction rejects.
var notWord = regexp.MustCompile(`(?i)^(?:[\s,.;:!?—-]|\b(?:and|then|so|no|oh|um|uh|well|okay|ok|hmm|wait)\b)*not\s+(\S+)`)

var negation = regexp.MustCompile(`(?i)\b(?:not|don['’]?t|never|cancel|stop|instead|without)\b`)

// RetractsExplicit is the strict test for text the user is dictating, which
// can contain anything: only unmistakable phrases take it back.
func RetractsExplicit(said, now string) bool {
	if tail, ok := WordsAfter(said, now); ok {
		return retraction.MatchString(tail)
	}
	return len(retraction.FindAllString(now, -1)) > len(retraction.FindAllString(said, -1)) ||
		len(negation.FindAllString(now, -1)) > len(negation.FindAllString(said, -1))
}

// Retracts reports whether now takes back something in said, rather than
// adding to it or spelling it differently. Besides the explicit phrases it
// recognizes the usual spoken corrections that open the new words, and
// "not Copper, Cobalt" when Copper was already said.
func Retracts(said, now string) bool {
	if RetractsExplicit(said, now) {
		return true
	}
	tail, ok := WordsAfter(said, now)
	if !ok {
		return false
	}
	if spokenCorrection.MatchString(tail) {
		return true
	}
	if m := notWord.FindStringSubmatch(tail); m != nil {
		rejected := spokenWords(m[1])
		for _, w := range spokenWords(said) {
			if len(rejected) > 0 && w.text == rejected[0].text {
				return true
			}
		}
	}
	return false
}

// StillAsks reports whether work started for live wording can go on now that
// more is known. Added words never stop it, nor do small disagreements between
// the transcribers. Different words do, e.g. F1 and F12.
func StillAsks(live, final string) bool {
	if Retracts(live, final) {
		return false
	}
	if _, ok := wordsAfter(live, final, soundsLike); ok {
		return true
	}
	// "a story about about 500 words" and "a story of about 500 words"
	a, b := joinNumbers(spokenWords(live)), joinNumbers(spokenWords(final))
	_, ok := follows(withoutFillers(a), withoutFillers(b), final, soundsLike)
	return ok
}
