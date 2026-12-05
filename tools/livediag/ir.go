package main

import (
	"math"
	"math/cmplx"

	"github.com/fim/odx/internal/dsp"
)

// irWindow estimates the impulse response from x (reference) to y (recording) over one window by averaging the
// cross and auto spectra of overlapping segments (H = Sxy/Sxx), and returns where its peak is (samples, relative to
// the window's alignment), how far the peak stands above the rest of the response (dB), and the coherence in bands.
func irWindow(x, y []float64, seg int, bands [][2]float64) (peakAt int, pnr float64, coh []float64) {
	peakAt, pnr, coh, _ = irWindowPhat(x, y, seg, bands)
	return
}

// irWindowPhat also gives the delay found by the phase transform (cross spectrum normalised to unit magnitude over
// 200 Hz–4 kHz, where the music is coherent): a sharp peak even for coloured music and a reverberant room.
func irWindowPhat(x, y []float64, seg int, bands [][2]float64) (peakAt int, pnr float64, coh []float64, phat float64) {
	w := hann(seg)
	sxx := make([]float64, seg/2+1)
	syy := make([]float64, seg/2+1)
	sxy := make([]complex128, seg/2+1)
	for s := 0; s+seg <= len(x) && s+seg <= len(y); s += seg / 2 {
		X := make([]complex128, seg)
		Y := make([]complex128, seg)
		for i := 0; i < seg; i++ {
			X[i] = complex(x[s+i]*w[i], 0)
			Y[i] = complex(y[s+i]*w[i], 0)
		}
		dsp.FFT(X)
		dsp.FFT(Y)
		for k := range sxx {
			sxx[k] += sq(X[k])
			syy[k] += sq(Y[k])
			sxy[k] += cmplx.Conj(X[k]) * Y[k]
		}
	}
	P := make([]complex128, seg)
	for k := range sxy {
		f := float64(k) * fs / float64(seg)
		if f < 200 || f > 4000 || cmplx.Abs(sxy[k]) == 0 {
			continue
		}
		P[k] = sxy[k] / complex(cmplx.Abs(sxy[k]), 0)
		if k > 0 && k < seg/2 {
			P[seg-k] = cmplx.Conj(P[k])
		}
	}
	dsp.IFFT(P)
	pb, pi := 0.0, 0
	for i, v := range P {
		if real(v) > pb {
			pb, pi = real(v), i
		}
	}
	if pi > seg/2 {
		pi -= seg
	}
	// parabolic refinement
	at := func(i int) float64 { return real(P[(i%seg+seg)%seg]) }
	y0, y1, y2 := at(pi-1), at(pi), at(pi+1)
	phat = float64(pi)
	if d := y0 - 2*y1 + y2; d != 0 {
		phat += 0.5 * (y0 - y2) / d
	}
	H := make([]complex128, seg)
	for k := range sxx {
		if sxx[k] > 0 {
			H[k] = sxy[k] / complex(sxx[k], 0)
		}
		if k > 0 && k < seg/2 {
			H[seg-k] = cmplx.Conj(H[k])
		}
	}
	dsp.IFFT(H)
	best, at0 := 0.0, 0
	var sum float64
	for i, v := range H {
		a := math.Abs(real(v))
		sum += a * a
		if a > best {
			best, at0 = a, i
		}
	}
	if at0 > seg/2 {
		at0 -= seg
	}
	peakAt = at0
	rmsRest := math.Sqrt((sum - best*best) / float64(seg-1))
	pnr = 20 * math.Log10(best/math.Max(rmsRest, 1e-30))
	for _, b := range bands {
		var num, den float64
		for k := range sxx {
			f := float64(k) * fs / float64(seg)
			if f < b[0] || f >= b[1] || sxx[k] <= 0 || syy[k] <= 0 {
				continue
			}
			num += sq(sxy[k])
			den += sxx[k] * syy[k]
		}
		if den > 0 {
			coh = append(coh, num/den)
		} else {
			coh = append(coh, 0)
		}
	}
	return peakAt, pnr, coh, phat
}
