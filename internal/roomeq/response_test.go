package roomeq_test

import (
	"math"
	"reflect"
	"testing"

	"github.com/fim/odx/internal/average"
	"github.com/fim/odx/internal/roomeq"
	"github.com/fim/odx/internal/unit"
)

func grid(t *testing.T, lo, hi float64, perOctave int) []float64 {
	t.Helper()
	g, err := average.Grid(lo, hi, perOctave)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// A one-position average is the sweep itself: on roomeq's own grid, with the shared front end, the response path
// proposes exactly what Propose does, so `roomeq --group` of one sweep equals `roomeq --left` of it.
func TestOneSweepAsAResponseEqualsPropose(t *testing.T) {
	left, right := load(t)
	p := roomeq.Defaults()
	hz, err := roomeq.Grid(p)
	if err != nil {
		t.Fatal(err)
	}
	for name, h := range map[string][]float64{"left": left, "right": right} {
		fromH, err := roomeq.Propose(h, 48000, p)
		if err != nil {
			t.Fatal(err)
		}
		db, err := average.Spectrum(h, 48000, hz, p.SmoothOctaves)
		if err != nil {
			t.Fatal(err)
		}
		fromR, err := roomeq.ProposeResponse(roomeq.Response{Hz: hz, DB: db}, p)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(fromH, fromR) {
			t.Errorf("%s: impulse %+v\nresponse %+v", name, fromH.Bands, fromR.Bands)
		}
	}
}

// A mode that was cut is not "left alone", even though the cut leaves some of its excess and the spread is not
// zero: the residual after a cut sits near tolerance/2 + spread, over the tolerance in the raw average.
func TestACutPeakIsNotListedAsLeftAlone(t *testing.T) {
	hz := grid(t, 15, 1000, 48)
	db, sd := make([]float64, len(hz)), make([]float64, len(hz))
	for k, f := range hz {
		db[k] = roomeq.PeakingDB(45, 12, 4, f) // +12 over the midband, +8 over the +4 dB room-gain target
		sd[k] = 1.5
	}
	p, err := roomeq.ProposeResponse(roomeq.Response{Hz: hz, DB: db, SpreadDB: sd}, roomeq.Defaults())
	if err != nil {
		t.Fatal(err)
	}
	if bandIn(p.Bands, 40, 50) == nil {
		t.Fatalf("the mode was not cut: %+v", p.Bands)
	}
	for _, k := range p.Skipped {
		if k.Hz > 30 && k.Hz < 70 {
			t.Errorf("the cut mode is listed as left alone: %+v (bands %+v)", k, p.Bands)
		}
	}
}

// The same sweep given as a magnitude response proposes the same cuts as given as an impulse: the response path
// differs only in reading a log grid instead of FFT bins.
func TestProposeResponseAgreesWithProposeOnOneSweep(t *testing.T) {
	left, right := load(t)
	hz := grid(t, 15, 1000, 48)
	for name, h := range map[string][]float64{"left": left, "right": right} {
		fromH, err := roomeq.Propose(h, 48000, roomeq.Defaults())
		if err != nil {
			t.Fatal(err)
		}
		db, err := average.Spectrum(h, 48000, hz, roomeq.Defaults().SmoothOctaves)
		if err != nil {
			t.Fatal(err)
		}
		fromR, err := roomeq.ProposeResponse(roomeq.Response{Hz: hz, DB: db}, roomeq.Defaults())
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: impulse %+v, response %+v", name, fromH.Bands, fromR.Bands)
		if math.Abs(fromH.LevelDB-fromR.LevelDB) > 0.3 {
			t.Errorf("%s: level %.2f vs %.2f", name, fromH.LevelDB, fromR.LevelDB)
		}
		// The two biggest cuts of each must match: same place within 5 %, same depth within 1 dB.
		for _, b := range fromH.Bands[:2] {
			found := false
			for _, c := range fromR.Bands {
				if math.Abs(c.Fc-b.Fc) <= 0.05*b.Fc && math.Abs(c.DB-b.DB) <= 1 {
					found = true
				}
			}
			if !found {
				t.Errorf("%s: cut %+v from the impulse has no match in %+v", name, b, fromR.Bands)
			}
		}
		if len(fromR.Before) < 100 || fromR.Before[0].Hz != 20 {
			t.Errorf("%s: before starts at %v with %d points", name, fromR.Before[0], len(fromR.Before))
		}
	}
}

// positions builds n in-room responses on hz: flat, plus a room mode every position shares (+10 dB at 45 Hz, the
// height wobbling ±0.5 dB from seat to seat) and, at position `odd` only, a +10 dB peak at 140 Hz.
func positions(hz []float64, n, odd int) [][]float64 {
	out := make([][]float64, n)
	for i := range out {
		out[i] = make([]float64, len(hz))
		for k, f := range hz {
			out[i][k] = roomeq.PeakingDB(45, 10+0.5*math.Sin(float64(i)), 4, f)
			if i == odd {
				out[i][k] += roomeq.PeakingDB(140, 10, 5, f)
			}
		}
	}
	return out
}

func bandIn(bands []unit.Band, lo, hi float64) *unit.Band {
	for _, b := range bands {
		if b.Fc >= lo && b.Fc <= hi {
			return &b
		}
	}
	return nil
}

// The rule for averaged responses: a peak present at every position is a room mode and gets cut; a peak at one
// position only is local and must not be (cutting it would take a hole out of the other seats). The control case
// proves it is the spread that makes the difference: without it, the power average's +4 dB bump at 140 Hz is cut.
func TestConsistentPeaksAreCutPositionSpecificOnesAreNot(t *testing.T) {
	hz := grid(t, 15, 1000, 48)
	avg, err := average.Average(hz, positions(hz, 6, 2), average.Params{Method: average.Power, RefLowHz: 300, RefHighHz: 600})
	if err != nil {
		t.Fatal(err)
	}
	p, err := roomeq.ProposeResponse(roomeq.Response{Hz: avg.Hz, DB: avg.DB, SpreadDB: avg.Std}, roomeq.Defaults())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("with spread: %+v, skipped %+v", p.Bands, p.Skipped)
	if b := bandIn(p.Bands, 40, 50); b == nil || -b.DB < 4 {
		t.Errorf("the mode every position has was not cut: %+v", p.Bands)
	}
	if b := bandIn(p.Bands, 100, 200); b != nil {
		t.Errorf("the peak at one position was cut: %+v", *b)
	}
	if len(p.Skipped) == 0 || math.Abs(p.Skipped[0].Hz-140) > 10 || p.Skipped[0].SpreadDB < 2 {
		t.Errorf("the position-specific peak is not reported as left alone: %+v", p.Skipped)
	}
	for _, pt := range p.Before {
		if math.Abs(pt.Hz-140) < 3 && pt.SpreadDB < 2 {
			t.Errorf("the spread at 140 Hz is not carried in the curve: %+v", pt)
		}
	}

	ctrl, err := roomeq.ProposeResponse(roomeq.Response{Hz: avg.Hz, DB: avg.DB}, roomeq.Defaults())
	if err != nil {
		t.Fatal(err)
	}
	if bandIn(ctrl.Bands, 100, 200) == nil {
		t.Errorf("control: without the spread the 140 Hz bump should have been cut: %+v", ctrl.Bands)
	}

	// The same peak at every position is cut like the mode.
	all := positions(hz, 6, -1)
	for i := range all {
		for k, f := range hz {
			all[i][k] += roomeq.PeakingDB(140, 10, 5, f)
		}
	}
	avg2, err := average.Average(hz, all, average.Params{Method: average.Power, RefLowHz: 300, RefHighHz: 600})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := roomeq.ProposeResponse(roomeq.Response{Hz: avg2.Hz, DB: avg2.DB, SpreadDB: avg2.Std}, roomeq.Defaults())
	if err != nil {
		t.Fatal(err)
	}
	if b := bandIn(p2.Bands, 125, 155); b == nil || -b.DB < 6 {
		t.Errorf("a 140 Hz peak at every position was not cut: %+v", p2.Bands)
	}
	if len(p2.Skipped) != 0 {
		t.Errorf("nothing should be left alone when every position agrees: %+v", p2.Skipped)
	}
}

func TestProposeResponseRefusesNonsense(t *testing.T) {
	hz := grid(t, 15, 1000, 48)
	db := make([]float64, len(hz))
	short := grid(t, 40, 1000, 48)
	narrow := grid(t, 15, 400, 48)
	for name, r := range map[string]roomeq.Response{
		"empty":            {},
		"length mismatch":  {Hz: hz, DB: db[1:]},
		"spread mismatch":  {Hz: hz, DB: db, SpreadDB: db[1:]},
		"negative spread":  {Hz: hz, DB: db, SpreadDB: append(make([]float64, len(hz)-1), -1)},
		"misses the range": {Hz: short, DB: make([]float64, len(short))},
		"misses the band":  {Hz: narrow, DB: make([]float64, len(narrow))},
		"descending":       {Hz: []float64{1000, 15}, DB: []float64{0, 0}},
		"not a number":     {Hz: hz, DB: append(make([]float64, len(hz)-1), math.NaN())},
	} {
		if _, err := roomeq.ProposeResponse(r, roomeq.Defaults()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	p := roomeq.Defaults()
	p.SpreadWeight = -1
	if _, err := roomeq.ProposeResponse(roomeq.Response{Hz: hz, DB: db}, p); err == nil {
		t.Error("a negative spread weight accepted")
	}
}
