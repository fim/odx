package validate

import (
	"math"
	"strings"
	"testing"
)

// highPass is a curve on a 1/24-octave grid 20 Hz–20 kHz: flat at level dB, falling at order×6 dB/oct below fc
// (a Butterworth-like magnitude), with an optional narrow dip.
func highPass(fc float64, order int, level float64, dip func(hz float64) float64) Curve {
	var c Curve
	for f := 20.0; f <= 20000; f *= math.Pow(2, 1.0/24) {
		r := math.Pow(f/fc, float64(order))
		db := level + 10*math.Log10(r*r/(1+r*r))
		if dip != nil {
			db += dip(f)
		}
		c.Hz, c.DB = append(c.Hz, f), append(c.DB, db)
	}
	return c
}

func TestRollOffIsTheMinus6dBPointBelowTheReferenceBand(t *testing.T) {
	// A second-order high-pass at 40 Hz is −3 dB at 40 Hz and −6 dB about 32 Hz; the absolute level does not matter.
	hz, ok := RollOff(highPass(40, 2, 74, nil), 300, 600, 6)
	if !ok || hz < 30 || hz > 34 {
		t.Fatalf("roll-off %.1f Hz (%v), want about 32", hz, ok)
	}
	// A speaker that reaches below the grid: none.
	if hz, ok := RollOff(highPass(8, 4, 0, nil), 300, 600, 6); ok {
		t.Fatalf("a speaker flat to 20 Hz rolls off at %.1f Hz", hz)
	}
	// A narrow room null (−12 dB over a sixth of an octave at 90 Hz) is not the roll-off; a wide shelf is.
	null := func(f float64) float64 {
		if math.Abs(math.Log2(f/90)) < 1.0/12 {
			return -12
		}
		return 0
	}
	if hz, ok := RollOff(highPass(40, 2, 0, null), 300, 600, 6); !ok || hz < 30 || hz > 34 {
		t.Fatalf("a narrow null moved the roll-off to %.1f Hz", hz)
	}
	// Nothing in the reference band: no answer.
	if _, ok := RollOff(Curve{Hz: []float64{20, 40}, DB: []float64{0, 0}}, 300, 600, 6); ok {
		t.Fatal("a roll-off without a reference level")
	}
}

func TestNearestThirdOctave(t *testing.T) {
	for _, c := range []struct{ in, want float64 }{{32, 31.5}, {35, 31.5}, {36, 40}, {44, 40}, {12, 25}, {27, 25}, {28.5, 31.5}} {
		if got := NearestBand(c.in); got != c.want {
			t.Errorf("NearestBand(%g) = %g, want %g", c.in, got, c.want)
		}
	}
}

func TestSplitBelowKeepsTheScoredRangeFromTheRollOff(t *testing.T) {
	ts := []Tolerance{{25, 500, 3}}
	scored, below := SplitBelow(ts, 40)
	if len(scored) != 1 || scored[0].LowHz != 40 || scored[0].HighHz != 500 || len(below) != 1 || below[0].LowHz != 25 {
		t.Fatalf("scored %v below %v", scored, below)
	}
	if b := Bands(scored); b[0].Hz != 40 || b[len(b)-1].Hz != 500 {
		t.Fatalf("scored bands %v", b)
	}
	if b := Bands(below); len(b) != 2 || b[0].Hz != 25 || b[1].Hz != 31.5 {
		t.Fatalf("below bands %v", b)
	}
	// At or under the range's start: nothing moves.
	if scored, below := SplitBelow(ts, 25); len(scored) != 1 || scored[0].LowHz != 25 || below != nil {
		t.Fatalf("at the start: %v %v", scored, below)
	}
	// Several ranges: those wholly below go below, the one it falls in is cut.
	scored, below = SplitBelow([]Tolerance{{20, 40, 4}, {40, 200, 3}, {200, 500, 2}}, 50)
	if len(scored) != 2 || scored[0] != (Tolerance{50, 200, 3}) || len(below) != 2 || below[1].DB != 3 {
		t.Fatalf("scored %v below %v", scored, below)
	}
	if err := CheckTolerances(scored); err != nil {
		t.Fatal(err)
	}
	// Above the scored range altogether: nothing is left to score, so nothing moves.
	if scored, below := SplitBelow(ts, 630); len(scored) != 1 || scored[0].LowHz != 25 || below != nil {
		t.Fatalf("above the range: %v %v", scored, below)
	}
}

func TestSummaryReportsBelowTheSpeakersRangeApart(t *testing.T) {
	scored, below := SplitBelow([]Tolerance{{25, 500, 3}}, 40)
	in := func(hz, dev float64) BandResult {
		return BandResult{Band: Band{Hz: hz, ToleranceDB: 3}, DeviationDB: dev, Pass: math.Abs(dev) <= 3}
	}
	var bands []BandResult
	for _, b := range Bands(scored) {
		bands = append(bands, in(b.Hz, 1))
	}
	s := Side{Channel: "L", Bands: bands, Below: []BandResult{in(25, -14), in(31.5, -9)}}
	lines, pass := Summarise([]Side{s}, nil, Scope{Tolerances: scored, Full: DefaultFullTolerances(), Below: below, RollOffHz: 37})
	if !pass {
		t.Fatalf("misses below the speakers' range decided the verdict:\n%s", strings.Join(lines, "\n"))
	}
	text := strings.Join(lines, "\n")
	if !strings.Contains(lines[0], "40–500 Hz") {
		t.Errorf("verdict does not name the scored range: %q", lines[0])
	}
	if !strings.Contains(text, "below the speakers' range") || !strings.Contains(text, "−14.0 dB at 25 Hz") || !strings.Contains(text, "37 Hz") {
		t.Errorf("no below-range line:\n%s", text)
	}
}
