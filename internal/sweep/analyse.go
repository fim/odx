package sweep

import (
	"errors"
	"fmt"
	"math"
	"math/cmplx"

	"github.com/fim/odx/internal/dsp"
	"github.com/fim/odx/internal/measure"
	"github.com/fim/odx/internal/miccal"
	"github.com/fim/odx/internal/resample"
)

// PreDelay is how much of the impulse is kept before its peak. The unit's own sweeps put the peak about 3 ms into
// the record (the time of flight at 1 m), so a recorded measurement lines up with them in the store.
const PreDelay = 0.003

// ErrNoSweep means the recording does not contain the sweep (wrong file, wrong input, or far too quiet).
var ErrNoSweep = errors.New("no sweep found in the recording")

const (
	defaultIRSeconds = 1.0 // as long as the unit's own sweep period
	// minPeakToRMSDB is how far the matched filter's peak must stand above its own RMS. Noise alone gives about
	// 15 dB (the largest of a few hundred thousand Gaussian samples); a real sweep 40 dB or more.
	minPeakToRMSDB = 25.0
	// clipAt is the sample magnitude taken as clipping: an int16 full scale is 32767/32768.
	clipAt = 0.999
	// regularisation bounds the band-edge equalisation at −60 dB of its strongest bin, so the empty bins outside the
	// sweep are attenuated rather than amplified.
	regularisation = 1e-3
	maxOrder       = 5
	maxDistWindow  = 0.1     // seconds: the harmonic window never exceeds this
	distPerOctave  = 12      // distortion points per octave
	distSmoothing  = 1.0 / 3 // as the unit-sweep analysis (measure.HarmonicDistortion) defaults to
)

// The impulse length's limits (Options.IRSeconds; 0 means 1 s).
const (
	MinIRSeconds = 0.05
	MaxIRSeconds = 10.0
)

// ValidIRSeconds checks an impulse length, 0 meaning the default.
func ValidIRSeconds(s float64) error {
	if s != 0 && !(s >= MinIRSeconds && s <= MaxIRSeconds) {
		return fmt.Errorf("sweep: impulse length %g s is outside %g–%g s", s, MinIRSeconds, MaxIRSeconds)
	}
	return nil
}

// Options adjust Analyse.
type Options struct {
	OutFS     int         // sample rate of the returned impulse; 0 keeps the recording's
	IRSeconds float64     // length of the returned impulse; 0 is 1 s
	Cal       *miccal.Cal // microphone calibration to remove; nil for none
}

// Result is what a recording of the sweep yields.
type Result struct {
	FS       int       // of IR
	IR       []float64 // the linear impulse response, peak PreDelay into it, in recorded per played full scale
	SweepAt  float64   // seconds into the recording at which the sweep's first sample arrived (direct sound)
	MarkerAt float64   // likewise for the marker; −1 without one
	PeakDBFS float64   // loudest recorded sample
	Clipped  bool      // the recording reached full scale
	// SPLOffsetDB turns the response into SPL: response dB + offset is the SPL the sweep produced at that frequency.
	// Nil unless the calibration carries a sensitivity.
	SPLOffsetDB *float64
	// Distortion is orders 2–5 against the frequency played, in the unit-sweep analysis' shape. Nil for a sweep
	// under two octaves.
	Distortion *measure.Distortion
	// DistortionWindow is the length of the window each order (the fundamental included) was read through, in s.
	DistortionWindow float64
	// NoiseDB is the deconvolution's level shortly before the arrival, relative to the impulse's peak (dB, power):
	// noise that is not the sweep (a car, a door, a voice) spreads there evenly, where a clean take holds almost
	// nothing. Compare takes with each other; it also rises with a quieter sweep.
	NoiseDB float64
}

