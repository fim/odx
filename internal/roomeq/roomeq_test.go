package roomeq_test

import (
	"encoding/json"
	"math"
	"os"
	"testing"

	"github.com/fim/odx/internal/roomeq"
	"github.com/fim/odx/internal/unit"
)

func load(t *testing.T) (left, right []float64) {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/room-impulse-2026-11-08.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct{ Left, Right []float64 }
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	return fx.Left, fx.Right
}

// The author's room (2026-11-08, from the seat): peaks around 40 Hz (L +7, R +9 dB over the 300–600 Hz level), 85–93 Hz
// (L +6, R +9) and 57–62 Hz on the right (+6). The hand-made EQ cut 39/40 Hz by 3/5 dB, 92/87 Hz by 3.5/6 dB and
// 60 Hz on the right by 2.5 dB. The proposal must land in the same places.
func TestProposalFindsTheRoomModes(t *testing.T) {
	left, right := load(t)
	for _, c := range []struct {
		name  string
		h     []float64
		wants []struct{ lo, hi, minCut float64 }
	}{
		{"left", left, []struct{ lo, hi, minCut float64 }{{34, 44, 2}, {82, 96, 2}}},
		{"right", right, []struct{ lo, hi, minCut float64 }{{34, 44, 3}, {80, 94, 3}}},
	} {
		p, err := roomeq.Propose(c.h, 48000, roomeq.Defaults())
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: level %.1f dB, bands %+v", c.name, p.LevelDB, p.Bands)
		for _, w := range c.wants {
			found := false
			for _, b := range p.Bands {
				if b.Fc >= w.lo && b.Fc <= w.hi && -b.DB >= w.minCut {
					found = true
				}
			}
			if !found {
				t.Errorf("%s: no cut of at least %.0f dB between %.0f and %.0f Hz in %+v", c.name, w.minCut, w.lo, w.hi, p.Bands)
			}
		}
		if len(p.Bands) > roomeq.Defaults().MaxBands {
			t.Errorf("%s: %d bands, allowed %d", c.name, len(p.Bands), roomeq.Defaults().MaxBands)
		}
		for _, b := range p.Bands {
			if b.DB >= 0 || b.DB < -roomeq.Defaults().MaxCutDB-1e-9 {
				t.Errorf("%s: band %+v is not a cut within %.0f dB", c.name, b, roomeq.Defaults().MaxCutDB)
			}
			if b.Q < 1 || b.Q > 10 || b.Fc <= 20 || b.Fc >= 300 {
				t.Errorf("%s: band %+v outside the sensible range, or sitting on its edge", c.name, b)
			}
		}
		// The EQ must take the worst excess down, and never push the response below the target by more than it was over it.
		if worst(p.After) >= worst(p.Before)-2 {
			t.Errorf("%s: worst excess only went from %.1f to %.1f dB", c.name, worst(p.Before), worst(p.After))
		}
	}
}

func worst(pts []roomeq.Point) float64 {
	m := -math.MaxFloat64
	for _, p := range pts {
		if p.Hz >= 20 && p.Hz <= 300 {
			m = math.Max(m, p.DB-p.Target)
		}
	}
	return m
}

func TestAFlatRoomNeedsNoEQ(t *testing.T) {
	h := make([]float64, 16000)
	h[144] = 0.02
	p, err := roomeq.Propose(h, 48000, roomeq.Defaults())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Bands) != 0 {
		t.Fatalf("a flat response got bands %+v", p.Bands)
	}
}

func TestProposeRefusesNonsense(t *testing.T) {
	left, _ := load(t)
	if _, err := roomeq.Propose(make([]float64, 100), 48000, roomeq.Defaults()); err == nil {
		t.Error("silent record accepted")
	}
	p := roomeq.Defaults()
	p.MaxCutDB = 30
	if _, err := roomeq.Propose(left, 48000, p); err == nil {
		t.Error("a 30 dB cut limit accepted")
	}
	p = roomeq.Defaults()
	p.LowHz, p.HighHz = 300, 100
	if _, err := roomeq.Propose(left, 48000, p); err == nil {
		t.Error("an inverted range accepted")
	}
}

