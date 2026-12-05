package analysis

import (
	"errors"
	"fmt"
	"math"
	"math/cmplx"
	"strings"

	"github.com/fim/odx/internal/dsp"
)

// DecayParams choose the bands: Fraction 1 for octaves, 3 for third octaves, centres (nominal, IEC 61260) from LowHz
// to HighHz.
type DecayParams struct {
	Fraction      int
	LowHz, HighHz float64
	Ref           int // where the decay starts (the direct sound); -1 for the peak
}

// BandDecay is one band's decay. Times are in seconds and nil where the decay never fell far enough to fit.
type BandDecay struct {
	Hz          float64  `json:"hz"`
	EDTS        *float64 `json:"edtS"` // early decay time: the 0 to −10 dB slope, ×6
	T20S        *float64 `json:"t20S"` // the −5 to −25 dB slope, ×3
	EDTReliable bool     `json:"edtReliable"`
	T20Reliable bool     `json:"t20Reliable"`
	RangeDB     float64  `json:"rangeDb"` // the band's peak level over its noise floor
	Note        string   `json:"note,omitempty"`
}

// DecayResult is the decay per band, with what limits it.
type DecayResult struct {
	Fraction   int         `json:"fraction"`
	RecordMs   float64     `json:"recordMs"` // from time zero to the end of the record
	Bands      []BandDecay `json:"bands"`
	Limitation string      `json:"limitation"`
}

// Nominal third-octave centres; every third one is an octave centre.
var nominal = []float64{10, 12.5, 16, 20, 25, 31.5, 40, 50, 63, 80, 100, 125, 160, 200, 250, 315, 400, 500, 630, 800, 1000, 1250, 1600, 2000, 2500, 3150, 4000, 5000, 6300, 8000, 10000, 12500, 16000, 20000}

const (
	blockMs     = 5    // envelope resolution
	noiseTail   = 0.15 // the last part of the record that is taken as noise
	meetNoiseDB = 3    // integration stops where the envelope comes this close to the noise
	edtRangeDB  = 20   // the band range EDT needs (10 dB of fit plus margin)
	t20RangeDB  = 35   // and T20 (25 dB of fit plus 10 dB)
	minBT       = 16   // bandwidth × decay time below this measures the band filter, not the room
	edgeOct     = 1.0 / 12
	// minDecayMs is the shortest record after time zero a decay is measured over: ten envelope blocks, the last
	// 15 % (7.5 ms) of it taken as noise.
	minDecayMs = 50
)

// Decay integrates each band's energy backwards from where its decay meets the noise (Schroeder, with the noise
// subtracted first) and fits EDT and T20 to the curve.
func Decay(h []float64, fs int, p DecayParams) (*DecayResult, error) {
	if p.Fraction != 1 && p.Fraction != 3 {
		return nil, errors.New("analysis: bands are octaves (1) or third octaves (3)")
	}
	if !(p.LowHz > 0 && p.HighHz >= p.LowHz) {
		return nil, errors.New("analysis: the band range must run upwards from above 0 Hz")
	}
	if silent(h) {
		return nil, errors.New("analysis: the impulse is silent")
	}
	pk := peakIndex(h, p.Ref)
	if after := msOf(len(h)-pk, fs); after < minDecayMs {
		return nil, fmt.Errorf("analysis: the record runs %.1f ms after time zero; a decay needs at least %d ms", after, minDecayMs)
	}
	n := dsp.NextPow2(2 * len(h))
	spec := make([]complex128, n)
	for i, v := range h {
		spec[i] = complex(v, 0)
	}
	dsp.FFT(spec)
	binHz := float64(fs) / float64(n)
	out := &DecayResult{Fraction: p.Fraction, RecordMs: math.Round(msOf(len(h)-pk, fs)*10) / 10, Bands: []BandDecay{}}
	out.Limitation = fmt.Sprintf("The record is %.0f ms from the direct sound, so each band's decay is followed only until it meets "+
		"the noise floor (estimated from the last %.0f%% of the record and subtracted before the backward integration) "+
		"or the record ends. EDT needs %d dB of range above the band's noise and T20 needs %d dB; a band narrower than "+
		"%d / T rings for about as long as the decay itself, so low bands with short decays measure the band filter. "+
		"Values failing any of these are flagged unreliable.", msOf(len(h)-pk, fs), noiseTail*100, edtRangeDB, t20RangeDB, minBT)
	buf := make([]complex128, n) // one band at a time
	for i, hz := range nominal {
		if p.Fraction == 1 && (i+1)%3 != 0 { // octaves: 16, 31.5, 63, 125 … (index 2, 5, 8 …)
			continue
		}
		if hz < p.LowHz || hz > p.HighHz {
			continue
		}
		exact := 1000 * math.Pow(2, math.Round(math.Log2(hz/1000)*3)/3) // base-2 centre the nominal stands for
		lo := exact * math.Pow(2, -0.5/float64(p.Fraction))
		hi := exact * math.Pow(2, 0.5/float64(p.Fraction))
		if hi >= float64(fs)/2 {
			continue
		}
		out.Bands = append(out.Bands, bandDecay(spec, buf, binHz, fs, len(h), pk, hz, lo, hi))
	}
	return out, nil
}

