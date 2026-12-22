package voice

import (
	"math"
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