// The peaking filter's magnitude is what the unit's PEQ applies; check the textbook points.
func TestPeakingGain(t *testing.T) {
	if g := roomeq.PeakingDB(100, -6, 4, 100); math.Abs(g+6) > 1e-9 {
		t.Fatalf("gain at Fc %.3f, want -6", g)
	}
	if g := roomeq.PeakingDB(100, -6, 4, 1000); math.Abs(g) > 0.2 {
		t.Fatalf("gain far away %.3f, want ~0", g)
	}
	// Off centre the cut eases off; narrower Q eases off sooner.
	wide, narrow := roomeq.PeakingDB(100, -6, 2, 120), roomeq.PeakingDB(100, -6, 8, 120)
	if !(wide < -0.5 && wide > -6 && narrow > wide) {
		t.Fatalf("off-centre gains: Q2 %.2f, Q8 %.2f", wide, narrow)
	}
}

// The target: RoomGainDB up to the knee, a straight line in log frequency to 0 dB at HighHz, flat above; a tilt adds
// TiltDBPerOct per octave about the middle of the reference band (so the reference level still reads 0 dB there).
func TestTarget(t *testing.T) {
	p := roomeq.Defaults() // +4 dB below 60 Hz, 0 dB from 300 Hz, reference 300–600 Hz
	for _, c := range []struct{ hz, want float64 }{
		{20, 4}, {60, 4}, {300, 0}, {1000, 0}, {math.Sqrt(60 * 300), 2},
	} {
		if got := roomeq.Target(p, c.hz); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("flat target at %.1f Hz = %.4f, want %.4f", c.hz, got, c.want)
		}
	}
	p.TiltDBPerOct = -1
	pivot := math.Sqrt(p.RefLowHz * p.RefHighHz)
	for _, c := range []struct{ hz, want float64 }{
		{pivot, 0}, {pivot * 2, -1}, {pivot / 4, 4*(1-math.Log2(pivot/4/60)/math.Log2(5)) + 2}, {pivot / 16, 4 + 4},
	} {
		if got := roomeq.Target(p, c.hz); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("tilted target at %.1f Hz = %.4f, want %.4f", c.hz, got, c.want)
		}
	}
}

// A downward tilt lets the bass sit higher, so the proposal cuts less; the reported target is the tilted one.
func TestProposalFollowsTheTilt(t *testing.T) {
	left, _ := load(t)
	flat, err := roomeq.Propose(left, 48000, roomeq.Defaults())
	if err != nil {
		t.Fatal(err)
	}
	p := roomeq.Defaults()
	p.TiltDBPerOct = -1
	tilted, err := roomeq.Propose(left, 48000, p)
	if err != nil {
		t.Fatal(err)
	}
	total := func(bs []unit.Band) (s float64) {
		for _, b := range bs {
			s += -b.DB
		}
		return s
	}
	if !(total(tilted.Bands) < total(flat.Bands)) {
		t.Errorf("tilted cuts %+v not smaller than flat %+v", tilted.Bands, flat.Bands)
	}
	for _, pt := range tilted.Before {
		if math.Abs(pt.Target-roomeq.Target(p, pt.Hz)) > 1e-9 {
			t.Fatalf("point %+v: target is not Target()", pt)
		}
	}
	p.TiltDBPerOct = 4
	if _, err := roomeq.Propose(left, 48000, p); err == nil {
		t.Error("a 4 dB/octave tilt accepted")
	}
}

// ProposeResponse (averaged positions) aims at the same Target as Propose: one target function for both, which
// web/test/fixtures/eq-reference.json pins for the EQ designer.
func TestProposeResponseUsesTarget(t *testing.T) {
	var r roomeq.Response
	for f := 15.0; f < 2000; f *= math.Pow(2, 1.0/48) {
		r.Hz = append(r.Hz, f)
		r.DB = append(r.DB, 0)
	}
	p := roomeq.Defaults()
	p.RoomGainDB, p.KneeHz, p.TiltDBPerOct = 5, 80, -0.7
	prop, err := roomeq.ProposeResponse(r, p)
	if err != nil {
		t.Fatal(err)
	}
	for _, pt := range append(prop.Before, prop.After...) {
		if math.Abs(pt.Target-roomeq.Target(p, pt.Hz)) > 1e-12 {
			t.Fatalf("point %+v: target is not Target()", pt)
		}
	}
	p.TiltDBPerOct = -3.5
	if _, err := roomeq.ProposeResponse(r, p); err == nil {
		t.Error("a 3.5 dB/octave tilt accepted")
	}
}
