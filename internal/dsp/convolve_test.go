package dsp

import (
	"math"
	"math/rand"
	"testing"
)

func TestConvolveMatchesTheDirectSum(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for _, n := range [][2]int{{1, 1}, {5, 3}, {300, 4096}, {1000, 17}} {
		a := make([]float64, n[0])
		b := make([]float64, n[1])
		for i := range a {
			a[i] = rng.NormFloat64()
		}
		for i := range b {
			b[i] = rng.NormFloat64()
		}
		got := Convolve(a, b)
		if len(got) != len(a)+len(b)-1 {
			t.Fatalf("%v: length %d, want %d", n, len(got), len(a)+len(b)-1)
		}
		for k := range got {
			want := 0.0
			for i := max(0, k-len(b)+1); i <= min(k, len(a)-1); i++ {
				want += a[i] * b[k-i]
			}
			if math.Abs(got[k]-want) > 1e-9*(1+math.Abs(want)) {
				t.Fatalf("%v: y[%d] = %g, want %g", n, k, got[k], want)
			}
		}
	}
	if Convolve(nil, []float64{1}) != nil || Convolve([]float64{1}, nil) != nil {
		t.Fatal("an empty input must give an empty result")
	}
}
