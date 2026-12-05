package dsp

import (
	"math"
	"math/cmplx"
	"testing"
)

// A one-pole low-pass and a zero inside the unit circle are minimum phase: the spectrum rebuilt from their magnitude
// alone must be the spectrum itself, phase included.
func TestMinimumPhaseRebuildsAMinimumPhaseFilter(t *testing.T) {
	const n = 1 << 14
	h := make([]complex128, n)
	// (1 - 0.5 z^-1) / (1 - 0.9 z^-1): zero at 0.5, pole at 0.9, both inside the unit circle.
	v := 1.0
	for i := range 400 {
		h[i] = complex(v, 0)
		v *= 0.9
	}
	for i := n - 1; i > 0; i-- {
		h[i] -= 0.5 * h[i-1]
	}
	FFT(h)
	mag := make([]float64, n/2+1)
	for k := range mag {
		mag[k] = cmplx.Abs(h[k])
	}
	got := MinimumPhase(mag, n)
	if len(got) != n {
		t.Fatalf("%d bins, want %d", len(got), n)
	}
	for _, k := range []int{1, 10, 100, 1000, n / 4, n/2 - 1} {
		if d := cmplx.Abs(got[k] - h[k]); d > 1e-6*cmplx.Abs(h[k]) {
			t.Fatalf("bin %d: %v, want %v", k, got[k], h[k])
		}
	}
	// Conjugate symmetric, so its inverse is a real impulse.
	if d := cmplx.Abs(got[n-5] - cmplx.Conj(got[5])); d > 1e-9 {
		t.Fatalf("not conjugate symmetric: %v vs %v", got[n-5], got[5])
	}
}

// The log form's phase is continuous: (1 + 0.9 z^-1)^4 dips to −1.43π below Nyquist, and does not wrap.
func TestMinimumPhaseLogIsUnwrapped(t *testing.T) {
	const n = 1 << 12
	h := make([]complex128, n)
	h[0] = 1
	for range 4 {
		for i := n - 1; i > 0; i-- {
			h[i] += 0.9 * h[i-1]
		}
	}
	FFT(h)
	mag := make([]float64, n/2+1)
	for k := range mag {
		mag[k] = cmplx.Abs(h[k])
	}
	l := MinimumPhaseLog(mag, n)
	prev, lowest := 0.0, 0.0
	for k := 1; k <= n/2; k++ {
		if d := imag(l[k]) - prev; math.Abs(d) > 0.5 {
			t.Fatalf("bin %d: phase jumps by %v", k, d)
		}
		prev = imag(l[k])
		lowest = math.Min(lowest, prev)
		if want := cmplx.Phase(h[k]); math.Abs(math.Remainder(prev-want, 2*math.Pi)) > 1e-6 {
			t.Fatalf("bin %d: %v, want %v modulo 2π", k, prev, want)
		}
	}
	if lowest > -1.2*math.Pi {
		t.Fatalf("lowest phase %v: the test wants one past −π", lowest)
	}
}

// A null is floored rather than taken to log(0).
func TestMinimumPhaseSurvivesANull(t *testing.T) {
	const n = 1024
	mag := make([]float64, n/2+1)
	for k := range mag {
		mag[k] = math.Abs(math.Cos(math.Pi * float64(k) / float64(n))) // zero at Nyquist
	}
	for k, v := range MinimumPhase(mag, n) {
		if cmplx.IsNaN(v) || cmplx.IsInf(v) {
			t.Fatalf("bin %d: %v", k, v)
		}
	}
}
