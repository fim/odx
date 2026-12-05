package validate

import (
	"math"
	"strings"
	"testing"

	"github.com/fim/odx/internal/analysis"
)

func grid(lo, hi float64, perOct int) []float64 {
	var out []float64
	for f := lo; f <= hi*(1+1e-9); f *= math.Pow(2, 1/float64(perOct)) {
		out = append(out, f)
	}
	return out
}

func curve(f func(hz float64) float64) Curve {
	hz := grid(20, 20000, 24)
	db := make([]float64, len(hz))
	for i, h := range hz {
		db[i] = f(h)
	}
	return Curve{Hz: hz, DB: db}
}

func TestPurposeAndTag(t *testing.T) {
	for _, p := range []string{Design, Validation} {
		if err := CheckPurpose(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	if CheckPurpose("verify") == nil || CheckPurpose("") == nil {
		t.Error("unknown or empty purpose accepted")
	}
	if tag, err := CleanTag("  ab-12  "); err != nil || tag != "ab-12" {
		t.Errorf("trim: %q %v", tag, err)
	}
	if tag, err := CleanTag(""); err != nil || tag != "" {
		t.Errorf("empty tag: %q %v", tag, err)
	}
	if _, err := CleanTag(strings.Repeat("x", MaxTagLen)); err != nil {
		t.Errorf("tag at the limit: %v", err)
	}
	if _, err := CleanTag(strings.Repeat("x", MaxTagLen+1)); err == nil {
		t.Error("over-long tag accepted")
	}
	if _, err := CleanTag("a\nb"); err == nil {
		t.Error("control character accepted")
	}
}

// oldTolerances were the default until 2026-11-11: ±2 dB above 200 Hz at the seat is stricter than any room EQ can
// make it, so the scored range became the room EQ's own (DefaultTolerances).
var oldTolerances = []Tolerance{{30, 200, 3}, {200, 10000, 2}}

func TestTolerances(t *testing.T) {
	if d := DefaultTolerances(); len(d) != 1 || d[0] != (Tolerance{25, 500, 3}) {
		t.Fatalf("defaults %v", d)
	}
	if f := DefaultFullTolerances(); len(f) != 3 || f[0] != (Tolerance{20, 500, 3}) || f[1] != (Tolerance{500, 10000, 4}) || f[2] != (Tolerance{10000, 20000, 6}) {
		t.Fatalf("full defaults %v", f)
	}
	def := oldTolerances
	got, err := ParseTolerances("30-200:3, 200-10000:2")
	if err != nil || len(got) != 2 || got[1] != def[1] {
		t.Fatalf("parse: %v %v", got, err)
	}
	if s := FormatTolerances(def); s != "30-200:3,200-10000:2" {
		t.Errorf("format %q", s)
	}
	for _, bad := range []string{"", "30-200", "200-30:3", "30-200:0", "30-200:30", "5-200:3", "30-30000:3", "30-300:3,200-1000:2", "x-200:3"} {
		if _, err := ParseTolerances(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if CheckTolerances([]Tolerance{{30, 200, MaxToleranceDB}}) != nil || CheckTolerances([]Tolerance{{30, 200, MaxToleranceDB + 0.01}}) == nil {
		t.Error("tolerance bound")
	}
	if CheckTolerances([]Tolerance{{MinHz, MaxHz, 3}}) != nil || CheckTolerances([]Tolerance{{MinHz - 0.01, 200, 3}}) == nil || CheckTolerances([]Tolerance{{30, MaxHz + 0.01, 3}}) == nil {
		t.Error("frequency bounds")
	}
}

func TestBandsCoverTheTolerancesByThirdOctave(t *testing.T) {
	if b := Bands(DefaultTolerances()); len(b) != 14 || b[0].Hz != 25 || b[13].Hz != 500 {
		t.Fatalf("default bands %v", b)
	}
	if b := Bands(DefaultFullTolerances()); len(b) != 30 || b[0].Hz != 25 || b[29].Hz != 20000 {
		t.Fatalf("full bands %v", b)
	}
	bands := Bands(oldTolerances)
	if bands[0].Hz != 31.5 || bands[len(bands)-1].Hz != 10000 {
		t.Fatalf("bands run %v..%v", bands[0].Hz, bands[len(bands)-1].Hz)
	}
	for _, b := range bands {
		want := 2.0
		if b.Hz < 200 {
			want = 3
		}
		if b.ToleranceDB != want {
			t.Errorf("%v Hz: tolerance %v, want %v", b.Hz, b.ToleranceDB, want)
		}
		if !(b.LowHz < b.Hz && b.HighHz > b.Hz) || math.Abs(math.Log2(b.HighHz/b.LowHz)-1.0/3) > 1e-9 {
			t.Errorf("%v Hz: edges %v..%v", b.Hz, b.LowHz, b.HighHz)
		}
	}
	if len(bands) != 26 { // 31.5 … 160 (8) and 200 … 10000 (18)
		t.Errorf("%d bands", len(bands))
	}
}

func TestCompareAgainstTheTarget(t *testing.T) {
	target := func(hz float64) float64 {
		if hz < 60 {
			return 4
		}
		return 0
	}
	// 1 dB over the target everywhere, with a +6 dB mode around 63 Hz.
	measured := curve(func(hz float64) float64 {
		return target(hz) + 1 + 5*math.Exp(-math.Pow(math.Log2(hz/63)*8, 2))
	})
	predicted := curve(func(hz float64) float64 { return target(hz) + 0.5 })
	res := Compare(measured, target, DefaultTolerances(), &predicted)
	failed := 0
	for _, b := range res {
		if !b.Pass {
			failed++
			if b.Hz != 63 {
				t.Errorf("%v Hz failed: %+v", b.Hz, b)
			}
			continue
		}
		if b.Hz > 100 && math.Abs(b.DeviationDB-1) > 0.05 {
			t.Errorf("%v Hz: deviation %v, want 1", b.Hz, b.DeviationDB)
		}
		if b.PredictedDB == nil || b.ErrorDB == nil {
			t.Fatalf("%v Hz: no prediction", b.Hz)
		}
		if b.Hz > 100 && math.Abs(*b.ErrorDB-0.5) > 0.05 {
			t.Errorf("%v Hz: measured − predicted %v, want 0.5", b.Hz, *b.ErrorDB)
		}
	}
	if failed != 1 {
		t.Errorf("%d bands failed, want only 63 Hz", failed)
	}
	if res := Compare(measured, target, DefaultTolerances(), nil); res[0].PredictedDB != nil {
		t.Error("a prediction without one")
	}
}

func TestLeftRight(t *testing.T) {
	l := curve(func(hz float64) float64 { return -30 })
	r := curve(func(hz float64) float64 {
		if hz > 2000 && hz < 3000 {
			return -33
		}
		return -30.5
	})
	lr := LeftRight(l, r, oldTolerances)
	for _, b := range lr {
		switch {
		case b.Hz == 2500:
			if b.Pass || math.Abs(b.DiffDB-3) > 0.3 {
				t.Errorf("2.5 kHz: %+v", b)
			}
		case b.Hz < 1600 || b.Hz > 4000:
			if !b.Pass || math.Abs(b.DiffDB-0.5) > 0.01 {
				t.Errorf("%v Hz: %+v", b.Hz, b)
			}
		}
	}
}

// impulse is a decaying click at peak with noise-free silence before it, 48 kHz.
func impulse(n, peak int) []float64 {
	h := make([]float64, n)
	for i := peak; i < n; i++ {
		k := float64(i - peak)
		h[i] = math.Exp(-k/30) * math.Cos(k/3)
	}
	return h
}

func TestPreRinging(t *testing.T) {
	fs := 48000
	clean := impulse(16000, 960)
	pr, err := PreRinging(clean, fs, DefaultPreRing())
	if err != nil {
		t.Fatal(err)
	}
	if !pr.Pass || pr.PreEnergyDB > -60 || math.Abs(pr.AvailableMs-20) > 0.01 {
		t.Fatalf("clean impulse: %+v", pr)
	}
	if len(pr.Step) == 0 || len(pr.Step) != len(pr.StepTimes) || pr.StepTimes[0] >= 0 {
		t.Fatalf("step response %d/%d from %v", len(pr.Step), len(pr.StepTimes), pr.StepTimes[0])
	}
	// A ringing 5–2 ms ahead of the peak, as a linear-phase filter leaves.
	rung := append([]float64(nil), clean...)
	var pre float64
	for i := 960 - 240; i < 960-96; i++ {
		rung[i] = 0.02 * math.Sin(float64(i)/2)
		pre += rung[i] * rung[i]
	}
	var direct float64
	for i := 960 - 24; i < 960+240; i++ {
		direct += rung[i] * rung[i]
	}
	pr, err = PreRinging(rung, fs, DefaultPreRing())
	if err != nil {
		t.Fatal(err)
	}
	want := 10 * math.Log10(pre/direct)
	if math.Abs(pr.PreEnergyDB-want) > 0.1 {
		t.Errorf("pre-energy %v dB, want %v", pr.PreEnergyDB, want)
	}
	if pr.Pass != (want <= DefaultPreRing().LimitDB) {
		t.Errorf("pass %v at %v dB against %v", pr.Pass, want, DefaultPreRing().LimitDB)
	}
	if math.Abs(pr.PrePeakDB-20*math.Log10(0.02)) > 0.2 || pr.PrePeakMs < 2 || pr.PrePeakMs > 5 {
		t.Errorf("pre-peak %v dB at %v ms", pr.PrePeakDB, pr.PrePeakMs)
	}
	strict := DefaultPreRing()
	strict.LimitDB = want - 1
	if pr, _ := PreRinging(rung, fs, strict); pr.Pass {
		t.Error("passes a limit below its pre-energy")
	}
	if _, err := PreRinging(impulse(16000, 10), fs, DefaultPreRing()); err == nil {
		t.Error("a record with no room before the peak was measured")
	}
	if CheckPreRing(PreRingParams{GuardMs: 0.5, LimitDB: MinPreRingLimitDB}) != nil || CheckPreRing(PreRingParams{GuardMs: 0.5, LimitDB: MaxPreRingLimitDB + 0.01}) == nil {
		t.Error("limit bounds")
	}
}

func TestSummary(t *testing.T) {
	target := func(float64) float64 { return 0 }
	ts, full := DefaultTolerances(), DefaultFullTolerances()
	goodC := curve(func(float64) float64 { return 0.5 })
	// A +5 dB mode at 40 Hz, and above the room EQ's range a −7 dB reflection notch at 3.15 kHz.
	badC := curve(func(hz float64) float64 {
		switch {
		case hz > 34 && hz < 46: // covers the 40 Hz band, a little of its neighbours
			return 5
		case hz > 2850 && hz < 3500:
			return -7
		}
		return 0
	})
	good, goodFull := Compare(goodC, target, ts, nil), Compare(goodC, target, full, nil)
	bad, badFull := Compare(badC, target, ts, nil), Compare(badC, target, full, nil)
	lr := LeftRight(curve(func(float64) float64 { return 0 }), curve(func(float64) float64 { return -0.4 }), ts)
	pr := &PreRing{PreEnergyDB: -41, LimitDB: -25, Pass: true}
	before := &analysis.DecayResult{Bands: []analysis.BandDecay{{Hz: 63, EDTS: ptr(0.8), EDTReliable: true}, {Hz: 125, EDTS: ptr(0.5), EDTReliable: true}}}
	after := &analysis.DecayResult{Bands: []analysis.BandDecay{{Hz: 63, EDTS: ptr(0.5), EDTReliable: true}, {Hz: 125, EDTS: ptr(0.5), EDTReliable: true}}}
	sc := Scope{Tolerances: ts, Full: full}
	lines, pass := Summarise([]Side{{Channel: "L", Bands: good, FullBands: goodFull, PreRing: pr, DecayBefore: before, DecayAfter: after}, {Channel: "R", Bands: bad, FullBands: badFull, Simulated: true}}, lr, sc)
	text := strings.Join(lines, "\n")
	if pass {
		t.Errorf("a side with a failing band passed:\n%s", text)
	}
	// The verdict names the range and the tolerance it scored.
	if !strings.Contains(lines[0], "25–500 Hz") || !strings.Contains(lines[0], "±3 dB") {
		t.Errorf("the verdict does not say what it scored: %q", lines[0])
	}
	for _, want := range []string{
		"Left: all 14 third-octave bands 25–500 Hz within ±3 dB", "Right: 93% of third-octave bands 25–500 Hz within ±3 dB (13 of 14); biggest miss +5.0 dB at 40 Hz",
		"simulated", "Left and right", "0.4 dB", "−41 dB", "EDT", "63 Hz",
		"Right, full range 20 Hz–20 kHz (not what the room EQ changes):", "biggest miss −6.1 dB at 3.15 kHz", "±3 dB to 500 Hz, ±4 dB to 10 kHz, ±6 dB to 20 kHz",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("summary lacks %q:\n%s", want, text)
		}
	}
	// The full range is shown, not scored: a miss there alone still passes.
	lines, pass = Summarise([]Side{{Channel: "L", Bands: good, FullBands: badFull}}, nil, sc)
	if !pass {
		t.Errorf("a miss outside the scored range failed the check:\n%s", strings.Join(lines, "\n"))
	}
	if _, pass = Summarise([]Side{{Channel: "L", Bands: good}}, nil, sc); !pass {
		t.Error("all within tolerance, yet not a pass")
	}
}

func TestToleranceTexts(t *testing.T) {
	for _, c := range []struct {
		ts         []Tolerance
		span, lims string
	}{
		{DefaultTolerances(), "25–500 Hz", "±3 dB"},
		{DefaultFullTolerances(), "20 Hz–20 kHz", "±3 dB to 500 Hz, ±4 dB to 10 kHz, ±6 dB to 20 kHz"},
		{[]Tolerance{{30, 200, 3}, {200, 10000, 2}}, "30 Hz–10 kHz", "±3 dB to 200 Hz, ±2 dB to 10 kHz"},
		{[]Tolerance{{20, 200, 3}, {200, 20000, 3}}, "20 Hz–20 kHz", "±3 dB"},
	} {
		if got := SpanText(c.ts); got != c.span {
			t.Errorf("%v span %q, want %q", c.ts, got, c.span)
		}
		if got := LimitText(c.ts); got != c.lims {
			t.Errorf("%v limits %q, want %q", c.ts, got, c.lims)
		}
	}
}

func ptr(v float64) *float64 { return &v }
