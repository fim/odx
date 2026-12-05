package compare

import (
	"encoding/base64"
	"math"
	"strings"
	"testing"

	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/unit"
)

// delta is a seat measurement of a perfectly flat system: a unit impulse 3 ms in, as the unit records them.
func delta(n int) []float64 {
	h := make([]float64, n)
	h[144] = 1
	return h
}

func near(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Fatalf("%s = %.4f, want %.4f ± %g", what, got, want, tol)
	}
}

// The K-weighting filter's published coefficients (BS.1770-4 Tables 1 and 2) put +0.691 dB at 997 Hz (the reason
// for the −0.691 in the LKFS formula), a +4 dB shelf above ~2 kHz and the RLB high-pass's roll-off in the bass.
func TestKWeightingMatchesTheStandard(t *testing.T) {
	near(t, "K(997 Hz)", KWeightDB(997), 0.691, 0.001)
	near(t, "K(10 kHz)", KWeightDB(10000), 4.04, 0.01)
	near(t, "K(100 Hz)", KWeightDB(100), -1.13, 0.01)
	near(t, "K(20 Hz)", KWeightDB(20), -13.28, 0.01)
}

func TestBroadbandGainGivesItsOwnOffset(t *testing.T) {
	h := delta(8192)
	plus3 := []float64{math.Pow(10, 3.0/20)}
	flat := Playback{Sides: [2]Side{{H: h, FS: 48000}, {H: h, FS: 48000}}}
	loud := Playback{Sides: [2]Side{{H: h, FS: 48000, FIR: plus3}, {H: h, FS: 48000, FIR: plus3}}}
	for _, w := range []Weighting{WeightK, WeightZ} {
		got, err := Predict([]Playback{flat, loud}, w)
		if err != nil {
			t.Fatal(err)
		}
		near(t, "flat offset", got.OffsetDB[0], 0, 1e-9)
		near(t, "+3 dB offset", got.OffsetDB[1], -3, 1e-6)
		near(t, "loudness difference", got.LoudnessDB[1]-got.LoudnessDB[0], 3, 1e-6)
	}
}

// Offsets only ever trim down: the quietest contender is 0 and every other is negative, whatever the order.
func TestOffsetsTrimDownToTheQuietest(t *testing.T) {
	h := delta(8192)
	mk := func(db float64) Playback {
		g := []float64{math.Pow(10, db/20)}
		return Playback{Sides: [2]Side{{H: h, FS: 48000, FIR: g}, {H: h, FS: 48000, FIR: g}}}
	}
	got, err := Predict([]Playback{mk(2), mk(-1), mk(0.5)}, WeightK)
	if err != nil {
		t.Fatal(err)
	}
	near(t, "A", got.OffsetDB[0], -3, 1e-6)
	near(t, "B", got.OffsetDB[1], 0, 1e-12)
	near(t, "C", got.OffsetDB[2], -1.5, 1e-6)
}

// A bass boost raises the loudness less under K-weighting (whose high-pass discounts the bass) than unweighted, and
// both less than a broadband boost of the same size.
func TestBassBoostIsDiscountedByKWeighting(t *testing.T) {
	h := delta(16384)
	boost := []unit.Band{{Fc: 50, DB: 6, Q: 1.4}}
	flat := Playback{Sides: [2]Side{{H: h, FS: 48000}, {H: h, FS: 48000}}}
	bass := Playback{Sides: [2]Side{{H: h, FS: 48000, Bands: boost}, {H: h, FS: 48000, Bands: boost}}}
	k, err := Predict([]Playback{flat, bass}, WeightK)
	if err != nil {
		t.Fatal(err)
	}
	z, err := Predict([]Playback{flat, bass}, WeightZ)
	if err != nil {
		t.Fatal(err)
	}
	if !(k.OffsetDB[1] < -0.01) {
		t.Fatalf("K-weighted bass offset %.4f: a boost must be trimmed", k.OffsetDB[1])
	}
	if !(k.OffsetDB[1] > z.OffsetDB[1]) {
		t.Fatalf("K-weighted offset %.4f should be smaller in size than the unweighted %.4f", k.OffsetDB[1], z.OffsetDB[1])
	}
	if !(z.OffsetDB[1] > -6) {
		t.Fatalf("unweighted bass offset %.4f should be far below the boost itself", z.OffsetDB[1])
	}
	// Independent check of the K-weighted figure: pink noise (equal power per log frequency) through the band and K,
	// integrated on a dense log grid, against the same without the band.
	var with, without float64
	for f := 20.0; f <= 20000; f *= math.Pow(2, 1.0/480) {
		kp := math.Pow(10, KWeightDB(f)/10)
		bp := math.Pow(10, peakingDB(f, 50, 6, 1.4)/10)
		with += kp * bp
		without += kp
	}
	near(t, "K-weighted bass offset", k.OffsetDB[1], -10*math.Log10(with/without), 0.02)
}

