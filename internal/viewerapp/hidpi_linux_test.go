package viewerapp

import "testing"

func TestMixesFractionalScale(t *testing.T) {
	for _, c := range []struct {
		scales []float64
		want   bool
	}{
		{nil, false},
		{[]float64{1}, false},
		{[]float64{1.3333334}, false},
		{[]float64{1, 2}, false},        // whole scales use buffer scale, no viewport
		{[]float64{1.25, 1.5}, false},   // the viewport stays, only resized
		{[]float64{1.3333334, 1}, true}, // laptop at 133% and a monitor at 100%
		{[]float64{2, 1.5}, true},
		{[]float64{1.0000001, 1.3333334}, true},
	} {
		if got := mixesFractionalScale(c.scales); got != c.want {
			t.Errorf("mixesFractionalScale(%v) = %v, want %v", c.scales, got, c.want)
		}
	}
}
