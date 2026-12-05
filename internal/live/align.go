package live

import (
	"math"

	"github.com/fim/odx/internal/dsp"
)

// Fractional-delay interpolation: a Blackman-windowed sinc, tabulated at 2048 sub-sample phases.
const (
	interpHalf   = 16
	interpPhases = 2048
	interpCutoff = 0.95 // of Nyquist; the reference is only ever moved by fractions of a sample
)

var interpTable = func() [][2 * interpHalf]float64 {
	t := make([][2 * interpHalf]float64, interpPhases+1)
	for p := 0; p <= interpPhases; p++ {
		frac := float64(p) / interpPhases
		var sum float64
		for k := 0; k < 2*interpHalf; k++ {
			x := float64(k-interpHalf+1) - frac // tap k sits at offset k−half+1 from the integer part
			s := interpCutoff
			if x != 0 {
				s = math.Sin(math.Pi*interpCutoff*x) / (math.Pi * x)
			}
			n := (x + interpHalf) / (2 * interpHalf) // 0..1 across the kernel
			w := 0.42 - 0.5*math.Cos(2*math.Pi*n) + 0.08*math.Cos(4*math.Pi*n)
			t[p][k] = s * w
			sum += s * w
		}
		for k := range t[p] {
			t[p][k] /= sum // unity gain at DC for every phase
		}
	}
	return t
}()

// interp is x at fractional position pos; false when pos is too close to either end to interpolate.
func interp(x []float32, pos float64) (float64, bool) {
	i := math.Floor(pos)
	base := int(i) - interpHalf + 1
	if base < 0 || base+2*interpHalf > len(x) {
		return 0, false
	}
	taps := &interpTable[int(math.Round((pos-i)*interpPhases))]
	var s float64
	for k, w := range taps {
		s += w * float64(x[base+k])
	}
	return s, true
}

// resample fills out with x at positions r0 + step·i; false if any falls outside x.
func resample(x []float32, r0, step float64, out []float64) bool {
	for i := range out {
		v, ok := interp(x, r0+step*float64(i))
		if !ok {
			return false
		}
		out[i] = v
	}
	return true
}

// The correlation is weighted by the phase transform (GCC-PHAT) over this band: every frequency counts alike, so a
// boomy room or a bass-heavy track does not blur the peak, and the band edges keep out rumble and hiss.
const (
	phatLowHz  = 100
	phatHighHz = 4000
)

// xcorr is the PHAT-weighted circular cross-correlation r[k] = Σ a[i+k]·b[i] over n points (n ≥ len(a)+len(b)
// avoids wrap-around).
func xcorr(a, b []float64, n, rate int) []float64 {
	A := make([]complex128, n)
	B := make([]complex128, n)
	for i, v := range a {
		A[i] = complex(v, 0)
	}
	for i, v := range b {
		B[i] = complex(v, 0)
	}
	dsp.FFT(A)
	dsp.FFT(B)
	lo := int(math.Ceil(phatLowHz * float64(n) / float64(rate)))
	hi := int(math.Floor(phatHighHz * float64(n) / float64(rate)))
	for k := range A {
		kk := k
		if kk > n/2 {
			kk = n - k
		}
		if kk < lo || kk > hi {
			A[k] = 0
			continue
		}
		g := A[k] * complex(real(B[k]), -imag(B[k]))
		m := math.Hypot(real(g), imag(g))
		if m < 1e-30 {
			A[k] = 0
			continue
		}
		A[k] = g / complex(m, 0)
	}
	dsp.IFFT(A)
	r := make([]float64, n)
	for i, v := range A {
		r[i] = real(v)
	}
	return r
}

// echoPeakRatio and echoWindow decide which of near-equal correlation peaks is the arrival: a peak at least this
// fraction (−3 dB) of the largest and up to this many samples (5 ms at 48 kHz) before it is the direct sound, the
// larger one a reflection (whitened, a strong early reflection correlates almost as well; seen live 2026-11-11).
const (
	echoPeakRatio = 0.7
	echoWindow    = 240
)

// peakIn finds the arrival in r[k] for k in [from, to] (circular indices): the largest peak, or the earliest local
// peak up to echoWindow before it that reaches echoPeakRatio of it, refined by a parabola through its neighbours; and
// how far it stands above the RMS of r, in dB.
func peakIn(r []float64, from, to int) (at float64, qualityDB float64) {
	n := len(r)
	get := func(k int) float64 { return r[((k%n)+n)%n] }
	best, bk := math.Inf(-1), from
	for k := from; k <= to; k++ {
		if v := get(k); v > best {
			best, bk = v, k
		}
	}
	for k := max(from, bk-echoWindow); k < bk; k++ {
		if v := get(k); v >= echoPeakRatio*best && v >= get(k-1) && v >= get(k+1) {
			best, bk = v, k // the earliest qualifying peak
			break
		}
	}
	var s float64
	for _, v := range r {
		s += v * v
	}
	rms := math.Sqrt(s / float64(n))
	y0, y1, y2 := get(bk-1), best, get(bk+1)
	d := 0.0
	if den := y0 - 2*y1 + y2; den < 0 {
		d = 0.5 * (y0 - y2) / den
	}
	return float64(bk) + d, 20 * math.Log10(math.Max(best, 1e-30)/math.Max(rms, 1e-30))
}

// lagOf is how many samples cap lags pred (cap[i] ≈ pred[i − lag]), within ±maxLag, and the peak's quality in dB.
func lagOf(cap, pred []float64, maxLag, rate int) (float64, float64) {
	n := dsp.NextPow2(len(cap) + len(pred))
	r := xcorr(cap, pred, n, rate)
	return peakIn(r, -maxLag, maxLag)
}

// offsetOf is where in region the block starts (block[i] ≈ region[o + i]), o in [0, len(region) − len(block)], and
// the peak's quality in dB.
func offsetOf(region, block []float64, rate int) (float64, float64) {
	n := dsp.NextPow2(len(region) + len(block))
	r := xcorr(region, block, n, rate)
	return peakIn(r, 0, len(region)-len(block))
}
