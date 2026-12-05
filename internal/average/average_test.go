package average_test

import (
	"math"
	"testing"

	"github.com/fim/odx/internal/average"
)

func grid(t *testing.T, lo, hi float64, perOctave int) []float64 {
	t.Helper()
	g, err := average.Grid(lo, hi, perOctave)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// A grid is built point by point, so an infinite or absurd top would never end or take all memory.
func TestGridRejectsAbsurdRanges(t *testing.T) {
	for _, c := range []struct {
		lo, hi float64
		per    int
	}{
		{20, 1.79e308, 48}, {20, math.Inf(1), 48}, {math.NaN(), 100, 48}, {20, math.NaN(), 48},
		{0.5, 100, 48}, {100, 50, 48}, {100, 100, 48}, {20, 20000, 0}, {20, 20000, 1000},
	} {
		if g, err := average.Grid(c.lo, c.hi, c.per); err == nil {
			t.Errorf("Grid(%g, %g, %d) accepted (%d points)", c.lo, c.hi, c.per, len(g))
		}
	}
}

// Spectrum reads the record exactly as roomeq's single-sweep path does: from 2 ms before the peak, at most one
// 65536-point FFT. Anything after that is not part of it.
func TestSpectrumTruncatesLongRecords(t *testing.T) {
	short := make([]float64, 104+65536)
	short[200] = 1
	for i := 300; i < len(short); i++ {
		short[i] = 0.001 * math.Sin(float64(i)/7)
	}
	long := append(append([]float64(nil), short...), make([]float64, 40000)...)
	for i := len(short); i < len(long); i++ {
		long[i] = 0.5 * math.Sin(float64(i)/3) // a tail that would change the spectrum if it were read
	}
	hz := grid(t, 20, 20000, 12)
	a, err := average.Spectrum(short, 48000, hz, 1.0/6)
	if err != nil {
		t.Fatal(err)
	}
	b, err := average.Spectrum(long, 48000, hz, 1.0/6)
	if err != nil {
		t.Fatal(err)
	}
	for i := range hz {
		if a[i] != b[i] {
			t.Fatalf("at %.0f Hz: %.4f vs %.4f; the tail past the FFT was read", hz[i], a[i], b[i])
		}
	}
}

func flat(hz []float64, db float64) []float64 {
	out := make([]float64, len(hz))
	for i := range out {
		out[i] = db
	}
	return out
}

func near(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Errorf("%s = %.4f, want %.4f ±%g", what, got, want, tol)
	}
}

func TestGridIsLogarithmicAndInclusive(t *testing.T) {
	hz := grid(t, 20, 20000, 48)
	if last := hz[len(hz)-1]; hz[0] != 20 || last > 20000 || last < 20000/math.Pow(2, 1.0/48) {
		t.Fatalf("grid runs %g..%g", hz[0], last)
	}
	if n := len(hz); n != 479 { // log2(1000) × 48 = 478.4 steps → 479 points, the last one under 20 kHz
		t.Fatalf("%d points", n)
	}
	near(t, "step ratio", hz[1]/hz[0], math.Pow(2, 1.0/48), 1e-12)
}

// Two flat positions 6 dB apart: the power average leans to the louder one (10·log10((1+10^0.6)/2) = 3.97 dB), the
// dB average sits half way, and the spread is the full 6 dB with a standard deviation of 3.
func TestPowerAndDBAveragesOfTwoFlatPositions(t *testing.T) {
	hz := grid(t, 20, 1000, 12)
	pos := [][]float64{flat(hz, 0), flat(hz, 6)}
	pw, err := average.Average(hz, pos, average.Params{Method: average.Power})
	if err != nil {
		t.Fatal(err)
	}
	db, err := average.Average(hz, pos, average.Params{Method: average.DB})
	if err != nil {
		t.Fatal(err)
	}
	for i := range hz {
		near(t, "power", pw.DB[i], 10*math.Log10((1+math.Pow(10, 0.6))/2), 1e-9)
		near(t, "dB", db.DB[i], 3, 1e-9)
		near(t, "min", pw.Min[i], 0, 1e-9)
		near(t, "max", pw.Max[i], 6, 1e-9)
		near(t, "std", pw.Std[i], 3, 1e-9)
	}
	if len(pw.OffsetsDB) != 2 || pw.OffsetsDB[0] != 0 || pw.OffsetsDB[1] != 0 {
		t.Fatalf("no normalisation asked, offsets %v", pw.OffsetsDB)
	}
}

// Matching at a reference band removes level differences between positions (mic distance, not the room): both
// positions move to their common mean level, the offsets say by how much, and nothing is left to spread.
func TestNormalisingAtAReferenceBand(t *testing.T) {
	hz := grid(t, 20, 1000, 24)
	pos := [][]float64{flat(hz, -2), flat(hz, 4)}
	res, err := average.Average(hz, pos, average.Params{Method: average.Power, RefLowHz: 300, RefHighHz: 600})
	if err != nil {
		t.Fatal(err)
	}
	near(t, "offset 0", res.OffsetsDB[0], 3, 1e-9)
	near(t, "offset 1", res.OffsetsDB[1], -3, 1e-9)
	for i := range hz {
		near(t, "average", res.DB[i], 1, 1e-9)
		near(t, "std", res.Std[i], 0, 1e-9)
	}
}

