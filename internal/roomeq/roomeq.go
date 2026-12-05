// Package roomeq proposes parametric-EQ cuts for the room's bass peaks from an in-room sweep taken at the listening
// position: the step DEQX leaves to the Para EQ page, done the way it was done by hand on 2026-11-08. It smooths the
// response, compares it with a target, and places one cut per peak until nothing sticks out any more. The target is
// either parametric (some room gain below the knee) or a curve: a preset (Presets) or an imported house curve.
//
// Cuts only by default: a narrow dip at the seat is a cancellation, and a boost there wastes amplifier power without
// filling it. Given MaxBoostDB, the design also fills dips, but only those it can fill: at least a third of an
// octave wide on the smoothed response (a narrower one is a null), wholly above the speaker's bass extension (where
// the response first comes within 6 dB of the target; below it the speaker has rolled off and a boost only drives
// the woofer harder), and never past MaxBoostDB, per band or summed with the other bands at any frequency. Dips
// left alone for those reasons are reported in Skipped, with why. Peaks and dips compete for the bands: each band
// goes to whichever is further from the target.
//
// ProposeResponse does the same from a magnitude response, typically the average of several mic positions around
// the seat (internal/average). Given the positions' spread as well, it prefers the peaks the positions agree on:
// every excess over the target is reduced by SpreadWeight standard deviations of the positions at that frequency
// before peaks are found, measured and sized. A room mode shows at every position with a small spread and keeps
// nearly all of its cut (about as deep as the peak at the quieter positions); a peak at one position only has a
// spread as large as the bump it leaves in the average and is left alone, because cutting it would carve a hole at
// every other position. Peaks (and dips) left alone that way are reported in Skipped.
package roomeq

import (
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/fim/odx/internal/average"
	"github.com/fim/odx/internal/unit"
)

// Params are the proposal's settings.
type Params struct {
	LowHz, HighHz       float64 // the range tamed
	RefLowHz, RefHighHz float64 // the band whose level counts as 0 dB
	RoomGainDB          float64 // how far above that level the bass may sit below KneeHz
	KneeHz              float64 // the room-gain allowance holds below this and tapers to nothing at HighHz
	SmoothOctaves       float64
	MaxBands            int
	MaxCutDB            float64
	ToleranceDB         float64 // peaks this far above the target are left alone
	// TiltDBPerOct slopes the whole target by this much per octave about the middle of the reference band
	// (geometric), so the reference level still reads 0 dB; negative lets the bass sit higher. Within ±3.
	TiltDBPerOct float64
	// SpreadWeight is how many standard deviations of the positions' spread come off each excess before peaks are
	// found and sized (ProposeResponse given a spread only; 0 ignores the spread).
	SpreadWeight float64
	// Curve, when set, is the target instead of the parametric one (RoomGainDB and KneeHz then do not apply; the
	// curve is the bass): see Target.
	Curve []CurvePoint
	// MaxBoostDB, when above 0, lets the design fill dips as the package comment says, by at most this much per band
	// and in sum at any frequency. 0 cuts only. Up to MaxBoostDB (the constant).
	MaxBoostDB float64
}

// MaxHighHz bounds Params.HighHz: room EQ matches a target through the bass and lower midrange, no further.
const MaxHighHz = 1000

// MaxTiltDBPerOct bounds Params.TiltDBPerOct.
const MaxTiltDBPerOct = 3

// Defaults suit a full-range pair in a domestic room (they were settled on the seat sweeps the tests use): 20–300 Hz
// against the 300–600 Hz level, +4 dB allowed below 60 Hz, 1/6-octave smoothing, up to 4 cuts of at most 8 dB, 1.5 dB
// tolerance, one standard deviation of spread.
func Defaults() Params {
	return Params{LowHz: 20, HighHz: 300, RefLowHz: 300, RefHighHz: 600, RoomGainDB: 4, KneeHz: 60, SmoothOctaves: 1.0 / 6, MaxBands: 4, MaxCutDB: 8, ToleranceDB: 1.5, SpreadWeight: 1}
}

