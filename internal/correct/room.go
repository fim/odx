package correct

import (
	"errors"
	"fmt"
	"math"
	"math/cmplx"

	"github.com/fim/odx/internal/average"
	"github.com/fim/odx/internal/dsp"
	"github.com/fim/odx/internal/roomeq"
)

// In-room correction, in the manner of Acourate's room macros and Audiolense: the seat's impulse response (one
// position, or several averaged in magnitude) seen through a frequency-dependent window (dsp.FDW: long in the
// bass, where the room's modes are the problem and are worth correcting; short in the treble, where only the direct
// sound counts and the reflections are left to the ear), its magnitude inverted towards a target (roomeq's) within
// boost and cut limits, and realised as a minimum-phase 4096-tap filter with its lobe at DefaultDelay, where the
// speaker correction has its own.
//
// The limits are the room's: boosts are small (+3 dB by default) and never fill a null (a dip narrower than a
// third of an octave, or one below the speaker's bass extension; both are cancellations or roll-off, and a boost
// there spends headroom and drives the woofer without filling anything at the next seat), cuts go deep.
//
// It is designed against the seat measured through what plays now. When that was a speaker correction, the
// installed filter is the product of the two (base): one 4096-tap filter that does both. See DESIGN.md, "In-room
// correction".

// RoomParams are the in-room design's settings.
type RoomParams struct {
	LowHz   float64 `json:"lowHz"`   // the band corrected; outside it the filter fades to 0 dB over a third of an octave
	HighHz  float64 `json:"highHz"`  //
	BoostDB float64 `json:"boostDb"` // most the filter may raise any frequency (never a null)
	CutDB   float64 `json:"cutDb"`   // most it may lower any frequency
	// Window is the magnitude's frequency-dependent window.
	Window dsp.FDWParams `json:"window"`
	// Weights are per position (the first is the main seat); nil weighs them alike.
	Weights []float64 `json:"weights,omitempty"`
	// Target is roomeq's target: its RefLowHz..RefHighHz band reads 0 dB, the parametric one's room gain tapers to
	// nothing at its HighHz, a curve is used as given. The other roomeq settings do not apply.
	Target roomeq.Params `json:"-"`
	// Phase corrects the excess phase over a band, within a pre-ringing limit (room_phase.go); off by default.
	Phase PhaseParams `json:"phase"`
}

// The in-room settings' limits, which RoomParams.Validate enforces.
const (
	MinRoomHz      = 10
	MaxRoomBoostDB = roomeq.MaxBoostDB // a boost spends headroom
	MaxRoomCutDB   = 30
)

const (
	roomPerOct      = 48
	roomEdgeOct     = 1.0 / 3 // the fade to 0 dB outside the band
	roomNullOct     = 1.0 / 3 // a dip narrower than this is a null and is never boosted
	roomNullDB      = 3       // a null standing at least this far below its surroundings is reported
	roomExtensionDB = 6       // the bass extension: where the response first comes within this of the target
)

// DefaultRoom: 20–500 Hz, +3/−20 dB, the default FDW and roomeq's default target (+4 dB below 60 Hz, tapering to
// 0 dB at 300 Hz, 300–600 Hz reading 0 dB). The band stops at 500 Hz because above it the speaker correction (from
// the 1 m measurement, which sees the speaker without the room) already did the work, and the seat's response
// there is the speaker's off-axis sound and the room's early reflections, which a correction at one seat should
// leave alone (Toole: the steady-state in-room curve above the transition is a result, not a target).
func DefaultRoom() RoomParams {
	return RoomParams{LowHz: 20, HighHz: 500, BoostDB: 3, CutDB: 20, Window: dsp.DefaultFDW(), Target: roomeq.Defaults(), Phase: DefaultPhase()}
}

// Validate checks the settings for measurements at fs.
func (p RoomParams) Validate(fs int) error {
	top := roomTop(fs)
	switch {
	case !(p.LowHz >= MinRoomHz):
		return fmt.Errorf("correct: the room band starts at %d Hz or above", MinRoomHz)
	case !(p.HighHz <= top):
		return fmt.Errorf("correct: the room band ends at %.0f Hz at most", top)
	case !(p.HighHz >= 2*p.LowHz):
		return errors.New("correct: the room band must span an octave at least")
	case !(p.BoostDB >= 0 && p.BoostDB <= MaxRoomBoostDB):
		return fmt.Errorf("correct: room boost must be 0..%d dB", MaxRoomBoostDB)
	case !(p.CutDB >= 0 && p.CutDB <= MaxRoomCutDB):
		return fmt.Errorf("correct: room cut must be 0..%d dB", MaxRoomCutDB)
	}
	if err := p.Window.Validate(); err != nil {
		return fmt.Errorf("correct: %v", err)
	}
	if err := p.Target.Validate(); err != nil {
		return fmt.Errorf("correct: target: %v", err)
	}
	return p.Phase.validate(fs)
}