// Analyse finds the sweep described by p in rec (sampled at fs; p.FS is the rate the file was generated at and does
// not need to match), deconvolves it and separates the harmonics.
//
// The deconvolution is linear: the recording is convolved with Farina's inverse filter over an FFT long enough that
// nothing wraps, and equalised by the sweep's own response through that inverse (regularised), which removes the
// inverse's stationary-phase error at the band edges and its delay. The linear impulse then sits at the sweep's
// arrival and harmonic n's impulse L·ln(n) before it, in negative time.
func Analyse(rec []float64, fs int, p Params, o Options) (*Result, error) {
	res, err := analyse(rec, fs, p, o)
	if err != nil && p.Marker {
		// The marker can be lost while the sweep survives: a player or the DEQX's input switch swallows the start of
		// the file. The sweep alone then still locates itself (MarkerAt says -1).
		q := p
		q.Marker = false
		if r, err2 := analyse(rec, fs, q, o); err2 == nil {
			return r, nil
		}
	}
	return res, err
}

// preArrivalNoise is the mean power of h from up to 90 ms before the peak to 5 ms before it (clear of the impulse's
// own ringing, and stopping short of the 2nd harmonic's impulse, which a log sweep puts earlier), relative to the
// peak's power, in dB.
func preArrivalNoise(at func(int) float64, pk, fs int, q Params) float64 {
	far := 0.09
	if h2 := q.Seconds * math.Ln2 / math.Log(q.To/q.From); h2*0.6 < far {
		far = h2 * 0.6
	}
	from, to := pk-int(far*float64(fs)), pk-int(0.005*float64(fs))
	if to <= from {
		return math.NaN()
	}
	var s float64
	for i := from; i < to; i++ {
		s += at(i) * at(i)
	}
	peak := at(pk) * at(pk)
	return 10 * math.Log10(math.Max(s/float64(to-from), 1e-30)/math.Max(peak, 1e-30))
}

