package compare

import (
	"errors"
	"fmt"
	"math"

	"github.com/fim/odx/internal/dsp"
)

// The curves' grid and smoothing: 1/24-octave points from 20 Hz to 20 kHz, each the 1/6-octave power average around
// it. Fine enough to show a shelf or a target's tilt, coarse enough that the room's comb at the seat does not bury
// the difference between two filters.
const (
	CurvePerOctave = 24
	CurveSmoothOct = 1.0 / 6
	// refLowHz..refHighHz is where the seat curves' common reference (contender A's level) is read.
	refLowHz  = 200.0
	refHighHz = 2000.0
)

// Curves is what each contender is predicted to sound like at the seat, as frequency responses on Hz.
type Curves struct {
	Hz           []float64         `json:"hz"`
	SmoothingOct float64           `json:"smoothingOct"`
	Contenders   []ContenderCurves `json:"contenders"`
}

// ContenderCurves is one contender's curves, in dB, with its level-matching offset added.
type ContenderCurves struct {
	// Label and Name are filled by whoever knows them (the gateway); the curves are in the order given.
	Label    string  `json:"label,omitempty"`
	Name     string  `json:"name,omitempty"`
	OffsetDB float64 `json:"offsetDb"`
	// AtSeat is the seat measurement through the contender's filter and EQ. Every contender's seat curves share one
	// reference (contender A's L+R level from 200 Hz to 2 kHz, before its offset), so they sit near 0 dB whatever the
	// measurement's arbitrary scale, and differences between contenders are what they are.
	AtSeat SideCurves `json:"atSeat"`
	// Filter is the contender's filter and EQ alone (the change it makes, without the room): 0 dB is unchanged, before
	// the offset is added.
	Filter SideCurves `json:"filter"`
}

// SideCurves is a response per side and L+R (the power average of the two).
type SideCurves struct {
	Left  []float64 `json:"left"`
	Right []float64 `json:"right"`
	Both  []float64 `json:"both"`
}

// CurvesOf predicts each contender's response at the seat and its filter's own response, smoothed over
// CurveSmoothOct on the CurvePerOctave grid, each moved by its offset (offsets[i], usually Predict's OffsetDB plus
// any trim; nil for none), so the curves are as heard once the comparison has matched the levels. It reads the same
// bins as Predict.
func CurvesOf(contenders []Playback, offsets []float64) (*Curves, error) {
	if len(contenders) < 2 {
		return nil, errors.New("compare: curves need at least two contenders")
	}
	if offsets == nil {
		offsets = make([]float64, len(contenders))
	}
	if len(offsets) != len(contenders) {
		return nil, fmt.Errorf("compare: %d offsets for %d contenders", len(offsets), len(contenders))
	}
	for _, o := range offsets {
		if math.IsNaN(o) || math.IsInf(o, 0) {
			return nil, errors.New("compare: an offset is not finite")
		}
	}
	hz := curveGrid()
	out := &Curves{Hz: hz, SmoothingOct: CurveSmoothOct, Contenders: make([]ContenderCurves, len(contenders))}
	cache := map[*float64]*measured{}
	ref := 0.0
	for i, c := range contenders {
		var seat, filt [2][]float64
		for s, side := range c.Sides {
			r, err := prepareSide(side, cache)
			if err != nil {
				return nil, fmt.Errorf("compare: contender %d, %s side: %w", i+1, [2]string{"left", "right"}[s], err)
			}
			seat[s], filt[s] = r.curves(hz)
		}
		cc := ContenderCurves{OffsetDB: offsets[i],
			AtSeat: SideCurves{Left: seat[0], Right: seat[1], Both: powerMean(seat)},
			Filter: SideCurves{Left: filt[0], Right: filt[1], Both: powerMean(filt)}}
		if i == 0 {
			ref = meanBetween(hz, cc.AtSeat.Both, refLowHz, refHighHz)
		}
		out.Contenders[i] = cc
	}
	for i := range out.Contenders {
		cc := &out.Contenders[i]
		for _, sc := range []*SideCurves{&cc.AtSeat, &cc.Filter} {
			shift := cc.OffsetDB
			if sc == &cc.AtSeat {
				shift -= ref
			}
			for _, v := range [][]float64{sc.Left, sc.Right, sc.Both} {
				for k := range v {
					v[k] = math.Round((v[k]+shift)*100) / 100 // 0.01 dB: what a chart can show, a third of the JSON
				}
			}
		}
	}
	return out, nil
}

// curveGrid is the CurvePerOctave grid from LowHz up to HighHz.
func curveGrid() []float64 {
	var hz []float64
	for k := 0; ; k++ {
		f := LowHz * math.Pow(2, float64(k)/CurvePerOctave)
		if f > HighHz*(1+1e-9) {
			return hz
		}
		hz = append(hz, f)
	}
}

// curves is the side at the seat and its filter alone, smoothed and read at hz, in dB.
func (r *sideResponse) curves(hz []float64) (seat, filt []float64) {
	n := len(r.m.power)
	ps, pf := make([]float64, n), make([]float64, n)
	for k := range n {
		g := r.filterPower(k)
		pf[k] = math.Max(g, 1e-24)
		ps[k] = math.Max(r.m.power[k]*g, 1e-24)
	}
	return readLog(dsp.SmoothOctavesDB(ps, CurveSmoothOct), r.m.binHz, hz), readLog(dsp.SmoothOctavesDB(pf, CurveSmoothOct), r.m.binHz, hz)
}

// readLog reads a per-bin dB curve at hz, interpolating linearly between bins.
func readLog(db []float64, binHz float64, hz []float64) []float64 {
	out := make([]float64, len(hz))
	for i, f := range hz {
		x := f / binHz
		k := min(int(x), len(db)-2)
		frac := x - float64(k)
		out[i] = db[k]*(1-frac) + db[k+1]*frac
	}
	return out
}

// powerMean is the power average of the two sides, in dB.
func powerMean(s [2][]float64) []float64 {
	out := make([]float64, len(s[0]))
	for i := range out {
		out[i] = 10 * math.Log10((math.Pow(10, s[0][i]/10)+math.Pow(10, s[1][i]/10))/2)
	}
	return out
}

// meanBetween is the mean of db over the points of hz in [lo, hi].
func meanBetween(hz, db []float64, lo, hi float64) float64 {
	sum, n := 0.0, 0
	for i, f := range hz {
		if f >= lo && f <= hi {
			sum += db[i]
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}
