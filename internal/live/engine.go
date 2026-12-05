// Package live measures the room's transfer function from music: the gateway plays a track through the streamer,
// records the microphone continuously, and compares the two (dual-channel FFT analysis, as Smaart or REW's RTA
// transfer function do).
//
//   - Alignment: the recording is matched to the decoded track by a PHAT-weighted cross-correlation, first over a
//     wide window (the streamer's start-up latency is unknown), then every couple of seconds around the prediction.
//   - Clock drift: the microphone (UMIK-1) and the DEQX run on separate crystals, tens of ppm apart. Every
//     re-alignment adds a point (capture sample → track position); a least-squares line through the recent points
//     is the mapping, and its slope the drift. The track is read at the mapped, fractional positions (windowed-sinc
//     interpolation), so each analysis block lines up to a fraction of a sample.
//   - Transfer function: Hann-windowed blocks with 50 % overlap; auto- and cross-spectra averaged exponentially
//     for the live view and cumulatively per "state" (what the DEQX was playing through), H = Sxy/Sxx and the
//     coherence γ² = |Sxy|²/(Sxx·Syy). Read on a log-frequency grid with fractional-octave smoothing.
//   - Two inputs (stereo music, both speakers playing): the two-input least-squares estimate per bin, which
//     separates the left and right speakers wherever the channels differ, and the multiple coherence. Where the
//     channels are alike (mono bass, centred vocals) the sides cannot be told apart and their trust drops; the sum
//     (L+R as one input) is always available.
//
// Nothing here knows about the gateway; it is fed samples and state keys and asked for curves.
package live

import (
	"errors"
	"fmt"
	"math"
	"math/cmplx"
	"slices"

	"github.com/fim/odx/internal/dsp"
)

// Config tunes an Engine. Zero values take the defaults.
type Config struct {
	FS     int // sample rate of the track and the capture; default 48000
	NFFT   int // analysis block; default 16384 (2.9 Hz bins at 48 kHz)
	Inputs int // 1 (the track as one signal) or 2 (left and right separately); default 1
	// Tau is the live view's averaging time constant, in seconds; default 4.
	Tau float64
	// RealignEvery is how often the alignment is checked, in seconds; default 2.
	RealignEvery float64
	// Settle is how long after a state change blocks are left out (the switch itself, and the room's decay of what
	// played before), in seconds; default 1.5.
	Settle float64
	// SearchSeconds is how far apart the track and the recording may start; default 15.
	SearchSeconds float64
	// NoDrift fixes the clock ratio at 1 (for tests: the control that shows drift matters).
	NoDrift bool
}

func (c *Config) defaults() {
	if c.FS == 0 {
		c.FS = 48000
	}
	if c.NFFT == 0 {
		c.NFFT = 16384
	}
	if c.Inputs == 0 {
		c.Inputs = 1
	}
	if c.Tau == 0 {
		c.Tau = 4
	}
	if c.RealignEvery == 0 {
		c.RealignEvery = 2
	}
	if c.Settle == 0 {
		c.Settle = 1.5
	}
	if c.SearchSeconds == 0 {
		c.SearchSeconds = 15
	}
}

