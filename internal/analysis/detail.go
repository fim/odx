package analysis

import (
	"errors"
	"fmt"
	"math"
	"math/cmplx"

	"github.com/fim/odx/internal/dsp"
)

// DelayMethod chooses time zero: the delay taken out of phase and group delay, and where the step starts.
type DelayMethod string

const (
	// DelayFit is the delay that best straightens the phase over the fit band: the magnitude-weighted least-squares
	// fit of a linear phase, done on the unit circle (maximise |Σ X(ω)·e^{jωτ}| over the band) so it needs no
	// unwrapping, and a crossover's rotation in part of the band only weakens that part instead of dragging the fit.
	// That is the peak of the impulse's envelope within the band, refined between samples.
	DelayFit DelayMethod = "fit"
	// DelayPeak is the reference sample (the peak unless the caller names another): the old behaviour, a whole
	// sample, so a delay between samples stays in the phase as a slope.
	DelayPeak DelayMethod = "peak"
)

// PhaseKind chooses what phaseDeg holds.
type PhaseKind string

const (
	PhaseMeasured PhaseKind = "measured"
	// PhaseExcess is the measured phase less the minimum phase the magnitude implies (folded cepstrum): what the
	// system adds beyond a minimum-phase filter of the same magnitude (crossovers' all-pass rotation, delay). With
	// DelayFit the delay is fitted to the excess phase, so a minimum-phase system reads flat.
	PhaseExcess PhaseKind = "excess"
)

// Polarity chooses whether an inverted impulse is flipped before it is analysed.
type Polarity string

const (
	PolarityAuto Polarity = "auto" // flip when the reference sample is negative
	PolarityAsIs Polarity = "asis"
)

// The delay fit's band: above what the room and the window blur, below where a tweeter's response gets ragged. Its
// low end rises to 1/window when that is higher.
const (
	FitLowHz  = 200.0
	FitHighHz = 10000.0
	// DefaultStepMs is the step response's length after time zero unless asked otherwise (shorter for a shorter
	// record).
	DefaultStepMs = 5.0
)

// DetailParams window the impulse from 0.5 ms before the reference sample to GateMs after it (the last fifth a
// half-Hann fade, as measure.GatedResponse does) and read it on a log-frequency grid.
type DetailParams struct {
	GateMs        float64
	LowHz, HighHz float64
	Points        int
	SmoothOctaves float64 // magnitude only; 0 for none
	StepMs        float64 // step response length after time zero; 0 for DefaultStepMs (or the record, if shorter)
	Ref           int     // reference sample; -1 for the peak
	Delay         DelayMethod
	Phase         PhaseKind
	Polarity      Polarity
	// ReflectionMs is the first reflection, ms after the reference sample (measure.Analysis); 0 for none. It is
	// reported on the step's time axis.
	ReflectionMs float64
}

// DetailResult is the windowed impulse in the frequency domain, with the delay to time zero removed, and its step
// response.
type DetailResult struct {
	GateMs          float64     `json:"gateMs"`
	DelayMs         float64     `json:"delayMs"` // time zero's position in the record: the delay taken out of phase and group delay
	DelayMethod     DelayMethod `json:"delayMethod"`
	PeakMs          float64     `json:"peakMs"` // the reference sample's position in the record
	Phase           PhaseKind   `json:"phase"`
	PolarityFlipped bool        `json:"polarityFlipped"` // the impulse was inverted and has been flipped
	// TrustedFromHz is 1/window: below it the window cannot resolve the response, and those points are flagged.
	TrustedFromHz float64   `json:"trustedFromHz"`
	FitBandHz     []float64 `json:"fitBandHz,omitempty"` // the band the delay was fitted over; absent for peak
	Freqs         []float64 `json:"freqs"`
	MagDB         []float64 `json:"magDb"`    // absolute, as measure.GatedResponse
	PhaseDeg      []float64 `json:"phaseDeg"` // unwrapped, a whole number of turns taken out so the fit band's low end reads within ±180°
	GroupDelayMs  []float64 `json:"groupDelayMs"`
	Trusted       []bool    `json:"trusted"`   // per point: at or above TrustedFromHz
	StepTimes     []float64 `json:"stepTimes"` // ms after time zero
	Step          []float64 `json:"step"`      // running sum of the impulse; a flat system settles at its DC gain
	// StepMinPhase is the step of the minimum-phase system with the same (windowed) magnitude, starting at the
	// excess-phase delay: the clean rise the measurement would have without its crossovers' phase rotation.
	StepMinPhase []float64 `json:"stepMinPhase"`
	ReflectionMs *float64  `json:"reflectionMs,omitempty"` // the first reflection, ms after time zero
}

const (
	detailPreMs  = 0.5
	maxStepPts   = 1000
	gateFadePart = 5 // the last 1/gateFadePart of the window fades
)

