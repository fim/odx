package correct

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"math/cmplx"
	"slices"

	"github.com/fim/odx/internal/dsp"
	"github.com/fim/odx/internal/validate"
)

// The in-room design's excess-phase correction. The minimum-phase filter fixes the magnitude and with it the
// minimum phase that goes with it; what is left is the excess phase: a passive crossover's all-pass rotation (the
// woofer-to-midrange one sits below the band the 1 m speaker correction can see), the room's late arrivals and
// the delay. It is read from the seat through a short frequency-dependent window of its own (a few cycles: the
// direct sound and the speaker's own phase, not the room's late field), less the minimum phase of the same
// windowed magnitude, less the best straight-line fit (the delay and polarity), over a band where it is trusted;
// with several positions, only where they agree (the circular mean of their excess phases, weighted by how close
// together they lie: a reflection's phase differs from seat to seat, a crossover's does not; the Dirac patent's
// "common factors" idea at its simplest). The filter undoes it, which needs anticipation: the correction rings
// ahead of the lobe. Two limits keep that sound. The anticipation never exceeds the samples the filter keeps whole
// ahead of its lobe (preRing, 200 samples, 4.2 ms, inside the DefaultDelay of 240), and the seat's predicted
// response (the main measurement through the filter) must pass validate's pre-ringing check with a margin; the
// share of the excess phase corrected (Strength) is the most that does both.

// PhaseParams set the excess-phase correction.
type PhaseParams struct {
	On     bool          `json:"on"`
	LowHz  float64       `json:"lowHz"`
	HighHz float64       `json:"highHz"`
	Window dsp.FDWParams `json:"window"` // the phase's own frequency-dependent window, shorter than the magnitude's
	// PreRing is the check the seat's predicted response must pass (validate.PreRinging), less preRingMarginDB.
	PreRing validate.PreRingParams `json:"preRing"`
}

// PhaseResult is what the excess-phase correction did.
type PhaseResult struct {
	// Strength is the share of the excess phase corrected, 0..1; MaxStrength the most the anticipation limit
	// allows (the pre-ringing check may then allow less).
	Strength    float64 `json:"strength"`
	MaxStrength float64 `json:"maxStrength"`
	// AdvanceMs is the most the correction anticipates the lobe by, at Strength.
	AdvanceMs float64 `json:"advanceMs"`
	// Agreement is how closely the positions' excess phases agree over the band, 0..1 (the mean resultant length
	// of their unit phasors); 1 for one position.
	Agreement float64 `json:"agreement"`
	// ExcessBeforeMs and ExcessAfterMs are the RMS of the main seat's excess group delay over the band (read
	// through the phase window, its best straight line out) as measured and through the room filter, ms.
	ExcessBeforeMs float64 `json:"excessBeforeMs"`
	ExcessAfterMs  float64 `json:"excessAfterMs"`
	// PreRing is the seat's predicted response (the main position through the room filter) checked at Strength;
	// MinPhasePreRing the same with no phase correction, for comparison.
	PreRing         *validate.PreRing `json:"preRing"`
	MinPhasePreRing *validate.PreRing `json:"minPhasePreRing"`
	// FilterPreRing is the room filter alone checked the same way at Strength: what a seat whose own phase does not
	// take up the anticipation hears ahead of the music.
	FilterPreRing *validate.PreRing `json:"filterPreRing"`
}

const (
	preRingMarginDB = 3    // the design keeps this far under the pre-ringing limit, for a measurement's noise
	phaseTopOct     = 1.0  // the correction fades out over this much above the band
	agreeFull       = 0.95 // positions whose phasors' resultant is this long (about ±18° apart) are trusted fully
	agreeNone       = 0.8  // and this short (about ±37°) not at all
	strengthSteps   = 8    // bisection steps for the strength (1/256 resolution)
)

// DefaultPhase: off; 100 Hz–1 kHz; 5 cycles at 20 Hz to 3 at 20 kHz (Audiolense's "5-3" time-domain window);
// validate's default pre-ringing check (−25 dB after a 0.5 ms guard).
func DefaultPhase() PhaseParams {
	return PhaseParams{LowHz: 100, HighHz: 1000, Window: dsp.FDWParams{Low: 5, High: 3}, PreRing: validate.DefaultPreRing()}
}