const (
	acquireLen       = 1 << 17 // 2.7 s at 48 kHz: the block matched over the wide window
	realignLen       = 1 << 16 // 1.4 s: the block checked around the prediction
	realignMaxLag    = 200     // samples either side of the prediction
	acquireQualityDB = 25      // a PHAT peak this far above the correlation's RMS is a match (noise reaches ~15 dB)
	// realignQualityDB is lower than acquire's: the search spans ±realignMaxLag samples, where noise alone peaks near
	// 11 dB. At a listening seat (2026-11-11, UMIK at the seat, reverberant room) 0.68 s blocks read 12–19 dB and the
	// lock kept dropping at 18; 1.4 s blocks gain ~3 dB.
	realignQualityDB = 14
	// fitOutlier is how far (samples) a point may sit from the drift line and still be fitted; trustLag is the largest
	// correction a fitted lock accepts as a point (drift moves the alignment by hundredths of a sample per second):
	// beyond it the check counts as a miss, so a false match never becomes a point, and a real skip still unlocks
	// after maxBadRealigns.
	fitOutlier       = 8
	trustLag         = 24
	blockMaxLag      = 12     // samples either side of the line a block's own lag is looked for
	stepDB           = 6      // how much clearer a match beyond the trusted window must be to count as a step
	maxBadRealigns   = 4      // in a row, with music playing: the lock is lost (a skip, a seek, a stall)
	maxDrift         = 500e-6 // a clock further off than this is not a clock difference
	fitWindowSeconds = 120    // the drift line is fitted to this much recent history
	minFitSpan       = 3      // seconds of history before the slope is fitted at all
	silentRef        = 1e-3   // a block whose track RMS is below −60 dBFS is not analysed
	preDelaySeconds  = 0.003  // stored impulses put their peak here, as the unit's own sweeps do
	// maxHeldSeconds bounds the recording held for blocks still waiting to be analysed (a quiet passage gives the
	// alignment nothing to check, so no block can be analysed): older samples are dropped, and their blocks with them.
	maxHeldSeconds = 10
	// maxQuietRealigns is how many alignment checks in a row may find the track quiet (or not playing) before the
	// lock is dropped and the wide search runs again: after a long pause the streamer may have moved on.
	maxQuietRealigns = 30
	// gapSeconds is the shortest run of exact zeros taken for a recording without a microphone: the gateway fills a
	// browser microphone's absence with digital silence (so the recording keeps pace with what plays), and a real
	// microphone's noise never holds exactly zero for 10 ms.
	gapSeconds = 0.01
)

// Status is how the alignment stands.
type Status struct {
	Locked bool `json:"locked"`
	// DriftPPM is how much faster the microphone's clock runs than the DEQX's, in parts per million.
	DriftPPM float64 `json:"driftPpm"`
	// OffsetSeconds is the recording time at which the track's start arrived at the microphone.
	OffsetSeconds float64 `json:"offsetSeconds"`
	// Position is how far into the track the latest recorded sample is, in seconds.
	Position float64 `json:"position"`
	// Captured is how much has been recorded, in seconds.
	Captured float64 `json:"captured"`
	// QualityDB is the last alignment's correlation peak above its RMS.
	QualityDB float64 `json:"qualityDb"`
	// Blocks counts the analysed blocks.
	Blocks int `json:"blocks"`
	// Points are the alignment points the drift line is fitted to; ScatterSamples their RMS distance from it, and
	// Rejected the checks refused (a weak peak, or a lag the fitted lock does not trust). For diagnosing a lock.
	Points         int     `json:"points"`
	ScatterSamples float64 `json:"scatterSamples"`
	Rejected       int     `json:"rejected"`
	// Checks counts the alignment checks made against music (refused ones included); Losses the times a held lock was
	// lost because checks kept failing (a skip, a stall, a seek). A quiet passage dropping the lock is not a loss.
	Checks int `json:"checks"`
	Losses int `json:"losses"`
	// Recent are the last alignment checks as [lag in samples, quality in dB], oldest first.
	Recent [][2]float64 `json:"recent,omitempty"`
}

// Mark is a state change on the timeline.
type Mark struct {
	Key string  `json:"key"`
	At  float64 `json:"at"` // seconds into the recording
}

type change struct {
	key string
	at  int64
}

type point struct{ c, r float64 }

// acc holds averaged spectra (half spectrum, NFFT/2+1 bins). Input 2's terms are nil with one input.
type acc struct {
	key           string
	blocks        int
	s11, s22, syy []float64
	s12, s1y, s2y []complex128
}

func newAcc(key string, bins, inputs int) *acc {
	a := &acc{key: key, s11: make([]float64, bins), syy: make([]float64, bins), s1y: make([]complex128, bins)}
	if inputs == 2 {
		a.s22, a.s12, a.s2y = make([]float64, bins), make([]complex128, bins), make([]complex128, bins)
	}
	return a
}

