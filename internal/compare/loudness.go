// Package compare holds what a fair listening comparison needs that is pure: the loudness each contender will play
// at the seat (so the louder ones can be trimmed down to the quietest), and the comparison session itself
// (labelled, blind or ABX, with the blind secret and the ABX statistics). The gateway does the switching.
//
// Why: a louder version of the same music is heard as "better" (more detail, more bass) well below 1 dB of
// difference, so an A/B that is not level-matched mostly measures level.
package compare

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"math/cmplx"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/dsp"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/unit"
)

// K-weighting, ITU-R BS.1770-4 (10/2015), Annex 1: the "pre-filter" (Table 1, a high shelf of about +4 dB above
// 2 kHz, modelling the head) followed by the "RLB" high-pass (Table 2, revised low-frequency B-curve). The
// coefficients are the standard's own, for 48 kHz, normalised to a0 = 1.
var (
	KPreFilter = analysis.Biquad{B0: 1.53512485958697, B1: -2.69169618940638, B2: 1.19839281085285, A1: -1.69065929318241, A2: 0.73248077421585}
	KRLB       = analysis.Biquad{B0: 1.0, B1: -2.0, B2: 1.0, A1: -1.99004745483398, A2: 0.99007225036621}
)

// KRate is the sample rate the K-weighting coefficients are published for; measurements must be at this rate.
const KRate = 48000

// The loudness band: pink noise from LowHz to HighHz.
const (
	LowHz  = 20.0
	HighHz = 20000.0
)

const (
	// fftSize is the one transform each side gets: 1.37 s of the seat's room response at 48 kHz from the peak,
	// 0.73 Hz bins, fine enough that no 4096-tap filter's detail falls between them.
	fftSize = 1 << 16
	// preMs is how much of the record before the impulse peak is kept (as internal/average reads seat sweeps).
	preMs = 2
)

// Weighting is the frequency weighting of the loudness sum.
type Weighting int

const (
	// WeightK is BS.1770's K-weighting, the default: it discounts the deep bass the way loudness perception does,
	// so a bass boost is not trimmed as hard as a broadband one.
	WeightK Weighting = iota
	// WeightZ is no weighting (flat), for comparison.
	WeightZ
)

// KWeightDB is the K-weighting filter's gain at f Hz (at 48 kHz).
func KWeightDB(f float64) float64 {
	w := 2 * math.Pi * f / KRate
	return 10 * math.Log10(biquadPower(KPreFilter, w)*biquadPower(KRLB, w))
}

// biquadPower is |H(e^jw)|² of a section normalised to a0 = 1.
func biquadPower(b analysis.Biquad, w float64) float64 {
	z1 := cmplx.Rect(1, -w)
	z2 := z1 * z1
	num := complex(b.B0, 0) + complex(b.B1, 0)*z1 + complex(b.B2, 0)*z2
	den := 1 + complex(b.A1, 0)*z1 + complex(b.A2, 0)*z2
	r := cmplx.Abs(num) / cmplx.Abs(den)
	return r * r
}

// Side is what one loudspeaker side plays at the seat for a contender: the seat measurement (taken through the
// unit's flat measurement filter, so it is the speaker and the room alone), the contender's FIR for that side (the
// sum of the side's outputs; nil for flat, as a bypass is), and the EQ bands that act on the side.
type Side struct {
	H     []float64
	FS    int
	FIR   []float64
	Bands []unit.Band
}

// Playback is what one contender plays, as its two sides.
type Playback struct {
	Sides [2]Side
}

// Prediction is the predicted loudness of each contender and the offset that matches it to the quietest.
type Prediction struct {
	// LoudnessDB is relative (the measurement's scale is arbitrary): only differences mean anything.
	LoudnessDB []float64 `json:"loudnessDb"`
	// OffsetDB is −(loudness − the quietest's loudness): 0 for the quietest, negative for the rest. Adding it to the
	// listener's volume plays every contender equally loud, and never louder than the volume they chose.
	OffsetDB []float64 `json:"offsetDb"`
}

// Predict computes each contender's loudness at the seat: pink noise (equal power per octave) from LowHz to
// HighHz through the measured response, the contender's filter and EQ, and the weighting, power-summed over L and R.
// It works on magnitudes alone (power is what loudness sums), from each measurement's FFT bins, so nothing is
// smoothed away and a filter's delay changes nothing.
func Predict(contenders []Playback, w Weighting) (*Prediction, error) {
	if len(contenders) < 2 {
		return nil, errors.New("compare: a prediction needs at least two contenders")
	}
	// The same measurement usually serves every contender; its spectrum is computed once.
	cache := map[*float64]*measured{}
	out := &Prediction{LoudnessDB: make([]float64, len(contenders)), OffsetDB: make([]float64, len(contenders))}
	for i, c := range contenders {
		total := 0.0
		for s, side := range c.Sides {
			p, err := sidePower(side, w, cache)
			if err != nil {
				return nil, fmt.Errorf("compare: contender %d, %s side: %w", i+1, [2]string{"left", "right"}[s], err)
			}
			total += p
		}
		out.LoudnessDB[i] = 10 * math.Log10(total)
	}
	quietest := math.Inf(1)
	for _, l := range out.LoudnessDB {
		quietest = math.Min(quietest, l)
	}
	for i, l := range out.LoudnessDB {
		out.OffsetDB[i] = -(l - quietest)
	}
	return out, nil
}

// measured is a seat measurement's power spectrum on fftSize bins.
type measured struct {
	power []float64
	binHz float64
}