// Point is one frequency of the response relative to the reference level, with the target at that frequency and,
// for an averaged response, the positions' standard deviation there.
type Point struct {
	Hz       float64 `json:"hz"`
	DB       float64 `json:"db"`
	Target   float64 `json:"target"`
	SpreadDB float64 `json:"spreadDb,omitempty"`
}

// Skipped is a peak or dip past the tolerance that was left alone, and why.
type Skipped struct {
	Hz       float64 `json:"hz"`
	ExcessDB float64 `json:"excessDb"` // over the target (negative: a dip under it), with the EQ applied
	SpreadDB float64 `json:"spreadDb"` // the positions' standard deviation there
	Reason   string  `json:"reason"`   // one of the Skip constants
}

// Why a peak or dip was left alone.
const (
	SkipSpread   = "spread"   // the positions disagree about it
	SkipNarrow   = "narrow"   // a dip under a third of an octave wide: a null, which a boost does not fill
	SkipRollOff  = "rolloff"  // a dip reaching below the speaker's bass extension
	SkipHeadroom = "headroom" // a dip the boost limit leaves no room to fill, given the other bands
)

// Proposal is the EQ and what it does.
type Proposal struct {
	LevelDB float64     `json:"levelDb"`           // the reference level, absolute
	Bands   []unit.Band `json:"bands"`             // Channel left empty; the caller knows which side the sweep was
	Before  []Point     `json:"before"`            // smoothed response, 20 Hz to twice HighHz
	After   []Point     `json:"after"`             // the same with the bands applied
	Skipped []Skipped   `json:"skipped,omitempty"` // peaks and dips left alone, furthest from the target first
	// ExtensionHz is the speaker's bass extension as the boosts read it: the lowest frequency of the range where the
	// response is within 6 dB of the target. 0 when boosts are off, or when the response never comes that close.
	ExtensionHz float64 `json:"extensionHz,omitempty"`
}

// Response is a magnitude response on ascending frequencies, in dB (any absolute level), already smoothed as
// wanted. SpreadDB, optional, is the standard deviation of the positions it averages at each frequency.
type Response struct {
	Hz, DB, SpreadDB []float64
}

const pointsPerOct = 48

// The settings' limits, which Params.Validate enforces (and the MCP schema publishes).
const (
	MaxCutDB         = 24 // the unit's PEQ range; a cut limit must also be above 0
	MaxBands         = 16
	MaxRoomGainDB    = 12 // either way
	MinSmoothOctaves = 1.0 / 48
	MaxSmoothOctaves = 1.0
	MaxSpreadWeight  = 4
	MaxBoostDB       = 6 // Params.MaxBoostDB's limit: a boost spends headroom
)

// Validate checks the settings.
func (p Params) Validate() error {
	switch {
	case !(p.LowHz > 0 && p.HighHz > p.LowHz*1.5):
		return errors.New("roomeq: the range must run upwards from above 0 Hz")
	case !(p.HighHz <= MaxHighHz):
		return fmt.Errorf("roomeq: the range ends at %d Hz at most", MaxHighHz)
	case !(p.RefHighHz > p.RefLowHz && p.RefLowHz > 0):
		return errors.New("roomeq: the reference band must run upwards from above 0 Hz")
	case !(p.MaxCutDB > 0 && p.MaxCutDB <= MaxCutDB):
		return fmt.Errorf("roomeq: the cut limit must be above 0 and at most %d dB (the unit's PEQ range)", MaxCutDB)
	case p.MaxBands < 0 || p.MaxBands > MaxBands:
		return fmt.Errorf("roomeq: up to %d bands", MaxBands)
	case !(p.SmoothOctaves >= MinSmoothOctaves && p.SmoothOctaves <= MaxSmoothOctaves):
		return errors.New("roomeq: smoothing must be between 1/48 and 1 octave")
	case !(p.KneeHz >= p.LowHz && p.KneeHz <= p.HighHz):
		return errors.New("roomeq: the knee must lie inside the range")
	case !(p.ToleranceDB >= 0 && p.RoomGainDB >= -MaxRoomGainDB && p.RoomGainDB <= MaxRoomGainDB):
		return fmt.Errorf("roomeq: tolerance must be positive and room gain within ±%d dB", MaxRoomGainDB)
	case !(math.Abs(p.TiltDBPerOct) <= MaxTiltDBPerOct):
		return fmt.Errorf("roomeq: the tilt must be within ±%d dB per octave", MaxTiltDBPerOct)
	case !(p.SpreadWeight >= 0 && p.SpreadWeight <= MaxSpreadWeight):
		return fmt.Errorf("roomeq: the spread weight must be 0..%d standard deviations", MaxSpreadWeight)
	case !(p.MaxBoostDB >= 0 && p.MaxBoostDB <= MaxBoostDB):
		return fmt.Errorf("roomeq: the boost limit must be 0..%d dB", MaxBoostDB)
	}
	if p.Curve != nil {
		return ValidateCurve(p.Curve)
	}
	return nil
}