// Engine is not safe for concurrent use; the gateway serialises it.
type Engine struct {
	cfg  Config
	ref  [][]float32 // one or two channels
	mono []float32   // what the alignment matches: the sum of the channels
	// refBase is the reference position of ref[..][0]: 0 for a whole track; with a streamed reference (NewStream),
	// how much of its start has been dropped.
	refBase int64
	stream  bool

	cap     []float64 // recorded samples from capBase on
	capBase int64

	locked      bool
	a, b        float64 // track position = a + b·capture index
	points      []point
	coarse      bool  // points holds only the wide search's point
	fitted      bool  // the slope has been fitted to points spanning minFitSpan
	pointEnd    int64 // the end of the block the last point was measured on
	lastRealign int64
	lastAcquire int64
	bad         int
	quiet       int // alignment checks in a row that found the track quiet
	quality     float64
	rejected    int  // alignment checks refused, in all
	checks      int  // alignment checks made against music, in all
	losses      int  // locks lost to failing checks
	stepSeen    bool // the last check found a clear jump beyond the trusted window (stepLag): a step if the next agrees
	stepLag     float64
	steps       int          // steps followed
	recent      [][2]float64 // the last alignment checks: lag (samples) and quality (dB)

	nextBlock int64
	changes   []change
	live      *acc
	states    map[string]*acc
	blocks    int
	window    []float64
	alpha     float64
}

// New makes an engine for a track: ref holds its channels at cfg.FS (one, or left and right for two inputs).
func New(cfg Config, ref [][]float32) (*Engine, error) {
	cfg.defaults()
	switch {
	case cfg.Inputs != 1 && cfg.Inputs != 2:
		return nil, fmt.Errorf("live: %d inputs: want 1 or 2", cfg.Inputs)
	case len(ref) != cfg.Inputs:
		return nil, fmt.Errorf("live: %d reference channels for %d inputs", len(ref), cfg.Inputs)
	case cfg.NFFT < 1024 || cfg.NFFT&(cfg.NFFT-1) != 0:
		return nil, fmt.Errorf("live: block %d is not a power of two ≥ 1024", cfg.NFFT)
	case len(ref[0]) < cfg.NFFT*2:
		return nil, errors.New("live: the track is too short to analyse")
	}
	e := newEngine(cfg)
	e.ref = ref
	e.mono = ref[0]
	if len(ref) == 2 {
		if len(ref[1]) != len(ref[0]) {
			return nil, errors.New("live: the reference channels differ in length")
		}
		e.mono = make([]float32, len(ref[0]))
		for i := range e.mono {
			e.mono[i] = ref[0][i] + ref[1][i]
		}
	}
	return e, nil
}

// refKeepSeconds is how much of a streamed reference the engine keeps (the wide search looks SearchSeconds either
// side of the recording, and blocks wait up to maxHeldSeconds); refTrimSeconds how far past that it grows before the
// oldest is dropped.
const (
	refKeepSeconds = 30
	refTrimSeconds = 5
)

// NewStream makes an engine whose reference is not a whole track but arrives while it plays (WriteRef): what a
// network player is sending to the DEQX now. Reference position p is what should be heard p samples after the
// recording began, as best the sender knows; the alignment finds by how much that is off (up to SearchSeconds) and
// follows the clocks' drift, as with a track.
func NewStream(cfg Config) (*Engine, error) {
	cfg.defaults()
	switch {
	case cfg.Inputs != 1 && cfg.Inputs != 2:
		return nil, fmt.Errorf("live: %d inputs: want 1 or 2", cfg.Inputs)
	case cfg.NFFT < 1024 || cfg.NFFT&(cfg.NFFT-1) != 0:
		return nil, fmt.Errorf("live: block %d is not a power of two ≥ 1024", cfg.NFFT)
	case cfg.SearchSeconds+maxHeldSeconds > refKeepSeconds:
		return nil, fmt.Errorf("live: a streamed reference keeps %d s: too little to search %g s", refKeepSeconds, cfg.SearchSeconds)
	}
	e := newEngine(cfg)
	e.stream = true
	e.ref = make([][]float32, cfg.Inputs)
	return e, nil
}