func analyse(rec []float64, fs int, p Params, o Options) (*Result, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	switch {
	case fs < 8000 || fs > 192000:
		return nil, fmt.Errorf("sweep: recording rate %d Hz is not usable", fs)
	case p.To > float64(fs)/2:
		return nil, fmt.Errorf("sweep: the sweep reaches %g Hz, above the recording's Nyquist (%d Hz)", p.To, fs/2)
	}
	if err := ValidIRSeconds(o.IRSeconds); err != nil {
		return nil, err
	}
	if o.IRSeconds == 0 {
		o.IRSeconds = defaultIRSeconds
	}
	if o.OutFS == 0 {
		o.OutFS = fs
	}
	q := p
	q.FS = fs // the same continuous sweep, at the recording's rate
	x := q.Sweep()
	nx := len(x)
	if len(rec) < nx {
		return nil, fmt.Errorf("sweep: the recording (%.2f s) is shorter than the sweep (%.2f s)", float64(len(rec))/float64(fs), q.Duration())
	}

	res := &Result{FS: o.OutFS, MarkerAt: -1}
	r := make([]float64, len(rec))
	var mean, pk float64
	for _, v := range rec {
		mean += v
		pk = math.Max(pk, math.Abs(v))
	}
	mean /= float64(len(rec))
	for i, v := range rec {
		r[i] = v - mean // a DC offset would otherwise be divided by the sweep's empty bin 0
	}
	res.PeakDBFS = db(pk)
	res.Clipped = pk >= clipAt
	if pk == 0 {
		return nil, fmt.Errorf("sweep: the recording is silent: %w", ErrNoSweep)
	}

	inv := q.farina(x) // unscaled: the equalisation below divides by what it makes of the sweep, scale included
	// Locate: the inverse filter is a matched filter, so the sweep's arrival is where its output peaks, N−1 later.
	lo, hi := 0, len(r)+nx-1
	if q.Marker {
		m := q.MarkerSignal()
		c := convolveOLA(r, reversed(m))
		mi := argmaxAbs(c) - (len(m) - 1)
		res.MarkerAt = float64(mi) / float64(fs)
		expected := mi + q.SweepStart() - q.MarkerStart()
		// Silence the marker and the room's answer to it, so it leaves nothing in the deconvolution.
		for i := max(0, mi-len(m)); i < min(len(r), mi+len(m)+int(0.8*MarkerGap*float64(fs))); i++ {
			r[i] = 0
		}
		w := fs / 50 // the marker and the sweep take the same path: 20 ms covers any jitter in between
		lo, hi = max(0, expected+nx-1-w), min(hi, expected+nx-1+w)
	}
	d := convolveOLA(r, inv)
	if lo >= hi {
		return nil, fmt.Errorf("sweep: the marker leaves no room for the sweep: %w", ErrNoSweep)
	}
	pi := lo + argmaxAbs(d[lo:hi])
	var ss float64
	for _, v := range d {
		ss += v * v
	}
	if rms := math.Sqrt(ss / float64(len(d))); rms == 0 || db(math.Abs(d[pi])/rms) < minPeakToRMSDB {
		return nil, ErrNoSweep
	}
	arrival := pi - (nx - 1)
	if arrival < 0 {
		return nil, errors.New("sweep: the recording starts after the sweep did; start recording earlier")
	}
	if arrival+nx > len(r) {
		return nil, errors.New("sweep: the recording ends before the sweep does; record for longer")
	}
	// The room's decay after the sweep's last (highest) frequencies is part of the impulse: without it the late part
	// of the impulse would be regularised nothing, stored as if measured.
	irLen := int(math.Round(o.IRSeconds * float64(fs)))
	if need := min(irLen, fs/2); len(r)-(arrival+nx) < need {
		return nil, fmt.Errorf("sweep: the recording stops %.2f s after the sweep; record at least %.1f s past it",
			float64(len(r)-(arrival+nx))/float64(fs), float64(need)/float64(fs))
	}

	// Deconvolve the stretch that holds the sweep and the room's decay after it.
	lead := fs / 10
	c0 := max(0, arrival-lead)
	c1 := min(len(r), arrival+nx+irLen+lead)
	seg := r[c0:c1]
	n := dsp.NextPow2(max(len(seg), arrival-c0+irLen+lead) + nx) // positive and negative times never meet
	h := deconvolve(seg, x, inv, n)
	at := func(i int) float64 { return h[((i%n)+n)%n] }
	w5 := fs / 200
	p0 := arrival - c0
	pk0 := p0 - w5
	for i := p0 - w5; i <= p0+w5; i++ { // the deconvolution's own peak, which may differ from the matched filter's by a sample
		if math.Abs(at(i)) > math.Abs(at(pk0)) {
			pk0 = i
		}
	}
	res.SweepAt = float64(c0+pk0) / float64(fs)
	res.NoiseDB = preArrivalNoise(at, pk0, fs, q)

	if err := res.linear(at, pk0, fs, o); err != nil {
		return nil, err
	}
	res.distortion(at, pk0, q, irLen, o.Cal)
	if o.Cal != nil {
		if spl, ok := o.Cal.FullScaleSPL(); ok {
			off := spl + p.LevelDB
			res.SPLOffsetDB = &off
		}
	}
	return res, nil
}

// deconvolve returns n samples of IFFT(R·I·conj(E)/(|E|²+ε²)), E = X·I: the recording through the inverse filter,
// divided by what the inverse makes of the sweep itself.
func deconvolve(seg, x, inv []float64, n int) []float64 {
	spec := func(v []float64) []complex128 {
		b := make([]complex128, n)
		for i, s := range v {
			b[i] = complex(s, 0)
		}
		dsp.FFT(b)
		return b
	}
	R, X, I := spec(seg), spec(x), spec(inv)
	var emax float64
	for k := range X {
		X[k] *= I[k] // E
		emax = math.Max(emax, cmplx.Abs(X[k]))
	}
	eps := emax * regularisation
	for k := range R {
		e := X[k]
		R[k] = R[k] * I[k] * cmplx.Conj(e) / complex(real(e)*real(e)+imag(e)*imag(e)+eps*eps, 0)
	}
	dsp.IFFT(R)
	h := make([]float64, n)
	for i := range h {
		h[i] = real(R[i])
	}
	return h
}