// L and R are summed as power: +3 dB on one side only is 10·log10(3/2) louder overall.
func TestSidesArePowerSummed(t *testing.T) {
	h := delta(8192)
	g := []float64{math.Sqrt(2)}
	flat := Playback{Sides: [2]Side{{H: h, FS: 48000}, {H: h, FS: 48000}}}
	left := Playback{Sides: [2]Side{{H: h, FS: 48000, FIR: g}, {H: h, FS: 48000}}}
	got, err := Predict([]Playback{flat, left}, WeightK)
	if err != nil {
		t.Fatal(err)
	}
	near(t, "one side +3 dB", got.OffsetDB[1], -10*math.Log10(1.5), 1e-6)
}

// A pure delay in the filter changes nothing: only magnitudes count.
func TestFIRShapeAndDelay(t *testing.T) {
	h := delta(8192)
	delayed := make([]float64, 300)
	delayed[240] = 1
	flat := Playback{Sides: [2]Side{{H: h, FS: 48000}, {H: h, FS: 48000}}}
	late := Playback{Sides: [2]Side{{H: h, FS: 48000, FIR: delayed}, {H: h, FS: 48000, FIR: delayed}}}
	got, err := Predict([]Playback{flat, late}, WeightK)
	if err != nil {
		t.Fatal(err)
	}
	near(t, "delay offset", got.OffsetDB[0], 0, 1e-9)
	near(t, "delay offset", got.OffsetDB[1], 0, 1e-9)
}

func TestPredictRefusesWhatItCannotWeigh(t *testing.T) {
	h := delta(4096)
	ok := Playback{Sides: [2]Side{{H: h, FS: 48000}, {H: h, FS: 48000}}}
	cases := map[string][]Playback{
		"44.1 kHz": {ok, {Sides: [2]Side{{H: h, FS: 44100}, {H: h, FS: 48000}}}},
		"silent":   {ok, {Sides: [2]Side{{H: make([]float64, 100), FS: 48000}, {H: h, FS: 48000}}}},
		"no H":     {ok, {Sides: [2]Side{{FS: 48000}, {H: h, FS: 48000}}}},
		"one":      {ok},
		"bad band": {ok, {Sides: [2]Side{{H: h, FS: 48000, Bands: []unit.Band{{Fc: 5, DB: 3, Q: 1}}}, {H: h, FS: 48000}}}},
		"nan fir":  {ok, {Sides: [2]Side{{H: h, FS: 48000, FIR: []float64{math.NaN()}}, {H: h, FS: 48000}}}},
	}
	for name, cs := range cases {
		if _, err := Predict(cs, WeightK); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// SideFilters reads a profile export's FIR: integer PCM scaled by maxCoeff, each side the sum of its outputs.
func TestSideFiltersFromAProfileDocument(t *testing.T) {
	left := make([]float32, 64)
	right := make([]float32, 64)
	left[10], right[12] = 0.5, -0.25
	doc, err := correct.ProfileWith(map[int][]float32{2: left, 3: right}, 48000, fir.DefaultRules())
	if err != nil {
		t.Fatal(err)
	}
	got, err := SideFilters(doc)
	if err != nil {
		t.Fatal(err)
	}
	if len(got[0]) != 64 || len(got[1]) != 64 {
		t.Fatalf("lengths %d/%d", len(got[0]), len(got[1]))
	}
	near(t, "L tap", got[0][10], 0.5, 1e-6)
	near(t, "R tap", got[1][12], -0.25, 1e-6)
	// A float profile (the factory ones) sums every output of a side.
	f := &fir.FIR{Rate: 48000, Channels: make([][]float32, 8)}
	for ch := range f.Channels {
		f.Channels[ch] = make([]float32, 16)
	}
	f.Channels[0][0], f.Channels[2][0], f.Channels[1][3] = 0.25, 0.5, 1
	sides, err := SideFilters(map[string]any{"fir": map[string]any{"wav": base64.StdEncoding.EncodeToString(f.Encode())}})
	if err != nil {
		t.Fatal(err)
	}
	near(t, "L sum", sides[0][0], 0.75, 1e-7)
	near(t, "R", sides[1][3], 1, 1e-7)
	if _, err := SideFilters(map[string]any{}); err == nil || !strings.Contains(err.Error(), "fir") {
		t.Fatalf("no fir: %v", err)
	}
}

// peakingDB is the RBJ peaking band's gain, written out independently of internal/analysis for the check above.
func peakingDB(f, fc, gainDB, q float64) float64 {
	a := math.Pow(10, gainDB/40)
	w0 := 2 * math.Pi * fc / 48000
	alpha := math.Sin(w0) / (2 * q)
	b0, b1, b2 := 1+alpha*a, -2*math.Cos(w0), 1-alpha*a
	a0, a1, a2 := 1+alpha/a, -2*math.Cos(w0), 1-alpha/a
	w := 2 * math.Pi * f / 48000
	num := complex(b0, 0) + complex(b1, 0)*cexp(-w) + complex(b2, 0)*cexp(-2*w)
	den := complex(a0, 0) + complex(a1, 0)*cexp(-w) + complex(a2, 0)*cexp(-2*w)
	return 20 * math.Log10(cabs(num/den))
}

func cexp(w float64) complex128 { return complex(math.Cos(w), math.Sin(w)) }
func cabs(z complex128) float64 { return math.Hypot(real(z), imag(z)) }
