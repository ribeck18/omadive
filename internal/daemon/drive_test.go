package daemon

import (
	"testing"

	"github.com/ribeck18/omadive/internal/hypr"
)

func TestNearWarpTarget(t *testing.T) {
	w := &hypr.Window{At: [2]int{100, 50}, Size: [2]int{801, 600}}         // middle 500.5, 350
	m := &hypr.Monitor{X: 1920, Y: 0, Width: 3840, Height: 2160, Scale: 2} // middle 2880, 540
	tests := []struct {
		x, y float64
		w    *hypr.Window
		m    *hypr.Monitor
		want bool
	}{
		{500, 350, w, m, true},  // warped to the focused window
		{501, 352, w, m, true},  // rounding
		{520, 350, w, m, false}, // a hand on the mouse
		{2880, 540, w, m, true}, // empty workspace: monitor middle
		{2880, 540, nil, m, true},
		{500, 350, nil, nil, false},
		{0, 0, &hypr.Window{}, nil, false}, // no size: not a target
	}
	for _, tt := range tests {
		if got := nearWarpTarget(tt.x, tt.y, tt.w, tt.m); got != tt.want {
			t.Errorf("nearWarpTarget(%v,%v) = %v, want %v", tt.x, tt.y, got, tt.want)
		}
	}
}
