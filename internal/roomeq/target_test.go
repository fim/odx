package roomeq_test

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/fim/odx/internal/roomeq"
)

func near(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s = %.4f, want %.4f (±%g)", what, got, want, tol)
	}
}

// A curve target is the curve interpolated in log frequency, held flat past its ends, shifted so its mean over the
// reference band (in log frequency) is 0 dB, plus the tilt. Room gain and knee do not apply: the curve is the bass.
func TestCurveTarget(t *testing.T) {
	p := roomeq.Defaults()
	p.RoomGainDB, p.KneeHz = 12, 100 // ignored with a curve
	p.Curve = []roomeq.CurvePoint{{Hz: 20, DB: 6}, {Hz: 100, DB: 6}, {Hz: 300, DB: 0}, {Hz: 20000, DB: 0}}
	for _, c := range []struct{ hz, want float64 }{
		{10, 6}, {20, 6}, {50, 6}, {100, 6}, {math.Sqrt(100 * 300), 3}, {300, 0}, {450, 0}, {24000, 0},
	} {
		near(t, "lifted curve at "+fmtHz(c.hz), roomeq.Target(p, c.hz), c.want, 1e-9)
	}
	// A constant curve reads 0 dB everywhere: the reference band is the 0 dB.
	p.Curve = []roomeq.CurvePoint{{Hz: 10, DB: 5}, {Hz: 24000, DB: 5}}
	near(t, "constant curve", roomeq.Target(p, 40), 0, 1e-12)
	// −1 dB per octave: after the shift, 0 dB at the reference band's middle in log frequency.
	pivot := math.Sqrt(p.RefLowHz * p.RefHighHz)
	p.Curve = []roomeq.CurvePoint{{Hz: 10, DB: math.Log2(1000.0 / 10)}, {Hz: 20000, DB: -math.Log2(20000.0 / 1000)}}
	near(t, "sloped curve at the pivot", roomeq.Target(p, pivot), 0, 1e-9)
	near(t, "sloped curve an octave below", roomeq.Target(p, pivot/2), 1, 1e-9)
	near(t, "sloped curve four octaves up", roomeq.Target(p, pivot*16), -4, 1e-9)
	// The tilt adds on top, about the same pivot.
	p.TiltDBPerOct = -0.5
	near(t, "sloped and tilted an octave below", roomeq.Target(p, pivot/2), 1.5, 1e-9)
	// A curve that ends inside the reference band is held flat from its end, in the mean as everywhere.
	p.TiltDBPerOct = 0
	p.Curve = []roomeq.CurvePoint{{Hz: 100, DB: 4}, {Hz: 400, DB: 2}}
	// Mean over 300–600 in log frequency: linear 300→400 (from 2.415… to 2) for log2(4/3) octaves, then 2.
	at300 := 4 - 2*math.Log2(3)/2
	l1, l2 := math.Log2(400.0/300), math.Log2(600.0/400)
	mean := ((at300+2)/2*l1 + 2*l2) / (l1 + l2)
	near(t, "short curve at 100 Hz", roomeq.Target(p, 100), 4-mean, 1e-9)
	near(t, "short curve at 2 kHz", roomeq.Target(p, 2000), 2-mean, 1e-9)
}

func fmtHz(f float64) string { return fmt.Sprintf("%.1f Hz", f) }

// Without a curve, the target is the parametric one, whatever HighHz now allows.
func TestParametricTargetUnchanged(t *testing.T) {
	p := roomeq.Defaults()
	near(t, "default at 20 Hz", roomeq.Target(p, 20), 4, 1e-12)
	near(t, "default at 300 Hz", roomeq.Target(p, 300), 0, 1e-12)
}

func TestCurveValidation(t *testing.T) {
	ok := []roomeq.CurvePoint{{Hz: 20, DB: 3}, {Hz: 1000, DB: 0}}
	if err := roomeq.ValidateCurve(ok); err != nil {
		t.Fatal(err)
	}
	many := make([]roomeq.CurvePoint, 2001)
	for i := range many {
		many[i] = roomeq.CurvePoint{Hz: 10 + float64(i), DB: 0}
	}
	for name, c := range map[string]struct {
		pts  []roomeq.CurvePoint
		want string
	}{
		"one point":      {[]roomeq.CurvePoint{{Hz: 100, DB: 0}}, "at least 2"},
		"too many":       {many, "at most 2000"},
		"descending":     {[]roomeq.CurvePoint{{Hz: 100, DB: 0}, {Hz: 50, DB: 0}}, "point 2"},
		"repeated":       {[]roomeq.CurvePoint{{Hz: 100, DB: 0}, {Hz: 100, DB: 1}}, "point 2"},
		"too low":        {[]roomeq.CurvePoint{{Hz: 5, DB: 0}, {Hz: 50, DB: 0}}, "point 1"},
		"too high":       {[]roomeq.CurvePoint{{Hz: 50, DB: 0}, {Hz: 30000, DB: 0}}, "point 2"},
		"too loud":       {[]roomeq.CurvePoint{{Hz: 50, DB: 31}, {Hz: 500, DB: 0}}, "point 1"},
		"not a number":   {[]roomeq.CurvePoint{{Hz: 50, DB: math.NaN()}, {Hz: 500, DB: 0}}, "point 1"},
		"infinite level": {[]roomeq.CurvePoint{{Hz: 50, DB: 0}, {Hz: 500, DB: math.Inf(-1)}}, "point 2"},
	} {
		err := roomeq.ValidateCurve(c.pts)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error naming %q", name, err, c.want)
		}
		p := roomeq.Defaults()
		p.Curve = c.pts
		if p.Validate() == nil {
			t.Errorf("%s: Params.Validate accepted it", name)
		}
	}
}

