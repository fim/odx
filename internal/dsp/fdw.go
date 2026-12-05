package dsp

import (
	"errors"
	"fmt"
	"math"
)

// FDWParams set a frequency-dependent window: each frequency sees the impulse through a window Low cycles long at
// 20 Hz and High cycles long at 20 kHz, the count straight in log frequency between them and held beyond.
type FDWParams struct {
	Low  float64 `json:"low"`
	High float64 `json:"high"`
}

// The window's limits, which FDW enforces.
const (
	MinFDWCycles = 1
	MaxFDWCycles = 100
	fdwLowHz     = 20
	fdwHighHz    = 20000
	// fdwPreMs is how much of the record before the reference sample each window keeps (less when the window is
	// shorter), faded in by a half-Hann: the impulse's own rise, never the record's pre-delay noise.
	fdwPreMs = 1.0
)

// DefaultFDW is 15 cycles at 20 Hz to 5 at 20 kHz: 750 ms at 20 Hz (so a room mode's ringing is in it), 9.3 ms at
// 1 kHz, 0.25 ms at 20 kHz (the direct sound and little else). The 15 is the usual room-correction figure
// (Acourate's and REW's suggestion for in-room magnitude); the taper is Audiolense's and DRC-FIR's idea that the
// ear integrates fewer cycles of reflections the higher the frequency.
func DefaultFDW() FDWParams { return FDWParams{Low: 15, High: 5} }

// Validate checks the cycle counts.
func (p FDWParams) Validate() error {
	if !(p.Low >= MinFDWCycles && p.Low <= MaxFDWCycles && p.High >= MinFDWCycles && p.High <= MaxFDWCycles) {
		return fmt.Errorf("the window must be %d to %d cycles long at each end", MinFDWCycles, MaxFDWCycles)
	}
	return nil
}

// CyclesAt is the window's length in cycles at hz, before the record caps it.
func (p FDWParams) CyclesAt(hz float64) float64 {
	x := math.Max(0, math.Min(1, math.Log(hz/fdwLowHz)/math.Log(fdwHighHz/fdwLowHz)))
	return p.Low + (p.High-p.Low)*x
}

// FDWResult is the windowed response at each frequency asked for, its phase relative to the reference sample, and
// the window each frequency got, in cycles (fewer than asked where the record ran out).
type FDWResult struct {
	H      []complex128
	Cycles []float64
}

// FDW is h seen through a frequency-dependent window: at each frequency f the impulse from ref on is weighted by
// a half-Hann falling from 1 at ref to 0 at ref + cycles(f)/f seconds (less where the record ends first), with up
// to fdwPreMs before ref faded in, and its Fourier transform taken at f relative to ref. A long window in the
// bass keeps the room's modes; a short one in the treble keeps the direct sound and drops the reflections,
// which is what the ear does with them. The magnitude comes out smoothed by about 1/cycles of the frequency.
// It is a direct transform per frequency, so asking for a log grid of a few hundred points costs a few million
// multiplies.
func FDW(h []float64, fs, ref int, freqs []float64, p FDWParams) (*FDWResult, error) {
	switch {
	case fs <= 0:
		return nil, errors.New("fdw: no sample rate")
	case ref < 0 || ref >= len(h):
		return nil, fmt.Errorf("fdw: reference sample %d is outside the record of %d", ref, len(h))
	case len(freqs) == 0:
		return nil, errors.New("fdw: no frequencies")
	}
	if err := p.Validate(); err != nil {
		return nil, fmt.Errorf("fdw: %v", err)
	}
	nyq := float64(fs) / 2
	for _, f := range freqs {
		if !(f > 0 && f < nyq) {
			return nil, fmt.Errorf("fdw: %g Hz is not between 0 and half the sample rate", f)
		}
	}
	out := &FDWResult{H: make([]complex128, len(freqs)), Cycles: make([]float64, len(freqs))}
	after := len(h) - ref // samples from ref to the end, ref included
	preMax := min(ref, int(math.Round(fdwPreMs*float64(fs)/1000)))
	for k, f := range freqs {
		n := min(int(math.Round(p.CyclesAt(f)*float64(fs)/f)), after)
		pre := min(preMax, n)
		out.Cycles[k] = float64(n) * f / float64(fs)
		// e^{-jω(i-ref)} by rotation from i = ref-pre, renormalised now and then so it stays on the unit circle.
		w := 2 * math.Pi * f / float64(fs)
		step := complex(math.Cos(w), -math.Sin(w))
		rot := complex(math.Cos(w*float64(pre)), math.Sin(w*float64(pre)))
		var acc complex128
		for i := ref - pre; i < ref+n; i++ {
			var g float64
			switch d := i - ref; {
			case d < 0:
				g = 0.5 * (1 - math.Cos(math.Pi*float64(pre+d)/float64(pre)))
			default:
				g = 0.5 * (1 + math.Cos(math.Pi*float64(d)/float64(n)))
			}
			acc += complex(h[i]*g, 0) * rot
			rot *= step
			if (i-ref)&1023 == 0 {
				rot /= complex(math.Hypot(real(rot), imag(rot)), 0)
			}
		}
		out.H[k] = acc
	}
	return out, nil
}
