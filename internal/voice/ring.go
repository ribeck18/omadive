package voice

import "sync"

// ring is a fixed-capacity sample ring buffer addressed by absolute sample
// position (number of samples written since start).
type ring struct {
	mu    sync.Mutex
	buf   []float32
	total int64 // absolute position of the next sample to be written
}

func newRing(capacity int) *ring { return &ring{buf: make([]float32, capacity)} }

// Write appends samples.
func (r *ring) Write(s []float32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.buf)
	if len(s) >= n {
		r.total += int64(len(s) - n)
		s = s[len(s)-n:]
	}
	for len(s) > 0 {
		idx := int(r.total % int64(n))
		c := copy(r.buf[idx:], s)
		s = s[c:]
		r.total += int64(c)
	}
}

// Pos returns the absolute position of the next sample to be written.
func (r *ring) Pos() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

// Slice returns a copy of [from, to), clamped to what is still buffered.
func (r *ring) Slice(from, to int64) []float32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := int64(len(r.buf))
	if to > r.total {
		to = r.total
	}
	if from < r.total-n {
		from = r.total - n
	}
	if from < 0 {
		from = 0
	}
	if to <= from {
		return nil
	}
	out := make([]float32, to-from)
	for i := range out {
		out[i] = r.buf[int((from+int64(i))%n)]
	}
	return out
}