func (p *DetailParams) defaults() error {
	switch p.Delay {
	case "":
		p.Delay = DelayFit
	case DelayFit, DelayPeak:
	default:
		return fmt.Errorf("analysis: the delay is %q or %q", DelayFit, DelayPeak)
	}
	switch p.Phase {
	case "":
		p.Phase = PhaseMeasured
	case PhaseMeasured, PhaseExcess:
	default:
		return fmt.Errorf("analysis: the phase is %q or %q", PhaseMeasured, PhaseExcess)
	}
	switch p.Polarity {
	case "":
		p.Polarity = PolarityAuto
	case PolarityAuto, PolarityAsIs:
	default:
		return fmt.Errorf("analysis: the polarity is %q or %q", PolarityAuto, PolarityAsIs)
	}
	return nil
}

// Detail computes magnitude, phase, group delay and step response.
func Detail(h []float64, fs int, p DetailParams) (*DetailResult, error) {
	if err := checkRange(p.LowHz, p.HighHz, p.Points, fs); err != nil {
		return nil, err
	}
	if err := checkSmoothing(p.SmoothOctaves); err != nil {
		return nil, err
	}
	if err := p.defaults(); err != nil {
		return nil, err
	}
	pk := peakIndex(h, p.Ref)
	avail := msOf(len(h)-pk, fs)
	stepMs := p.StepMs
	if stepMs == 0 {
		stepMs = math.Min(DefaultStepMs, avail)
	}
	switch {
	case silent(h):
		return nil, errors.New("analysis: the impulse is silent")
	case !(p.GateMs >= 0.2) || p.GateMs > avail:
		return nil, fmt.Errorf("analysis: the window must be 0.2 ms to the end of the record (%.0f ms)", avail)
	case !(stepMs > 0) || stepMs > avail:
		return nil, fmt.Errorf("analysis: the step response must be up to %.0f ms long", avail)
	}
	flip := p.Polarity == PolarityAuto && h[pk] < 0
	if flip {
		neg := make([]float64, len(h))
		for i, v := range h {
			neg[i] = -v
		}
		h = neg
	}
	seg, start := gated(h, fs, pk, p.GateMs)
	n := dsp.NextPow2(max(1<<16, 4*len(seg)))
	binHz := float64(fs) / float64(n)
	X := spectrum(seg, n)
	// n·x[n] transforms to the derivative that gives group delay without differentiating a noisy phase:
	// τ(ω) = Re(FFT(n·x) / FFT(x)) samples.
	nx := make([]float64, len(seg))
	for i, v := range seg {
		nx[i] = float64(i) * v
	}
	NX := spectrum(nx, n)
	power := powerOf(X)
	mag := make([]float64, len(X))
	for k, v := range X {
		mag[k] = cmplx.Abs(v)
	}
	// The minimum-phase system of the same magnitude: its phase (continuous, from the cepstrum) and impulse.
	minLog := dsp.MinimumPhaseLog(mag, n)
	minPhase := make([]float64, len(X))
	for k := range minPhase {
		minPhase[k] = imag(minLog[k])
	}
	minImp := make([]complex128, n)
	for k, v := range minLog {
		minImp[k] = cmplx.Exp(v)
	}
	dsp.IFFT(minImp)

	r := &DetailResult{GateMs: p.GateMs, PeakMs: msOf(pk, fs), Phase: p.Phase, PolarityFlipped: flip, TrustedFromHz: 1000 / p.GateMs}
	fitLo := math.Max(r.TrustedFromHz, FitLowHz)
	fitHi := math.Min(FitHighHz, 0.45*float64(fs))
	kLo, kHi := int(math.Ceil(fitLo/binHz)), min(int(math.Floor(fitHi/binHz)), len(X)-2)
	// Time zero, in samples from the window's start: fitted, or the reference sample.
	d := float64(pk - start)
	// The excess-phase delay: where the minimum-phase version lines up with the measurement.
	dEx := d
	method := p.Delay
	if kHi > kLo {
		band := X[kLo : kHi+1]
		excess := make([]complex128, len(band))
		for i, v := range band {
			excess[i] = v * cmplx.Rect(1, -minPhase[kLo+i]) // the all-pass part, its magnitude kept as the weight
		}
		fit, okFit := fitDelay(band, kLo, n, len(seg))
		fitEx, okEx := fitDelay(excess, kLo, n, len(seg))
		if okFit && okEx {
			dEx = fitEx
			if method == DelayFit {
				d = fit
				if p.Phase == PhaseExcess {
					d = fitEx
				}
				r.FitBandHz = []float64{fitLo, fitHi}
			}
		} else {
			method = DelayPeak
		}
	} else {
		method = DelayPeak
	}
	r.DelayMethod = method
	t0 := float64(start) + d // time zero in the record, in samples
	r.DelayMs = t0 * 1000 / float64(fs)
	// A fitted time zero after the reference sample leaves less record after it: the step ends with the record rather
	// than running on into silence.
	stepMs = math.Min(stepMs, (float64(len(h))-t0)*1000/float64(fs))

	phase := make([]float64, len(X))
	tau := make([]float64, len(X))
	prev, turns := 0.0, 0.0
	for k, v := range X {
		w := 2 * math.Pi * float64(k) / float64(n)
		ph := cmplx.Phase(v * cmplx.Rect(1, w*d)) // delay to time zero removed
		if k > 0 {
			switch dp := ph - prev; {
			case dp > math.Pi:
				turns -= 2 * math.Pi
			case dp < -math.Pi:
				turns += 2 * math.Pi
			}
		}
		prev = ph
		phase[k] = ph + turns
		if p.Phase == PhaseExcess {
			phase[k] -= minPhase[k]
		}
		if power[k] > 1e-24 {
			tau[k] = real(NX[k]/v) - d
		}
	}
	// Unwrapped from DC, the phase can sit whole turns away from where it reads naturally (the window's blind region
	// below 1/window decides how many). Anchor it on the fit band's low end.
	anchor := min(int(math.Round(fitLo/binHz)), len(phase)-1)
	if shift := 2 * math.Pi * math.Round(phase[anchor]/(2*math.Pi)); shift != 0 {
		for k := range phase {
			phase[k] -= shift
		}
	}

	freqs := logFreqs(p.LowHz, p.HighHz, p.Points)
	r.Freqs = roundAll(freqs)
	r.MagDB = sampleLog(power, binHz, freqs, p.SmoothOctaves)
	half := math.Sqrt(freqs[1] / freqs[0])
	for i, f := range freqs {
		r.MagDB[i] = round2(r.MagDB[i])
		r.PhaseDeg = append(r.PhaseDeg, math.Round(interp(phase, f/binHz)*180/math.Pi*10)/10)
		r.Trusted = append(r.Trusted, f >= r.TrustedFromHz)
		// Group delay is averaged over the point's cell, weighted by power, so a deep null's wild value counts for
		// as little as the energy it holds.
		a := int(math.Ceil(f / half / binHz))
		b := min(int(math.Floor(f*half/binHz)), len(X)-1)
		var g float64
		if b >= a {
			var sw float64
			for k := a; k <= b; k++ {
				g += power[k] * tau[k]
				sw += power[k]
			}
			g /= sw
		} else {
			g = interp(tau, f/binHz)
		}
		r.GroupDelayMs = append(r.GroupDelayMs, math.Round(g*1e6/float64(fs))/1000)
	}

	// Step response from detailPreMs before time zero, with the record's outside counting as silence; the minimum-phase
	// version's running sum read at the same moments, its own time zero at the excess-phase delay.
	minSum := make([]float64, n)
	acc := 0.0
	for i := range minSum {
		acc += real(minImp[i])
		minSum[i] = acc
	}
	from := int(math.Floor(t0 - float64(samples(detailPreMs, fs))))
	to := int(math.Ceil(t0 + stepMs*float64(fs)/1000))
	every := max(1, (to-from+maxStepPts-1)/maxStepPts)
	sum := 0.0
	for i := from; i < to; i++ {
		if i >= 0 && i < len(h) {
			sum += h[i]
		}
		if (i-from)%every != 0 {
			continue
		}
		r.StepTimes = append(r.StepTimes, math.Round((float64(i)-t0)*1e6/float64(fs))/1000)
		r.Step = append(r.Step, sum)
		x := float64(i) - float64(start) - dEx // samples after the minimum-phase impulse's start
		switch {
		case x < -1:
			r.StepMinPhase = append(r.StepMinPhase, 0)
		case x < 0:
			r.StepMinPhase = append(r.StepMinPhase, (1+x)*minSum[0])
		default:
			r.StepMinPhase = append(r.StepMinPhase, interp(minSum, x))
		}
	}
	if p.ReflectionMs > 0 {
		v := p.ReflectionMs + (float64(pk)-t0)*1000/float64(fs)
		r.ReflectionMs = &v
	}
	return r, nil
}

