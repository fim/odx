package dsp

import (
	"math"
	"math/cmplx"
	"math/rand"
	"testing"
)

func naiveDFT(x []complex128) []complex128 {
	n := len(x)
	out := make([]complex128, n)
	for k := range out {
		for j, v := range x {
			out[k] += v * cmplx.Rect(1, -2*math.Pi*float64(j*k%n)/float64(n))
		}
	}
	return out
}

func TestDFTMatchesTheDefinitionAtAnyLength(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for _, n := range []int{1, 2, 3, 7, 12, 100, 375, 1000} {
		x := make([]complex128, n)
		for i := range x {
			x[i] = complex(rng.NormFloat64(), rng.NormFloat64())
		}
		want := naiveDFT(x)
		got := DFT(x)
		for k := range want {
			if cmplx.Abs(got[k]-want[k]) > 1e-9*float64(n) {
				t.Fatalf("n=%d bin %d: got %v want %v", n, k, got[k], want[k])
			}
		}
		back := IDFT(got)
		for i := range x {
			if cmplx.Abs(back[i]-x[i]) > 1e-9 {
				t.Fatalf("n=%d: IDFT(DFT(x))[%d] = %v, want %v", n, i, back[i], x[i])
			}
		}
	}
}

func TestDFTLeavesItsInputAlone(t *testing.T) {
	x := []complex128{1, 2, 3}
	DFT(x)
	IDFT(x)
	if x[0] != 1 || x[1] != 2 || x[2] != 3 {
		t.Fatalf("input changed: %v", x)
	}
}
