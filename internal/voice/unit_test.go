package voice

import (
	"math"
	"strings"
	"testing"
)

func TestRing(t *testing.T) {
	r := newRing(10)
	mk := func(a, b int) []float32 {
		var s []float32
		for i := a; i < b; i++ {
			s = append(s, float32(i))
		}
		return s
	}
	r.Write(mk(0, 4))
	if r.Pos() != 4 {
		t.Fatal(r.Pos())
	}
	got := r.Slice(1, 3)
	if len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatal(got)
	}
	r.Write(mk(4, 15)) // wraps; keeps 5..14
	if r.Pos() != 15 {
		t.Fatal(r.Pos())
	}
	got = r.Slice(0, 100) // clamped to [5,15)
	if len(got) != 10 || got[0] != 5 || got[9] != 14 {
		t.Fatal(got)
	}
	r.Write(mk(100, 125)) // larger than capacity
	got = r.Slice(r.Pos()-3, r.Pos())
	if len(got) != 3 || got[2] != 124 {
		t.Fatal(got)
	}
	if r.Slice(50, 40) != nil {
		t.Fatal("expected nil")
	}
}

func TestStripWake(t *testing.T) {
	cases := []struct{ in, out string }{
		{"Benson, open YouTube.", "open YouTube."},
		{"benson open youtube", "open youtube"},
		{"Hey Benson, what's the weather?", "what's the weather?"},
		{"Ben son: close this window", "close this window"},
		{"Bensen. Open Firefox", "Open Firefox"},
		{"Benson", ""},
		{"Benson!", ""},
		{"open YouTube", "open YouTube"},
		{"Um, so Benson, go home", "go home"},
		{"the weather in Bensonhurst", "the weather in Bensonhurst"},
	}
	for _, c := range cases {
		if got := StripWake(c.in, "benson"); got != c.out {
			t.Errorf("StripWake(%q) = %q, want %q", c.in, got, c.out)
		}
	}
	if s, ok := StripWakeStrict("Venson, open mail", "benson"); !ok || s != "open mail" {
		t.Errorf("fuzzy: %q %v", s, ok)
	}
	if _, ok := StripWakeStrict("open mail and send it", "benson"); ok {
		t.Error("should not match")
	}
}

func TestStripWakeOmadive(t *testing.T) {
	cases := []struct{ in, out string }{
		{"Omadive, open YouTube.", "open YouTube."},
		{"omadive open youtube", "open youtube"},
		{"Hey Omadive, what's the weather?", "what's the weather?"},
		{"Oma dive, close this window", "close this window"},
		{"Oma-dive. Open Firefox", "Open Firefox"},
		{"Oma  dive go home", "go home"},
		{"Ohma dive, mute", "mute"},
		{"Omadive", ""},
		{"Omadive!", ""},
		{"open YouTube", "open YouTube"},
		{"Um, so Omadive, go home", "go home"},
	}
	for _, c := range cases {
		got, ok := StripWakeStrict(c.in, "omadive")
		if got != c.out || ok != (c.in != "open YouTube") {
			t.Errorf("StripWakeStrict(%q) = %q, %v; want %q", c.in, got, ok, c.out)
		}
	}
	for _, s := range []string{"Omadyve, open mail", "Omedive, open mail", "Amadive, open mail"} {
		if got, ok := StripWakeStrict(s, "omadive"); !ok || got != "open mail" {
			t.Errorf("fuzzy %q: %q %v", s, got, ok)
		}
	}
	for _, s := range []string{"open mail and send it", "we made it home", "take my dive gear", "Oh my, dive in"} {
		if _, ok := StripWakeStrict(s, "omadive"); ok {
			t.Errorf("%q should not match", s)
		}
	}
}

func TestKeywordLinesOmadive(t *testing.T) {
	// Pieces from the gigaspeech KWS model's tokens.txt.
	vocab := map[string]bool{}
	for _, p := range strings.Fields("▁O ▁OH MA M DI VE ▁DI") {
		vocab[p] = true
	}
	got := KeywordLines("omadive", vocab, 1, 0.1)
	want := []string{
		"▁O MA DI VE :1 #0.1 @OMADIVE",
		"▁O MA ▁DI VE :1 #0.1 @OMADIVE",
		"▁O M MA ▁DI VE :1 #0.1 @OMADIVE",
		"▁OH MA ▁DI VE :1 #0.1 @OMADIVE",
		"▁OH MA DI VE :1 #0.1 @OMADIVE",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestKeywordLines(t *testing.T) {
	vocab := map[string]bool{}
	for _, p := range strings.Fields("▁BE N S ON EN ▁SO ▁B ▁BEN") {
		vocab[p] = true
	}
	lines := KeywordLines("benson", vocab, 2, 0.25)
	want := map[string]bool{
		"▁BEN S ON :2 #0.25 @BENSON":  true, // greedy (▁BEN in this toy vocab)
		"▁BEN S EN :2 #0.25 @BENSON":  true,
		"▁BEN ▁SO N :2 #0.25 @BENSON": true,
	}
	for _, l := range lines {
		if !want[l] {
			t.Errorf("unexpected line %q", l)
		}
		delete(want, l)
	}
	for l := range want {
		t.Errorf("missing line %q (got %q)", l, lines)
	}
	// Real vocab behaviour: sentencepiece gives ▁BE N S ON.
	v2 := map[string]bool{}
	for _, p := range strings.Fields("▁BE N S ON EN ▁SO ▁B") {
		v2[p] = true
	}
	lines = KeywordLines("benson", v2, 2, 0.25)
	if len(lines) == 0 || lines[0] != "▁BE N S ON :2 #0.25 @BENSON" {
		t.Errorf("got %q", lines)
	}
	if KeywordLines("zzz", map[string]bool{"A": true}, 1, 0.1) != nil {
		t.Error("untokenizable should be nil")
	}
}

func TestLevel(t *testing.T) {
	if levelFromRMS(0) != 0 || levelFromRMS(1e-5) != 0 {
		t.Error("silence should be 0")
	}
	if levelFromRMS(1) != 1 {
		t.Error("full scale should be 1")
	}
	mid := levelFromRMS(0.01) // -40 dBFS
	if math.Abs(mid-0.4) > 1e-9 {
		t.Errorf("-40 dBFS = %v", mid)
	}
	s := make([]float32, 100)
	for i := range s {
		s[i] = 0.5
	}
	if math.Abs(rmsOf(s)-0.5) > 1e-6 {
		t.Error("rms")
	}
	if rmsOf(nil) != 0 {
		t.Error("rms nil")
	}
}

func TestStripWakeStrictSplitWord(t *testing.T) {
	for _, c := range []struct {
		in, want string
		ok       bool
	}{
		{"Hey Oma dive, open Gmail", "open Gmail", true},
		{"Omma Dive open the browser", "open the browser", true},
		{"Oh my, dive into this", "Oh my, dive into this", false},
		{"open my email", "open my email", false},
	} {
		got, ok := StripWakeStrict(c.in, "omadive")
		if ok != c.ok || got != c.want {
			t.Errorf("%q: got %q %v, want %q %v", c.in, got, ok, c.want, c.ok)
		}
	}
}
