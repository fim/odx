// Package average combines in-room measurements taken at several microphone positions around the listening seat
// into one magnitude response, the way REW's averaging and the "moving mic" method do: a single position sits in
// whatever local interference pattern the room puts there, while the average shows what the room does to the whole
// seat. It also reports how much the positions disagree at each frequency, which is what tells a room mode (present
// everywhere, worth an EQ cut) from a local cancellation or a position-specific peak (not worth one).
//
// Only magnitudes are averaged ("vector-free"): impulses from different positions arrive at different times, and a
// complex average of them would cancel the very treble and midrange it is meant to describe.
package average

import (
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/fim/odx/internal/dsp"
)

// Method is how the positions' levels are combined at each frequency.
type Method string

const (
	// Power averages the energy (an RMS average): 10·log10(mean of 10^(dB/10)). A peak at some positions lifts it
	// more than a dip at others lowers it. What REW calls an "RMS average".
	Power Method = "power"
	// DB averages the levels in dB. Deep cancellations at one position pull it down as hard as peaks push it up.
	// REW's "dB average".
	DB Method = "db"
)

// Params are the averaging settings.
type Params struct {
	Method Method
	// RefLowHz..RefHighHz is the band where the positions are matched: each is shifted so that its median level
	// there equals the (weighted) mean of all positions' levels. Both zero: no normalisation.
	RefLowHz, RefHighHz float64
	// Weights are per position; nil weighs them equally. Non-negative, not all zero.
	Weights []float64
}

// Result is the averaged response and the spread of the positions around it, all on the input grid, in dB.
type Result struct {
	Hz        []float64 `json:"hz"`
	DB        []float64 `json:"db"`        // the average
	Min       []float64 `json:"min"`       // the lowest position at each frequency, after normalisation
	Max       []float64 `json:"max"`       // the highest
	Std       []float64 `json:"std"`       // weighted standard deviation of the positions' dB levels
	OffsetsDB []float64 `json:"offsetsDb"` // per position, what the normalisation added (0 without one)
}

// MaxHz bounds a grid: half the highest sample rate any measurement could have (768 kHz).
const MaxHz = 384000

// MaxCentreWeight bounds the weight a guided session gives each side's first (centre) position against 1 for the
// others; it must also be above 0.
const MaxCentreWeight = 10

// ValidCentreWeight checks a centre-position weight.
func ValidCentreWeight(w float64) error {
	if !(w > 0 && w <= MaxCentreWeight) {
		return fmt.Errorf("centreWeight must be above 0 and at most %d", MaxCentreWeight)
	}
	return nil
}

// Grid is the log-frequency grid from lo up to hi in steps of 1/perOctave octave; hi is included when it falls on a
// step and otherwise the last point lies just under it. lo is at least 1 Hz, hi above lo and at most MaxHz, and
// perOctave 1..96: the grid is built point by point, so an infinite or absurd range must not reach the loop.
func Grid(lo, hi float64, perOctave int) ([]float64, error) {
	if !(lo >= 1 && hi > lo && hi <= MaxHz) || perOctave < 1 || perOctave > 96 {
		return nil, fmt.Errorf("average: a frequency grid runs from at least 1 Hz up to at most %d Hz, 1 to 96 points per octave", MaxHz)
	}
	var out []float64
	for k := 0; ; k++ {
		f := lo * math.Pow(2, float64(k)/float64(perOctave))
		if f > hi*(1+1e-9) {
			return out, nil
		}
		out = append(out, f)
	}
}

const (
	preMs = 2.0 // the record starts this long before the impulse's peak
	// FFTSize is the one transform a record gets; samples past it (1.37 s at 48 kHz after the peak) are not read.
	FFTSize = 1 << 16
)

// Spectrum is the magnitude of the in-room impulse h (from 2 ms before its peak, not gated: at the seat the room is
// part of what is measured, but at most FFTSize samples), smoothed over octaves and read at freqs, in dB. It is the
// front end roomeq.Propose uses for a single sweep, so one position averaged is that sweep.
func Spectrum(h []float64, fs int, freqs []float64, octaves float64) ([]float64, error) {
	switch {
	case fs <= 0:
		return nil, errors.New("average: no sample rate")
	case !(octaves >= 1.0/48 && octaves <= 1):
		return nil, errors.New("average: smoothing must be between 1/48 and 1 octave")
	case len(freqs) == 0:
		return nil, errors.New("average: no frequencies")
	case freqs[len(freqs)-1] >= float64(fs)/2 || !(freqs[0] > 0):
		return nil, fmt.Errorf("average: frequencies must lie between 0 and half the sample rate (%d Hz)", fs/2)
	}
	pi, pk := 0, 0.0
	for i, v := range h {
		if a := math.Abs(v); a > pk {
			pi, pk = i, a
		}
	}
	if pk == 0 {
		return nil, errors.New("average: the measurement is silent")
	}
	seg := h[max(0, pi-int(preMs*float64(fs)/1000)):]
	seg = seg[:min(len(seg), FFTSize)]
	smoothed, binHz := dsp.SmoothedSpectrumDB(seg, fs, FFTSize, octaves)
	out := make([]float64, len(freqs))
	for i, f := range freqs {
		x := f / binHz
		k := min(int(x), len(smoothed)-2)
		frac := x - float64(k)
		out[i] = smoothed[k]*(1-frac) + smoothed[k+1]*frac
	}
	return out, nil
}