// linear cuts the impulse out around peak pk (an index for at), brings it to o.OutFS, removes the microphone's
// response and places the peak exactly PreDelay in.
func (res *Result) linear(at func(int) float64, pk, fs int, o Options) error {
	const margin = 256 // input samples either side, for the resampler's kernel and the calibration's settling
	pre := int(math.Round(PreDelay * float64(fs)))
	irLen := int(math.Round(o.IRSeconds * float64(fs)))
	seg := make([]float64, margin+pre+irLen+margin)
	for i := range seg {
		seg[i] = at(pk - pre - margin + i)
	}
	out := seg
	if o.OutFS != fs {
		var err error
		if out, err = resample.FIR(seg, fs, o.OutFS); err != nil {
			return fmt.Errorf("sweep: %w", err)
		}
	}
	if o.Cal != nil {
		out = o.Cal.Correct(out, o.OutFS)
	}
	ratio := float64(o.OutFS) / float64(fs)
	pre2 := int(math.Round(PreDelay * float64(o.OutFS)))
	len2 := int(math.Round(o.IRSeconds * float64(o.OutFS)))
	expected := int(math.Round(float64(margin+pre) * ratio))
	w := max(2, o.OutFS/1000) // the peak moves by a sample or two at most
	best := expected
	for i := expected - w; i <= expected+w; i++ {
		if i >= 0 && i < len(out) && math.Abs(out[i]) > math.Abs(out[best]) {
			best = i
		}
	}
	res.IR = make([]float64, len2)
	for i := range res.IR {
		if j := best - pre2 + i; j >= 0 && j < len(out) {
			res.IR[i] = out[j]
		}
	}
	return nil
}

