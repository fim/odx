package roomeq_test

import (
	"math"
	"testing"

	"github.com/fim/odx/internal/roomeq"
	"github.com/fim/odx/internal/unit"
)

// response is f(hz) on roomeq's own 1/48-octave grid, 15 Hz to 2.5 kHz.
func response(f func(hz float64) float64) roomeq.Response {
	var r roomeq.Response
	for hz := 15.0; hz < 2500; hz *= math.Pow(2, 1.0/48) {
		r.Hz = append(r.Hz, hz)
		r.DB = append(r.DB, f(hz))
	}
	return r
}

func flatParams(t *testing.T, boost float64) roomeq.Params {
	t.Helper()
	p, err := roomeq.WithPreset(roomeq.Defaults(), "flat")
	if err != nil {
		t.Fatal(err)
	}
	p.MaxBoostDB = boost
	return p
}

// maxEQ is the bands' summed gain at its highest, 10 Hz to 24 kHz and at each centre.
func maxEQ(bands []unit.Band) float64 {
	m := math.Inf(-1)
	at := func(f float64) {
		g := 0.0
		for _, b := range bands {
			g += roomeq.PeakingDB(b.Fc, b.DB, b.Q, f)
		}
		m = math.Max(m, g)
	}
	for f := 10.0; f <= 24000; f *= math.Pow(2, 1.0/96) {
		at(f)
	}
	for _, b := range bands {
		at(b.Fc)
	}
	return m
}

func boosts(bands []unit.Band) (out []unit.Band) {
	for _, b := range bands {
		if b.DB > 0 {
			out = append(out, b)
		}
	}
	return out
}

func skippedAt(sk []roomeq.Skipped, lo, hi float64) *roomeq.Skipped {
	for i := range sk {
		if sk[i].Hz >= lo && sk[i].Hz <= hi {
			return &sk[i]
		}
	}
	return nil
}