// REW house-curve text: one "freq dB" pair per line, whitespace, comma or semicolon between; comment lines (* # ;)
// and lines that do not start with a number are skipped; further columns are ignored.
func TestParseCurve(t *testing.T) {
	text := string(rune(0xFEFF)) + "* REW house curve\n# made by hand\n; another comment\nFreq(Hz) SPL(dB)\n\n20 6\n" +
		"40,5.5\n80;\t3.0\n  160\t1.5 0.0\n300 0\r\n20000 -3\n"
	pts, err := roomeq.ParseCurve(text)
	if err != nil {
		t.Fatal(err)
	}
	want := []roomeq.CurvePoint{{20, 6}, {40, 5.5}, {80, 3}, {160, 1.5}, {300, 0}, {20000, -3}}
	if len(pts) != len(want) {
		t.Fatalf("got %v", pts)
	}
	for i := range want {
		if pts[i] != want[i] {
			t.Fatalf("point %d: %v, want %v", i, pts[i], want[i])
		}
	}
	for name, c := range map[string]struct{ text, want string }{
		"descending":   {"20 0\n100 1\n50 2\n", "line 3"},
		"no level":     {"20 0\n# x\n100\n", "line 3"},
		"bad level":    {"20 0\n100 loud\n", "line 2"},
		"out of range": {"5 0\n100 1\n", "line 1"},
		"too loud":     {"20 0\n100 40\n", "line 2"},
		"empty":        {"* nothing here\n", "at least 2"},
		"one point":    {"100 0\n", "at least 2"},
	} {
		_, err := roomeq.ParseCurve(c.text)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want an error naming %q", name, err, c.want)
		}
	}
	var b strings.Builder
	for i := range 2001 {
		b.WriteString(fmt.Sprintf("%d 0\n", 10+i))
	}
	if _, err := roomeq.ParseCurve(b.String()); err == nil || !strings.Contains(err.Error(), "line 2001") {
		t.Errorf("2001 points: %v", err)
	}
}

