package measure

import (
	"errors"
	"fmt"
	"math"
	"math/cmplx"
	"sync"

	"github.com/fim/odx/internal/dsp"
)

// Harmonic distortion from the unit's own sweep (docs/API-MAP.md §12.4).
//
// The unit's chirp is a constant-amplitude exponential sweep, played periodically. A nonlinearity turns it into
// sin φ(t) plus harmonics cos 2φ(t), sin 3φ(t), …, and for an exponential sweep k·φ(t) is the sweep itself shifted
// earlier by L·ln k (L the sweep's rate constant), so circular deconvolution by the chirp puts each harmonic's
// impulse response at −L·ln k: near the end of the period. Deconvolving by the chirp alone would leave each harmonic
// with a constant phase rotation, whose slowly decaying tail any window truncates, which skews the low end. So each
// harmonic is deconvolved instead by its own reference, the Chebyshev polynomial T_k of the normalised chirp
// (T_k(sin φ) = ±sin kφ or ±cos kφ), after the fundamental has been subtracted from the recording. Harmonic k then
// sits compact at the fundamental's own time, in the same units as the fundamental, and its level relative to the
// fundamental at frequency f is read at k·f.

// DistortionOptions adjusts HarmonicDistortion. The zero value is the default.
type DistortionOptions struct {
	// MaxOrder is the highest harmonic, 2–9; 0 means 5.
	MaxOrder int
	// MaxWindowMs caps every window. Each harmonic's window is otherwise 80 % of the gap to the next lower
	// harmonic's landing point (78 ms for H2, 25 ms for H5 on the unit's sweep), and the fundamental is read through
	// the same window as the harmonic it is compared with. In a room, a cap below the first reflection keeps the
	// reflections out of both; 0 means no cap.
	MaxWindowMs float64
	// SmoothOctaves averages power over this width around each frequency, the same width (in octaves) at the
	// fundamental and at its harmonics; 0 means 1/3. Between 1/48 and 1.
	SmoothOctaves float64
	// PointsPerOctave is the output resolution; 0 means 12.
	PointsPerOctave int
}

// The options' limits, which DistortionOptions.Validate enforces (and the MCP schema publishes).
const (
	MaxDistortionOrder           = 9
	MinDistortionSmoothOctaves   = 1.0 / 48
	MaxDistortionSmoothOctaves   = 1.0
	MaxDistortionPointsPerOctave = 96
)

// Validate checks the options on their own, zero values standing for the defaults. Whether a sweep keeps the
// harmonics apart up to MaxOrder is checked by Distortion.
func (o DistortionOptions) Validate() error {
	switch {
	case o.MaxOrder != 0 && (o.MaxOrder < 2 || o.MaxOrder > MaxDistortionOrder):
		return fmt.Errorf("measure: harmonics up to order 2–%d", MaxDistortionOrder)
	case o.SmoothOctaves != 0 && !(o.SmoothOctaves >= MinDistortionSmoothOctaves && o.SmoothOctaves <= MaxDistortionSmoothOctaves):
		return errors.New("measure: smoothing must be between 1/48 and 1 octave")
	case o.MaxWindowMs < 0 || math.IsNaN(o.MaxWindowMs):
		return errors.New("measure: the window cap must be positive, or 0 for none")
	case o.PointsPerOctave != 0 && (o.PointsPerOctave < 1 || o.PointsPerOctave > MaxDistortionPointsPerOctave):
		return fmt.Errorf("measure: 1 to %d points per octave", MaxDistortionPointsPerOctave)
	}
	return nil
}

// Distortion is the harmonic distortion of one sweep.
type Distortion struct {
	FS    int   `json:"fs"`
	Sweep Sweep `json:"sweep"`
	// TopHz is the highest harmonic frequency read: a harmonic at k·f is reported only while k·f ≤ TopHz, so above
	// TopHz/3 THD holds H2 alone and the points end at TopHz/2.
	TopHz     float64 `json:"topHz"`
	SmoothOct float64 `json:"smoothOct"`
	Orders    []int   `json:"orders"` // the harmonic orders, in the order Point.H and Point.Noise list them
	// Harmonics are the harmonic impulse responses, in Orders' order.
	Harmonics []HarmonicIR      `json:"harmonics"`
	Points    []DistortionPoint `json:"points"`
}

// Sweep is the excitation's law, as read from the chirp: f(t) = StartHz·exp(t/RateS).
type Sweep struct {
	StartHz float64 `json:"startHz"`
	RateS   float64 `json:"rateS"`
}