// WriteRef appends to a streamed reference: one slice per input, all the same length. It panics on an engine made
// with New, or with the wrong number of channels: both are programming errors.
func (e *Engine) WriteRef(chans ...[]float32) {
	if !e.stream || len(chans) != e.cfg.Inputs || (len(chans) == 2 && len(chans[0]) != len(chans[1])) {
		panic("live: WriteRef needs a streamed engine and one equal-length slice per input")
	}
	for j, c := range chans {
		e.ref[j] = append(e.ref[j], c...)
	}
	if len(chans) == 1 {
		e.mono = e.ref[0]
	} else {
		for i := range chans[0] {
			e.mono = append(e.mono, chans[0][i]+chans[1][i])
		}
	}
	fs := e.cfg.FS
	if drop := len(e.mono) - refKeepSeconds*fs; drop > refTrimSeconds*fs {
		for j := range e.ref {
			e.ref[j] = slices.Clone(e.ref[j][drop:]) // copy, so the dropped history can be freed
		}
		if len(e.ref) == 1 {
			e.mono = e.ref[0]
		} else {
			e.mono = slices.Clone(e.mono[drop:])
		}
		e.refBase += int64(drop)
	}
}

// RefEnd is the reference position just past what a streamed reference holds.
func (e *Engine) RefEnd() int64 { return e.refBase + int64(len(e.mono)) }

func newEngine(cfg Config) *Engine {
	e := &Engine{cfg: cfg, b: 1, states: map[string]*acc{}, lastAcquire: math.MinInt64 / 2, lastRealign: math.MinInt64 / 2}
	n := cfg.NFFT
	e.window = make([]float64, n)
	for i := range e.window {
		e.window[i] = 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/float64(n))
	}
	hop := float64(n / 2)
	e.alpha = 1 - math.Exp(-hop/(cfg.Tau*float64(cfg.FS)))
	return e
}

// refRead fills out with reference channel x at reference positions r0 + step·i; false if any is not held.
func (e *Engine) refRead(x []float32, r0, step float64, out []float64) bool {
	return resample(x, r0-float64(e.refBase), step, out)
}

func (e *Engine) total() int64 { return e.capBase + int64(len(e.cap)) }

// capAt is the recorded block [from, from+n), or nil if it is not held.
func (e *Engine) capAt(from int64, n int) []float64 {
	i := from - e.capBase
	if i < 0 || i+int64(n) > int64(len(e.cap)) {
		return nil
	}
	return e.cap[i : i+int64(n)]
}

// SetState says that from now on the DEQX plays through state key: blocks recorded from here (after Settle) go into
// its own average, and the live view starts again.
func (e *Engine) SetState(key string) { e.SetStateAt(key, e.total()) }

// SetStateAt is SetState for a change at recording sample at, which may lie beyond what has been written (samples
// recorded but still on their way to the engine belong to the state before). Changes must come in order.
func (e *Engine) SetStateAt(key string, at int64) {
	n := len(e.changes)
	if n > 0 && e.changes[n-1].key == key {
		return
	}
	if n > 0 && at < e.changes[n-1].at {
		at = e.changes[n-1].at
	}
	e.changes = append(e.changes, change{key: key, at: at})
}

// Timeline lists the state changes, oldest first.
func (e *Engine) Timeline() []Mark {
	out := make([]Mark, len(e.changes))
	for i, c := range e.changes {
		out[i] = Mark{Key: c.key, At: float64(c.at) / float64(e.cfg.FS)}
	}
	return out
}