// A peak at one of four positions: the band level is the median, so the peak (outside the band) does not move it;
// the spread shows exactly where the positions disagree.
func TestSpreadMarksWherePositionsDisagree(t *testing.T) {
	hz := grid(t, 20, 1000, 48)
	pos := [][]float64{flat(hz, 0), flat(hz, 0), flat(hz, 0), flat(hz, 0)}
	k := 0
	for i, f := range hz {
		if math.Abs(f-100) < math.Abs(hz[k]-100) {
			k = i
		}
	}
	pos[2][k] = 12
	res, err := average.Average(hz, pos, average.Params{Method: average.DB, RefLowHz: 300, RefHighHz: 600})
	if err != nil {
		t.Fatal(err)
	}
	near(t, "average at the peak", res.DB[k], 3, 1e-9)
	near(t, "max at the peak", res.Max[k], 12, 1e-9)
	near(t, "min at the peak", res.Min[k], 0, 1e-9)
	near(t, "std at the peak", res.Std[k], math.Sqrt((81+3*9)/4.0), 1e-9)
	near(t, "std elsewhere", res.Std[k+5], 0, 1e-9)
}

// The centre position can count for more: weights 2:1 put a dB average of 0 and 6 at 2.
func TestWeights(t *testing.T) {
	hz := grid(t, 20, 200, 6)
	res, err := average.Average(hz, [][]float64{flat(hz, 0), flat(hz, 6)}, average.Params{Method: average.DB, Weights: []float64{2, 1}})
	if err != nil {
		t.Fatal(err)
	}
	near(t, "weighted average", res.DB[0], 2, 1e-9)
	near(t, "weighted std", res.Std[0], math.Sqrt((2*4+16)/3.0), 1e-9)
}

func TestAverageRefusesNonsense(t *testing.T) {
	hz := grid(t, 20, 1000, 12)
	ok := [][]float64{flat(hz, 0), flat(hz, 1)}
	for name, c := range map[string]struct {
		hz  []float64
		pos [][]float64
		p   average.Params
	}{
		"no positions":       {hz, nil, average.Params{Method: average.Power}},
		"length mismatch":    {hz, [][]float64{flat(hz, 0), flat(hz[1:], 0)}, average.Params{Method: average.Power}},
		"unknown method":     {hz, ok, average.Params{Method: "vector"}},
		"weights mismatch":   {hz, ok, average.Params{Method: average.Power, Weights: []float64{1}}},
		"negative weight":    {hz, ok, average.Params{Method: average.Power, Weights: []float64{1, -1}}},
		"all weights zero":   {hz, ok, average.Params{Method: average.Power, Weights: []float64{0, 0}}},
		"band off the grid":  {hz, ok, average.Params{Method: average.Power, RefLowHz: 2000, RefHighHz: 4000}},
		"band upside down":   {hz, ok, average.Params{Method: average.Power, RefLowHz: 600, RefHighHz: 300}},
		"not a number":       {hz, [][]float64{flat(hz, math.NaN()), flat(hz, 0)}, average.Params{Method: average.Power}},
		"grid not ascending": {[]float64{100, 50}, [][]float64{{0, 0}}, average.Params{Method: average.Power}},
	} {
		if _, err := average.Average(c.hz, c.pos, c.p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The front end: a unit impulse scaled by 0.5 is flat at −6.02 dB, whatever the smoothing.
func TestSpectrumOfAScaledImpulse(t *testing.T) {
	h := make([]float64, 9600)
	h[200] = 0.5
	hz := grid(t, 20, 20000, 12)
	db, err := average.Spectrum(h, 48000, hz, 1.0/6)
	if err != nil {
		t.Fatal(err)
	}
	for i := range hz {
		near(t, "level", db[i], 20*math.Log10(0.5), 1e-6)
	}
	if _, err := average.Spectrum(make([]float64, 100), 48000, hz, 1.0/6); err == nil {
		t.Error("silent impulse accepted")
	}
	if _, err := average.Spectrum(h, 48000, grid(t, 20, 30000, 12), 1.0/6); err == nil {
		t.Error("a grid past half the sample rate accepted")
	}
	if _, err := average.Spectrum(h, 48000, hz, 2); err == nil {
		t.Error("2-octave smoothing accepted")
	}
}

// Spectra of impulses, averaged: δ and 2δ give 0 and +6.02 dB, whose dB average is +3.01.
func TestAveragingImpulses(t *testing.T) {
	a, b := make([]float64, 4800), make([]float64, 4800)
	a[100], b[100] = 1, 2
	hz := grid(t, 20, 1000, 12)
	sa, _ := average.Spectrum(a, 48000, hz, 1.0/6)
	sb, _ := average.Spectrum(b, 48000, hz, 1.0/6)
	res, err := average.Average(hz, [][]float64{sa, sb}, average.Params{Method: average.DB})
	if err != nil {
		t.Fatal(err)
	}
	near(t, "average", res.DB[3], 10*math.Log10(2), 1e-6)
}