// HarmonicIR is one harmonic's impulse response.
type HarmonicIR struct {
	Order int `json:"order"`
	// OffsetMs is how far before the fundamental the harmonic lands in a plain deconvolution, L·ln k.
	OffsetMs float64 `json:"offsetMs"`
	// WindowMs is the window it (and the fundamental it is compared with) is read through, starting PreMs before
	// the fundamental's peak.
	WindowMs float64 `json:"windowMs"`
	PreMs    float64 `json:"preMs"`
	// IR is the harmonic's impulse response over that window, unwindowed, on the same time axis and scale as the
	// fundamental's: sample 0 is PreMs before the fundamental's peak.
	IR []float64 `json:"ir"`
}

// DistortionPoint is the distortion at one fundamental frequency. Levels are dB relative to the fundamental at Hz,
// each harmonic and its noise read at Order·Hz; nil where that is above TopHz.
type DistortionPoint struct {
	Hz     float64 `json:"hz"`
	FundDB float64 `json:"fundDb"` // the fundamental's level through the H2 window, on GatedResponse's scale
	// H is each harmonic's level; Noise is what the same window reads where no harmonic is (the noise floor, which
	// includes the fundamental's late room decay). A harmonic within a few dB of its noise is not resolved.
	H     []*float64 `json:"h"`
	Noise []*float64 `json:"noise"`
	// THDPct is the root sum of the harmonics' power, in percent of the fundamental; THDNoisePct the same sum over
	// the noise floors, what THD reads with no distortion at all.
	THDPct      *float64 `json:"thdPct"`
	THDNoisePct *float64 `json:"thdNoisePct"`
}

const (
	distDefaultOrder = 5
	distTopHz        = 20000.0 // the mic's band: harmonics are read up to here
	distPreMs        = 1.0     // windows open this far before the fundamental's peak
	distWindowShare  = 0.8     // of the gap between neighbouring harmonics
	distGuardMs      = 10.0    // the fundamental is taken as starting this far before its peak
	distTailShare    = 0.45    // … and as ending this far into the period, past which only noise and harmonics are
	distTailFadeMs   = 20.0
	distMinPeriodS   = 0.5
	// The checks that the chirp is what this method assumes.
	distEnvelopeTol = 0.02 // its RMS is within this of a constant-amplitude sine's
	distLawTolMs    = 0.2  // its third harmonic lands within this of where an exponential law puts it
)

// ErrUnusable marks sweep data that cannot carry a distortion analysis, as opposed to options out of range.
var ErrUnusable = errors.New("measure: unusable for distortion")

func unusable(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrUnusable, fmt.Sprintf(format, a...))
}

// HarmonicDistortion extracts the harmonic impulse responses and THD, H2, H3, … against frequency from one period of
// the mic recording and the chirp that produced it, both int32-scaled as the unit reports them: PrepareDistortion
// and then Distortion. Errors wrapping ErrUnusable are the data's; the others are the options'.
func HarmonicDistortion(mic, chirp []float64, fs int, opt DistortionOptions) (*Distortion, error) {
	in, err := PrepareDistortion(mic, chirp, fs)
	if err != nil {
		return nil, err
	}
	return in.Distortion(opt)
}

// DistortionInput is the part of the analysis that no option changes: the deconvolution, the sweep law, the
// recording with the fundamental subtracted, and each harmonic's impulse response once it has been asked for. It is
// safe for concurrent use, so one can be kept per sweep and asked for any options.
type DistortionInput struct {
	fs, n int
	top   float64
	sweep Sweep
	x     []float64    // the chirp as a unit sine around zero
	peakC float64      // and its scale
	h1    []float64    // the fundamental's impulse, Deconvolve's over the whole period
	p0    int          // its peak, anywhere in the period
	res   []complex128 // the recording's spectrum with the fundamental subtracted

	mu   sync.Mutex
	harm map[int][]float64 // harmonic k's impulse, on the fundamental's time axis
}

