package gateway

import (
	"io"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/live"
	"github.com/fim/odx/internal/roomeq"
	"github.com/fim/odx/internal/unit"
	"github.com/fim/odx/internal/validate"
)

// synthSide is a curve on the live grid: db(f) and coherence coh(f).
func synthSide(name string, hz []float64, db, coh func(float64) float64) live.Side {
	s := live.Side{Name: name, DB: make([]float64, len(hz)), Deg: make([]float64, len(hz)), Coh: make([]float64, len(hz))}
	for i, f := range hz {
		s.DB[i], s.Coh[i] = db(f), coh(f)
	}
	return s
}

func between(lo, hi, in, out float64) func(float64) float64 {
	return func(f float64) float64 {
		if f >= lo && f <= hi {
			return in
		}
		return out
	}
}

func flatAt(v float64) func(float64) float64 { return func(float64) float64 { return v } }

func steadyStatus() live.Status {
	return live.Status{Locked: true, DriftPPM: 1.2, ScatterSamples: 0.3, Points: 60, Checks: 120, Rejected: 2}
}

// The usable range is where the coherence reaches cohUsable, small holes bridged and named as gaps.
func TestUsableRangeIsWhereTheCoherenceHolds(t *testing.T) {
	g := live.DefaultGrid()
	coh := func(f float64) float64 {
		switch {
		case f < 40 || f > 8000:
			return 0.2
		case f > 95 && f < 115: // a room null, a quarter octave
			return 0.3
		case f > 2000:
			return 0.6 // indicative only
		}
		return 0.95
	}
	r := usableRange(synthSide("sum", g.Hz, flatAt(-6), coh), g.Hz)
	if math.Abs(r.FromHz-40) > 2 || math.Abs(r.ToHz-8000) > 300 {
		t.Fatalf("range %+v, want 40 Hz–8 kHz", r)
	}
	if len(r.Gaps) != 1 || r.Gaps[0][0] < 90 || r.Gaps[0][1] > 120 {
		t.Fatalf("gaps %v, want one about 95–115 Hz", r.Gaps)
	}
	if r.TrustedPct < 55 || r.TrustedPct > 75 {
		t.Fatalf("trusted %d%%: 40 Hz–2 kHz of 40 Hz–8 kHz is about two thirds", r.TrustedPct)
	}
	// A hole wider than half an octave splits the range: the widest part is the range.
	split := usableRange(synthSide("sum", g.Hz, flatAt(-6), func(f float64) float64 {
		if (f > 50 && f < 150) || f < 30 {
			return 0.1
		}
		return 0.9
	}), g.Hz)
	if math.Abs(split.FromHz-150) > 8 || split.ToHz < 19000 {
		t.Fatalf("split range %+v, want 150 Hz up", split)
	}
	if none := usableRange(synthSide("sum", g.Hz, flatAt(-6), flatAt(0.1)), g.Hz); none.FromHz != 0 || none.ToHz != 0 {
		t.Fatalf("nothing usable: %+v", none)
	}
}

func TestQualitySaysWhereTheReadingHoldsAndWhy(t *testing.T) {
	g := live.DefaultGrid()
	c := live.Curves{Hz: g.Hz, Seconds: 45, Sides: []live.Side{
		synthSide("L", g.Hz, flatAt(-6), between(150, 8000, 0.9, 0.05)),
		synthSide("R", g.Hz, flatAt(-6), between(150, 8000, 0.9, 0.05)),
		synthSide("sum", g.Hz, flatAt(-6), between(40, 8000, 0.95, 0.1)),
	}}
	q := qualityOf(c, lockOf(steadyStatus()), 10)
	if q.Grade != "good" || !q.Enough || q.Seconds != 45 {
		t.Fatalf("quality %+v", q)
	}
	for _, want := range []string{"40 Hz to 7.9 kHz", "above 7.9 kHz", "below 40 Hz"} { // the grid point under 8 kHz is 7.9 kHz
		if !strings.Contains(q.Summary, want) {
			t.Errorf("summary %q lacks %q", q.Summary, want)
		}
	}
	if r := q.Ranges["L"]; math.Abs(r.FromHz-150) > 8 {
		t.Fatalf("left range %+v", r)
	}
	if !strings.Contains(strings.Join(q.Notes, " "), "150 Hz") {
		t.Fatalf("notes %v: left and right apart only from 150 Hz", q.Notes)
	}
	c.Seconds = 6
	if q := qualityOf(c, lockOf(steadyStatus()), 10); q.Grade != "wait" || q.Enough {
		t.Fatalf("6 s of a 10 s minimum: %+v", q)
	}
	narrow := live.Curves{Hz: g.Hz, Seconds: 45, Sides: []live.Side{synthSide("H", g.Hz, flatAt(-6), between(300, 1500, 0.9, 0.1))}}
	if q := qualityOf(narrow, lockOf(steadyStatus()), 10); q.Grade != "poor" {
		t.Fatalf("a little over two octaves read: %+v", q)
	}
}