// Write adds recorded samples and analyses whatever they complete.
func (e *Engine) Write(samples []float64) {
	e.cap = append(e.cap, samples...)
	fs := int64(e.cfg.FS)
	if !e.locked && e.total()-e.lastAcquire >= fs/2 && len(e.cap) >= acquireLen {
		e.acquire()
	}
	if e.locked && e.total()-e.lastRealign >= int64(e.cfg.RealignEvery*float64(fs)) {
		e.realign()
	}
	// A block waits until the drift has been fitted and an alignment point lies past its end, so it is read through
	// the mapping between measured points, never extrapolated from them. The live view runs that much behind (about
	// RealignEvery plus a block).
	if e.locked && (e.fitted || e.cfg.NoDrift) {
		n := int64(e.cfg.NFFT)
		upTo := e.total()
		if !e.cfg.NoDrift {
			upTo = min(upTo, e.pointEnd)
		}
		for e.nextBlock+n <= upTo {
			e.block(e.nextBlock)
			e.nextBlock += n / 2
		}
	}
	keep := e.total() - acquireLen
	if e.locked && e.nextBlock < keep {
		keep = max(e.nextBlock, e.total()-maxHeldSeconds*fs) // blocks waiting longer than that are given up
	}
	if drop := keep - e.capBase; drop > 0 {
		e.cap = slices.Clone(e.cap[drop:]) // copy, so the dropped history can be freed
		e.capBase += drop
	}
	if e.nextBlock < e.capBase {
		e.nextBlock = e.capBase
	}
}

// acquire matches the latest recorded block against the track over the whole search window.
func (e *Engine) acquire() {
	e.lastAcquire = e.total()
	c0 := e.total() - acquireLen
	block := e.capAt(c0, acquireLen)
	if rms(block) < 1e-6 || e.gap(block) {
		return
	}
	s := int64(e.cfg.SearchSeconds * float64(e.cfg.FS))
	start := c0 - s // the region's first track position (may be before the track: zeros)
	region := make([]float64, acquireLen+2*s)
	for i := range region {
		if p := start + int64(i) - e.refBase; p >= 0 && p < int64(len(e.mono)) {
			region[i] = float64(e.mono[p])
		}
	}
	if rms(region) < silentRef/10 {
		return
	}
	o, q := offsetOf(region, block, e.cfg.FS)
	e.quality = q
	if q < acquireQualityDB {
		return
	}
	r := float64(start) + o
	e.points, e.coarse = []point{{c: float64(c0), r: r}}, true
	e.a = r - e.b*float64(c0)
	e.locked, e.bad = true, 0
	e.lastRealign = e.total()
	if e.nextBlock < c0 {
		e.nextBlock = c0
	}
}