// validate checks the settings when the correction is on.
func (pp PhaseParams) validate(fs int) error {
	if !pp.On {
		return nil
	}
	switch top := roomTop(fs); {
	case !(pp.LowHz >= MinRoomHz):
		return fmt.Errorf("correct: the phase band starts at %d Hz or above", MinRoomHz)
	case !(pp.HighHz <= top):
		return fmt.Errorf("correct: the phase band ends at %.0f Hz at most", top)
	case !(pp.HighHz >= 2*pp.LowHz):
		return errors.New("correct: the phase band must span an octave at least")
	}
	if err := pp.Window.Validate(); err != nil {
		return fmt.Errorf("correct: phase %v", err)
	}
	if err := validate.CheckPreRing(pp.PreRing); err != nil {
		return fmt.Errorf("correct: %v", err)
	}
	// The filter-alone check reads the DefaultDelay samples ahead of the lobe, and needs half a millisecond of them
	// before the guard.
	if lead := float64(DefaultDelay) * 1000 / float64(fs); pp.PreRing.GuardMs > lead-0.5+1e-9 {
		return fmt.Errorf("correct: the pre-ringing guard is at most %.1f ms here: the filter leads its lobe by %.1f ms and the check needs 0.5 ms before the guard", lead-0.5, lead)
	}
	return nil
}