func TestLockSteadiness(t *testing.T) {
	if l := lockOf(steadyStatus()); l.Grade != "steady" || !strings.Contains(l.Summary, "+1.2 ppm") || !strings.Contains(l.Summary, "2 of 120") {
		t.Fatalf("steady: %+v", l)
	}
	if l := lockOf(live.Status{Locked: true, ScatterSamples: 4, Checks: 100, Rejected: 5}); l.Grade != "unsteady" {
		t.Fatalf("4 samples of scatter: %+v", l)
	}
	if l := lockOf(live.Status{Locked: true, ScatterSamples: 0.4, Checks: 100, Rejected: 40}); l.Grade != "unsteady" {
		t.Fatalf("40 %% refused: %+v", l)
	}
	if l := lockOf(live.Status{Locked: true, ScatterSamples: 1.5, Checks: 100, Rejected: 5}); l.Grade != "fair" {
		t.Fatalf("1.5 samples: %+v", l)
	}
	if l := lockOf(live.Status{}); l.Grade != "searching" {
		t.Fatalf("no lock yet: %+v", l)
	}
}

// The target check is Validate's: level at the reference band's median, third-octave bands 25–500 Hz at ±3 dB,
// read only where the coherence holds.
func TestTargetCheckIsValidatesRuleOnTheUsableBands(t *testing.T) {
	g := live.DefaultGrid()
	p := roomeq.Defaults()
	target := func(f float64) float64 { return roomeq.Target(p, f) }
	bump := func(f float64) float64 { return 5 * math.Exp(-math.Pow(math.Log2(f/40)*3, 2)) }
	c := live.Curves{Hz: g.Hz, Seconds: 30, Sides: []live.Side{
		synthSide("sum", g.Hz, func(f float64) float64 { return -20 + target(f) + bump(f) }, flatAt(0.95)),
	}}
	chk := checkTarget(c, "sum", p, validate.DefaultTolerances(), nil)
	if chk.Pass == nil || *chk.Pass || chk.WorstHz != 40 || math.Abs(chk.WorstDB-5) > 0.8 {
		t.Fatalf("a +5 dB bump at 40 Hz: %+v", chk)
	}
	if chk.LevelDB == nil || math.Abs(*chk.LevelDB+20) > 0.1 || chk.Read != chk.Scored || chk.Scored != len(validate.Bands(validate.DefaultTolerances())) {
		t.Fatalf("level and bands: %+v", chk)
	}
	if !strings.Contains(chk.Summary, "40 Hz") {
		t.Fatalf("summary %q", chk.Summary)
	}
	c.Sides[0] = synthSide("sum", g.Hz, func(f float64) float64 { return -20 + target(f) + 0.5 }, flatAt(0.95))
	if ok := checkTarget(c, "sum", p, validate.DefaultTolerances(), nil); ok.Pass == nil || !*ok.Pass || ok.RMSDB > 0.2 {
		t.Fatalf("on target: %+v", ok)
	}
	// The speakers' roll-off: bands under it are not scored, as Validate does.
	ro := 45.0
	if chk := checkTarget(c, "sum", p, validate.DefaultTolerances(), &ro); chk.Scored >= len(validate.Bands(validate.DefaultTolerances())) || chk.Bands[0].Hz != 50 {
		t.Fatalf("rolled off at 45 Hz: %+v", chk)
	}
	// A side whose bass does not separate: per-side bass needs a sweep.
	c.Sides = append(c.Sides, synthSide("L", g.Hz, func(f float64) float64 { return -26 + target(f) }, between(150, 20000, 0.9, 0.05)))
	l := checkTarget(c, "L", p, validate.DefaultTolerances(), nil)
	if l.Pass != nil || !l.NeedsSweep || !strings.Contains(l.Summary, "sweep") {
		t.Fatalf("left with no separable bass: %+v", l)
	}
}