// realign checks the mapping on the latest recorded stretch and refits it.
func (e *Engine) realign() {
	e.lastRealign = e.total()
	c0 := e.total() - realignLen
	block := e.capAt(c0, realignLen)
	if block == nil {
		return
	}
	if e.gap(block) {
		// The microphone is away. Whatever comes back (the same page reloaded, another device) records at a latency
		// of its own, so the lock is not worth keeping: it is dropped now, and the wide search finds the music once
		// a whole block of real recording has arrived. Blocks wait for an alignment point past their end, so none
		// holding the zeros is analysed in between.
		e.unlock()
		return
	}
	pred := make([]float64, realignLen)
	if !e.refRead(e.mono, e.a+e.b*float64(c0), e.b, pred) || rms(pred) < silentRef {
		// The track has not started, has ended, or is quiet here: nothing to check against. For long, and the lock
		// is given up, so the music is searched for afresh when it comes back.
		if e.quiet++; e.quiet >= maxQuietRealigns {
			e.unlock()
		}
		return
	}
	e.quiet = 0
	// A fitted lock looks only within trustLag of its prediction: a strong reflection further off must not be taken
	// for the arrival.
	window := realignMaxLag
	if e.fitted {
		window = trustLag
	}
	lag, q := lagOf(block, pred, window, e.cfg.FS)
	// Looked for wider too, for a step: a match far clearer than anything near the prediction.
	var farLag, farQ float64
	if e.fitted {
		farLag, farQ = lagOf(block, pred, realignMaxLag, e.cfg.FS)
	}
	// A parabola through a correlation peak is biased by up to a few tenths of a sample, depending on where between
	// samples the peak falls. Shifting the prediction by the estimate and correlating again measures a residual
	// near zero, where the bias vanishes.
	for iter := 0; iter < 3 && q >= realignQualityDB && math.Abs(lag) <= realignMaxLag-2; iter++ {
		if !e.refRead(e.mono, e.a+e.b*float64(c0)-e.b*lag, e.b, pred) {
			break
		}
		res, q2 := lagOf(block, pred, 4, e.cfg.FS)
		lag += res
		q = q2
		if math.Abs(res) < 0.005 {
			break
		}
	}
	e.quality = q
	e.checks++
	e.recent = append(e.recent, [2]float64{math.Round(lag*100) / 100, math.Round(q*10) / 10})
	if len(e.recent) > 30 {
		e.recent = e.recent[len(e.recent)-30:]
	}
	// A step: the recording jumped against the music (a browser that dropped a quantum, a stream that skipped) and
	// the clock did not change. Two clear checks in a row that agree on the same jump move the line by it, with its
	// slope as it was; fitting a slope through the jump instead would run the clock off to the drift limit.
	// A reflection is never this much clearer than the direct sound near the prediction: stepDB keeps a strong echo
	// from being taken for a step.
	if e.fitted && farQ >= realignQualityDB && farQ >= q+stepDB && math.Abs(farLag) > trustLag && math.Abs(farLag) <= realignMaxLag-2 {
		lag = farLag
		if e.stepSeen && math.Abs(lag-e.stepLag) <= 2 {
			e.a -= e.b * lag
			mid := float64(c0) + realignLen/2
			e.points = []point{{c: mid, r: e.a + e.b*mid}}
			e.pointEnd = c0 + realignLen
			e.stepSeen, e.steps, e.bad = false, e.steps+1, 0
			return
		}
		e.stepSeen, e.stepLag = true, lag
	} else {
		e.stepSeen = false
	}
	if q < realignQualityDB || math.Abs(lag) > realignMaxLag-2 || (e.fitted && math.Abs(lag) > trustLag) {
		e.rejected++
		if e.bad++; e.bad >= maxBadRealigns {
			e.losses++
			e.unlock() // lost: acquire again over the wide window
		}
		return
	}
	e.bad = 0
	mid := float64(c0) + realignLen/2
	if e.coarse {
		// The wide search's point is good to a few samples only: the fine points replace it.
		e.points, e.coarse = e.points[:0], false
	}
	e.points = append(e.points, point{c: mid, r: e.a + e.b*mid - e.b*lag})
	e.pointEnd = c0 + realignLen
	e.fit()
}

// unlock drops the lock: the next Write searches the wide window again.
func (e *Engine) unlock() {
	e.locked, e.points, e.fitted, e.coarse = false, nil, false, false
	e.bad, e.quiet = 0, 0
}

// fit is the least-squares line through the recent points, its slope held at the last value until the history spans
// minFitSpan seconds (and at 1 with NoDrift).
func (e *Engine) fit() {
	fs := float64(e.cfg.FS)
	from := float64(e.total()) - fitWindowSeconds*fs
	i := 0
	for i < len(e.points)-2 && e.points[i].c < from {
		i++
	}
	e.points = e.points[i:]
	ps := e.points
	span := ps[len(ps)-1].c - ps[0].c
	if !e.cfg.NoDrift && len(ps) >= 2 && span >= minFitSpan*fs {
		// A false match (a weak peak elsewhere in the search) sits far off the line and drags a least-squares slope
		// (seen live: −264 ppm for clocks ~1 ppm apart). The median line ignores it; the points near that line are
		// then fitted by least squares for precision.
		a, b := medianLine(ps)
		if kept := within(ps, a, b, fitOutlier); len(kept) >= 2 && kept[len(kept)-1].c-kept[0].c >= minFitSpan*fs {
			a, b = lineFit(kept)
		}
		e.b = math.Max(1-maxDrift, math.Min(1+maxDrift, b))
		e.fitted = true
		e.a = a + (b-e.b)*meanC(ps) // the clamped slope through the same centre
		return
	}
	if e.cfg.NoDrift {
		e.b = 1
	}
	var s float64
	for _, p := range ps {
		s += p.r - e.b*p.c
	}
	e.a = s / float64(len(ps))
}

