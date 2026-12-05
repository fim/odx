package correct

import (
	"math"
	"testing"
)

// clickWithLateBass is a click at sample 144 plus a raised-cosine bump of the given width and DC gain centred
// at sample at: a late, low-frequency arrival that dominates the spectrum below the band, so that the phase there
// winds by whole turns before the click takes over.
func clickWithLateBass(at, width int, gain float64) []float64 {
	seg := make([]float64, 400)
	seg[144] = 1
	for i := 0; i < width; i++ {
		seg[at-width/2+i] += gain / float64(width) * (1 - math.Cos(2*math.Pi*float64(i)/float64(width)))
	}
	return seg
}

// The phase target must not depend on the 2πk branch the bins below the band land on. Unwrapping from DC carries
// every turn the phase makes below lowHz (where the measurement is not trusted) into the band, and the fade-in
// above lowHz then turns that offset into a twist of up to 2πk. Unwrapped from a bin in the band, the band's phase
// starts from its principal value whatever happens below it.
func TestPhaseTargetDoesNotFollowDCsBranch(t *testing.T) {
	binHz := 48000.0 / fftSize
	ref := int(math.Ceil(312.5 / binHz))
	seg := clickWithLateBass(300, 120, 4)
	fromDC := measuredPhase(seg, 144, 1, 0)[ref]
	anchored := measuredPhase(seg, 144, 1, ref)[ref]
	t.Logf("phase at 312.5 Hz: %.3f rad unwrapped from DC, %.3f anchored in the band", fromDC, anchored)
	if math.Abs(fromDC-anchored) < math.Pi {
		t.Fatalf("the case does not exercise the hazard: from DC %.3f, anchored %.3f", fromDC, anchored)
	}
	if !(anchored > -math.Pi && anchored <= math.Pi) {
		t.Fatalf("anchored phase %.3f is not principal", anchored)
	}
	// Where the correction is in full (2·lowHz up) the target follows the band-anchored phase (up to the advance
	// cap, which this abrupt case touches), not the one carried up from DC.
	target := phaseTarget(seg, 144, 1, binHz, 312.5, 20000, 24000)
	i := 2*ref + 10
	anch, dc := -measuredPhase(seg, 144, 1, ref)[i], -measuredPhase(seg, 144, 1, 0)[i]
	if math.Abs(target[i]-anch) >= math.Abs(target[i]-dc) || math.Abs(target[i]-anch) > math.Pi/2 {
		t.Fatalf("the target at 2·lowHz is %.2f rad: anchored %.2f, from DC %.2f", target[i], anch, dc)
	}
}

// A real filter's DC and Nyquist bins are real: with MaxHz at Nyquist the phase target must still give none there.
func TestPhaseTargetLeavesDCAndNyquistReal(t *testing.T) {
	binHz := 48000.0 / fftSize
	ph := phaseTarget(clickWithLateBass(300, 120, 0), 140, 1, binHz, 312.5, 24000, 24000)
	if ph[0] != 0 || ph[len(ph)-1] != 0 {
		t.Fatalf("phase at DC %v, at Nyquist %v; both must be 0", ph[0], ph[len(ph)-1])
	}
}

// A measurement whose late arrival dominates part of the band would need the filter to anticipate its lobe by
// more than it can (here about 400 samples): the target caps the advance at maxAdvance instead of leaving the
// realisation to cut it off.
func TestPhaseTargetFitsTheAnticipationBudget(t *testing.T) {
	binHz := 48000.0 / fftSize
	seg := make([]float64, 700)
	seg[144] = 1
	for i := 0; i < 60; i++ { // a strong arrival 400 samples late, dominating up to about 1 kHz
		seg[514+i] += 3.0 / 60 * (1 - math.Cos(2*math.Pi*float64(i)/60))
	}
	step := 2 * math.Pi / fftSize // phase slope per bin of a one-sample advance
	worst := 0.0
	ph := phaseTarget(seg, 144, 1, binHz, 312.5, 20000, 24000)
	// Where the correction is in full; in its fades the fade itself adds slope, bounded by the phase it fades.
	for i := int(2 * 312.5 / binHz); i < int(20000/binHz); i++ {
		worst = math.Max(worst, (ph[i]-ph[i-1])/step)
	}
	t.Logf("largest anticipation asked for: %.0f samples (budget %d)", worst, maxAdvance)
	if worst > maxAdvance*1.01 {
		t.Fatalf("the target asks the filter to anticipate its lobe by %.0f samples; it has %d", worst, maxAdvance)
	}
}