func spectrumOf(h []float64, fs int) (*measured, error) {
	if len(h) == 0 {
		return nil, errors.New("no measurement")
	}
	pk, peak := 0, 0.0
	for i, v := range h {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, errors.New("the measurement is not finite")
		}
		if a := math.Abs(v); a > peak {
			pk, peak = i, a
		}
	}
	if peak == 0 {
		return nil, errors.New("the measurement is silent")
	}
	seg := h[max(0, pk-preMs*fs/1000):]
	seg = seg[:min(len(seg), fftSize)]
	return &measured{power: powerSpectrum(seg), binHz: float64(fs) / fftSize}, nil
}

// powerSpectrum is |X[k]|² for k = 0..fftSize/2 of x zero-padded to fftSize.
func powerSpectrum(x []float64) []float64 {
	buf := make([]complex128, fftSize)
	for i, v := range x {
		buf[i] = complex(v, 0)
	}
	dsp.FFT(buf)
	p := make([]float64, fftSize/2+1)
	for k := range p {
		a := cmplx.Abs(buf[k])
		p[k] = a * a
	}
	return p
}

// prepareSide checks a side and computes its spectra. cache holds each measurement's spectrum, by its first sample.
func prepareSide(s Side, cache map[*float64]*measured) (*sideResponse, error) {
	if s.FS <= 0 || HighHz >= float64(s.FS)/2 {
		return nil, fmt.Errorf("the measurement's sample rate %d Hz cannot carry %g Hz", s.FS, HighHz)
	}
	if err := unit.ValidateBands(s.Bands); err != nil {
		return nil, err
	}
	if len(s.FIR) > fftSize {
		return nil, fmt.Errorf("the filter has %d taps, more than %d", len(s.FIR), fftSize)
	}
	for _, v := range s.FIR {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, errors.New("the filter is not finite")
		}
	}
	if len(s.H) == 0 {
		return nil, errors.New("no measurement")
	}
	m, ok := cache[&s.H[0]]
	if !ok || len(m.power) == 0 {
		var err error
		if m, err = spectrumOf(s.H, s.FS); err != nil {
			return nil, err
		}
		cache[&s.H[0]] = m
	}
	r := &sideResponse{m: m, fs: s.FS}
	if s.FIR != nil {
		r.filt = powerSpectrum(s.FIR)
	}
	for _, b := range s.Bands {
		if b.Fc < float64(s.FS)/2 { // as analysis.ApplyEQ: a band the rate cannot carry is left out
			r.eq = append(r.eq, analysis.Peaking(s.FS, b.Fc, b.DB, b.Q))
		}
	}
	return r, nil
}

// sideResponse is one side ready to read bin by bin: the seat measurement's power spectrum and the contender's filter
// (FIR and EQ) as power gains on the same bins. Predict and CurvesOf both read it, so the loudness and the curves are
// the same arithmetic on the same bins.
type sideResponse struct {
	m    *measured
	fs   int
	filt []float64 // the FIR's power per bin; nil for none
	eq   []analysis.Biquad
}

// filterPower is the contender's filter and EQ, as a power gain, at bin k.
func (r *sideResponse) filterPower(k int) float64 {
	p := 1.0
	if r.filt != nil {
		p = r.filt[k]
	}
	om := 2 * math.Pi * float64(k) * r.m.binHz / float64(r.fs)
	for _, b := range r.eq {
		p *= biquadPower(b, om)
	}
	return p
}

func sidePower(s Side, w Weighting, cache map[*float64]*measured) (float64, error) {
	if w == WeightK && s.FS != KRate {
		return 0, fmt.Errorf("the measurement is at %d Hz; K-weighting is defined here for %d Hz", s.FS, KRate)
	}
	r, err := prepareSide(s, cache)
	if err != nil {
		return 0, err
	}
	m := r.m
	sum := 0.0
	lo, hi := int(math.Ceil(LowHz/m.binHz)), int(math.Floor(HighHz/m.binHz))
	for k := lo; k <= hi; k++ {
		f := float64(k) * m.binHz
		p := m.power[k] / f * r.filterPower(k) // pink: power density ∝ 1/f, equal power per octave
		if w == WeightK {
			om := 2 * math.Pi * f / float64(s.FS)
			p *= biquadPower(KPreFilter, om) * biquadPower(KRLB, om)
		}
		sum += p
	}
	if !(sum > 0) || math.IsInf(sum, 0) {
		return 0, errors.New("the predicted level is silent or not finite")
	}
	return sum, nil
}

// SideFilters reads a profile document's (an export's) main FIR and returns each side's filter: the sum of its
// outputs (left: 0, 2, 4, 6; right: 1, 3, 5, 7), which for a speaker on one output per side is that output's
// filter, and for an active crossover the electrical sum the drivers add up from. Integer files are scaled by the
// document's maxCoeff, as the unit stores its cloud-made profiles (API-MAP §4.3).
func SideFilters(doc map[string]any) ([2][]float64, error) {
	var out [2][]float64
	sub, _ := doc["fir"].(map[string]any)
	wav, _ := sub["wav"].(string)
	if wav == "" {
		return out, errors.New("compare: the profile has no fir.wav")
	}
	b, err := base64.StdEncoding.DecodeString(wav)
	if err != nil {
		return out, fmt.Errorf("compare: fir.wav is not base64: %w", err)
	}
	scale := 1.0
	if mc, ok := sub["maxCoeff"].(float64); ok && mc > 0 {
		scale = mc
	}
	f, err := fir.ParseScaled(b, scale)
	if err != nil {
		return out, fmt.Errorf("compare: %w", err)
	}
	if f.Rate != KRate {
		return out, fmt.Errorf("compare: the profile's filter is at %d Hz, not %d", f.Rate, KRate)
	}
	for s := range out {
		out[s] = make([]float64, f.Taps())
	}
	for ch, taps := range f.Channels {
		for i, v := range taps {
			out[ch%2][i] += float64(v)
		}
	}
	return out, nil
}