// lineFit is the least-squares line r = a + b·c through ps.
func lineFit(ps []point) (a, b float64) {
	mc, mr := meanC(ps), 0.0
	for _, p := range ps {
		mr += p.r
	}
	mr /= float64(len(ps))
	var sxy, sxx float64
	for _, p := range ps {
		sxy += (p.c - mc) * (p.r - mr)
		sxx += (p.c - mc) * (p.c - mc)
	}
	b = sxy / sxx
	return mr - b*mc, b
}

// medianLine is the Theil–Sen line through ps: the median of the pairwise slopes, and the median intercept for it.
func medianLine(ps []point) (a, b float64) {
	var slopes []float64
	for i := range ps {
		for j := i + 1; j < len(ps); j++ {
			if dc := ps[j].c - ps[i].c; dc > 0 {
				slopes = append(slopes, (ps[j].r-ps[i].r)/dc)
			}
		}
	}
	if len(slopes) == 0 {
		return lineFit(ps)
	}
	b = median(slopes)
	ints := make([]float64, len(ps))
	for i, p := range ps {
		ints[i] = p.r - b*p.c
	}
	return median(ints), b
}

func median(v []float64) float64 {
	v = slices.Clone(v)
	slices.Sort(v)
	if n := len(v); n%2 == 1 {
		return v[n/2]
	} else {
		return (v[n/2-1] + v[n/2]) / 2
	}
}

func meanC(ps []point) float64 {
	var m float64
	for _, p := range ps {
		m += p.c
	}
	return m / float64(len(ps))
}

// within is the points no further than tol samples from the line a + b·c.
func within(ps []point, a, b, tol float64) []point {
	var out []point
	for _, p := range ps {
		if math.Abs(p.r-(a+b*p.c)) <= tol {
			out = append(out, p)
		}
	}
	return out
}

// stateAt is the state the block [from, from+n) belongs to, and whether it is clear of every change's settling
// time.
func (e *Engine) stateAt(from int64, n int) (string, bool) {
	settle := int64(e.cfg.Settle * float64(e.cfg.FS))
	key, ok := "", true
	for _, c := range e.changes {
		if c.at >= from+int64(n) {
			break
		}
		key = c.key
		ok = from >= c.at+settle
	}
	return key, ok
}

// block analyses the recorded block starting at c.
func (e *Engine) block(c int64) {
	n := e.cfg.NFFT
	y := e.capAt(c, n)
	if y == nil {
		return
	}
	key, clear := e.stateAt(c, n)
	if !clear || e.gap(y) {
		return // zeros would drag the averages down: the microphone heard nothing, the room was not silent
	}
	r0 := e.a + e.b*float64(c)
	// The fitted line is where the block is on average. The clocks also wander about it by a sample or two over
	// seconds (a browser resampling the microphone, a streamer's buffering), and a sample is 75° at 10 kHz: averaged
	// as they stand, such blocks cancel in the treble. So each block is placed by its own residual lag first, when
	// the match is clear enough to say what it is.
	if !e.cfg.NoDrift {
		pred := make([]float64, n)
		if e.refRead(e.mono, r0, e.b, pred) && rms(pred) >= silentRef {
			if lag, q := lagOf(y, pred, blockMaxLag, e.cfg.FS); q >= realignQualityDB && math.Abs(lag) <= blockMaxLag-2 {
				// The parabola's bias (see realign): measured again about the estimate, where it vanishes.
				if e.refRead(e.mono, r0-e.b*lag, e.b, pred) {
					if res, q2 := lagOf(y, pred, 4, e.cfg.FS); q2 >= realignQualityDB && math.Abs(res) < 1 {
						lag += res
					}
				}
				r0 -= e.b * lag
			}
		}
	}
	xs := make([][]float64, e.cfg.Inputs)
	var level float64
	for j := range xs {
		xs[j] = make([]float64, n)
		if !e.refRead(e.ref[j], r0, e.b, xs[j]) {
			return // before the track starts or after it ends
		}
		level += rms(xs[j])
	}
	if level < silentRef {
		return
	}
	Y := e.spectrum(y)
	X := make([][]complex128, len(xs))
	for j, x := range xs {
		X[j] = e.spectrum(x)
	}
	if e.live == nil || e.live.key != key {
		e.live = newAcc(key, n/2+1, e.cfg.Inputs)
	}
	e.add(e.live, X, Y, e.alpha)
	if key != "" {
		st := e.states[key]
		if st == nil {
			st = newAcc(key, n/2+1, e.cfg.Inputs)
			e.states[key] = st
		}
		e.add(st, X, Y, 0)
	}
	e.blocks++
}

