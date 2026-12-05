// Package correct designs a speaker correction filter from a measured impulse response, the way DEQX's cloud does
// for a single driver (docs/DESIGN.md, "Speaker correction"): window the impulse to the reflection-free part, smooth the magnitude, invert it towards its
// 1–10 kHz level within boost and cut limits over the band the window can resolve, hold one gain outside that band
// (the power average of the limited inverse over 20 Hz–MaxHz), undo the measured phase over the band as well
// (time-domain correction), and realise the result as a 4096-tap filter whose main lobe sits 240 samples in.
// Checked on measured speakers (correct_test.go): the measurement played through the filter is flat within
// 0.5 dB in 1/6 octave wherever the limits leave the correction free, and its phase is one constant within ±3°
// from 600 Hz to 10 kHz.
package correct

import (
	"errors"
	"fmt"
	"math"
	"math/cmplx"

	"github.com/fim/odx/internal/dsp"
)

// Params are the design settings, the stock app's Chirp Config.
type Params struct {
	GateMs  float64 `json:"gateMs"`  // window after the impulse peak; 1000/GateMs is the lowest frequency corrected
	MaxHz   float64 `json:"maxHz"`   // highest frequency corrected
	BoostDB float64 `json:"boostDb"` // most the filter may raise any frequency
	CutDB   float64 `json:"cutDb"`   // most it may lower any frequency
	// SmoothOctaves is the fractional-octave smoothing of the measured magnitude; 0 means 1/12, which reproduces
	// the cloud's result best.
	SmoothOctaves float64 `json:"smoothOctaves"`
	// LinearPhase corrects the magnitude only, leaving the speaker's phase as it is; the cloud also inverts the
	// phase (time-domain correction), which is the default.
	LinearPhase bool `json:"linearPhase"`
}

// Filter is a designed correction.
type Filter struct {
	Taps    []float32
	FS      int
	LowHz   float64 // where correction starts: the window's resolution limit
	LevelDB float64 // the target level: the mean of the smoothed response in dB over 1–10 kHz (within the band)
	HoldDB  float64 // the gain held outside the band
	// AheadLossDB is the share of the ideal filter's energy, in dB, that would have to come earlier than the
	// DefaultDelay samples the filter has ahead of its lobe (or falls in their fade-in) and is therefore not kept.
	AheadLossDB float64
	// Measured is the smoothed, windowed speaker response relative to LevelDB, Gain the realised 4096-tap filter's
	// magnitude, and Corrected their sum, all on a 1/48-octave grid from 20 Hz to MaxHz.
	Measured  []Point
	Gain      []Point
	Corrected []Point
}

// Point is one frequency-response value.
type Point struct {
	Hz float64 `json:"hz"`
	DB float64 `json:"db"`
}

const (
	// DefaultTaps and DefaultDelay are the cloud's: 4096 taps with the main lobe at sample 240 (5 ms latency).
	DefaultTaps  = 4096
	DefaultDelay = 240
	fftSize      = 65536   // 0.73 Hz bins at 48 kHz, fine enough for 1/12-octave work down to 20 Hz
	preMs        = 3.0     // kept before the peak: the cloud's DEFAULT_DELAY (hSm's peak sits at sample 144)
	fadeInShare  = 2.0 / 3 // the pre-peak part fades in over its first two thirds (96 of hSm's 144 samples)
	fadeFraction = 0.5     // the fade-out covers the second half of the window after the peak (fadeOutLength = 77)
	levelLowHz   = 1000    // the target level is the mean over this range, clipped to the band
	levelHighHz  = 10000
	holdLowHz    = 20       // the hold below the band averages the limited inverse from here (the cloud's lowF(1)) to MaxHz
	preRing      = 200      // samples kept whole before the main lobe (the phase correction rings ahead of it); the rest fade in
	tailFade     = 1024     // samples of fade-out at the end of the filter
	maxAdvance   = preRing  // samples the phase correction may anticipate the lobe by: those kept whole ahead of it
	lowRampOct   = 1.0 / 6  // the gain rises from the hold to the inverse over this much above lowHz
	highRampOct  = 1.0 / 12 // and falls back over this much below MaxHz
)