// fitDelay is the delay τ (samples from the window's start, within it: 0..span) that maximises |Σ w_k·e^{jω_k τ}| over
// the band's bins (w_k at bin kLo+k): every whole-sample candidate at once by an inverse FFT, then the best refined
// between its neighbours by golden-section search. Searching only the window keeps a noisy band from fitting an alias
// far outside it. ok is false when the band holds nothing there.
func fitDelay(w []complex128, kLo, n, span int) (float64, bool) {
	buf := make([]complex128, n)
	copy(buf[kLo:], w)
	dsp.IFFT(buf)
	best, bestAbs := 0, 0.0
	for j := 0; j <= span && j < n; j++ {
		if a := cmplx.Abs(buf[j]); a > bestAbs {
			best, bestAbs = j, a
		}
	}
	if !(bestAbs > 0) {
		return 0, false
	}
	dw := 2 * math.Pi / float64(n)
	score := func(tau float64) float64 {
		var s complex128
		for i, v := range w {
			s += v * cmplx.Rect(1, dw*float64(kLo+i)*tau)
		}
		return cmplx.Abs(s)
	}
	const g = 0.6180339887498949 // golden section
	a, b := float64(best)-1, float64(best)+1
	c, d := b-g*(b-a), a+g*(b-a)
	fc, fd := score(c), score(d)
	for b-a > 1e-4 {
		if fc > fd {
			b, d, fd = d, c, fc
			c = b - g*(b-a)
			fc = score(c)
		} else {
			a, c, fc = c, d, fd
			d = a + g*(b-a)
			fd = score(d)
		}
	}
	return (a + b) / 2, true
}