// bandDecay band-passes spec (the record's FFT) between lo and hi with raised-cosine edges in log frequency, and
// measures the decay from sample pk. buf, as long as spec, is scratch space; its contents are overwritten.
func bandDecay(spec, buf []complex128, binHz float64, fs, length, pk int, hz, lo, hi float64) BandDecay {
	n := len(spec)
	clear(buf)
	edge := math.Pow(2, edgeOct)
	for k := 1; k <= n/2; k++ {
		f := float64(k) * binHz
		var g float64
		switch {
		case f <= lo/edge || f >= hi*edge:
			continue
		case f < lo*edge:
			g = 0.5 * (1 - math.Cos(math.Pi*math.Log(f*edge/lo)/math.Log(edge*edge)))
		case f > hi/edge:
			g = 0.5 * (1 + math.Cos(math.Pi*math.Log(f*edge/hi)/math.Log(edge*edge)))
		default:
			g = 1
		}
		buf[k] = spec[k] * complex(g, 0)
		if k < n/2 {
			buf[n-k] = cmplx.Conj(buf[k])
		}
	}
	dsp.IFFT(buf)
	e := make([]float64, length-pk)
	for i := range e {
		v := real(buf[pk+i])
		e[i] = v * v
	}
	b := BandDecay{Hz: hz}
	tail := e[int(float64(len(e))*(1-noiseTail)):]
	var noise float64
	for _, v := range tail {
		noise += v
	}
	noise /= float64(len(tail))
	// Envelope in blocks; the decay is followed from the loudest block to the first that meets the noise.
	blk := samples(blockMs, fs)
	var env []float64
	for s := 0; s+blk <= len(e); s += blk {
		var m float64
		for _, v := range e[s : s+blk] {
			m += v
		}
		env = append(env, m/float64(blk))
	}
	top := 0
	for i, v := range env {
		if v > env[top] {
			top = i
		}
	}
	b.RangeDB = math.Round(10*math.Log10(env[top]/math.Max(noise, 1e-30))*10) / 10
	stop := len(e) - len(tail)
	for i := top; i < len(env); i++ {
		if 10*math.Log10(env[i]/math.Max(noise, 1e-30)) <= meetNoiseDB {
			stop = min(stop, i*blk)
			break
		}
	}
	// Backward integration of the noise-subtracted energy up to stop.
	sch := make([]float64, stop)
	acc := 0.0
	for i := stop - 1; i >= 0; i-- {
		acc += e[i] - noise
		sch[i] = acc
	}
	var notes []string
	if stop < 2 || sch[0] <= 0 {
		b.Note = "no decay above the noise"
		return b
	}
	curve := make([]float64, stop)
	for i, v := range sch {
		curve[i] = 10 * math.Log10(math.Max(v, 1e-30)/sch[0])
	}
	bw := hi - lo
	fit := func(from, to float64, scale float64, needRange float64, label string) (*float64, bool) {
		t, ok := slopeTime(curve, fs, from, to)
		if !ok {
			notes = append(notes, fmt.Sprintf("%s: the decay does not reach %.0f dB before the noise or the end of the record", label, to))
			return nil, false
		}
		t *= scale
		v := math.Round(t*1000) / 1000
		reliable := true
		if b.RangeDB < needRange {
			notes = append(notes, fmt.Sprintf("%s: %.1f dB above the noise, %.0f needed", label, b.RangeDB, needRange))
			reliable = false
		}
		if bw*t < minBT {
			notes = append(notes, fmt.Sprintf("%s: band filter rings as long as the decay (B·T %.0f < %d)", label, bw*t, minBT))
			reliable = false
		}
		return &v, reliable
	}
	b.EDTS, b.EDTReliable = fit(0, -10, 6, edtRangeDB, "EDT")
	b.T20S, b.T20Reliable = fit(-5, -25, 3, t20RangeDB, "T20")
	b.Note = strings.Join(notes, "; ")
	return b
}

// slopeTime fits a line to the curve (dB) between its first crossings of from and to, and returns the time in
// seconds it takes to fall by (from − to) dB at that slope; false when the curve never reaches to.
func slopeTime(curve []float64, fs int, from, to float64) (float64, bool) {
	a, z := -1, -1
	for i, v := range curve {
		if a < 0 && v <= from {
			a = i
		}
		if v <= to {
			z = i
			break
		}
	}
	if a < 0 || z <= a+1 {
		return 0, false
	}
	var sx, sy, sxx, sxy float64
	m := float64(z - a + 1)
	for i := a; i <= z; i++ {
		x := float64(i) / float64(fs)
		sx += x
		sy += curve[i]
		sxx += x * x
		sxy += x * curve[i]
	}
	slope := (m*sxy - sx*sy) / (m*sxx - sx*sx) // dB per second
	if !(slope < 0) {
		return 0, false
	}
	return (to - from) / slope, true
}