// The settings' limits, which Params.Validate enforces (and the MCP schema publishes).
const (
	MaxBoostDB       = 12 // the unit's own upload rule (fir.DefaultRules); nothing above it could be installed
	MaxCutDB         = 60
	MinSmoothOctaves = 1.0 / 48
	MaxSmoothOctaves = 1.0
	// DefaultSmoothOctaves is used when SmoothOctaves is 0; it reproduces the cloud's result best.
	DefaultSmoothOctaves = 1.0 / 12
)

// measurement is h windowed and smoothed as both Design and Evaluate read it.
type measurement struct {
	seg      []float64
	peakAt   int
	sign     float64
	smoothed []float64 // dB on the FFT grid
	binHz    float64
	lowHz    float64
	level    float64
}

// Validate checks the settings that do not depend on the measurement (ValidateFor adds the top frequency against
// the window and the sample rate).
func (p Params) Validate() error {
	switch {
	case p.GateMs <= 0 || math.IsNaN(p.GateMs):
		return errors.New("correct: the window must be longer than 0 ms")
	case !(p.BoostDB >= 0 && p.BoostDB <= MaxBoostDB):
		return fmt.Errorf("correct: boost must be 0..%d dB", MaxBoostDB)
	case !(p.CutDB >= 0 && p.CutDB <= MaxCutDB):
		return fmt.Errorf("correct: cut must be 0..%d dB", MaxCutDB)
	case !(p.smoothing() >= MinSmoothOctaves && p.smoothing() <= MaxSmoothOctaves):
		return errors.New("correct: smoothing must be between 1/48 and 1 octave")
	}
	return nil
}

// ValidateFor checks the settings for measurements at fs: Validate, and the top frequency against the window and
// half the sample rate. Design and Evaluate apply it; a caller can check before doing anything costly.
func (p Params) ValidateFor(fs int) error {
	if err := p.Validate(); err != nil {
		return err
	}
	lowHz := 1000 / p.GateMs
	switch {
	case !(p.MaxHz > lowHz*2):
		return fmt.Errorf("correct: the top frequency %.0f Hz must be well above the %.0f Hz the window resolves", p.MaxHz, lowHz)
	case p.MaxHz > float64(fs)/2:
		return fmt.Errorf("correct: the top frequency %.0f Hz is above half the sample rate", p.MaxHz)
	}
	return nil
}

func (p Params) smoothing() float64 {
	if p.SmoothOctaves == 0 {
		return DefaultSmoothOctaves
	}
	return p.SmoothOctaves
}

// analyse checks p and windows, smooths and levels h.
func analyse(h []float64, fs int, p Params) (*measurement, error) {
	if err := p.ValidateFor(fs); err != nil {
		return nil, err
	}
	lowHz, smooth := 1000/p.GateMs, p.smoothing()
	seg, peakAt, sign, err := window(h, fs, p.GateMs)
	if err != nil {
		return nil, err
	}

	// Measured magnitude on the FFT grid, smoothed in fractional octaves (power average).
	smoothed, binHz := dsp.SmoothedSpectrumDB(seg, fs, fftSize, smooth)
	m := &measurement{seg: seg, peakAt: peakAt, sign: sign, smoothed: smoothed, binHz: binHz, lowHz: lowHz}

	// Target level: the mean in dB of the smoothed response over 1–10 kHz, sampled per 1/48 octave rather than per
	// bin, so the top octave (half of all bins) does not outweigh the rest. The cloud's hSm is the measurement
	// scaled to exactly this level (0.02 dB left, 0.13 dB right). A band that misses 1–10 kHz uses all of itself.
	lo, hi := math.Max(levelLowHz, lowHz), math.Min(levelHighHz, p.MaxHz)
	if lo >= hi {
		lo, hi = lowHz, p.MaxHz
	}
	m.level = logMean(lo, hi, m.at)
	return m, nil
}

// bin is the FFT bin nearest hz; at is the smoothed measurement there, in dB.
func (m *measurement) bin(hz float64) int    { return int(math.Round(hz / m.binHz)) }
func (m *measurement) at(hz float64) float64 { return m.smoothed[m.bin(hz)] }

