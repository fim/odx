// Package audition is the DSP behind hearing a correction filter before it is installed: the gateway convolves
// the music it streams with the candidate filter, or with the filter installed on the unit, while the unit plays its
// pass-through bypass, and crossfades between them (docs/DESIGN.md, "Filter audition").
package audition

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/resample"
	"github.com/fim/odx/internal/unit"
)

// Branch is what the engine plays.
type Branch int

const (
	// Pass is the music untouched: with the unit in bypass, the speakers uncorrected. The engine starts and ends here.
	Pass Branch = iota
	// Installed is the music through the installed profile's filter (and its room EQ): what the unit plays when not
	// in bypass, attenuated by the engine's gain.
	Installed
	// Candidate is the music through the candidate filter (and the same room EQ), attenuated by the same gain.
	Candidate
)

func (b Branch) String() string {
	switch b {
	case Installed:
		return "installed"
	case Candidate:
		return "candidate"
	}
	return "pass"
}

const (
	// MaxBoostDB is the most a candidate filter may raise any frequency: its peak gain is taken off both branches as
	// attenuation, so this is also the most the audition turns the music down.
	MaxBoostDB = 12
	// MaxTaps is the longest filter, at its own rate, the engine takes (resampled to 192 kHz it is four times longer).
	MaxTaps = 16384
	// DefaultFade is the crossfade between branches.
	DefaultFade = 40 * time.Millisecond
)

// ErrBoost: the candidate raises some frequency by more than MaxBoostDB.
var ErrBoost = errors.New("audition: the candidate boosts by more than 12 dB")

// Filter is a stereo FIR at its own sample rate: L filters the stream's left channel, R its right.
type Filter struct {
	Rate int
	L, R []float64
}

func (f Filter) check(what string) error {
	switch {
	case f.Rate < 8000 || f.Rate > 384000:
		return fmt.Errorf("audition: the %s filter's rate %d Hz is not usable", what, f.Rate)
	case len(f.L) == 0 || len(f.R) == 0:
		return fmt.Errorf("audition: the %s filter is empty", what)
	case max(len(f.L), len(f.R)) > MaxTaps:
		return fmt.Errorf("audition: the %s filter has %d taps, more than %d", what, max(len(f.L), len(f.R)), MaxTaps)
	}
	for _, h := range [][]float64{f.L, f.R} {
		for _, v := range h {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return fmt.Errorf("audition: the %s filter is not finite", what)
			}
		}
	}
	return nil
}

// Config is what an engine plays.
type Config struct {
	Installed, Candidate Filter
	// EQ is room EQ the engine applies to both filtered branches: the installed profile's bands, when the unit's
	// bypass form does not carry them itself. Bands at or above the stream's Nyquist frequency are left out.
	EQ []unit.Band
	// Fade is the crossfade between branches; 0: DefaultFade.
	Fade time.Duration
}

// Engine runs the audition on PCM: s32le interleaved stereo in, the same out, as many frames as went in and none
// later (it adds no latency). Safe for concurrent use: the hub's pump calls Process while the gateway selects.
type Engine struct {
	cfg  Config
	gain float64 // linear, ≤ 1, on both filtered branches
	peak [2]float64

	mu    sync.Mutex
	rate  int
	prep  map[int]*prepared
	from  [3]float64 // branch weights when the fade began
	to    [3]float64 // and where it goes
	pos   int        // frames into the fade
	flen  int        // the fade's length at the current rate; 0 until a rate is known
	fadeS float64    // seconds
	sel   Branch
	done  chan struct{} // closed when the weights reach to
	last  time.Time     // when Process last ran
}

// prepared is the engine's state at one stream rate.
type prepared struct {
	c        *conv
	inst     *kernel
	cand     *kernel
	eqL, eqR []biquadState
}

type biquadState struct {
	b      analysis.Biquad
	s1, s2 float64
}

// New makes an engine playing Pass. It refuses a candidate boosting by more than MaxBoostDB, and sets the gain both
// filtered branches share to the larger of the two filters' peak gains (room EQ included) taken off: never above
// 0 dB net, and never raised to make up for a filter that only cuts.
func New(cfg Config) (*Engine, error) {
	if err := cfg.Installed.check("installed"); err != nil {
		return nil, err
	}
	if err := cfg.Candidate.check("candidate"); err != nil {
		return nil, err
	}
	if err := unit.ValidateBands(cfg.EQ); err != nil {
		return nil, fmt.Errorf("audition: the room EQ: %w", err)
	}
	if cfg.Fade <= 0 {
		cfg.Fade = DefaultFade
	}
	candAlone := max(PeakDB(cfg.Candidate.L, cfg.Candidate.Rate, nil), PeakDB(cfg.Candidate.R, cfg.Candidate.Rate, nil))
	if candAlone > MaxBoostDB+0.05 {
		return nil, fmt.Errorf("%w (it raises some frequency by %.1f dB)", ErrBoost, candAlone)
	}
	e := &Engine{cfg: cfg, prep: map[int]*prepared{}, fadeS: cfg.Fade.Seconds(), done: closed()}
	left, right := sideBands(cfg.EQ, "L"), sideBands(cfg.EQ, "R")
	e.peak[0] = max(PeakDB(cfg.Installed.L, cfg.Installed.Rate, left), PeakDB(cfg.Installed.R, cfg.Installed.Rate, right))
	e.peak[1] = max(PeakDB(cfg.Candidate.L, cfg.Candidate.Rate, left), PeakDB(cfg.Candidate.R, cfg.Candidate.Rate, right))
	e.gain = math.Pow(10, -max(0, e.peak[0], e.peak[1])/20)
	e.from[Pass], e.to[Pass] = 1, 1
	return e, nil
}