// excessPhase works out the correction for the seat measurements on the design grid hz and applies it to spec
// (the minimum-phase room filter on bins 0..fftSize/2).
func excessPhase(positions [][]float64, fs int, hz []float64, spec []complex128, p RoomParams) (*PhaseResult, error) {
	pp := p.Phase
	mid := nearestIndex(hz, math.Sqrt(pp.LowHz*pp.HighHz))
	weights := p.Weights
	if weights == nil {
		weights = make([]float64, len(positions))
		for i := range weights {
			weights[i] = 1
		}
	}
	sum := make([]complex128, len(hz))
	wsum := 0.0
	exs := make([][]float64, len(positions))
	for i, h := range positions {
		ex, err := positionExcess(h, fs, hz, mid, pp)
		if err != nil {
			return nil, err
		}
		for k := range sum {
			sum[k] += complex(weights[i], 0) * cmplx.Rect(1, ex[k])
		}
		wsum += weights[i]
		exs[i] = ex
	}
	// The correction undoes the shared excess phase's slope (its group delay): per grid step the positions' weighted
	// median slope (so one seat's own rotation does not pull the others' correction), trusted as far as the
	// positions' phases agree there. It starts from 0 at the band's bottom: nothing below it, so no fade there (a
	// fade in log frequency is only a few Hz wide in the bass, a steep phase slope that would ask for more
	// anticipation than the correction itself). Above the band it fades out over phaseTopOct, where an octave is
	// wide enough for the fade's own slope to be mild.
	corr := make([]float64, len(hz))
	agree, n := 0.0, 0
	slopes := make([]float64, len(positions))
	for k, f := range hz {
		if f < pp.LowHz || k == 0 {
			continue
		}
		if f > pp.HighHz {
			corr[k] = corr[k-1]
			continue
		}
		r := cmplx.Abs(sum[k]) / wsum
		agree += r
		n++
		for i, ex := range exs {
			slopes[i] = ex[k] - ex[k-1]
		}
		trust := ramp((r - agreeNone) / (agreeFull - agreeNone))
		corr[k] = corr[k-1] - trust*weightedMedian(slopes, weights)
	}
	for k, f := range hz {
		if f > pp.HighHz {
			corr[k] *= 1 - ramp(math.Log2(f/pp.HighHz)/phaseTopOct)
		}
	}

	// On the FFT grid; the steepest rise is the most anticipation it asks for.
	binHz := float64(fs) / fftSize
	phase := make([]float64, len(spec))
	ahead := 0.0
	for i := 1; i < len(phase)-1; i++ {
		f := float64(i) * binHz
		if f < hz[0] || f > hz[len(hz)-1] {
			continue
		}
		phase[i] = interpLog(hz, corr, f)
		ahead = math.Max(ahead, (phase[i]-phase[i-1])*fftSize/(2*math.Pi))
	}
	res := &PhaseResult{MaxStrength: 1, Agreement: agree / float64(n)}
	if ahead > maxAdvance {
		res.MaxStrength = maxAdvance / ahead
	}

	// The strength: the most, up to MaxStrength, at which both pre-ringing checks keep preRingMarginDB under the
	// limit: the main seat's predicted response (where the seat's own excess phase takes up much of the filter's
	// anticipation) and the room filter alone (what a seat whose phase does not cancel it hears ahead of the music).
	// Pre-ringing grows with the strength, so a bisection finds it.
	main := FromGuard(positions[0], fs, pp.PreRing.GuardMs)
	type checks struct{ seat, filter *validate.PreRing }
	try := func(s float64) (checks, error) {
		trial := make([]complex128, len(spec))
		for i := range trial {
			trial[i] = spec[i] * cmplx.Rect(1, s*phase[i])
		}
		taps, _ := realiseSpectrum(trial)
		t := make([]float64, len(taps))
		for i, v := range taps {
			t[i] = float64(v)
		}
		seat, err := validate.PreRinging(dsp.Convolve(main, t), fs, pp.PreRing)
		if err != nil {
			return checks{}, fmt.Errorf("correct: pre-ringing at the seat: %v", err)
		}
		filter, err := validate.PreRinging(t, fs, pp.PreRing)
		if err != nil {
			return checks{}, fmt.Errorf("correct: pre-ringing of the filter: %v", err)
		}
		return checks{seat, filter}, nil
	}
	limit := pp.PreRing.LimitDB - preRingMarginDB
	ok := func(c checks) bool { return c.seat.PreEnergyDB <= limit && c.filter.PreEnergyDB <= limit }
	base, err := try(0)
	if err != nil {
		return nil, err
	}
	res.MinPhasePreRing = base.seat
	best, bestC := 0.0, base
	if ok(base) {
		if c, err := try(res.MaxStrength); err != nil {
			return nil, err
		} else if ok(c) {
			best, bestC = res.MaxStrength, c
		} else {
			lo, hi := 0.0, res.MaxStrength
			for range strengthSteps {
				m := (lo + hi) / 2
				c, err := try(m)
				if err != nil {
					return nil, err
				}
				if ok(c) {
					lo, best, bestC = m, m, c
				} else {
					hi = m
				}
			}
		}
	}
	res.Strength, res.PreRing, res.FilterPreRing = best, bestC.seat, bestC.filter
	res.AdvanceMs = best * ahead * 1000 / float64(fs)
	for i := range spec {
		spec[i] *= cmplx.Rect(1, best*phase[i])
	}

	// The main seat's excess group delay over the band, as measured and through the filter.
	taps, _ := realiseSpectrum(spec)
	t := make([]float64, len(taps))
	for i, v := range taps {
		t[i] = float64(v)
	}
	before, err := positionExcess(main, fs, hz, mid, pp)
	if err != nil {
		return nil, err
	}
	after, err := positionExcess(dsp.Convolve(main, t), fs, hz, mid, pp)
	if err != nil {
		return nil, err
	}
	res.ExcessBeforeMs, res.ExcessAfterMs = excessGroupDelayMs(hz, before, pp), excessGroupDelayMs(hz, after, pp)
	return res, nil
}

// excessGroupDelayMs is the RMS of the excess phase's group delay over the band, ms.
func excessGroupDelayMs(hz, ex []float64, pp PhaseParams) float64 {
	var s float64
	n := 0
	for k := 1; k < len(hz); k++ {
		if hz[k] < pp.LowHz || hz[k] > pp.HighHz {
			continue
		}
		gd := -(ex[k] - ex[k-1]) / (2 * math.Pi * (hz[k] - hz[k-1])) * 1000
		s += gd * gd
		n++
	}
	return math.Sqrt(s / float64(n))
}