// Design builds the correction for the impulse response h sampled at fs.
func Design(h []float64, fs int, p Params) (*Filter, error) {
	m, err := analyse(h, fs, p)
	if err != nil {
		return nil, err
	}
	smoothed, binHz, lowHz, level := m.smoothed, m.binHz, m.lowHz, m.level
	half := len(smoothed)
	limited := func(hz float64) float64 { return math.Max(-p.CutDB, math.Min(p.BoostDB, level-m.at(hz))) }

	// Below the band the cloud holds one gain: the power average of the limited inverse over 20 Hz–MaxHz, as if
	// the whole user range (the cloud's lowF(1) = 20 Hz) were corrected, the part below lowHz that the window
	// cannot resolve included. Against the cloud's hold (+1.699 / +1.591 dB, left / right) this gives +1.678 /
	// +1.573; averaging only lowHz..MaxHz, the physically tidier range, gives +0.52 / +1.11, and the band edge's gain
	// or 0 dB are further off. So the cloud does use the leaky low end, and so do we.
	hold := 10 * math.Log10(logMean(math.Min(holdLowHz, lowHz), p.MaxHz, func(hz float64) float64 {
		return math.Pow(10, limited(hz)/10)
	}))

	// Correction per bin: towards the target within the limits, the hold outside the band. Above MaxHz the cloud
	// also holds one flat gain (+1.45 dB on both sides, rule not found); the below-band hold is the nearest rule we
	// have (+1.68/+1.57), far closer than the edge's +3. The cloud does not step from one to the other: its gain
	// rises from the hold at lowHz to the inverse over about 1/7 octave (left: 1.7 dB at 310 Hz, 3.0 at 345), and
	// falls back over the 1/12 octave below MaxHz; so do we, with raised cosines in log frequency.
	nyquist := float64(fs) / 2
	gainDB := make([]float64, half)
	for i := range gainDB {
		hz := float64(i) * binHz
		if hz < lowHz || (hz > p.MaxHz && p.MaxHz < nyquist) {
			gainDB[i] = hold
			continue
		}
		g := math.Max(-p.CutDB, math.Min(p.BoostDB, level-smoothed[i]))
		w := ramp(math.Log2(hz/lowHz) / lowRampOct)
		if p.MaxHz < nyquist {
			w = math.Min(w, ramp(math.Log2(p.MaxHz/hz)/highRampOct))
		}
		gainDB[i] = hold + (g-hold)*w
	}

	// The phase: the cloud inverts the measurement's whole phase over the corrected band, not only its magnitude
	// (hInv × hSm is a constant phase from 600 Hz to 17.7 kHz on the left), keeping its polarity and the onset
	// delay. phase is zero (a linear-phase filter) where nothing is corrected.
	phase := make([]float64, half)
	if !p.LinearPhase {
		phase = phaseTarget(m.seg, m.peakAt, m.sign, binHz, lowHz, p.MaxHz, nyquist)
	}
	taps, ahead := realise(gainDB, phase)

	f := &Filter{Taps: taps, FS: fs, LowHz: lowHz, LevelDB: level, HoldDB: hold, AheadLossDB: 10 * math.Log10(math.Max(ahead, 1e-30))}
	f.describe(m, p.MaxHz)
	return f, nil
}

// describe fills the preview curves: the realised filter, not the design it approximates.
func (f *Filter) describe(m *measurement, maxHz float64) {
	real := responseDB(f.Taps)
	for hz := 20.0; hz <= maxHz*(1+1e-9); hz *= math.Pow(2, 1.0/48) {
		i := m.bin(hz)
		f.Measured = append(f.Measured, Point{Hz: hz, DB: m.smoothed[i] - m.level})
		f.Gain = append(f.Gain, Point{Hz: hz, DB: real[i]})
		f.Corrected = append(f.Corrected, Point{Hz: hz, DB: m.smoothed[i] - m.level + real[i]})
	}
}

// Evaluate describes a filter designed elsewhere (the one installed, an imported one) against the measurement h, as Design describes its
// own: the measurement windowed and smoothed with p, relative to its 1–10 kHz level, the filter's gain and their
// sum. HoldDB and AheadLossDB are left at zero; they belong to our design.
func Evaluate(h []float64, fs int, p Params, taps []float32) (*Filter, error) {
	if len(taps) == 0 || len(taps) > fftSize {
		return nil, fmt.Errorf("correct: a filter of %d taps cannot be shown", len(taps))
	}
	m, err := analyse(h, fs, p)
	if err != nil {
		return nil, err
	}
	f := &Filter{Taps: taps, FS: fs, LowHz: m.lowHz, LevelDB: m.level}
	f.describe(m, p.MaxHz)
	return f, nil
}