// roomTop is the highest frequency the design reads: a little under half the sample rate.
func roomTop(fs int) float64 { return 0.45 * float64(fs) }

// RoomPoint is one frequency of an in-room curve, with the target there.
type RoomPoint struct {
	Hz     float64 `json:"hz"`
	DB     float64 `json:"db"`
	Target float64 `json:"target"`
}

// RoomFilter is a designed in-room correction.
type RoomFilter struct {
	// Taps are what to install: the room filter, or its product with the base filter when there is one.
	Taps []float32
	// RoomTaps are the room filter alone, realised the same way: what changes at the seat.
	RoomTaps []float32
	FS       int
	LevelDB  float64 // the measurement's level over the target's reference band, absolute
	// ExtensionHz is the speaker's bass extension as the boosts read it; no boost goes below it. 0 when the
	// response never comes within roomExtensionDB of the target (then nothing is boosted).
	ExtensionHz float64
	// AheadLossDB is the share of the installed filter's ideal energy that falls ahead of its DefaultDelay samples
	// of anticipation and is not kept, dB.
	AheadLossDB float64
	// NotFilled are the nulls the boost left alone: the deepest point of each, DB the dip under the target.
	NotFilled []RoomPoint
	// Measured is the windowed (and averaged) seat response relative to LevelDB; Gain what the installed filter
	// changes against the base (the realised room filter alone, without one); Corrected their sum. 1/48 octave
	// from 20 Hz to 20 kHz.
	Measured  []RoomPoint
	Gain      []RoomPoint
	Corrected []RoomPoint
	// Phase is what the excess-phase correction did; nil when it is off.
	Phase *PhaseResult
}

