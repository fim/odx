package compare

import (
	"fmt"
	"math"
	"testing"

	"github.com/fim/odx/internal/unit"
)

// lowShelf is the impulse response of an RBJ low shelf (S = 1) of gainDB at fc, n taps at 48 kHz: a FIR that lifts
// everything well below fc by gainDB and leaves everything well above it alone.
func lowShelf(fc, gainDB float64, n int) []float64 {
	a := math.Pow(10, gainDB/40)
	w0 := 2 * math.Pi * fc / 48000
	alpha := math.Sin(w0) / 2 * math.Sqrt(2)
	c, sa := math.Cos(w0), 2*math.Sqrt(a)*alpha
	b0 := a * ((a + 1) - (a-1)*c + sa)
	b1 := 2 * a * ((a - 1) - (a+1)*c)
	b2 := a * ((a + 1) - (a-1)*c - sa)
	a0 := (a + 1) + (a-1)*c + sa
	a1 := -2 * ((a - 1) + (a+1)*c)
	a2 := (a + 1) + (a-1)*c - sa
	out := make([]float64, n)
	var x1, x2, y1, y2 float64
	for i := range out {
		x := 0.0
		if i == 0 {
			x = 1
		}
		y := (b0*x + b1*x1 + b2*x2 - a1*y1 - a2*y2) / a0
		out[i], x2, x1, y2, y1 = y, x1, x, y1, y
	}
	return out
}

// at reads a curve at the grid point nearest f.
func at(c *Curves, curve []float64, f float64) float64 {
	best := 0
	for i, x := range c.Hz {
		if math.Abs(math.Log(x/f)) < math.Abs(math.Log(c.Hz[best]/f)) {
			best = i
		}
	}
	return curve[best]
}