// ramp is a raised cosine from 0 at x ≤ 0 to 1 at x ≥ 1.
func ramp(x float64) float64 { return 0.5 * (1 - math.Cos(math.Pi*math.Max(0, math.Min(1, x)))) }

// realise turns the per-bin gain (dB) and phase (radians, bins 0..fftSize/2) into the cloud's layout: the lobe at
// DefaultDelay, a short fade-in before it and a long fade-out at the end. It also returns the share of the
// impulse's energy the taps do not keep ahead of the lobe (what lies earlier than DefaultDelay, or in the fade).
func realise(gainDB, phase []float64) ([]float32, float64) {
	half := make([]complex128, len(gainDB))
	for i := range half {
		half[i] = cmplx.Rect(math.Pow(10, gainDB[i]/20), phase[i])
	}
	return realiseSpectrum(half)
}

// realiseSpectrum is realise for a spectrum given as complex gains on bins 0..fftSize/2, time zero at the lobe.
func realiseSpectrum(halfSpec []complex128) ([]float32, float64) {
	half := len(halfSpec)
	spec := make([]complex128, fftSize)
	copy(spec, halfSpec)
	spec[0] = complex(real(spec[0]), 0) // DC and Nyquist of a real filter are real
	spec[half-1] = complex(real(spec[half-1]), 0)
	for i := half; i < fftSize; i++ {
		spec[i] = cmplx.Conj(spec[fftSize-i])
	}
	dsp.IFFT(spec)
	var total, lost float64
	for i, v := range spec {
		e := real(v) * real(v)
		total += e
		if n := i - fftSize; i >= fftSize/2 {
			w := 0.0
			if n >= -DefaultDelay {
				w = fadeIn(n)
			}
			lost += e * (1 - w*w)
		}
	}
	taps := make([]float32, DefaultTaps)
	for k := range taps {
		n := k - DefaultDelay // time relative to the lobe
		idx := (n + fftSize) % fftSize
		w := 1.0
		if n < 0 {
			w = fadeIn(n)
		} else if rem := DefaultTaps - 1 - k; rem < tailFade {
			w = 0.5 * (1 - math.Cos(math.Pi*float64(rem)/float64(tailFade)))
		}
		taps[k] = float32(real(spec[idx]) * w)
	}
	taps[0], taps[len(taps)-1] = 0, 0
	return taps, lost / total
}

// responseDB is the magnitude of taps in dB on the design's FFT grid (bins 0..fftSize/2).
func responseDB(taps []float32) []float64 {
	spec := make([]complex128, fftSize)
	for i, v := range taps {
		spec[i] = complex(float64(v), 0)
	}
	dsp.FFT(spec)
	out := make([]float64, fftSize/2+1)
	for i := range out {
		out[i] = 20 * math.Log10(math.Max(cmplx.Abs(spec[i]), 1e-12))
	}
	return out
}

// fadeIn weights the samples ahead of the main lobe: full from preRing samples before it, rising from zero at the
// filter's start.
func fadeIn(n int) float64 {
	ahead := -n // samples before the lobe, 1..DefaultDelay
	if ahead <= preRing {
		return 1
	}
	x := float64(DefaultDelay-ahead) / float64(DefaultDelay-preRing) // 1 at preRing ahead, 0 at the start
	return 0.5 * (1 - math.Cos(math.Pi*x))
}

// window keeps h from preMs before its peak to gateMs after it, as the cloud's hSm shows: a raised-cosine fade-in
// over the first two thirds of the part before the peak, and a raised-cosine fade-out over the second half of the
// part after it. It also returns where the peak sits in the segment and its sign. It refuses a silent measurement.
func window(h []float64, fs int, gateMs float64) (seg []float64, peakAt int, sign float64, err error) {
	pi, pk := 0, 0.0
	for i, v := range h {
		if a := math.Abs(v); a > pk {
			pi, pk = i, a
		}
	}
	if pk == 0 {
		return nil, 0, 0, errors.New("correct: the measurement is silent")
	}
	start := max(0, pi-int(math.Round(preMs*float64(fs)/1000)))
	post := gateMs * float64(fs) / 1000
	end := pi + int(math.Round(post))
	if end > len(h) {
		return nil, 0, 0, fmt.Errorf("correct: the window of %.1f ms runs past the end of the measurement", gateMs)
	}
	if end-start > fftSize {
		return nil, 0, 0, errors.New("correct: window too long")
	}
	seg = append([]float64(nil), h[start:end]...)
	n := len(seg)
	in := int(math.Round(float64(pi-start) * fadeInShare))
	for i := 0; i < in; i++ {
		seg[i] *= 0.5 * (1 - math.Cos(math.Pi*float64(i)/float64(in)))
	}
	fade := min(int(math.Round(post*fadeFraction)), n)
	for i := 0; i < fade; i++ {
		seg[n-fade+i] *= 0.5 * (1 + math.Cos(math.Pi*float64(i+1)/float64(fade+1)))
	}
	return seg, pi - start, math.Copysign(1, h[pi]), nil
}