// Average combines positions (each a dB response on hz) per p.
func Average(hz []float64, positions [][]float64, p Params) (*Result, error) {
	n := len(positions)
	switch {
	case n == 0:
		return nil, errors.New("average: no positions")
	case len(hz) == 0:
		return nil, errors.New("average: no frequencies")
	case p.Method != Power && p.Method != DB:
		return nil, fmt.Errorf("average: method must be %q or %q", Power, DB)
	case p.Weights != nil && len(p.Weights) != n:
		return nil, fmt.Errorf("average: %d weights for %d positions", len(p.Weights), n)
	}
	for i := range hz {
		if !(hz[i] > 0) || i > 0 && !(hz[i] > hz[i-1]) || math.IsInf(hz[i], 0) {
			return nil, errors.New("average: frequencies must be positive and ascending")
		}
	}
	for i, pos := range positions {
		if len(pos) != len(hz) {
			return nil, fmt.Errorf("average: position %d has %d points, the grid %d", i+1, len(pos), len(hz))
		}
		for _, v := range pos {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("average: position %d is not a finite response", i+1)
			}
		}
	}
	w := p.Weights
	if w == nil {
		w = make([]float64, n)
		for i := range w {
			w[i] = 1
		}
	}
	wsum := 0.0
	for _, v := range w {
		if !(v >= 0) || math.IsInf(v, 0) {
			return nil, errors.New("average: weights must be finite and not negative")
		}
		wsum += v
	}
	if wsum == 0 {
		return nil, errors.New("average: the weights are all zero")
	}

	offsets := make([]float64, n)
	if p.RefLowHz != 0 || p.RefHighHz != 0 {
		if !(p.RefLowHz > 0 && p.RefHighHz > p.RefLowHz) {
			return nil, errors.New("average: the reference band must run upwards from above 0 Hz")
		}
		var idx []int
		for i, f := range hz {
			if f >= p.RefLowHz && f <= p.RefHighHz {
				idx = append(idx, i)
			}
		}
		if len(idx) == 0 {
			return nil, fmt.Errorf("average: no frequencies between %g and %g Hz to match the positions at", p.RefLowHz, p.RefHighHz)
		}
		levels := make([]float64, n)
		mean := 0.0
		for i, pos := range positions {
			vals := make([]float64, len(idx))
			for j, k := range idx {
				vals[j] = pos[k]
			}
			levels[i] = median(vals)
			mean += w[i] * levels[i]
		}
		mean /= wsum
		for i := range offsets {
			offsets[i] = mean - levels[i]
		}
	}

	r := &Result{
		Hz: slices.Clone(hz), DB: make([]float64, len(hz)), Min: make([]float64, len(hz)), Max: make([]float64, len(hz)),
		Std: make([]float64, len(hz)), OffsetsDB: offsets,
	}
	for k := range hz {
		lo, hi := math.Inf(1), math.Inf(-1)
		var mdb float64
		for i, pos := range positions {
			v := pos[k] + offsets[i]
			if w[i] > 0 { // a position weighed at zero takes no part, in the spread either
				lo, hi = math.Min(lo, v), math.Max(hi, v)
			}
			mdb += w[i] * v
		}
		mdb /= wsum
		// The energy is summed relative to the dB mean: no overflow, and positions that agree come back exactly.
		var ss, pw float64
		for i, pos := range positions {
			d := pos[k] + offsets[i] - mdb
			ss += w[i] * d * d
			pw += w[i] * math.Pow(10, d/10)
		}
		r.Min[k], r.Max[k], r.Std[k] = lo, hi, math.Sqrt(ss/wsum)
		if p.Method == Power {
			r.DB[k] = mdb + 10*math.Log10(pw/wsum)
		} else {
			r.DB[k] = mdb
		}
	}
	return r, nil
}

func median(v []float64) float64 {
	s := slices.Clone(v)
	slices.Sort(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}
