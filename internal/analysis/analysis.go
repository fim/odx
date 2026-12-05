// Package analysis turns a stored impulse response into the views a room-acoustics tool shows (REW, Klippel): the
// cumulative spectral decay (waterfall), a spectrogram, phase, group delay and step response, decay times per band,
// and the same after a parametric EQ simulated in the time domain. Everything here is a pure function of the impulse;
// nothing touches the unit.
//
// Time zero is the impulse's peak (the direct sound) unless the caller names another reference sample, which is how
// a before/after pair keeps one time axis when the EQ moves the peak by a sample or two.
package analysis

import (
	"errors"
	"fmt"
	"math"
	"math/cmplx"

	"github.com/fim/odx/internal/dsp"
)

// Grid limits keep a response a few tens of kilobytes.
const (
	MaxPoints = 200 // frequencies per grid
	MaxSlices = 60  // waterfall slices
	MaxFrames = 100 // spectrogram frames
)

// Grid is a time-frequency surface: DB[t][f] in dB relative to RefDB, the absolute level that reads 0 dB.
type Grid struct {
	Freqs []float64   `json:"freqs"` // Hz, log-spaced
	Times []float64   `json:"times"` // ms after time zero
	DB    [][]float64 `json:"db"`
	RefDB float64     `json:"refDb"`
}

// floorDB is where an empty cell bottoms out, so the JSON never carries -Inf.
const floorDB = -200

// peakIndex is ref when it is a valid sample, otherwise the sample with the largest magnitude.
func peakIndex(h []float64, ref int) int {
	if ref >= 0 && ref < len(h) {
		return ref
	}
	pi, pk := 0, 0.0
	for i, v := range h {
		if a := math.Abs(v); a > pk {
			pi, pk = i, a
		}
	}
	return pi
}

// Peak is the sample with the largest magnitude: the direct sound, time zero by default.
func Peak(h []float64) int { return peakIndex(h, -1) }

func silent(h []float64) bool {
	for _, v := range h {
		if v != 0 {
			return false
		}
	}
	return true
}

// logFreqs is n frequencies from lo to hi inclusive, equally spaced in log frequency.
func logFreqs(lo, hi float64, n int) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = lo * math.Pow(hi/lo, float64(i)/float64(n-1))
	}
	return out
}

// checkRange validates a frequency range and point count against the sample rate.
func checkRange(lo, hi float64, points, fs int) error {
	switch {
	case !(lo > 0 && hi > lo):
		return errors.New("analysis: the frequency range must run upwards from above 0 Hz")
	case hi > float64(fs)/2:
		return fmt.Errorf("analysis: the range must stay at or below half the sample rate (%d Hz)", fs/2)
	case points < 2 || points > MaxPoints:
		return fmt.Errorf("analysis: 2 to %d frequency points", MaxPoints)
	}
	return nil
}

func checkSmoothing(oct float64) error {
	if oct != 0 && !(oct >= 1.0/48 && oct <= 1) {
		return errors.New("analysis: smoothing must be 0 (none) or between 1/48 and 1 octave")
	}
	return nil
}

// spectrum is the FFT of seg zero-padded to n (a power of two), bins 0..n/2.
func spectrum(seg []float64, n int) []complex128 {
	buf := make([]complex128, n)
	for i, v := range seg {
		buf[i] = complex(v, 0)
	}
	dsp.FFT(buf)
	return buf[:n/2+1]
}

func powerOf(spec []complex128) []float64 {
	p := make([]float64, len(spec))
	for i, v := range spec {
		m := cmplx.Abs(v)
		p[i] = math.Max(m*m, 1e-24)
	}
	return p
}

// sampleLog reads a power spectrum (bin i at i·binHz) at the log-spaced freqs, in dB. With smoothing it is the
// fractional-octave average, interpolated between bins; without, each point averages the power of the bins in its
// own cell (half a grid step either side), so a coarse grid over a fine spectrum shows energy rather than whatever one
// bin happens to hold, and a fine grid over a coarse spectrum interpolates.
func sampleLog(power []float64, binHz float64, freqs []float64, smoothOct float64) []float64 {
	out := make([]float64, len(freqs))
	if smoothOct > 0 {
		sm := dsp.SmoothOctavesDB(power, smoothOct)
		for i, f := range freqs {
			out[i] = interp(sm, f/binHz)
		}
		return out
	}
	half := math.Sqrt(freqs[1] / freqs[0])
	for i, f := range freqs {
		a := int(math.Ceil(f / half / binHz))
		b := min(int(math.Floor(f*half/binHz)), len(power)-1)
		v := 0.0
		if b >= a {
			for k := a; k <= b; k++ {
				v += power[k]
			}
			v /= float64(b - a + 1)
		} else {
			v = interp(power, f/binHz)
		}
		out[i] = 10 * math.Log10(math.Max(v, 1e-24))
	}
	return out
}

// interp reads xs at fractional index x, linearly.
func interp(xs []float64, x float64) float64 {
	i := int(x)
	if i >= len(xs)-1 {
		return xs[len(xs)-1]
	}
	if i < 0 {
		return xs[0]
	}
	fr := x - float64(i)
	return xs[i]*(1-fr) + xs[i+1]*fr
}

// round2 keeps two decimals, which is all a plot needs and halves the JSON.
func round2(x float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return floorDB
	}
	return math.Round(x*100) / 100
}

func samples(ms float64, fs int) int { return int(math.Round(ms * float64(fs) / 1000)) }

func msOf(n, fs int) float64 { return float64(n) * 1000 / float64(fs) }

// halfHannUp is the rising half of a Hann window over length samples, at position i (0 → 0, length → 1).
func halfHannUp(i, length int) float64 {
	if length <= 0 {
		return 1
	}
	return 0.5 * (1 - math.Cos(math.Pi*float64(i)/float64(length)))
}
