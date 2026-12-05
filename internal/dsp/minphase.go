package dsp

import (
	"math"
	"math/cmplx"
)

// minPhaseFloor bounds how far below the largest magnitude a bin may fall before the log is taken, so a null costs
// a deep dip instead of log(0).
const minPhaseFloor = 1e-6 // −120 dB

// MinimumPhase is the n-point spectrum (n a power of two) of the minimum-phase filter with magnitude mag (bins
// 0..n/2, bin k at k/n of the sample rate), by the folded real cepstrum (Oppenheim & Schafer §5.6): the log magnitude's
// inverse transform is folded onto positive quefrencies and transformed back, giving log|H| + j·arg H. The result is
// conjugate symmetric. Cepstral aliasing is small when n is several times the length of the system's impulse.
func MinimumPhase(mag []float64, n int) []complex128 {
	c := MinimumPhaseLog(mag, n)
	for i := range c {
		c[i] = cmplx.Exp(c[i])
	}
	return c
}

// MinimumPhaseLog is MinimumPhase's log spectrum: bin k is log|H_k| + j·φ_k, the phase continuous (never wrapped to
// ±π), since it comes out of the cepstrum as a sum rather than an angle.
func MinimumPhaseLog(mag []float64, n int) []complex128 {
	peak := 0.0
	for _, v := range mag {
		peak = math.Max(peak, v)
	}
	floor := math.Max(peak*minPhaseFloor, 1e-300)
	c := make([]complex128, n)
	for k := 0; k <= n/2; k++ {
		c[k] = complex(math.Log(math.Max(mag[k], floor)), 0)
		if k > 0 && k < n/2 {
			c[n-k] = c[k]
		}
	}
	IFFT(c) // real, even cepstrum
	for i := 1; i < n/2; i++ {
		c[i] *= 2
	}
	for i := n/2 + 1; i < n; i++ {
		c[i] = 0
	}
	FFT(c)
	return c
}