// The measured difference between two states against the EQ bands' own response.
func TestEffectComparesTheMeasuredChangeWithTheDesignedOne(t *testing.T) {
	g := live.DefaultGrid()
	bands := []unit.Band{{Fc: 91, DB: -6, Q: 4}}
	eq := eqResponse(bands, "sum", g.Hz)
	room := func(f float64) float64 { return -20 + 6*math.Exp(-math.Pow(math.Log2(f/91)*3, 2)) }
	off := live.Curves{Hz: g.Hz, Seconds: 30, Sides: []live.Side{synthSide("sum", g.Hz, room, flatAt(0.95))}}
	on := live.Curves{Hz: g.Hz, Seconds: 30, Sides: []live.Side{live.Side{Name: "sum", DB: make([]float64, len(g.Hz)), Deg: make([]float64, len(g.Hz)), Coh: off.Sides[0].Coh}}}
	for i, f := range g.Hz {
		on.Sides[0].DB[i] = room(f) + eq[i] + 2 // and 2 dB louder: the volume moved
	}
	a := effectState{key: "p|false|off", label: "p · EQ off", ctx: &MeasureContext{Profile: "p", EQSet: EQSetOff}, curves: off}
	b := effectState{key: "p|false|room", label: "p · EQ room", ctx: &MeasureContext{Profile: "p", EQSet: "room", Bands: bands}, curves: on}
	e := effectOf(b, a, "sum") // given either way round, EQ off is the "from"
	if e.From != a.key || !e.Predicted || math.Abs(e.LevelDB-2) > 0.2 || e.Grade != "ok" || len(e.Bands) != 1 {
		t.Fatalf("effect %+v", e)
	}
	bd := e.Bands[0]
	if bd.Hz != 91 || math.Abs(bd.DesignedDB+6) > 0.2 || bd.MeasuredDB == nil || math.Abs(*bd.MeasuredDB+6) > 0.5 || bd.Verdict != "ok" {
		t.Fatalf("band %+v", bd)
	}
	if !strings.Contains(e.Summary, "91 Hz cut measured −") || !strings.Contains(e.Summary, "designed −6.0 dB") {
		t.Fatalf("summary %q", e.Summary)
	}
	// Half the cut measured: the EQ did not do what it was designed to.
	for i, f := range g.Hz {
		on.Sides[0].DB[i] = room(f) + eq[i]/3
	}
	if e := effectOf(a, b, "sum"); e.Grade != "off" || e.Bands[0].Verdict != "off" {
		t.Fatalf("a third of the cut: %+v", e)
	}
	// Where the coherence fails at the band, nothing is claimed.
	low := live.Curves{Hz: g.Hz, Seconds: 30, Sides: []live.Side{synthSide("sum", g.Hz, room, between(200, 20000, 0.9, 0.1))}}
	if e := effectOf(effectState{key: a.key, ctx: a.ctx, curves: low}, b, "sum"); e.Grade != "unread" || e.Bands[0].MeasuredDB != nil {
		t.Fatalf("unread: %+v", e)
	}
	// Another profile as well: the difference is measured, not predicted.
	c := b
	c.ctx = &MeasureContext{Profile: "q", EQSet: "room", Bands: bands}
	if e := effectOf(a, c, "sum"); e.Predicted || e.Bands != nil || !strings.Contains(e.Summary, "profile") {
		t.Fatalf("another profile: %+v", e)
	}
	// A blind comparison's contenders: what played is hidden, so nothing is predicted from it.
	h := b
	h.ctx = &MeasureContext{Hidden: true}
	if e := effectOf(a, h, "sum"); e.Predicted {
		t.Fatalf("hidden: %+v", e)
	}
}

