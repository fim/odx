package measure

import "github.com/fim/odx/internal/dsp"

// Where an impulse came from.
const (
	MethodUnit = "unit" // the unit's own impulse model (computeAndGetImpulsemodel's h)
	MethodOwn  = "own"  // our deconvolution of the mic recording by the sweep
)

// regularisation keeps the deconvolution from dividing by the sweep's near-empty bins (outside its band): bins below
// this fraction of the sweep's strongest are attenuated rather than amplified.
const regularisation = 1e-3

// ownWinsByDB is how much cleaner (peak to noise) our impulse must be before it replaces the unit's. The unit's model
// is the reference whenever it works; ours stands in when the model returns noise, as it does for a woofer measured
// near-field (2026-11-09: the unit gave 13 dB, a clean sweep gives 35–40).
const ownWinsByDB = 10

// Deconvolve recovers an impulse of taps samples from one period of the mic recording and the sweep that produced it.
// The unit plays the sweep periodically and averages the periods, so the relation is a circular convolution over the
// period, and the result shares the unit's time reference (verified against a 2026-11-08 sweep: same peak sample).
// The mic's DC offset is removed first. It returns nil when the two do not form a usable pair.
func Deconvolve(mic, chirp []float64, taps int) []float64 {
	n := len(chirp)
	if n == 0 || len(mic) != n || taps <= 0 || taps > n || !nonZero(chirp) || !nonZero(mic) {
		return nil // a period holds at most n distinct taps; padding with zeros would fake a silent tail
	}
	_, _, h := deconvolvePeriod(mic, chirp)
	return h[:taps:taps]
}

// deconvolvePeriod is the circular deconvolution of one period: the spectra of the mic (its DC removed) and of the
// chirp (as given), and the impulse over the whole period. Deconvolve and the distortion analysis share it, so they
// share one scale.
func deconvolvePeriod(mic, chirp []float64) (M, C []complex128, h []float64) {
	// The mic input can sit at a large constant offset (−18 dBFS during the 2026-11-09 woofer sweeps). The sweep has
	// almost no DC, so dividing by its bin 0 would turn that offset into a level spread over the whole impulse.
	dc := meanOf(mic)
	m := make([]complex128, len(mic))
	for i, v := range mic {
		m[i] = complex(v-dc, 0)
	}
	M, C = dsp.DFT(m), dsp.DFT(scaled(chirp, 1))
	return M, C, realPart(dsp.IDFT(divide(M, C, nil)))
}

// betterThan reports whether own is clearly cleaner than the unit's impulse. Both are measured over the same span
// (taps well inside the period, so the regularisation's wrapped pre-ringing at the period's end is not in it).
func betterThan(own, unit []float64, fs int) bool {
	if !nonZero(unit) {
		return true
	}
	return Analyse(unit, fs).NoiseDB-Analyse(own, fs).NoiseDB >= ownWinsByDB
}