// DesignRoom builds the in-room correction from the seat measurements (impulse responses at fs, the main seat
// first). base, when given, is the DefaultTaps-long filter the measurements were taken through (the speaker
// correction playing); the installed filter is then its product with the room filter.
func DesignRoom(positions [][]float64, fs int, base []float32, p RoomParams) (*RoomFilter, error) {
	if err := p.Validate(fs); err != nil {
		return nil, err
	}
	if len(positions) == 0 {
		return nil, errors.New("correct: no seat measurements")
	}
	baseLobe := 0
	if base != nil {
		// The base is the unit's 48 kHz filter resampled to the sweeps' rate: DefaultTaps and DefaultDelay scale with it.
		scale := float64(fs) / baseRate
		if n := int(math.Round(DefaultTaps * scale)); abs(len(base)-n) > 2 {
			return nil, fmt.Errorf("correct: the filter to stack on has %d taps; at %d Hz the unit's %d taps are %d", len(base), fs, DefaultTaps, n)
		}
		// The product is centred on the base's own lobe and realised with it at DefaultDelay, as every filter of ours
		// is: sound for a lobe a few samples either side (the cloud's sits at 239), not for one far from it, whose
		// response ahead of it the product's DefaultDelay samples of lead could not hold.
		want, slack := int(math.Round(DefaultDelay*scale)), int(math.Round(maxBaseLobeShift*scale))
		if baseLobe = peakIndex64(base); baseLobe < 0 || abs(baseLobe-want) > slack {
			return nil, fmt.Errorf("correct: the filter to stack on has its main lobe at tap %d, not within %d of %d as a correction of ours or DEQX's cloud; a room correction is not stacked on it", baseLobe, slack, want)
		}
	}
	// The grid starts where the fade below the band has reached 0 dB (or at MinRoomHz, if lower), so the gain held
	// below the grid, down to DC, is 0 dB and never the band edge's.
	hz, err := average.Grid(math.Min(MinRoomHz, p.LowHz*math.Pow(2, -roomEdgeOct)), roomTop(fs), roomPerOct)
	if err != nil {
		return nil, fmt.Errorf("correct: %v", err)
	}
	dbs := make([][]float64, len(positions))
	for i, h := range positions {
		ref := peakIndex(h)
		if ref < 0 {
			return nil, fmt.Errorf("correct: seat measurement %d is silent", i+1)
		}
		w, err := dsp.FDW(h, fs, ref, hz, p.Window)
		if err != nil {
			return nil, fmt.Errorf("correct: %v", err)
		}
		dbs[i] = make([]float64, len(hz))
		for k, c := range w.H {
			dbs[i][k] = 20 * math.Log10(math.Max(cmplx.Abs(c), 1e-12))
		}
	}
	avg, err := average.Average(hz, dbs, average.Params{Method: average.Power, RefLowHz: p.Target.RefLowHz, RefHighHz: p.Target.RefHighHz, Weights: p.Weights})
	if err != nil {
		return nil, fmt.Errorf("correct: %v", err)
	}
	level, n := 0.0, 0
	for k, f := range hz {
		if f >= p.Target.RefLowHz && f <= p.Target.RefHighHz {
			level += avg.DB[k]
			n++
		}
	}
	level /= float64(n)
	rel, tgt := make([]float64, len(hz)), make([]float64, len(hz))
	for k, f := range hz {
		rel[k], tgt[k] = avg.DB[k]-level, roomeq.Target(p.Target, f)
	}
	gain, ext, nulls := roomGain(hz, rel, tgt, p)

	// The gain on the FFT grid, interpolated in log frequency (held past the grid's ends), and its minimum phase.
	binHz := float64(fs) / fftSize
	mag := make([]float64, fftSize/2+1)
	for i := range mag {
		mag[i] = math.Pow(10, interpLog(hz, gain, float64(i)*binHz)/20)
	}
	logSpec := dsp.MinimumPhaseLog(mag, fftSize)
	spec := make([]complex128, fftSize/2+1)
	for i := range spec {
		spec[i] = cmplx.Rect(mag[i], imag(logSpec[i]))
	}
	f := &RoomFilter{FS: fs, LevelDB: level, ExtensionHz: ext, NotFilled: nulls}
	if p.Phase.On {
		if f.Phase, err = excessPhase(positions, fs, hz, spec, p); err != nil {
			return nil, err
		}
	}
	var ahead float64
	f.RoomTaps, ahead = realiseSpectrum(spec)
	f.Taps = f.RoomTaps
	if base != nil {
		b := centred(base, baseLobe)
		for i := range spec {
			spec[i] *= b[i]
		}
		f.Taps, ahead = realiseSpectrum(spec)
	}
	f.AheadLossDB = 10 * math.Log10(math.Max(ahead, 1e-30))

	// The gain shown is the change at the seat: the installed filter against the one the seat was measured through,
	// each read exactly at the curve's frequencies (a deep cut's walls move fast between FFT bins).
	for k, hzk := range hz {
		if hzk < 20*(1-1e-9) || hzk > 20000*(1+1e-9) {
			continue
		}
		g := magAtDB(f.Taps, fs, hzk)
		if base != nil {
			g -= magAtDB(base, fs, hzk)
		}
		f.Measured = append(f.Measured, RoomPoint{Hz: hzk, DB: rel[k], Target: tgt[k]})
		f.Gain = append(f.Gain, RoomPoint{Hz: hzk, DB: g, Target: tgt[k]})
		f.Corrected = append(f.Corrected, RoomPoint{Hz: hzk, DB: rel[k] + g, Target: tgt[k]})
	}
	return f, nil
}