func TestPresets(t *testing.T) {
	ps := roomeq.Presets()
	var ids []string
	for _, pr := range ps {
		ids = append(ids, pr.ID)
		if pr.Name == "" || pr.Description == "" {
			t.Errorf("%s: unnamed or undescribed", pr.ID)
		}
		if pr.Approx != (pr.Points != nil) {
			t.Errorf("%s: approx %v", pr.ID, pr.Approx)
		}
		if pr.Approx && !strings.Contains(pr.Description, "Built from") {
			t.Errorf("%s: a curve built from a published description must say so: %q", pr.ID, pr.Description)
		}
		if pr.Points != nil {
			if err := roomeq.ValidateCurve(pr.Points); err != nil {
				t.Errorf("%s: %v", pr.ID, err)
			}
		}
	}
	if strings.Join(ids, ",") != "default,flat,harman2013,bk1974,dolby-music" {
		t.Fatalf("presets %v", ids)
	}
	at := func(id string, hz float64) float64 {
		p, err := roomeq.WithPreset(roomeq.Defaults(), id)
		if err != nil {
			t.Fatal(err)
		}
		return roomeq.Target(p, hz)
	}
	rel := func(id string, hz float64) float64 { return at(id, hz) - at(id, 1000) } // relative to 1 kHz, as published
	// default is today's parametric target; flat has no room gain.
	near(t, "default at 30 Hz", at("default", 30), 4, 1e-12)
	near(t, "flat at 30 Hz", at("flat", 30), 0, 1e-12)
	near(t, "flat at 5 kHz", at("flat", 5000), 0, 1e-12)
	// Harman (Olive, Welti & McMullin 2013, AES 8994): the listeners' average, +6.6 dB of bass below 105 Hz and
	// −2.4 dB of treble above 2.5 kHz relative to 1 kHz, as first-order shelves centred there.
	near(t, "harman2013 at 20 Hz", rel("harman2013", 20), 6.6, 0.4)
	near(t, "harman2013 at 105 Hz (shelf centre)", rel("harman2013", 105), 3.3, 0.3)
	near(t, "harman2013 at 2.5 kHz (shelf centre)", rel("harman2013", 2500), -1.2, 0.3)
	near(t, "harman2013 at 20 kHz", rel("harman2013", 20000), -2.4, 0.2)
	// B&K 1974 (application note 17-197): flat to about 160 Hz, then a straight slope to about −6 dB at 20 kHz.
	near(t, "bk1974 20–160 Hz", at("bk1974", 20)-at("bk1974", 160), 0, 1e-9)
	near(t, "bk1974 at 20 kHz", at("bk1974", 20000)-at("bk1974", 160), -6, 0.05)
	near(t, "bk1974 straight in log f", at("bk1974", 1789)-at("bk1974", 160), -3, 0.05) // halfway in octaves
	// Dolby Atmos music room: +1 dB below 160 Hz, flat 160 Hz–1.6 kHz, −1.5 dB/octave to 10 kHz, −3 dB/octave above.
	near(t, "dolby-music at 40 Hz", rel("dolby-music", 40), 1, 0.05)
	near(t, "dolby-music at 1.6 kHz", rel("dolby-music", 1600), 0, 0.05)
	near(t, "dolby-music 1.6–10 kHz", at("dolby-music", 10000)-at("dolby-music", 1600), -1.5*math.Log2(10000.0/1600), 0.05)
	near(t, "dolby-music 10–20 kHz", at("dolby-music", 20000)-at("dolby-music", 10000), -3, 0.05)
	// The first names stay accepted for EQ sets and pages that still send them.
	for old, now := range map[string]string{"harman-like": "harman2013", "bk1974-like": "bk1974"} {
		near(t, old+" is "+now, at(old, 250), at(now, 250), 1e-12)
	}
	if _, err := roomeq.WithPreset(roomeq.Defaults(), "nope"); err == nil || !strings.Contains(err.Error(), "harman2013") {
		t.Errorf("unknown preset: %v", err)
	}
}

// A proposal aims at the curve: each point carries it, and a response under a bass lift needs no cut there.
func TestProposalFollowsTheCurve(t *testing.T) {
	var r roomeq.Response
	for f := 15.0; f < 2500; f *= math.Pow(2, 1.0/48) {
		r.Hz = append(r.Hz, f)
		r.DB = append(r.DB, roomeq.PeakingDB(50, 6, 1, f)) // +6 dB of bass: a room mode against flat, the curve's lift against harman-like
	}
	flat, err := roomeq.WithPreset(roomeq.Defaults(), "flat")
	if err != nil {
		t.Fatal(err)
	}
	pf, err := roomeq.ProposeResponse(r, flat)
	if err != nil {
		t.Fatal(err)
	}
	if len(pf.Bands) == 0 {
		t.Fatal("flat: the bass bump was not cut")
	}
	h, _ := roomeq.WithPreset(roomeq.Defaults(), "harman2013")
	ph, err := roomeq.ProposeResponse(r, h)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range ph.Bands {
		if b.Fc < 70 {
			t.Errorf("harman2013: cut %+v inside the lift it asks for", b)
		}
	}
	for _, pt := range append(ph.Before, ph.After...) {
		if math.Abs(pt.Target-roomeq.Target(h, pt.Hz)) > 1e-12 {
			t.Fatalf("point %+v: target is not Target()", pt)
		}
	}
}

func TestRangeTopUpTo1kHz(t *testing.T) {
	var r roomeq.Response
	for f := 15.0; f < 2500; f *= math.Pow(2, 1.0/48) {
		r.Hz = append(r.Hz, f)
		r.DB = append(r.DB, roomeq.PeakingDB(750, 8, 5, f))
	}
	p, _ := roomeq.WithPreset(roomeq.Defaults(), "flat")
	low, err := roomeq.ProposeResponse(r, p)
	if err != nil {
		t.Fatal(err)
	}
	if len(low.Bands) != 0 {
		t.Errorf("300 Hz top: designed above the range: %+v", low.Bands)
	}
	p.HighHz = 1000
	high, err := roomeq.ProposeResponse(r, p)
	if err != nil {
		t.Fatal(err)
	}
	if bandIn(high.Bands, 700, 800) == nil {
		t.Errorf("1 kHz top: the 750 Hz peak was not cut: %+v", high.Bands)
	}
	if last := high.Before[len(high.Before)-1].Hz; last < 2000*math.Pow(2, -1.0/48) {
		t.Errorf("curves stop at %.0f Hz, want twice the top", last)
	}
	p.HighHz = 1001
	if p.Validate() == nil {
		t.Error("a 1001 Hz top accepted")
	}
}