// Grid is the 1/48-octave grid a proposal reads its response on: from 20 Hz (or lower, if the range or reference
// band starts lower) to one step past the top of the curves (twice HighHz) or of the reference band.
func Grid(p Params) ([]float64, error) {
	return average.Grid(min(20, p.LowHz, p.RefLowHz), max(2*p.HighHz, p.RefHighHz)*math.Pow(2, 1.0/pointsPerOct), pointsPerOct)
}

// Propose designs the cuts for the in-room impulse response h. It reads h through the same front end as a
// spatial average (average.Spectrum on Grid(p)), so a one-position average of h proposes exactly this.
func Propose(h []float64, fs int, p Params) (*Proposal, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	hz, err := Grid(p)
	if err != nil {
		return nil, fmt.Errorf("roomeq: %v", err)
	}
	if hz[len(hz)-1] >= float64(fs)/2 {
		return nil, fmt.Errorf("roomeq: the range and reference band must stay below half the sample rate (%d Hz)", fs/2)
	}
	db, err := average.Spectrum(h, fs, hz, p.SmoothOctaves)
	if err != nil {
		return nil, fmt.Errorf("roomeq: %v", err)
	}
	return ProposeResponse(Response{Hz: hz, DB: db}, p)
}

// ProposeResponse designs the cuts for a magnitude response, which must cover LowHz..HighHz and the reference band;
// the curves run from 20 Hz (or the response's first frequency) to twice HighHz (or its last). With a spread, peaks
// are judged as the package comment says. The response is used as given: SmoothOctaves does not apply.
func ProposeResponse(r Response, p Params) (*Proposal, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	n := len(r.Hz)
	switch {
	case n < 2 || len(r.DB) != n:
		return nil, errors.New("roomeq: the response needs matching frequencies and levels")
	case r.SpreadDB != nil && len(r.SpreadDB) != n:
		return nil, errors.New("roomeq: the spread must have one value per frequency")
	}
	for i := range n {
		if !(r.Hz[i] > 0) || math.IsInf(r.Hz[i], 0) || i > 0 && !(r.Hz[i] > r.Hz[i-1]) {
			return nil, errors.New("roomeq: frequencies must be positive and ascending")
		}
		if math.IsNaN(r.DB[i]) || math.IsInf(r.DB[i], 0) {
			return nil, errors.New("roomeq: the response has a level that is not a number")
		}
		if r.SpreadDB != nil && !(r.SpreadDB[i] >= 0 && !math.IsInf(r.SpreadDB[i], 0)) {
			return nil, errors.New("roomeq: the spread must be finite and not negative")
		}
	}
	lo, hi := r.Hz[0]*(1-1e-9), r.Hz[n-1]*(1+1e-9)
	if lo > p.LowHz || hi < p.HighHz || lo > p.RefLowHz || hi < p.RefHighHz {
		return nil, fmt.Errorf("roomeq: the response runs %.0f–%.0f Hz; it must cover %.0f–%.0f Hz and the reference band %.0f–%.0f Hz",
			r.Hz[0], r.Hz[n-1], p.LowHz, p.HighHz, p.RefLowHz, p.RefHighHz)
	}
	// Linear interpolation in log frequency, held flat past the ends.
	interp := func(v []float64) func(float64) float64 {
		return func(hz float64) float64 {
			i := sort.SearchFloat64s(r.Hz, hz)
			switch {
			case i == 0:
				return v[0]
			case i >= n:
				return v[n-1]
			}
			t := math.Log(hz/r.Hz[i-1]) / math.Log(r.Hz[i]/r.Hz[i-1])
			return v[i-1]*(1-t) + v[i]*t
		}
	}
	var spread func(float64) float64
	if r.SpreadDB != nil {
		spread = interp(r.SpreadDB)
	}
	return propose(interp(r.DB), spread, max(20, r.Hz[0]), r.Hz[n-1], p), nil
}

