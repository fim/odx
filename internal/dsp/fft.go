// Package dsp holds the signal-processing primitives shared by the FIR checks and the measurement analysis.
package dsp

import (
	"math"
	"math/cmplx"
)

// FFT is an in-place iterative radix-2 FFT; len(a) must be a power of two.
func FFT(a []complex128) {
	n := len(a)
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j |= bit
		if i < j {
			a[i], a[j] = a[j], a[i]
		}
	}
	for size := 2; size <= n; size <<= 1 {
		w := cmplx.Exp(complex(0, -2*math.Pi/float64(size)))
		for start := 0; start < n; start += size {
			t := complex(1, 0)
			for k := 0; k < size/2; k++ {
				u, v := a[start+k], a[start+k+size/2]*t
				a[start+k], a[start+k+size/2] = u+v, u-v
				t *= w
			}
		}
	}
}

// NextPow2 is the smallest power of two that is at least n (and at least 1).
func NextPow2(n int) int {
	p := 1
	for p < n {
		p <<= 1
	}
	return p
}

// IFFT is the in-place inverse of FFT, scaled so IFFT(FFT(a)) == a.
func IFFT(a []complex128) {
	for i := range a {
		a[i] = cmplx.Conj(a[i])
	}
	FFT(a)
	n := complex(float64(len(a)), 0)
	for i := range a {
		a[i] = cmplx.Conj(a[i]) / n
	}
}

// SmoothOctavesDB averages power over a window of the given width in octaves around each FFT bin (bin 0 is DC,
// bin i is i × the bin spacing) and returns dB. The running sum keeps the pass linear in the bin count.
func SmoothOctavesDB(power []float64, octaves float64) []float64 {
	n := len(power)
	out := make([]float64, n)
	if n < 2 {
		return out
	}
	lo, hi := math.Pow(2, -octaves/2), math.Pow(2, octaves/2)
	sum := 0.0
	a, b := 1, 1 // [a, b) is the summed range; DC is never part of it
	for i := 1; i < n; i++ {
		na, nb := int(math.Floor(float64(i)*lo)), int(math.Ceil(float64(i)*hi))+1
		na, nb = max(na, 1), min(nb, n)
		for ; b < nb; b++ {
			sum += power[b]
		}
		for ; a < na; a++ {
			sum -= power[a]
		}
		out[i] = 10 * math.Log10(math.Max(sum/float64(nb-na), 1e-24))
	}
	out[0] = out[1]
	return out
}

// SmoothedSpectrumDB is the front end the designers share: seg zero-padded into an FFT of size n (a power of two),
// its power smoothed over octaves fractional octaves, in dB per bin. binHz is the bin spacing at sample rate fs.
func SmoothedSpectrumDB(seg []float64, fs, n int, octaves float64) (db []float64, binHz float64) {
	spec := make([]complex128, n)
	for i, v := range seg {
		spec[i] = complex(v, 0)
	}
	FFT(spec)
	power := make([]float64, n/2+1)
	for i := range power {
		m := cmplx.Abs(spec[i])
		power[i] = math.Max(m*m, 1e-24)
	}
	return SmoothOctavesDB(power, octaves), float64(fs) / float64(n)
}