func TestEQResponseIsTheUnitsPeakingBands(t *testing.T) {
	hz := []float64{50, 91, 200}
	bands := []unit.Band{{Fc: 91, DB: -6, Q: 4, Channel: "L"}, {Fc: 50, DB: 3, Q: 2}}
	l, s := eqResponse(bands, "L", hz), eqResponse(bands, "sum", hz)
	want := analysis.Peaking(48000, 91, -6, 4).MagnitudeDB(91, 48000) + analysis.Peaking(48000, 50, 3, 2).MagnitudeDB(91, 48000)
	if math.Abs(l[1]-want) > 1e-9 {
		t.Fatalf("left at 91 Hz %.3f, want %.3f", l[1], want)
	}
	if r := eqResponse(bands, "R", hz); math.Abs(s[1]-(l[1]+r[1])/2) > 1e-9 {
		t.Fatalf("sum %.3f is not the mean of the sides", s[1])
	}
}

// The session view carries the verdict: per state the quality and the target check against the set's target, and
// the effect between states.
func TestTheLiveViewCarriesTheVerdict(t *testing.T) {
	gw := New(Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), LiveMinStoreSeconds: 10})
	bands := []unit.Band{{Fc: 91, DB: -6, Q: 4}}
	gw.eq.data.Sets["room"] = bands
	gw.eq.data.Targets = map[string]*setTarget{"room": {ID: "flat", Name: "Flat"}}
	g := live.DefaultGrid()
	eq := eqResponse(bands, "sum", g.Hz)
	mk := func(withEQ bool) live.Curves {
		c := live.Curves{Hz: g.Hz, Seconds: 30}
		for _, n := range []string{"L", "R", "sum"} {
			coh := between(20, 20000, 0.95, 0)
			if n != "sum" {
				coh = between(150, 20000, 0.9, 0.05)
			}
			s := synthSide(n, g.Hz, flatAt(-20), coh)
			if withEQ {
				for i := range s.DB {
					s.DB[i] += eq[i]
				}
			}
			c.Sides = append(c.Sides, s)
		}
		return c
	}
	t0 := time.Now()
	ls := &liveSession{id: "v", inputs: 2, side: "LR", states: map[string]*liveState{
		"p|false|off":  {key: "p|false|off", ctx: &MeasureContext{Profile: "p", EQSet: EQSetOff}, first: t0},
		"p|false|room": {key: "p|false|room", ctx: &MeasureContext{Profile: "p", EQSet: "room", Bands: bands}, first: t0.Add(time.Minute)},
	}, frozen: &liveFrozen{status: steadyStatus(), secs: map[string]float64{"p|false|off": 30, "p|false|room": 30},
		curves: map[string]live.Curves{"p|false|off": mk(false), "p|false|room": mk(true)}}, play: &playSession{}}
	v := gw.liveView(ls, false)
	if v.Lock == nil || v.Lock.Grade != "steady" {
		t.Fatalf("lock %+v", v.Lock)
	}
	if len(v.States) != 2 {
		t.Fatalf("states %+v", v.States)
	}
	on := v.States[1].Verdict
	if on == nil || on.Target == nil || on.Target.ID != "flat" || on.Target.Set != "room" || len(on.Target.DB) != len(g.Hz) {
		t.Fatalf("the set's target: %+v", on)
	}
	if on.Checks["sum"] == nil || on.Checks["sum"].Pass == nil || !on.Checks["sum"].NeedsSweep && on.Checks["L"] == nil {
		t.Fatalf("checks %+v", on.Checks)
	}
	if l := on.Checks["L"]; l == nil || !l.NeedsSweep {
		t.Fatalf("left: %+v", on.Checks["L"])
	}
	off := v.States[0].Verdict
	if off == nil || off.Target == nil || off.Target.ID != "flat" || !strings.Contains(off.Target.Why, "room") {
		t.Fatalf("EQ off is read against the session's set's target, so the two read alike: %+v", off.Target)
	}
	if len(v.Effects) != 1 || v.Effects[0].Grade != "ok" || v.Effects[0].From != "p|false|off" {
		t.Fatalf("effects %+v", v.Effects)
	}
}