// PrepareDistortion does the order-independent work. It returns an error wrapping ErrUnusable when the pair cannot
// carry the analysis: the wrong lengths, silence, or a chirp that is not a constant-amplitude exponential sweep
// starting at the period's first sample.
func PrepareDistortion(mic, chirp []float64, fs int) (*DistortionInput, error) {
	n := len(chirp)
	switch {
	case fs <= 0:
		return nil, unusable("no sample rate")
	case len(mic) != n:
		return nil, unusable("the mic period has %d samples, the chirp %d", len(mic), n)
	case float64(n) < distMinPeriodS*float64(fs):
		return nil, unusable("a %d-sample period is too short to separate harmonics", n)
	}
	in := &DistortionInput{fs: fs, n: n, top: math.Min(distTopHz, 0.42*float64(fs)), harm: map[int][]float64{}}
	var err error
	if in.x, in.peakC, err = unitSine(chirp); err != nil {
		return nil, err
	}
	var peakM float64
	mean := meanOf(mic)
	for _, v := range mic {
		peakM = math.Max(peakM, math.Abs(v-mean))
	}
	if peakM < 1 { // under one int32 LSB around the mic's DC offset: nothing was heard
		return nil, unusable("the mic heard nothing")
	}
	// The fundamental exactly as Deconvolve has it (the chirp as the unit gives it, the mic without its DC), so FundDB
	// shares GatedResponse's scale and the subtraction below removes precisely what was deconvolved.
	M, C, h1 := deconvolvePeriod(mic, chirp)
	in.h1 = h1
	in.p0, _ = peak(h1) // the whole period: every window below is circular, so any latency reads alike
	if in.sweep, err = sweepLaw(in.x, in.peakC, C, fs, in.top); err != nil {
		return nil, err
	}

	// Subtract the fundamental: the deconvolution from distGuardMs before its peak to distTailShare of the period,
	// re-convolved with the chirp. What remains is the harmonics, the noise and the fundamental's latest decay.
	guard := int(distGuardMs * float64(fs) / 1000)
	tail := int(distTailShare * float64(n))
	fadeIn, fadeOut := int(float64(fs)/1000), int(distTailFadeMs*float64(fs)/1000)
	fund := make([]complex128, n)
	for j := 0; j < tail+fadeOut; j++ {
		w := 1.0
		switch {
		case j < fadeIn:
			w = 0.5 * (1 - math.Cos(math.Pi*float64(j)/float64(fadeIn)))
		case j >= tail:
			w = 0.5 * (1 + math.Cos(math.Pi*float64(j-tail)/float64(fadeOut)))
		}
		i := ((in.p0-guard+j)%n + n) % n
		fund[i] = complex(h1[i]*w, 0)
	}
	F := dsp.DFT(fund)
	in.res = make([]complex128, n)
	for i := range in.res {
		in.res[i] = M[i] - F[i]*C[i]
	}
	return in, nil
}

// Sweep is the sweep law read from the chirp.
func (in *DistortionInput) Sweep() Sweep { return in.sweep }

// unitSine is the chirp around zero and scaled to a unit sine, and the scale; T_k needs exactly that.
func unitSine(chirp []float64) ([]float64, float64, error) {
	n := len(chirp)
	cm := meanOf(chirp)
	x := make([]float64, n)
	var peakC, ss float64
	for i, v := range chirp {
		x[i] = v - cm
		peakC = math.Max(peakC, math.Abs(x[i]))
	}
	if peakC == 0 {
		return nil, 0, unusable("the chirp is silent")
	}
	for i := range x {
		x[i] /= peakC
		ss += x[i] * x[i]
	}
	if rms := math.Sqrt(ss / float64(n)); math.Abs(rms*math.Sqrt2-1) > distEnvelopeTol {
		return nil, 0, unusable("the chirp is not a constant-amplitude sweep (RMS %.3f of its peak, a sine's is 0.707)", rms)
	}
	return x, peakC, nil
}

// readSweepLaw is sweepLaw from the chirp alone.
func readSweepLaw(chirp []float64, fs int) (Sweep, error) {
	x, peakC, err := unitSine(chirp)
	if err != nil {
		return Sweep{}, err
	}
	return sweepLaw(x, peakC, dsp.DFT(scaled(chirp, 1)), fs, math.Min(distTopHz, 0.42*float64(fs)))
}