// propose is the design both entry points share: at is the smoothed level in dB at a frequency, spread (nil for
// none) the positions' standard deviation there; the curves run from fromHz to twice HighHz, capped at topHz. The
// settings have been checked.
func propose(at, spread func(float64) float64, fromHz, topHz float64, p Params) *Proposal {
	sd := func(float64) float64 { return 0 }
	if spread != nil {
		sd = spread
	}
	var ref []float64
	for f := p.RefLowHz; f <= p.RefHighHz; f *= math.Pow(2, 1.0/pointsPerOct) {
		ref = append(ref, at(f))
	}
	sort.Float64s(ref)
	level := ref[len(ref)/2]

	target := targetFunc(p) // the one target, shared with the EQ designer

	// Work on a log grid over the tamed range; the EQ so far is applied analytically.
	var grid []float64
	for f := p.LowHz; f <= p.HighHz*(1+1e-9); f *= math.Pow(2, 1.0/pointsPerOct) {
		grid = append(grid, f)
	}
	var bands []unit.Band
	eq := func(hz float64) float64 {
		g := 0.0
		for _, b := range bands {
			g += PeakingDB(b.Fc, b.DB, b.Q, hz)
		}
		return g
	}
	raw := func(i int) float64 { return at(grid[i]) - level + eq(grid[i]) - target(grid[i]) }
	excess := func(i int) float64 { return raw(i) - p.SpreadWeight*sd(grid[i]) } // raw itself without a spread
	// deficit is how far under the target, judged like excess: the spread comes off first.
	deficit := func(i int) float64 { return -raw(i) - p.SpreadWeight*sd(grid[i]) }
	// halfWidth is the run of grid points around i where v stays above half of v(i).
	halfWidth := func(i int, v func(int) float64) (lo, hi int) {
		top := v(i)
		lo, hi = i, i
		for lo > 0 && v(lo-1) > top/2 {
			lo--
		}
		for hi < len(grid)-1 && v(hi+1) > top/2 {
			hi++
		}
		return lo, hi
	}
	unbounded := func(lo, hi int) bool { return lo == 0 || hi == len(grid)-1 }
	shape := func(i, lo, hi int) (fc, q float64) {
		fc = math.Round(grid[i])
		q = math.Max(1, math.Min(10, fc/math.Max(grid[hi]-grid[lo], fc/10)))
		return fc, math.Round(q*10) / 10
	}
	size := func(e float64, limit float64) float64 { // on the 0.5 dB grid, never past the limit
		return math.Min(limit, math.Round((e-p.ToleranceDB/2)*2)/2)
	}

	// The worst peak that is a real peak: a maximum whose half-height width lies inside the range. A response still
	// rising into the range's edge has no measurable top or width, so it is left alone.
	skip := map[int]bool{} // peaks whose width the range cannot show
	nextCut := func() (unit.Band, float64, bool) {
		for {
			best, bestE := -1, p.ToleranceDB
			for i := 1; i < len(grid)-1; i++ {
				if e := excess(i); !skip[i] && e > bestE && e >= excess(i-1) && e >= excess(i+1) {
					best, bestE = i, e
				}
			}
			if best < 0 {
				return unit.Band{}, 0, false
			}
			lo, hi := halfWidth(best, excess)
			if unbounded(lo, hi) {
				skip[best] = true
				continue
			}
			fc, q := shape(best, lo, hi)
			cut := size(bestE, p.MaxCutDB)
			if cut <= 0 {
				return unit.Band{}, 0, false
			}
			return unit.Band{Fc: fc, DB: -cut, Q: q}, bestE, true
		}
	}

	// Boosts. The bass extension is read from the response as measured, before any of the proposal's EQ: the
	// lowest frequency of the range no more than 6 dB under the target. Above it the speaker plays; below, it has
	// rolled off, and filling that is asking the woofer for what it cannot give.
	const extensionDB = 6
	boosting := p.MaxBoostDB > 0
	ext := math.Inf(1)
	if boosting {
		for _, f := range grid {
			if at(f)-level-target(f) >= -extensionDB {
				ext = f
				break
			}
		}
	}
	// The boost limit holds for the summed EQ anywhere: checked on a 1/48-octave grid over the unit's band range
	// and at every band's centre, where a peaking band is at its highest.
	var anywhere []float64
	for f := float64(unit.PEQBandLimits.FcMinHz); f <= unit.PEQBandLimits.FcMaxHz; f *= math.Pow(2, 1.0/pointsPerOct) {
		anywhere = append(anywhere, f)
	}
	fits := func(next []unit.Band) bool {
		for _, f := range append(anywhere[:len(anywhere):len(anywhere)], centres(next)...) {
			g := 0.0
			for _, b := range next {
				g += PeakingDB(b.Fc, b.DB, b.Q, f)
			}
			if g > p.MaxBoostDB+1e-9 {
				return false
			}
		}
		return true
	}
	// judgeDip says why the dip at i (deficit d, spanning lo..hi) is left alone, or gives its band: "" with no band
	// for one whose width the range cannot show.
	judgeDip := func(i, lo, hi int, d float64) (string, *unit.Band) {
		switch {
		case unbounded(lo, hi):
			return "", nil
		case grid[lo] < ext:
			return SkipRollOff, nil
		case float64(hi-lo+1)/pointsPerOct < 1.0/3:
			return SkipNarrow, nil
		}
		fc, q := shape(i, lo, hi)
		for g := size(d, p.MaxBoostDB); g > 0; g -= 0.5 {
			b := unit.Band{Fc: fc, DB: g, Q: q}
			if fits(append(bands[:len(bands):len(bands)], b)) {
				return "", &b
			}
		}
		return SkipHeadroom, nil
	}
	dipSkip := map[int]bool{} // dips found and left alone
	nextBoost := func() (unit.Band, float64, bool) {
		for boosting {
			best, bestD := -1, p.ToleranceDB
			for i := 1; i < len(grid)-1; i++ {
				if d := deficit(i); !dipSkip[i] && d > bestD && d >= deficit(i-1) && d >= deficit(i+1) {
					best, bestD = i, d
				}
			}
			if best < 0 {
				break
			}
			lo, hi := halfWidth(best, deficit)
			if _, b := judgeDip(best, lo, hi, bestD); b != nil {
				return *b, bestD, true
			}
			dipSkip[best] = true
		}
		return unit.Band{}, 0, false
	}

	for len(bands) < p.MaxBands {
		cut, e, okCut := nextCut()
		boost, d, okBoost := nextBoost()
		switch {
		case okCut && (!okBoost || e >= d):
			bands = append(bands, cut)
		case okBoost:
			bands = append(bands, boost)
		default:
			// nothing left that a band can help
		}
		if !okCut && !okBoost {
			break
		}
		clear(skip) // a band reshapes the response; a peak or dip skipped before may be bounded, or fit, now
		clear(dipSkip)
	}

	out := &Proposal{LevelDB: level, Bands: bands}
	covered := func(f float64) bool {
		for _, b := range bands {
			if math.Abs(math.Log2(f/b.Fc)) <= BandwidthOctaves(b.Q) {
				return true
			}
		}
		return false
	}
	if spread != nil {
		// What the spread kept from being cut: tops over the tolerance in the average that are not over it once
		// the spread comes off, and that no proposed band covers. A cut leaves about tolerance/2 + spread of its
		// peak behind, which would otherwise look like a peak left alone.
		for i := 1; i < len(grid)-1; i++ {
			if e := raw(i); e > p.ToleranceDB && e >= raw(i-1) && e >= raw(i+1) && excess(i) <= p.ToleranceDB && !covered(grid[i]) {
				out.Skipped = append(out.Skipped, Skipped{Hz: math.Round(grid[i]), ExcessDB: round1(e), SpreadDB: round1(sd(grid[i])), Reason: SkipSpread})
			}
		}
	}
	if boosting {
		if !math.IsInf(ext, 1) {
			out.ExtensionHz = round1(ext)
		}
		// The dips past the tolerance no band covers, and why: the spread, or a rule a boost must keep. A dip that
		// would have been filled had there been a band to spare is not listed, as a peak is not.
		for i := 1; i < len(grid)-1; i++ {
			r := -raw(i)
			if !(r > p.ToleranceDB && r >= -raw(i-1) && r >= -raw(i+1)) || covered(grid[i]) {
				continue
			}
			why := SkipSpread
			if d := deficit(i); d > p.ToleranceDB {
				lo, hi := halfWidth(i, deficit)
				why, _ = judgeDip(i, lo, hi, d)
			}
			if why != "" {
				out.Skipped = append(out.Skipped, Skipped{Hz: math.Round(grid[i]), ExcessDB: round1(-r), SpreadDB: round1(sd(grid[i])), Reason: why})
			}
		}
	}
	sort.SliceStable(out.Skipped, func(a, b int) bool { return math.Abs(out.Skipped[a].ExcessDB) > math.Abs(out.Skipped[b].ExcessDB) })
	for f := fromHz; f <= math.Min(p.HighHz*2, topHz)*(1+1e-9); f *= math.Pow(2, 1.0/pointsPerOct) {
		base := at(f) - level
		s := 0.0
		if spread != nil {
			s = round1(sd(f))
		}
		t := target(f)
		out.Before = append(out.Before, Point{Hz: f, DB: base, Target: t, SpreadDB: s})
		out.After = append(out.After, Point{Hz: f, DB: base + eq(f), Target: t, SpreadDB: s})
	}
	if out.Bands == nil {
		out.Bands = []unit.Band{}
	}
	return out
}

