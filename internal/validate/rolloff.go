package validate

import (
	"math"
	"sort"
)

// The speakers' low-frequency roll-off bounds what a check can score: below it the speakers barely play, so a room
// EQ cannot lift the response there to any target (it would only spend headroom) and a miss there says nothing about
// the EQ. From a design review of real results: "both worst misses are at 25 Hz, below where the speakers roll off".

// RollOffDropDB is how far below the reference level the response must fall for the speakers to have rolled off: the
// −6 dB point, a common definition of a speaker's low-frequency extension (and above the −3 dB of a single driver,
// which room gain in an ungated measurement easily hides).
const RollOffDropDB = 6

// RollOffMaxHz is the highest roll-off believed. A response that is under the threshold from above it all the way
// down is a room dip running into the roll-off, or a speaker so small that scoring from its roll-off would leave
// most of what a room EQ works on unscored; either way the ranges are scored as asked.
const RollOffMaxHz = 100

// RollOff finds where c (a magnitude response, smoothed to about a third of an octave) falls dropDB below its median
// over the reference band refLo..refHi for good: the crossing under which the response stays below the threshold
// down to the curve's lowest point. It may ripple on the way down, but a response that comes back over the
// threshold further down was a room dip (however broad), not the speakers rolling off, so the crossing is the lowest
// one. The answer is interpolated in log frequency between the two points either side of the crossing.
//
// ok is false when the curve has no point in the reference band or is at or over the threshold at its lowest point
// (hz 0: the speakers reach below the curve), and when the crossing lies above RollOffMaxHz (hz is then that
// crossing, so the caller can say what was not believed).
func RollOff(c Curve, refLo, refHi, dropDB float64) (hz float64, ok bool) {
	var ref []float64
	for i, f := range c.Hz {
		if f >= refLo && f <= refHi {
			ref = append(ref, c.DB[i])
		}
	}
	if len(ref) == 0 {
		return 0, false
	}
	sort.Float64s(ref)
	limit := ref[len(ref)/2] - dropDB
	top := sort.SearchFloat64s(c.Hz, refLo) // the first point at or above the reference band
	// over is the lowest point at or over the threshold, at most the reference band's first; everything under it is
	// below the threshold.
	over := 0
	for over < top && c.DB[over] < limit {
		over++
	}
	if over == 0 || over >= len(c.Hz) {
		return 0, false
	}
	hz = c.Hz[over]
	if under := over - 1; c.DB[over] > c.DB[under] {
		t := (limit - c.DB[under]) / (c.DB[over] - c.DB[under])
		hz = c.Hz[under] * math.Pow(c.Hz[over]/c.Hz[under], t)
	}
	return hz, hz <= RollOffMaxHz
}

// NearestBand is the nominal third-octave centre nearest hz in log frequency (25 Hz at the lowest: the lowest band
// a report names).
func NearestBand(hz float64) float64 {
	best := nominal[0]
	for _, c := range nominal {
		if math.Abs(math.Log(hz/c)) < math.Abs(math.Log(hz/best)) {
			best = c
		}
	}
	return best
}

// SplitBelow cuts the ranges at fromHz (a nominal third-octave centre): what lies under it, reported but never
// scored, and what is scored, from fromHz up. The cut range keeps its tolerance on both sides; the part below ends at
// the lower edge of fromHz's band, so its last band is the one under fromHz. With fromHz at or under the ranges'
// start, or at or over their end (nothing would be left to score), the ranges are scored as given and below is nil.
func SplitBelow(ts []Tolerance, fromHz float64) (scored, below []Tolerance) {
	if len(ts) == 0 || fromHz <= ts[0].LowHz || fromHz >= ts[len(ts)-1].HighHz {
		return ts, nil
	}
	edge := fromHz * math.Pow(2, -1.0/6)
	for _, t := range ts {
		switch {
		case t.HighHz <= fromHz:
			if t.LowHz < edge { // a range ending at fromHz must not take fromHz's band with it
				below = append(below, Tolerance{LowHz: t.LowHz, HighHz: math.Min(t.HighHz, edge), DB: t.DB})
			}
		case t.LowHz >= fromHz:
			scored = append(scored, t)
		default:
			below = append(below, Tolerance{LowHz: t.LowHz, HighHz: math.Max(edge, t.LowHz+1e-9), DB: t.DB})
			scored = append(scored, Tolerance{LowHz: fromHz, HighHz: t.HighHz, DB: t.DB})
		}
	}
	return scored, below
}