func closed() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// GainDB is the attenuation both filtered branches play with (≤ 0).
func (e *Engine) GainDB() float64 { return 20 * math.Log10(e.gain) }

// PeakDB is each filter's largest gain at any frequency, room EQ included: installed, then candidate.
func (e *Engine) PeaksDB() (installed, candidate float64) { return e.peak[0], e.peak[1] }

// Selected is the branch playing, or being faded to.
func (e *Engine) Selected() Branch {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.sel
}

// LastProcessed is when audio last went through the engine (zero: never).
func (e *Engine) LastProcessed() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.last
}

// Select fades to b over the engine's fade. The channel is closed when the fade has been processed, or when another
// Select or Force replaced it.
func (e *Engine) Select(b Branch) <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	cur := e.weights()
	close1(e.done)
	e.sel, e.from, e.to, e.pos = b, cur, [3]float64{}, 0
	e.to[b] = 1
	e.done = make(chan struct{})
	if cur == e.to {
		close(e.done)
	}
	return e.done
}

// Force switches to b at once: for when nothing is playing, so no fade can be heard (or wait for one).
func (e *Engine) Force(b Branch) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sel, e.from, e.to, e.pos = b, [3]float64{}, [3]float64{}, 0
	e.from[b], e.to[b] = 1, 1
	close1(e.done)
}

func close1(c chan struct{}) {
	select {
	case <-c:
	default:
		close(c)
	}
}

// weights is the mix now. Call with e.mu held.
func (e *Engine) weights() [3]float64 {
	if e.from == e.to || e.flen == 0 {
		if e.flen == 0 && e.from != e.to && e.pos == 0 {
			return e.from // no audio yet: the fade has not started
		}
		return e.to
	}
	return e.mix(e.pos)
}

// mix is the weights at frame pos of the fade: a raised cosine from from to to.
func (e *Engine) mix(pos int) [3]float64 {
	if pos >= e.flen {
		return e.to
	}
	r := 0.5 - 0.5*math.Cos(math.Pi*float64(pos)/float64(e.flen))
	var w [3]float64
	for i := range w {
		w[i] = e.from[i] + (e.to[i]-e.from[i])*r
	}
	return w
}

// Process runs s32le stereo frames at rate through the engine and returns them processed: the same bytes while it
// plays Pass with no fade under way.
func (e *Engine) Process(rate int, p []byte) []byte {
	n := len(p) / 8
	e.mu.Lock()
	defer e.mu.Unlock()
	e.last = time.Now()
	if n == 0 || rate <= 0 {
		return p
	}
	pr := e.at(rate)
	xl, xr := make([]float64, n), make([]float64, n)
	for i := 0; i < n; i++ {
		xl[i] = float64(int32(binary.LittleEndian.Uint32(p[8*i:]))) / (1 << 31)
		xr[i] = float64(int32(binary.LittleEndian.Uint32(p[8*i+4:]))) / (1 << 31)
	}
	el, er := xl, xr
	if len(pr.eqL)+len(pr.eqR) > 0 {
		el, er = append([]float64(nil), xl...), append([]float64(nil), xr...)
		runBiquads(pr.eqL, el)
		runBiquads(pr.eqR, er)
	}
	fading := e.from != e.to
	need := func(b Branch) bool { return e.to[b] != 0 || (fading && e.from[b] != 0) }
	var ks []*kernel
	var outs [][2][]float64
	var yi, yc [2][]float64
	if need(Installed) {
		yi = [2][]float64{make([]float64, n), make([]float64, n)}
		ks, outs = append(ks, pr.inst), append(outs, yi)
	}
	if need(Candidate) {
		yc = [2][]float64{make([]float64, n), make([]float64, n)}
		ks, outs = append(ks, pr.cand), append(outs, yc)
	}
	pr.c.process(el, er, ks, outs) // always: the history must be there when a branch is asked for
	if !fading && e.to[Pass] == 1 {
		return p
	}
	out := make([]byte, len(p))
	g := e.gain
	for i := 0; i < n; i++ {
		w := e.to
		if fading {
			w = e.mix(e.pos)
			e.pos++
		}
		l, r := w[Pass]*xl[i], w[Pass]*xr[i]
		if w[Installed] != 0 {
			l += w[Installed] * g * yi[0][i]
			r += w[Installed] * g * yi[1][i]
		}
		if w[Candidate] != 0 {
			l += w[Candidate] * g * yc[0][i]
			r += w[Candidate] * g * yc[1][i]
		}
		binary.LittleEndian.PutUint32(out[8*i:], uint32(toS32(l)))
		binary.LittleEndian.PutUint32(out[8*i+4:], uint32(toS32(r)))
	}
	if fading && e.pos >= e.flen {
		e.from, e.pos = e.to, 0
		close1(e.done)
	}
	return out
}