func (e *Engine) spectrum(x []float64) []complex128 {
	a := make([]complex128, len(x))
	for i, v := range x {
		a[i] = complex(v*e.window[i], 0)
	}
	dsp.FFT(a)
	return a[:len(x)/2+1]
}

// add folds one block's spectra into a: exponentially with weight alpha, or summed when alpha is 0.
func (e *Engine) add(a *acc, X [][]complex128, Y []complex128, alpha float64) {
	keep, w := 1.0, 1.0
	if alpha > 0 {
		keep, w = 1-alpha, alpha
		if a.blocks == 0 {
			keep, w = 0, 1 // the first block starts the average rather than fading in from zero
		}
	}
	for k := range Y {
		x1, y := X[0][k], Y[k]
		a.s11[k] = keep*a.s11[k] + w*sq(x1)
		a.syy[k] = keep*a.syy[k] + w*sq(y)
		a.s1y[k] = complex(keep, 0)*a.s1y[k] + complex(w, 0)*cmplx.Conj(x1)*y
		if len(X) == 2 {
			x2 := X[1][k]
			a.s22[k] = keep*a.s22[k] + w*sq(x2)
			a.s12[k] = complex(keep, 0)*a.s12[k] + complex(w, 0)*cmplx.Conj(x1)*x2
			a.s2y[k] = complex(keep, 0)*a.s2y[k] + complex(w, 0)*cmplx.Conj(x2)*y
		}
	}
	a.blocks++
}

// gap reports whether x holds a run of exact zeros gapSeconds long: no microphone was recording.
func (e *Engine) gap(x []float64) bool {
	need := int(gapSeconds * float64(e.cfg.FS))
	run := 0
	for _, v := range x {
		if v != 0 {
			run = 0
		} else if run++; run >= need {
			return true
		}
	}
	return false
}

func sq(c complex128) float64 { return real(c)*real(c) + imag(c)*imag(c) }

func rms(x []float64) float64 {
	if len(x) == 0 {
		return 0
	}
	var s float64
	for _, v := range x {
		s += v * v
	}
	return math.Sqrt(s / float64(len(x)))
}

// Status reports the alignment.
func (e *Engine) Status() Status {
	fs := float64(e.cfg.FS)
	st := Status{Locked: e.locked, Captured: float64(e.total()) / fs, QualityDB: e.quality, Blocks: e.blocks, Points: len(e.points), Rejected: e.rejected, Checks: e.checks, Losses: e.losses, Recent: slices.Clone(e.recent)}
	if n := len(e.points); n > 0 && e.locked {
		var ss float64
		for _, p := range e.points {
			d := p.r - (e.a + e.b*p.c)
			ss += d * d
		}
		st.ScatterSamples = math.Sqrt(ss / float64(n))
	}
	if e.locked {
		st.DriftPPM = (1/e.b - 1) * 1e6
		st.OffsetSeconds = -e.a / e.b / fs
		st.Position = (e.a + e.b*float64(e.total())) / fs
	}
	return st
}