// sweepLaw reads f(t) = StartHz·exp(t/RateS) from the chirp. A first estimate comes from its zero crossings over the
// first quarter and half of the period, where it is far below Nyquist. The rate is then measured where the chirp's own
// second and third harmonics land after deconvolution, with the same faded, band-limited references the analysis uses
// (so no harmonic folded back from above Nyquist can pull the peak), and the third must land where the second's rate
// puts it. A sweep that does not start at sample 0 is, up to its wrap, the same law from a higher start, and that law
// runs past Nyquist before the period ends; it is refused.
func sweepLaw(x []float64, peakC float64, C []complex128, fs int, top float64) (Sweep, error) {
	n := len(x)
	T := float64(n) / float64(fs)
	crossings := func(to int) float64 {
		var c int
		for i := 1; i < to; i++ {
			if (x[i-1] < 0) != (x[i] < 0) {
				c++
			}
		}
		return float64(c) / 2
	}
	startFor := func(L float64) float64 { return crossings(n/2) / (L * (math.Exp(T/2/L) - 1)) }
	q, h := crossings(n/4), crossings(n/2)
	if !(q > 0 && h > 2*q) {
		return Sweep{}, unusable("the chirp's frequency does not rise through the period")
	}
	L0 := T / 4 / math.Log(h/q-1) // h/q = exp(T/4L) + 1 for an exponential law
	f10 := startFor(L0)
	if !(L0 > 0) || math.IsInf(L0, 0) || !(f10 > 0) || 3*f10 >= top {
		return Sweep{}, unusable("the chirp is not an exponential sweep inside the band (start %.3g Hz, rate %.3g s)", f10, L0)
	}
	hi := math.Min(top, 0.9*f10*math.Exp(T/L0)) // the deconvolution can only see where the chirp has energy
	offset := func(k int) int {
		Rk := dsp.DFT(scaled(reference(x, k, L0, f10, top, fs), peakC))
		band := bandOf(n, fs, float64(k)*f10, hi)
		// The envelope's peak (analytic signal: positive frequencies only): T_k lands with a constant phase rotation,
		// which moves the peak of the band-limited real pulse by a few samples but not that of its envelope.
		D := divide(Rk, C, band)
		for i := range D {
			switch {
			case i > n/2:
				D[i] = 0
			case i > 0 && 2*i < n:
				D[i] *= 2
			}
		}
		env := dsp.IDFT(D)
		var at int
		var best float64
		for i, v := range env {
			if a := cmplx.Abs(v); a > best {
				at, best = i, a
			}
		}
		return (n - at) % n
	}
	d2, d3 := offset(2), offset(3)
	if d2 <= 0 || d2 >= n/2 || math.Abs(float64(d3)-float64(d2)*math.Log(3)/math.Ln2) > distLawTolMs*float64(fs)/1000 {
		return Sweep{}, unusable("the chirp is not an exponential sweep (its harmonics land %d and %d samples early)", d2, d3)
	}
	L := float64(d2) / float64(fs) / math.Ln2
	if math.Abs(L-L0) > 0.05*L {
		return Sweep{}, unusable("the chirp's rate from its harmonics (%.4f s) and from its zero crossings (%.4f s) disagree", L, L0)
	}
	f1 := startFor(L)
	if f2 := f1 * math.Exp(T/L); f2 > 0.55*float64(fs) {
		return Sweep{}, unusable("the chirp's sweep would end at %.0f Hz, past half the sample rate: it does not start at the period's first sample", f2)
	}
	return Sweep{StartHz: f1, RateS: L}, nil
}

// reference is harmonic k's reference: T_k of the unit-sine chirp, faded out where k·f(t) passes the band (top to
// 1.15·top), since past that point the sampled polynomial would fold back.
func reference(x []float64, k int, L, f1, top float64, fs int) []float64 {
	tEnd := L * math.Log(top/(float64(k)*f1))
	tOut := L * math.Log(1.15*top/(float64(k)*f1))
	return chebyshev(x, k, func(i int) float64 {
		t := float64(i) / float64(fs)
		switch {
		case t <= tEnd:
			return 1
		case t >= tOut:
			return 0
		}
		return 0.5 * (1 + math.Cos(math.Pi*(t-tEnd)/(tOut-tEnd)))
	})
}

// bandOf is bandTaper over the bins of an n-point DFT at fs, negative frequencies mirrored.
func bandOf(n, fs int, lo, top float64) []float64 {
	band := make([]float64, n)
	for i := range band {
		band[i] = bandTaper(float64(min(i, n-i))*float64(fs)/float64(n), lo, top)
	}
	return band
}

// harmonic is harmonic k's impulse response on the fundamental's time axis, computed once.
func (in *DistortionInput) harmonic(k int) []float64 {
	in.mu.Lock()
	h, ok := in.harm[k]
	in.mu.Unlock()
	if ok {
		return h
	}
	s := in.sweep
	Rk := dsp.DFT(scaled(reference(in.x, k, s.RateS, s.StartHz, in.top, in.fs), in.peakC))
	h = realPart(dsp.IDFT(divide(in.res, Rk, bandOf(in.n, in.fs, float64(k)*s.StartHz, in.top))))
	in.mu.Lock()
	in.harm[k] = h
	in.mu.Unlock()
	return h
}