func toS32(v float64) int32 {
	v = math.Round(v * (1 << 31))
	switch {
	case v >= math.MaxInt32:
		return math.MaxInt32
	case v <= math.MinInt32:
		return math.MinInt32
	}
	return int32(v)
}

// at is the state for rate, prepared the first time that rate plays; a change of rate starts the history afresh (the
// hub restarts its output then anyway). Call with e.mu held.
func (e *Engine) at(rate int) *prepared {
	pr := e.prep[rate]
	if pr == nil {
		var err error
		if pr, err = e.prepare(rate); err != nil {
			// The filters were checked in New, and resampling them cannot fail for a rate the hub plays; a failure
			// here is a bug, and the safe answer to it is silence, not unfiltered music at the filtered level.
			panic(err)
		}
		e.prep[rate] = pr
	}
	if rate != e.rate {
		pr.c.reset()
		for _, s := range [][]biquadState{pr.eqL, pr.eqR} {
			for i := range s {
				s[i].s1, s[i].s2 = 0, 0
			}
		}
		e.rate = rate
		e.flen = max(1, int(math.Round(e.fadeS*float64(rate))))
	}
	return pr
}

func (e *Engine) prepare(rate int) (*prepared, error) {
	res := func(f Filter) ([]float64, []float64, error) {
		l, err := resample.FIR(f.L, f.Rate, rate)
		if err != nil {
			return nil, nil, err
		}
		r, err := resample.FIR(f.R, f.Rate, rate)
		return l, r, err
	}
	il, ir, err := res(e.cfg.Installed)
	if err != nil {
		return nil, err
	}
	cl, cr, err := res(e.cfg.Candidate)
	if err != nil {
		return nil, err
	}
	c := newConv(blockSize, max(len(il), len(ir), len(cl), len(cr)))
	pr := &prepared{c: c, inst: c.kernel(il, ir), cand: c.kernel(cl, cr)}
	for _, b := range sideBands(e.cfg.EQ, "L") {
		if b.Fc < float64(rate)/2 {
			pr.eqL = append(pr.eqL, biquadState{b: analysis.Peaking(rate, b.Fc, b.DB, b.Q)})
		}
	}
	for _, b := range sideBands(e.cfg.EQ, "R") {
		if b.Fc < float64(rate)/2 {
			pr.eqR = append(pr.eqR, biquadState{b: analysis.Peaking(rate, b.Fc, b.DB, b.Q)})
		}
	}
	return pr, nil
}

// sideBands are the bands acting on side ("L" or "R"): its own and those for both.
func sideBands(bands []unit.Band, side string) []unit.Band {
	var out []unit.Band
	for _, b := range bands {
		if b.Channel == "" || b.Channel == side {
			out = append(out, b)
		}
	}
	return out
}

// runBiquads runs x through the sections in place (transposed direct form II), keeping their state.
func runBiquads(s []biquadState, x []float64) {
	for k := range s {
		q := &s[k]
		b0, b1, b2, a1, a2 := q.b.B0, q.b.B1, q.b.B2, q.b.A1, q.b.A2
		s1, s2 := q.s1, q.s2
		for i, v := range x {
			y := b0*v + s1
			s1 = b1*v - a1*y + s2
			s2 = b2*v - a2*y
			x[i] = y
		}
		q.s1, q.s2 = s1, s2
	}
}

// PeakDB is the largest gain of the FIR h at rate, through bands (peaking sections at that rate; those at or above
// its Nyquist frequency left out), at any frequency up to Nyquist, read on a grid fine enough for any band the unit
// takes (Q ≤ 30) and any filter up to MaxTaps.
func PeakDB(h []float64, rate int, bands []unit.Band) float64 {
	n := 1 << 17
	for n < 8*len(h) {
		n <<= 1
	}
	f := newFFT(n)
	z := make([]complex128, n)
	for i, v := range h {
		z[i] = complex(v, 0)
	}
	f.forward(z)
	var bq []analysis.Biquad
	for _, b := range bands {
		if b.Fc < float64(rate)/2 {
			bq = append(bq, analysis.Peaking(rate, b.Fc, b.DB, b.Q))
		}
	}
	peak := math.Inf(-1)
	for k := 0; k <= n/2; k++ {
		m := 10 * math.Log10(math.Max(real(z[k])*real(z[k])+imag(z[k])*imag(z[k]), 1e-30))
		hz := float64(k) * float64(rate) / float64(n)
		for _, b := range bq {
			m += b.MagnitudeDB(hz, rate)
		}
		peak = math.Max(peak, m)
	}
	return peak
}
