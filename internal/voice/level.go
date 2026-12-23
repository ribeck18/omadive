package voice

import "math"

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
