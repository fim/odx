package dsp

import (
	"math"
	"math/cmplx"
)

// DFT is the discrete Fourier transform at any length (Bluestein's chirp-z algorithm over the radix-2 FFT), for
// signals whose length is fixed by the source, such as the unit's one-second, 48000-sample sweep period. The input is
// not modified.
func DFT(x []complex128) []complex128 { return bluestein(x, -1) }

// IDFT is the inverse of DFT, scaled so IDFT(DFT(x)) == x. The input is not modified.
func IDFT(x []complex128) []complex128 {
	out := bluestein(x, 1)
	n := complex(float64(len(x)), 0)
	for i := range out {
		out[i] /= n
	}
	return out
}

// bluestein computes sum_j x[j]·exp(sign·2πi·jk/n) by writing jk = (j² + k² − (k−j)²)/2, which turns the transform
// into a convolution that a power-of-two FFT can do.
func bluestein(x []complex128, sign float64) []complex128 {
	n := len(x)
	out := make([]complex128, n)
	if n == 0 {
		return out
	}
	if n&(n-1) == 0 { // a power of two needs no detour
		copy(out, x)
		if sign < 0 {
			FFT(out)
		} else {
			for i := range out {
				out[i] = cmplx.Conj(out[i])
			}
			FFT(out)
			for i := range out {
				out[i] = cmplx.Conj(out[i])
			}
		}
		return out
	}
	w := make([]complex128, n) // w[k] = exp(sign·πi·k²/n); k² is reduced mod 2n to keep the angle accurate
	for k := range w {
		w[k] = cmplx.Rect(1, sign*math.Pi*float64((k*k)%(2*n))/float64(n))
	}
	m := NextPow2(2*n - 1)
	a := make([]complex128, m)
	b := make([]complex128, m)
	for k := 0; k < n; k++ {
		a[k] = x[k] * w[k]
	}
	b[0] = cmplx.Conj(w[0])
	for k := 1; k < n; k++ {
		b[k] = cmplx.Conj(w[k])
		b[m-k] = b[k]
	}
	FFT(a)
	FFT(b)
	for i := range a {
		a[i] *= b[i]
	}
	IFFT(a)
	for k := range out {
		out[k] = a[k] * w[k]
	}
	return out
}