// logMean is the mean of g over lo..hi Hz sampled every 1/48 octave.
func logMean(lo, hi float64, g func(float64) float64) float64 {
	sum, n := 0.0, 0
	for hz := lo; hz <= hi*(1+1e-9); hz *= math.Pow(2, 1.0/48) {
		sum += g(hz)
		n++
	}
	return sum / float64(n)
}

// measuredPhase is the unwrapped phase per FFT bin (0..fftSize/2) of sign × seg advanced by peakAt samples (its
// onset delay and polarity taken out). Unwrapping runs outwards from refBin, whose phase is kept in (−π, π]: DC's
// phase is only defined modulo 2π (and is π whenever the window's sum is negative), so unwrapping from it could
// put the whole band on another 2πk branch, which the fade-in would turn into a twist.
func measuredPhase(seg []float64, peakAt int, sign float64, refBin int) []float64 {
	spec := make([]complex128, fftSize)
	for i, v := range seg {
		spec[i] = complex(sign*v, 0)
	}
	dsp.FFT(spec)
	half := fftSize/2 + 1
	out := make([]float64, half)
	principal := func(i int) float64 {
		return cmplx.Phase(spec[i] * cmplx.Rect(1, 2*math.Pi*float64(i)/fftSize*float64(peakAt)))
	}
	follow := func(i int, prev float64) float64 {
		ph := principal(i)
		return ph - 2*math.Pi*math.Round((ph-prev)/(2*math.Pi))
	}
	out[refBin] = principal(refBin)
	for i := refBin + 1; i < half; i++ {
		out[i] = follow(i, out[i-1])
	}
	for i := refBin - 1; i >= 0; i-- {
		out[i] = follow(i, out[i+1])
	}
	return out
}

// phaseTarget is the filter phase per FFT bin (0..fftSize/2) that undoes the measured phase of seg: measuredPhase
// negated, faded in over the octave above lowHz and out between maxHz and nyquist (raised cosines in log
// frequency), so that nothing outside the band the window resolves is phase-corrected. DC and Nyquist get none.
func phaseTarget(seg []float64, peakAt int, sign, binHz, lowHz, maxHz, nyquist float64) []float64 {
	half := fftSize/2 + 1
	ref := min(int(math.Ceil(lowHz/binHz)), half-1)
	ph := measuredPhase(seg, peakAt, sign, ref)
	// The filter can anticipate its lobe by at most maxAdvance samples (those kept whole ahead of it), so no
	// stretch of the correction may ask for more: a phase slope above that is capped and the phase rebuilt from
	// the capped slopes, before the fades. For the author's speakers the most asked for is about 90 samples, so this
	// never acts there; it keeps a measurement with a strong late arrival from asking the filter to ring ahead of
	// its own start, which the realisation would otherwise cut off.
	limit := 2 * math.Pi / fftSize * maxAdvance
	want := make([]float64, half)
	for i := 1; i < half; i++ {
		want[i] = want[i-1] + math.Min(-(ph[i]-ph[i-1]), limit)
	}
	off := want[ref] + ph[ref] // keeps the band anchored where measuredPhase anchored it
	out := make([]float64, half)
	for i := 1; i < half-1; i++ {
		out[i] = (want[i] - off) * phaseWeight(float64(i)*binHz, lowHz, maxHz, nyquist)
	}
	return out
}

// phaseWeight is how much of the measured phase is undone at hz.
func phaseWeight(hz, lowHz, maxHz, nyquist float64) float64 {
	switch {
	case hz <= lowHz:
		return 0
	case hz < 2*lowHz:
		return ramp(math.Log2(hz / lowHz))
	case hz <= maxHz, maxHz >= nyquist:
		return 1
	default:
		return 1 - ramp(math.Log(hz/maxHz)/math.Log(nyquist/maxHz))
	}
}