// MaxOrder is the highest harmonic order this sweep keeps apart: the noise window (half a period after the
// fundamental, as long as H2's) must end before the next harmonic lands. Below 2 the sweep carries no analysis.
func (in *DistortionInput) MaxOrder() int {
	T, L := float64(in.n)/float64(in.fs), in.sweep.RateS
	k := 1
	for k < MaxDistortionOrder && T/2+distWindowShare*L*math.Ln2+L*math.Log(float64(k+2)) <= T {
		k++
	}
	return k
}

// Distortion reads the harmonics against frequency with the given options. The errors are the options' (an order or
// window this sweep cannot carry is named), except those wrapping ErrUnusable.
func (in *DistortionInput) Distortion(opt DistortionOptions) (*Distortion, error) {
	if err := opt.Validate(); err != nil {
		return nil, err
	}
	fits := in.MaxOrder()
	if fits < 2 {
		return nil, unusable("the sweep is too slow (rate %.3f s) to keep even H2 apart in a %.2f s period", in.sweep.RateS, float64(in.n)/float64(in.fs))
	}
	if opt.MaxOrder == 0 {
		opt.MaxOrder = min(distDefaultOrder, fits)
	}
	if opt.SmoothOctaves == 0 {
		opt.SmoothOctaves = 1.0 / 3
	}
	if opt.PointsPerOctave == 0 {
		opt.PointsPerOctave = 12
	}
	if opt.MaxOrder > fits {
		return nil, fmt.Errorf("measure: this sweep (rate %.3f s) keeps harmonics apart up to order %d: ask for at most %d", in.sweep.RateS, fits, fits)
	}
	fs, n, top, f1, L := in.fs, in.n, in.top, in.sweep.StartHz, in.sweep.RateS
	pre := int(math.Round(distPreMs * float64(fs) / 1000))
	out := &Distortion{FS: fs, Sweep: in.sweep, TopHz: top, SmoothOct: opt.SmoothOctaves}
	type spectra struct {
		fund, harm, noise []float64 // smoothed dB per bin
		binHz             float64
	}
	var specs []spectra
	prevOff := 0.0
	for k := 2; k <= opt.MaxOrder; k++ {
		off := L * math.Log(float64(k)) * float64(fs) // samples before the fundamental
		if 1.5*float64(k)*f1 >= top {
			break // the harmonic of the sweep's start is already above the band
		}
		W := int(distWindowShare * (off - prevOff))
		prevOff = off
		if W <= 2*pre {
			return nil, unusable("harmonic %d is %.2f ms from the next: too close to window", k, float64(W)*1000/float64(fs))
		}
		if opt.MaxWindowMs > 0 {
			if W = min(W, int(math.Round(opt.MaxWindowMs*float64(fs)/1000))); W <= 2*pre {
				return nil, fmt.Errorf("measure: a %.2f ms window is too short (more than %.0f ms)", opt.MaxWindowMs, 2*distPreMs)
			}
		}
		hk := in.harmonic(k)
		start := in.p0 - pre
		noiseAt := start + int(math.Round(off)) + n/2 // past the fundamental's subtracted span, before the next harmonic
		ir := make([]float64, W)
		for i := range ir {
			ir[i] = hk[((start+i)%n+n)%n]
		}
		out.Orders = append(out.Orders, k)
		out.Harmonics = append(out.Harmonics, HarmonicIR{
			Order: k, OffsetMs: off * 1000 / float64(fs), WindowMs: float64(W) * 1000 / float64(fs), PreMs: distPreMs, IR: ir,
		})
		nfft := dsp.NextPow2(max(65536, 4*W))
		var sp spectra
		sp.fund, sp.binHz = windowedDB(in.h1, start, W, pre, fs, nfft, opt.SmoothOctaves)
		sp.harm, _ = windowedDB(hk, start, W, pre, fs, nfft, opt.SmoothOctaves)
		sp.noise, _ = windowedDB(hk, noiseAt, W, pre, fs, nfft, opt.SmoothOctaves)
		specs = append(specs, sp)
	}
	if len(out.Orders) == 0 {
		return nil, unusable("no harmonic of this sweep falls inside the band")
	}

	// The lowest point is where the smoothing around k·f clears the band taper, which is full from 1.25·k·f1.
	lo := math.Max(1.5, 1.25*math.Pow(2, opt.SmoothOctaves/2)) * f1
	for i := 0; ; i++ {
		f := lo * math.Pow(2, float64(i)/float64(opt.PointsPerOctave))
		if f > top/2 {
			break
		}
		at := func(db []float64, bin, hz float64) float64 { return db[int(math.Round(hz/bin))] }
		p := DistortionPoint{Hz: f, FundDB: at(specs[0].fund, specs[0].binHz, f)}
		var thd, floor float64
		some := false
		for j, k := range out.Orders {
			if float64(k)*f > top {
				p.H = append(p.H, nil)
				p.Noise = append(p.Noise, nil)
				continue
			}
			sp := specs[j]
			ref := at(sp.fund, sp.binHz, f)
			h := at(sp.harm, sp.binHz, float64(k)*f) - ref
			nf := at(sp.noise, sp.binHz, float64(k)*f) - ref
			p.H = append(p.H, &h)
			p.Noise = append(p.Noise, &nf)
			thd += math.Pow(10, h/10)
			floor += math.Pow(10, nf/10)
			some = true
		}
		if some {
			a, b := 100*math.Sqrt(thd), 100*math.Sqrt(floor)
			p.THDPct, p.THDNoisePct = &a, &b
		}
		out.Points = append(out.Points, p)
	}
	return out, nil
}