// distortion reads each order's impulse through the same window and compares harmonic n at n·f with the
// fundamental at f, both corrected for the microphone. The result has the shape of the unit-sweep analysis
// (measure.Distortion), so GET /api/measure/{id}/distortion serves both alike. The noise floor is the same window
// over the last stretch of the stored impulse, where only noise and the room's late decay remain.
func (res *Result) distortion(at func(int) float64, pk int, q Params, irLen int, cal *miccal.Cal) {
	fs := q.FS
	top := 1
	for k := 2; k <= maxOrder && float64(k)*q.From < q.To; k++ {
		top = k
	}
	if top < 2 {
		return
	}
	win := math.Min(0.9*q.Rate()*math.Log(float64(top)/float64(top-1)), maxDistWindow)
	wl := int(win * float64(fs))
	pre := int(math.Round(math.Min(PreDelay, win/10) * float64(fs)))
	nf := dsp.NextPow2(max(65536, 2*wl))
	binHz := float64(fs) / float64(nf)
	read := func(start int) (raw, windowed []float64) {
		raw = make([]float64, wl)
		windowed = make([]float64, wl)
		fade := wl / 5
		for i := range raw {
			v := at(start + i)
			raw[i] = v
			if i < pre { // half-Hann rise over the pre-roll
				v *= 0.5 * (1 - math.Cos(math.Pi*float64(i)/float64(pre)))
			}
			if j := i - (wl - fade); j >= 0 {
				v *= 0.5 * (1 + math.Cos(math.Pi*float64(j)/float64(fade)))
			}
			windowed[i] = v
		}
		return raw, windowed
	}
	spectrum := func(seg []float64) []float64 {
		s, _ := dsp.SmoothedSpectrumDB(seg, fs, nf, distSmoothing)
		return s
	}
	d := &measure.Distortion{
		FS: fs, Sweep: measure.Sweep{StartHz: q.From, RateS: q.Rate()},
		TopHz: math.Min(q.To, 0.45*float64(fs)), SmoothOct: distSmoothing,
	}
	spectra := make([][]float64, top+1)
	for k := 1; k <= top; k++ {
		raw, w := read(pk - int(math.Round(q.HarmonicDelay(k)*float64(fs))) - pre)
		spectra[k] = spectrum(w)
		if k >= 2 {
			d.Orders = append(d.Orders, k)
			d.Harmonics = append(d.Harmonics, measure.HarmonicIR{
				Order: k, OffsetMs: 1000 * q.HarmonicDelay(k), WindowMs: 1000 * win, PreMs: 1000 * float64(pre) / float64(fs), IR: raw,
			})
		}
	}
	_, nw := read(pk + max(irLen-wl, wl))
	noise := spectrum(nw)
	level := func(s []float64, f float64) float64 {
		x := f / binHz
		i := int(x)
		if i+1 >= len(s) {
			return s[len(s)-1]
		}
		v := s[i] + (x-float64(i))*(s[i+1]-s[i])
		if cal != nil {
			v -= cal.DBAt(f)
		}
		return v
	}
	lo := math.Max(q.From, 2/win)
	for i := 0; ; i++ {
		f := lo * math.Pow(2, float64(i)/distPerOctave)
		if 2*f > d.TopHz*(1+1e-9) {
			break
		}
		fund := level(spectra[1], f)
		pt := measure.DistortionPoint{Hz: f, FundDB: fund, H: make([]*float64, len(d.Orders)), Noise: make([]*float64, len(d.Orders))}
		var sum, nsum float64
		for j, k := range d.Orders {
			kf := float64(k) * f
			if kf > d.TopHz*(1+1e-9) {
				continue
			}
			h := level(spectra[k], kf) - fund
			nz := level(noise, kf) - fund
			pt.H[j], pt.Noise[j] = &h, &nz
			sum += math.Pow(10, h/10)
			nsum += math.Pow(10, nz/10)
		}
		thd, thdN := 100*math.Sqrt(sum), 100*math.Sqrt(nsum)
		pt.THDPct, pt.THDNoisePct = &thd, &thdN
		d.Points = append(d.Points, pt)
	}
	res.Distortion = d
	res.DistortionWindow = win
}

// convolveOLA is the full linear convolution of a long signal with a kernel, by overlap-add in blocks twice the
// kernel's length, so memory stays proportional to the kernel rather than to the recording.
func convolveOLA(sig, k []float64) []float64 {
	if len(sig) == 0 || len(k) == 0 {
		return nil
	}
	n := dsp.NextPow2(2 * len(k))
	step := n - len(k) + 1
	K := make([]complex128, n)
	for i, v := range k {
		K[i] = complex(v, 0)
	}
	dsp.FFT(K)
	out := make([]float64, len(sig)+len(k)-1)
	buf := make([]complex128, n)
	for s := 0; s < len(sig); s += step {
		clear(buf)
		for i := 0; i < step && s+i < len(sig); i++ {
			buf[i] = complex(sig[s+i], 0)
		}
		dsp.FFT(buf)
		for i := range buf {
			buf[i] *= K[i]
		}
		dsp.IFFT(buf)
		for i := 0; i < n && s+i < len(out); i++ {
			out[s+i] += real(buf[i])
		}
	}
	return out
}

func reversed(x []float64) []float64 {
	out := make([]float64, len(x))
	for i, v := range x {
		out[len(x)-1-i] = v
	}
	return out
}

func argmaxAbs(x []float64) int {
	var bi int
	var m float64
	for i, v := range x {
		if a := math.Abs(v); a > m {
			bi, m = i, a
		}
	}
	return bi
}

func db(x float64) float64 { return 20 * math.Log10(math.Max(x, 1e-12)) }