// FromGuard is h with everything earlier than guardMs before its peak set to zero: the seat's response as the
// pre-ringing check should see it when what is judged is the filter's anticipation. A seat sweep's record before
// the peak holds the measurement's own artefacts (the test sweeps start with a decaying offset at −14 dB of the peak, which
// alone reads −17 dB of pre-ringing) and whatever the speaker correction it was taken through rings ahead; neither
// is the room filter's doing, and either would make every phase correction look as bad as none.
func FromGuard(h []float64, fs int, guardMs float64) []float64 {
	out := slices.Clone(h)
	if pk := peakIndex(h); pk >= 0 {
		clear(out[:max(0, pk-int(math.Round(guardMs*float64(fs)/1000)))])
	}
	return out
}

// positionExcess is one seat measurement's excess phase on hz (radians): the phase of h seen through the phase
// window from its peak (polarity taken out), less the minimum phase of the same windowed magnitude, less the
// straight line in frequency (delay and offset) that fits it best over the band.
func positionExcess(h []float64, fs int, hz []float64, mid int, pp PhaseParams) ([]float64, error) {
	ref := peakIndex(h)
	if ref < 0 {
		return nil, errors.New("correct: a seat measurement is silent")
	}
	w, err := dsp.FDW(h, fs, ref, hz, pp.Window)
	if err != nil {
		return nil, fmt.Errorf("correct: %v", err)
	}
	sign := math.Copysign(1, h[ref])
	db := make([]float64, len(hz))
	ex := make([]float64, len(hz))
	for k, c := range w.H {
		c *= complex(sign, 0)
		db[k] = 20 * math.Log10(math.Max(cmplx.Abs(c), 1e-12))
		ex[k] = cmplx.Phase(c)
	}
	unwrapFrom(ex, mid)
	binHz := float64(fs) / fftSize
	mag := make([]float64, fftSize/2+1)
	for i := range mag {
		mag[i] = math.Pow(10, interpLog(hz, db, float64(i)*binHz)/20)
	}
	minLog := dsp.MinimumPhaseLog(mag, fftSize)
	for k, f := range hz {
		x := f / binHz
		i := min(int(x), len(mag)-2)
		t := x - float64(i)
		ex[k] -= imag(minLog[i])*(1-t) + imag(minLog[i+1])*t
	}
	// The best line a + b·f over the band (least squares on the log grid), taken out everywhere.
	var sf, sp, sff, sfp float64
	n := 0.0
	for k, f := range hz {
		if f >= pp.LowHz && f <= pp.HighHz {
			sf, sp, sff, sfp, n = sf+f, sp+ex[k], sff+f*f, sfp+f*ex[k], n+1
		}
	}
	b := (n*sfp - sf*sp) / (n*sff - sf*sf)
	a := (sp - b*sf) / n
	for k, f := range hz {
		ex[k] -= a + b*f
	}
	return ex, nil
}

// unwrapFrom unwraps ph in place outwards from index ref, whose value is kept.
func unwrapFrom(ph []float64, ref int) {
	follow := func(i, prev int) {
		ph[i] -= 2 * math.Pi * math.Round((ph[i]-ph[prev])/(2*math.Pi))
	}
	for i := ref + 1; i < len(ph); i++ {
		follow(i, i-1)
	}
	for i := ref - 1; i >= 0; i-- {
		follow(i, i+1)
	}
}

// weightedMedian is the value below and above which lies at most half the weight (the lower of two when they split
// it exactly evenly, averaged with the next).
func weightedMedian(v, w []float64) float64 {
	idx := make([]int, len(v))
	total := 0.0
	for i := range idx {
		idx[i] = i
		total += w[i]
	}
	slices.SortFunc(idx, func(a, b int) int { return cmp.Compare(v[a], v[b]) })
	acc := 0.0
	for j, i := range idx {
		acc += w[i]
		switch {
		case acc > total/2:
			return v[i]
		case acc == total/2 && j+1 < len(idx):
			return (v[i] + v[idx[j+1]]) / 2
		}
	}
	return v[idx[len(idx)-1]]
}

// nearestIndex is the index of the value in the ascending v nearest to x in log terms.
func nearestIndex(v []float64, x float64) int {
	best := 0
	for i := range v {
		if math.Abs(math.Log(v[i]/x)) < math.Abs(math.Log(v[best]/x)) {
			best = i
		}
	}
	return best
}