// roomGain is the correction on the grid, dB: towards the target within the limits, faded to 0 dB outside the
// band. A boost goes only above the bass extension and never past the demand's morphological opening over a third
// of an octave (its running minimum, then the running maximum of that), which keeps every dip at least a third of
// an octave wide exactly as it is and takes out whatever part of a dip is narrower: such a dip is a null, a
// cancellation that moves with the seat, and is left alone whether it stands by itself or sits inside a broad dip
// that is filled. It also returns the extension and the nulls left alone.
func roomGain(hz, rel, tgt []float64, p RoomParams) (gain []float64, ext float64, nulls []RoomPoint) {
	n := len(hz)
	demand := make([]float64, n)
	for k := range demand {
		demand[k] = tgt[k] - rel[k]
	}
	for k, f := range hz {
		if f >= p.LowHz && f <= p.HighHz && demand[k] <= roomExtensionDB {
			ext = f
			break
		}
	}
	reach := int(math.Round(roomNullOct / 2 * roomPerOct)) // half the opening's width
	running := func(v []float64, pick func(a, b float64) float64) []float64 {
		out := make([]float64, n)
		for k := range out {
			out[k] = v[k]
			for j := max(0, k-reach); j < min(n, k+reach+1); j++ {
				out[k] = pick(out[k], v[j])
			}
		}
		return out
	}
	broad := running(running(demand, math.Min), math.Max)
	gain = make([]float64, n)
	for k, d := range demand {
		switch {
		case d <= 0:
			gain[k] = math.Max(d, -p.CutDB)
		case ext > 0 && hz[k] >= ext:
			gain[k] = math.Min(p.BoostDB, math.Min(d, math.Max(0, broad[k])))
		}
	}
	// The nulls: each run where the demand stands roomNullDB above its opening, by its deepest point.
	for k := 0; k < n; {
		if demand[k]-broad[k] < roomNullDB || demand[k] < roomNullDB {
			k++
			continue
		}
		deep := k
		for ; k < n && demand[k]-broad[k] >= roomNullDB && demand[k] >= roomNullDB; k++ {
			if demand[k] > demand[deep] {
				deep = k
			}
		}
		if f := hz[deep]; f >= p.LowHz && f <= p.HighHz && (ext == 0 || f >= ext) && p.BoostDB > 0 {
			nulls = append(nulls, RoomPoint{Hz: f, DB: -demand[deep], Target: tgt[deep]})
		}
	}
	for k, f := range hz {
		gain[k] *= bandWeight(f, p.LowHz, p.HighHz, roomEdgeOct)
	}
	return gain, ext, nulls
}

// magAtDB is the magnitude of taps at hz, dB.
func magAtDB(taps []float32, fs int, hz float64) float64 {
	w := 2 * math.Pi * hz / float64(fs)
	step, rot := cmplx.Rect(1, -w), complex(1, 0)
	var sum complex128
	for k, v := range taps {
		sum += complex(float64(v), 0) * rot
		rot *= step
		if k&511 == 511 {
			rot = cmplx.Rect(1, -w*float64(k+1))
		}
	}
	return 20 * math.Log10(math.Max(cmplx.Abs(sum), 1e-12))
}

// bandWeight is 1 inside lo..hi, falling to 0 over edge octaves outside it (raised cosines in log frequency).
func bandWeight(f, lo, hi, edge float64) float64 {
	switch {
	case f < lo:
		return ramp(1 - math.Log2(lo/f)/edge)
	case f > hi:
		return ramp(1 - math.Log2(f/hi)/edge)
	}
	return 1
}

// interpLog is v (on the ascending grid hz) at f, straight in log frequency between points, held past the ends.
func interpLog(hz, v []float64, f float64) float64 {
	switch {
	case f <= hz[0]:
		return v[0]
	case f >= hz[len(hz)-1]:
		return v[len(v)-1]
	}
	lo, hi := 0, len(hz)-1
	for hi-lo > 1 {
		mid := (lo + hi) / 2
		if hz[mid] <= f {
			lo = mid
		} else {
			hi = mid
		}
	}
	t := math.Log(f/hz[lo]) / math.Log(hz[hi]/hz[lo])
	return v[lo]*(1-t) + v[hi]*t
}

// maxBaseLobeShift is how far from DefaultDelay a base filter's lobe may sit (0.5 ms at 48 kHz).
const maxBaseLobeShift = 24

// baseRate is the rate a base filter comes from: the unit's.
const baseRate = 48000

func abs(n int) int { return max(n, -n) }

// peakIndex64 is where |taps| is largest, -1 for silent taps.
func peakIndex64(taps []float32) int {
	pi, pk := -1, 0.0
	for i, v := range taps {
		if a := math.Abs(float64(v)); a > pk {
			pi, pk = i, a
		}
	}
	return pi
}

// centred is taps' spectrum on bins 0..fftSize/2 with lobe samples of delay taken out, so time zero is at its lobe.
func centred(taps []float32, lobe int) []complex128 {
	spec := make([]complex128, fftSize)
	for i, v := range taps {
		spec[i] = complex(float64(v), 0)
	}
	dsp.FFT(spec)
	out := make([]complex128, fftSize/2+1)
	for i := range out {
		out[i] = spec[i] * cmplx.Rect(1, 2*math.Pi*float64(i)*float64(lobe)/fftSize)
	}
	return out
}

// peakIndex is where |h| is largest, -1 for a silent h.
func peakIndex(h []float64) int {
	pi, pk := -1, 0.0
	for i, v := range h {
		if a := math.Abs(v); a > pk {
			pi, pk = i, a
		}
	}
	return pi
}