func TestCurvesGrid(t *testing.T) {
	h := delta(8192)
	flat := Playback{Sides: [2]Side{{H: h, FS: 48000}, {H: h, FS: 48000}}}
	c, err := CurvesOf([]Playback{flat, flat}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Hz[0] != 20 || c.Hz[len(c.Hz)-1] > 20000 || c.Hz[len(c.Hz)-1] < 19000 {
		t.Fatalf("grid %g..%g", c.Hz[0], c.Hz[len(c.Hz)-1])
	}
	near(t, "points per octave", math.Log2(c.Hz[24]/c.Hz[0]), 1, 1e-9)
	near(t, "smoothing", c.SmoothingOct, 1.0/6, 1e-12)
	if len(c.Contenders) != 2 {
		t.Fatalf("%d contenders", len(c.Contenders))
	}
	for _, k := range c.Contenders {
		for _, cv := range [][]float64{k.AtSeat.Left, k.AtSeat.Right, k.AtSeat.Both, k.Filter.Left, k.Filter.Right, k.Filter.Both} {
			if len(cv) != len(c.Hz) {
				t.Fatalf("curve of %d points on a grid of %d", len(cv), len(c.Hz))
			}
		}
	}
}

// A contender with no filter and no EQ changes nothing: its filter-only curve is 0 dB everywhere. Through a flat seat
// its seat curve is flat too.
func TestCurvesOfNothingAreFlat(t *testing.T) {
	h := delta(8192)
	flat := Playback{Sides: [2]Side{{H: h, FS: 48000}, {H: h, FS: 48000}}}
	c, err := CurvesOf([]Playback{flat, flat}, []float64{0, 0})
	if err != nil {
		t.Fatal(err)
	}
	for i, f := range c.Hz {
		for _, cv := range [][]float64{c.Contenders[0].Filter.Left, c.Contenders[0].Filter.Right, c.Contenders[0].Filter.Both, c.Contenders[1].AtSeat.Both} {
			near(t, fmt.Sprintf("flat at %.0f Hz", f), cv[i], 0, 0.01)
		}
	}
}

// A +6 dB low shelf shows as +6 dB in the deep bass and nothing at 1 kHz; with the level-matching offsets applied
// the whole curve moves by the offset, so the bass still stands 6 dB above the mids, and the delta at 1 kHz is the
// trim level matching gave the louder contender.
func TestCurvesShowAShelfAtMatchedLevel(t *testing.T) {
	h := delta(16384)
	shelf := lowShelf(100, 6, 8192)
	flat := Playback{Sides: [2]Side{{H: h, FS: 48000}, {H: h, FS: 48000}}}
	bass := Playback{Sides: [2]Side{{H: h, FS: 48000, FIR: shelf}, {H: h, FS: 48000, FIR: shelf}}}
	plays := []Playback{flat, bass}

	raw, err := CurvesOf(plays, nil)
	if err != nil {
		t.Fatal(err)
	}
	a, b := raw.Contenders[0], raw.Contenders[1]
	near(t, "unmatched delta at 25 Hz", at(raw, b.AtSeat.Both, 25)-at(raw, a.AtSeat.Both, 25), 6, 0.1)
	near(t, "unmatched delta at 1 kHz", at(raw, b.AtSeat.Both, 1000)-at(raw, a.AtSeat.Both, 1000), 0, 0.1)
	near(t, "filter-only at 25 Hz", at(raw, b.Filter.Both, 25), 6, 0.1)
	near(t, "filter-only at 5 kHz", at(raw, b.Filter.Both, 5000), 0, 0.05)

	pred, err := Predict(plays, WeightK)
	if err != nil {
		t.Fatal(err)
	}
	if !(pred.OffsetDB[1] < -0.05) {
		t.Fatalf("the shelf was not trimmed: %v", pred.OffsetDB)
	}
	c, err := CurvesOf(plays, pred.OffsetDB)
	if err != nil {
		t.Fatal(err)
	}
	a, b = c.Contenders[0], c.Contenders[1]
	near(t, "offset carried", b.OffsetDB, pred.OffsetDB[1], 1e-9)
	d1k := at(c, b.AtSeat.Both, 1000) - at(c, a.AtSeat.Both, 1000)
	d25 := at(c, b.AtSeat.Both, 25) - at(c, a.AtSeat.Both, 25)
	near(t, "matched delta at 1 kHz", d1k, pred.OffsetDB[1], 0.1)
	near(t, "bass over mids at matched level", d25-d1k, 6, 0.15)
	near(t, "filter-only, matched, at 1 kHz", at(c, b.Filter.Both, 1000), pred.OffsetDB[1], 0.1)
}

// L+R is the power average of the two sides; each side's EQ acts on its own side.
func TestCurvesPerSideAndPowerAverage(t *testing.T) {
	h := delta(16384)
	flat := Playback{Sides: [2]Side{{H: h, FS: 48000}, {H: h, FS: 48000}}}
	g := []float64{math.Sqrt(2)} // +3 dB on the left only
	left := Playback{Sides: [2]Side{{H: h, FS: 48000, FIR: g}, {H: h, FS: 48000, Bands: []unit.Band{{Fc: 1000, DB: -6, Q: 2}}}}}
	c, err := CurvesOf([]Playback{flat, left}, nil)
	if err != nil {
		t.Fatal(err)
	}
	k := c.Contenders[1]
	near(t, "left at 100 Hz", at(c, k.AtSeat.Left, 100), 3, 0.02)
	near(t, "right at 100 Hz", at(c, k.AtSeat.Right, 100), 0, 0.05)
	near(t, "L+R at 100 Hz", at(c, k.AtSeat.Both, 100), 10*math.Log10(1.5), 0.05)
	if r := at(c, k.Filter.Right, 1000); !(r < -3) {
		t.Fatalf("right EQ dip at 1 kHz: %.2f dB", r)
	}
	near(t, "left untouched by the right's EQ", at(c, k.Filter.Left, 1000), 3, 0.02)
}

// The seat curves share one reference, contender A's level through the mids, so the chart sits near 0 dB whatever
// the measurement's arbitrary scale; differences between contenders are untouched by it.
func TestCurvesShareOneReference(t *testing.T) {
	h := delta(8192)
	h[144] = 0.01 // −40 dB
	flat := Playback{Sides: [2]Side{{H: h, FS: 48000}, {H: h, FS: 48000}}}
	g := []float64{2}
	loud := Playback{Sides: [2]Side{{H: h, FS: 48000, FIR: g}, {H: h, FS: 48000, FIR: g}}}
	c, err := CurvesOf([]Playback{flat, loud}, nil)
	if err != nil {
		t.Fatal(err)
	}
	near(t, "A at 1 kHz", at(c, c.Contenders[0].AtSeat.Both, 1000), 0, 0.01)
	near(t, "B at 1 kHz", at(c, c.Contenders[1].AtSeat.Both, 1000), 20*math.Log10(2), 0.01)
}

func TestCurvesRefuse(t *testing.T) {
	h := delta(4096)
	ok := Playback{Sides: [2]Side{{H: h, FS: 48000}, {H: h, FS: 48000}}}
	if _, err := CurvesOf([]Playback{ok}, nil); err == nil {
		t.Error("one contender accepted")
	}
	if _, err := CurvesOf([]Playback{ok, ok}, []float64{0}); err == nil {
		t.Error("offsets of the wrong length accepted")
	}
	if _, err := CurvesOf([]Playback{ok, {Sides: [2]Side{{FS: 48000}, {H: h, FS: 48000}}}}, nil); err == nil {
		t.Error("no measurement accepted")
	}
	if _, err := CurvesOf([]Playback{ok, ok}, []float64{0, math.NaN()}); err == nil {
		t.Error("a NaN offset accepted")
	}
}