func meanOf(x []float64) float64 {
	var s float64
	for _, v := range x {
		s += v
	}
	return s / float64(len(x))
}

// chebyshev is T_k(x)·fade(t) for a unit-amplitude x (fade nil means none). For x = sin φ, T_k(x) is ±sin kφ for odd
// k and ±cos kφ for even k: a memoryless polynomial's k-th harmonic, with the phase it has.
func chebyshev(x []float64, k int, fade func(i int) float64) []float64 {
	out := make([]float64, len(x))
	for i, v := range x {
		v = math.Max(-1, math.Min(1, v))
		t0, t1 := 1.0, v
		for j := 2; j <= k; j++ {
			t0, t1 = t1, 2*v*t1-t0
		}
		if fade != nil {
			t1 *= fade(i)
		}
		out[i] = t1
	}
	return out
}

// divide is the regularised spectral division Deconvolve uses, num·conj(den)/(|den|² + reg²), times the per-bin
// weight band when it is not nil.
func divide(num, den []complex128, band []float64) []complex128 {
	var dmax float64
	for _, v := range den {
		dmax = math.Max(dmax, cmplx.Abs(v))
	}
	reg := dmax * regularisation
	out := make([]complex128, len(den))
	for i := range den {
		p := real(den[i])*real(den[i]) + imag(den[i])*imag(den[i])
		out[i] = num[i] * cmplx.Conj(den[i]) / complex(p+reg*reg, 0)
		if band != nil {
			out[i] *= complex(band[i], 0)
		}
	}
	return out
}

// bandTaper is 0 below lo, rises to 1 by 1.25·lo, and falls from top to 0 at 1.1·top (raised-cosine edges).
func bandTaper(f, lo, top float64) float64 {
	switch {
	case f <= lo || f >= 1.1*top:
		return 0
	case f < 1.25*lo:
		return 0.5 * (1 - math.Cos(math.Pi*(f-lo)/(0.25*lo)))
	case f > top:
		return 0.5 * (1 + math.Cos(math.Pi*(f-top)/(0.1*top)))
	}
	return 1
}

// windowedDB is the smoothed power spectrum, in dB per bin of an nfft-point FFT, of w samples of the circular h from
// start, faded in over pre samples and out over the last fifth.
func windowedDB(h []float64, start, w, pre, fs, nfft int, octaves float64) (db []float64, binHz float64) {
	n := len(h)
	seg := make([]float64, w)
	fade := w / 5
	for i := range seg {
		g := 1.0
		if i < pre {
			g = 0.5 * (1 - math.Cos(math.Pi*float64(i)/float64(pre)))
		} else if i >= w-fade {
			g = 0.5 * (1 + math.Cos(math.Pi*float64(i-(w-fade))/float64(fade)))
		}
		seg[i] = h[((start+i)%n+n)%n] * g
	}
	return dsp.SmoothedSpectrumDB(seg, fs, nfft, octaves)
}

func scaled(x []float64, s float64) []complex128 {
	out := make([]complex128, len(x))
	for i, v := range x {
		out[i] = complex(v*s, 0)
	}
	return out
}

func realPart(x []complex128) []float64 {
	out := make([]float64, len(x))
	for i, v := range x {
		out[i] = real(v)
	}
	return out
}
