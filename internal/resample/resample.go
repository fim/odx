// Package resample converts filter coefficients between sample rates with a windowed-sinc interpolator, so a
// filter designed for 44.1 or 96 kHz can run on the unit at 48 kHz with its frequency response intact.
package resample

import (
	"errors"
	"fmt"
	"math"
)

const (
	halfWidth = 32   // zero crossings of the sinc kernel either side
	cutoff    = 0.47 // of the lower Nyquist, leaving the kernel room to roll off
	maxTaps   = 1 << 20
)

// FIR resamples the coefficients h from rate from to rate to. The result is scaled by from/to so the frequency
// response (DC gain included) is preserved: it is the area under the impulse that carries the gain, not the sum of
// the samples. Content above the lower of the two Nyquist frequencies is removed.
func FIR(h []float64, from, to int) ([]float64, error) {
	switch {
	case from <= 0 || to <= 0:
		return nil, fmt.Errorf("resample: rates must be positive (got %d and %d)", from, to)
	case len(h) == 0:
		return nil, errors.New("resample: no coefficients")
	case len(h) > maxTaps:
		return nil, fmt.Errorf("resample: %d taps is more than this resampler handles (%d)", len(h), maxTaps)
	}
	if from == to {
		return append([]float64(nil), h...), nil
	}
	ratio := float64(to) / float64(from)
	n := int(math.Round(float64(len(h)) * ratio))
	if n == 0 {
		n = 1
	}
	// The kernel is a sinc at the lower of the two Nyquist frequencies (in input samples), Blackman-windowed, wide
	// enough on the slow side to filter properly when decimating.
	fc := cutoff * math.Min(1, ratio) // cycles per input sample
	span := halfWidth / math.Min(1, ratio)
	kernel := func(x float64) float64 { // windowed sinc over ±span input samples
		s := 2 * fc
		if x != 0 {
			s = math.Sin(2*math.Pi*fc*x) / (math.Pi * x)
		}
		return s * (0.42 + 0.5*math.Cos(math.Pi*x/span) + 0.08*math.Cos(2*math.Pi*x/span))
	}
	// The windowed sinc has a tiny DC bias relative to the ideal; normalise so a constant maps to itself.
	var kernelSum float64
	for x := -span; x <= span; x++ {
		kernelSum += kernel(x)
	}
	out := make([]float64, n)
	for i := range out {
		centre := float64(i) / ratio // position in input samples
		lo := int(math.Ceil(centre - span))
		hi := int(math.Floor(centre + span))
		var acc float64
		for k := max(lo, 0); k <= min(hi, len(h)-1); k++ {
			acc += h[k] * kernel(float64(k)-centre)
		}
		out[i] = acc / ratio / kernelSum // from/to keeps the response, not the sample sum
	}
	return out, nil
}