func centres(bands []unit.Band) []float64 {
	out := make([]float64, len(bands))
	for i, b := range bands {
		out[i] = b.Fc
	}
	return out
}

// Target is the response the proposal aims for at hz, in dB relative to the reference level, plus the tilt
// (TiltDBPerOct per octave about the middle of the reference band, geometric, so the band still reads 0 dB).
// Without a curve: RoomGainDB up to KneeHz, a straight line in log frequency down to 0 dB at HighHz, 0 dB above.
// With one: the curve, interpolated linearly in log frequency and held flat past its ends, less its mean over the
// reference band in log frequency; RoomGainDB and KneeHz do not apply. web/static/eqmath.js mirrors it.
func Target(p Params, hz float64) float64 { return targetFunc(p)(hz) }

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// BandwidthOctaves is the bandwidth in octaves of a peaking filter of quality q (between its half-gain points).
func BandwidthOctaves(q float64) float64 { return 2 / math.Ln2 * math.Asinh(1/(2*q)) }

// PeakingDB is the gain in dB at f of a peaking equaliser with centre fc, gain gainDB and quality q, in the analog
// form the usual digital biquad is matched to; well below half the sample rate the two agree.
func PeakingDB(fc, gainDB, q, f float64) float64 {
	a := math.Pow(10, gainDB/40)
	w := f / fc
	d := (1 - w*w) * (1 - w*w)
	num := d + (w*a/q)*(w*a/q)
	den := d + (w/(a*q))*(w/(a*q))
	if num <= 0 || den <= 0 {
		return 0
	}
	return 10 * math.Log10(num/den)
}