// Cuts only by default: a wide dip is left as it is. Allowed a boost, the dip is filled, within the limit.
func TestAWideDipIsFilledOnlyWhenBoostsAreAllowed(t *testing.T) {
	r := response(func(hz float64) float64 { return roomeq.PeakingDB(120, -6, 1.4, hz) })
	none, err := roomeq.ProposeResponse(r, flatParams(t, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(none.Bands) != 0 || len(none.Skipped) != 0 {
		t.Fatalf("cuts only: %+v, skipped %+v", none.Bands, none.Skipped)
	}
	p := flatParams(t, 4)
	got, err := roomeq.ProposeResponse(r, p)
	if err != nil {
		t.Fatal(err)
	}
	b := bandIn(got.Bands, 100, 145)
	if b == nil || b.DB <= 0 || b.DB > 4 {
		t.Fatalf("no boost of at most 4 dB near 120 Hz: %+v", got.Bands)
	}
	if m := maxEQ(got.Bands); m > 4+1e-9 {
		t.Errorf("summed EQ reaches %.2f dB, limit 4", m)
	}
	if worstDip(got.After) >= worstDip(got.Before)-2 {
		t.Errorf("dip only went from %.1f to %.1f dB", worstDip(got.Before), worstDip(got.After))
	}
	// A deep wide dip is filled no further than the limit.
	deep := response(func(hz float64) float64 { return roomeq.PeakingDB(120, -12, 1.4, hz) })
	p.MaxBoostDB = 3
	got, err = roomeq.ProposeResponse(deep, p)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range got.Bands {
		if b.DB > 3 {
			t.Errorf("band %+v over the 3 dB boost limit", b)
		}
	}
	if m := maxEQ(got.Bands); m > 3+1e-9 {
		t.Errorf("summed EQ reaches %.2f dB, limit 3", m)
	}
}

func worstDip(pts []roomeq.Point) float64 {
	m := 0.0
	for _, p := range pts {
		if p.Hz >= 20 && p.Hz <= 300 {
			m = math.Max(m, p.Target-p.DB)
		}
	}
	return m
}

// A narrow dip is a cancellation at the seat: never boosted, reported as such.
func TestANarrowDipIsNeverBoosted(t *testing.T) {
	r := response(func(hz float64) float64 { return roomeq.PeakingDB(120, -10, 12, hz) })
	got, err := roomeq.ProposeResponse(r, flatParams(t, 6))
	if err != nil {
		t.Fatal(err)
	}
	if len(boosts(got.Bands)) != 0 {
		t.Fatalf("a narrow dip was boosted: %+v", got.Bands)
	}
	s := skippedAt(got.Skipped, 110, 130)
	if s == nil || s.Reason != roomeq.SkipNarrow || s.ExcessDB >= 0 {
		t.Fatalf("narrow dip not reported: %+v", got.Skipped)
	}
}

// Below the speaker's bass extension (the lowest frequency within 6 dB of the target) nothing is boosted, even a
// wide dip with a bounded shape.
func TestNoBoostBelowTheBassExtension(t *testing.T) {
	// Rolled off to −20 dB at 20 Hz with a notch at 33 Hz inside the roll-off (bounded: its sides come back above
	// half its depth), back to 0 dB from 50 Hz; within 6 dB of the target from about 43 Hz.
	knots := []roomeq.CurvePoint{{Hz: 15, DB: -20}, {Hz: 20, DB: -20}, {Hz: 26, DB: -9}, {Hz: 33, DB: -24}, {Hz: 40, DB: -9}, {Hz: 50, DB: 0}, {Hz: 2500, DB: 0}}
	r := response(func(hz float64) float64 { return logInterp(knots, hz) })
	got, err := roomeq.ProposeResponse(r, flatParams(t, 6))
	if err != nil {
		t.Fatal(err)
	}
	if len(boosts(got.Bands)) != 0 {
		t.Fatalf("boosted below the extension: %+v", got.Bands)
	}
	if got.ExtensionHz < 40 || got.ExtensionHz > 45 {
		t.Errorf("extension %.1f Hz, want about 42 (where the response comes within 6 dB)", got.ExtensionHz)
	}
	s := skippedAt(got.Skipped, 30, 36)
	if s == nil || s.Reason != roomeq.SkipRollOff {
		t.Fatalf("the dip below the extension is not reported: %+v", got.Skipped)
	}
	// Cuts only: no extension reported, no dips listed.
	plain, _ := roomeq.ProposeResponse(r, flatParams(t, 0))
	if plain.ExtensionHz != 0 || len(plain.Skipped) != 0 {
		t.Errorf("cuts only reports dips: %+v, %v", plain.Skipped, plain.ExtensionHz)
	}
}

// Two wide dips side by side: each band within the limit and their sum within it everywhere.
func TestBoostsNeverSumPastTheLimit(t *testing.T) {
	r := response(func(hz float64) float64 { return roomeq.PeakingDB(90, -7, 2, hz) + roomeq.PeakingDB(140, -7, 2, hz) })
	got, err := roomeq.ProposeResponse(r, flatParams(t, 4))
	if err != nil {
		t.Fatal(err)
	}
	if len(boosts(got.Bands)) == 0 {
		t.Fatalf("nothing boosted: %+v (skipped %+v)", got.Bands, got.Skipped)
	}
	if m := maxEQ(got.Bands); m > 4+1e-9 {
		t.Errorf("summed EQ reaches %.2f dB, limit 4: %+v", m, got.Bands)
	}
}

// A dip the positions disagree about is left alone, like a peak.
func TestADipThePositionsDisagreeAboutIsLeftAlone(t *testing.T) {
	r := response(func(hz float64) float64 { return roomeq.PeakingDB(120, -5, 1.4, hz) })
	r.SpreadDB = make([]float64, len(r.Hz))
	for i, hz := range r.Hz {
		r.SpreadDB[i] = 0.5 + 5*math.Exp(-math.Pow(math.Log2(hz/120), 2)/0.1)
	}
	got, err := roomeq.ProposeResponse(r, flatParams(t, 6))
	if err != nil {
		t.Fatal(err)
	}
	if len(boosts(got.Bands)) != 0 {
		t.Fatalf("boosted a disputed dip: %+v", got.Bands)
	}
	s := skippedAt(got.Skipped, 110, 130)
	if s == nil || s.Reason != roomeq.SkipSpread || s.ExcessDB >= 0 {
		t.Fatalf("disputed dip not reported: %+v", got.Skipped)
	}
}

func TestBoostLimitValidated(t *testing.T) {
	p := roomeq.Defaults()
	for _, v := range []float64{-0.5, 6.5, math.NaN()} {
		p.MaxBoostDB = v
		if p.Validate() == nil {
			t.Errorf("a %v dB boost limit accepted", v)
		}
	}
	p.MaxBoostDB = 6
	if err := p.Validate(); err != nil {
		t.Error(err)
	}
}

// The room's own sweeps with boosts allowed: the cuts are still found, and no boost lands below the extension.
func TestRoomSweepsWithBoosts(t *testing.T) {
	left, right := load(t)
	for name, h := range map[string][]float64{"left": left, "right": right} {
		p := roomeq.Defaults()
		p.MaxBoostDB = 3
		got, err := roomeq.Propose(h, 48000, p)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: bands %+v, extension %.0f Hz, skipped %+v", name, got.Bands, got.ExtensionHz, got.Skipped)
		if bandIn(got.Bands, 34, 44) == nil {
			t.Errorf("%s: the 40 Hz mode is no longer cut", name)
		}
		for _, b := range boosts(got.Bands) {
			if b.Fc < got.ExtensionHz || b.DB > 3 {
				t.Errorf("%s: boost %+v below the extension %.0f Hz or over the limit", name, b, got.ExtensionHz)
			}
		}
		if m := maxEQ(got.Bands); m > 3+1e-9 {
			t.Errorf("%s: summed EQ reaches %.2f dB", name, m)
		}
	}
}

func logInterp(k []roomeq.CurvePoint, hz float64) float64 {
	if hz <= k[0].Hz {
		return k[0].DB
	}
	for i := 1; i < len(k); i++ {
		if hz <= k[i].Hz {
			t := math.Log(hz/k[i-1].Hz) / math.Log(k[i].Hz/k[i-1].Hz)
			return k[i-1].DB*(1-t) + k[i].DB*t
		}
	}
	return k[len(k)-1].DB
}
