package correct_test

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/roomeq"
)

const roomFS = 48000

// peak runs x through an RBJ peaking filter (gainDB at hz, quality q): a room mode (a boost) or a dip (a cut),
// minimum phase like the room's own resonances.
func peak(x []float64, hz, gainDB, q float64) []float64 {
	a := math.Pow(10, gainDB/40)
	w := 2 * math.Pi * hz / roomFS
	alpha := math.Sin(w) / (2 * q)
	b0, b1, b2 := 1+alpha*a, -2*math.Cos(w), 1-alpha*a
	a0, a1, a2 := 1+alpha/a, -2*math.Cos(w), 1-alpha/a
	out := make([]float64, len(x))
	var x1, x2, y1, y2 float64
	for i, v := range x {
		y := (b0*v + b1*x1 + b2*x2 - a1*y1 - a2*y2) / a0
		out[i], x2, x1, y2, y1 = y, x1, v, y1, y
	}
	return out
}

// cascade runs h through each peaking filter {hz, gainDB, q} in turn.
func cascade(h []float64, bands ...[3]float64) []float64 {
	for _, b := range bands {
		h = peak(h, b[0], b[1], b[2])
	}
	return h
}

// seat is a synthetic seat measurement: a click 3 ms in, through the given peaking filters, plus its reflection 5 ms
// later at half the level (a comb the treble window must not see), half a second long.
func seat(bands ...[3]float64) []float64 {
	const n, at = roomFS / 2, 144
	h := make([]float64, n)
	h[at] = 1
	h[at+roomFS*5/1000] = 0.5
	return cascade(h, bands...)
}

// click is a seat measurement without the reflection: the bands alone.
func click(bands ...[3]float64) []float64 {
	h := make([]float64, roomFS/2)
	h[144] = 1
	return cascade(h, bands...)
}

// designedAt is the correction the design asked for at hz before realisation: the target less the measurement,
// within the limits.
func designedAt(f *correct.RoomFilter, p correct.RoomParams, hz float64) float64 {
	best := f.Measured[0]
	for _, pt := range f.Measured {
		if math.Abs(math.Log(pt.Hz/hz)) < math.Abs(math.Log(best.Hz/hz)) {
			best = pt
		}
	}
	return math.Max(-p.CutDB, math.Min(p.BoostDB, best.Target-best.DB))
}

// flatTarget is the parametric target with no room gain: 0 dB everywhere.
func flatTarget() roomeq.Params {
	p := roomeq.Defaults()
	p.RoomGainDB = 0
	return p
}

func roomParams() correct.RoomParams {
	p := correct.DefaultRoom()
	p.Target = flatTarget()
	return p
}

// realised is the filter's gain at hz.
func realised(f *correct.RoomFilter, hz float64) float64 { return magDB(f.Taps, hz) }

// A +8 dB mode at 50 Hz is cut to the target; the treble, where the window keeps only the direct sound, is left
// alone although the reflection combs the raw response there by +3.5/−6 dB.
func TestRoomCutsAModeAndLeavesTheTrebleAlone(t *testing.T) {
	h := seat([3]float64{50, 8, 4})
	p := roomParams()
	p.HighHz = 20000
	f, err := correct.DesignRoom([][]float64{h}, roomFS, nil, p)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Taps) != correct.DefaultTaps {
		t.Fatalf("%d taps", len(f.Taps))
	}
	if g := realised(f, 50); g > -5 || g < -9 {
		t.Errorf("50 Hz: gain %.2f dB, want about −8", g)
	}
	for _, hz := range []float64{3000, 5000, 8000, 12000, 16000} {
		if g := realised(f, hz); math.Abs(g) > 0.5 {
			t.Errorf("%.0f Hz: gain %.2f dB, want 0 (the reflection is outside the window there)", hz, g)
		}
	}
	// The corrected curve is the measurement plus the realised gain, near the target around the mode.
	for _, pt := range f.Corrected {
		if pt.Hz > 35 && pt.Hz < 70 && math.Abs(pt.DB) > 2 {
			t.Errorf("corrected %.1f Hz: %.2f dB off a flat target", pt.Hz, pt.DB)
		}
	}
}

// Narrow, deep dips are nulls (a cancellation at this seat, gone at the next): the boost never chases one. It gives
// the null what a third of an octave around it asks for (the null's walls a sixth of an octave out are part of
// that), so a −25 dB null gets a dB or two however high the limit, and a null inside a broad dip gets the broad
// dip's boost and those dB, no more. A broad dip is filled, but never past the boost limit. The limit here is the
// most allowed, 6 dB, where the difference shows.
func TestRoomNeverFillsANullAndLimitsTheBoost(t *testing.T) {
	p := roomParams()
	p.BoostDB = 6
	p.Target.RefLowHz, p.Target.RefHighHz = 2000, 4000 // clear of the dips
	design := func(h []float64) *correct.RoomFilter {
		t.Helper()
		f, err := correct.DesignRoom([][]float64{h}, roomFS, nil, p)
		if err != nil {
			t.Fatal(err)
		}
		for hz := 20.0; hz < 20000; hz *= math.Pow(2, 1.0/24) {
			if g := realised(f, hz); g > p.BoostDB+0.5 {
				t.Fatalf("%.0f Hz: %.2f dB is past the %g dB boost limit", hz, g, p.BoostDB)
			}
		}
		return f
	}
	null := design(click([3]float64{120, -25, 30}))
	if g := realised(null, 120); g > 2 {
		t.Errorf("120 Hz null: boosted by %.2f dB", g)
	}
	if len(null.NotFilled) != 1 || math.Abs(null.NotFilled[0].Hz-120) > 5 || null.NotFilled[0].DB > -10 {
		t.Errorf("the null at 120 Hz should be reported as not filled: %+v", null.NotFilled)
	}
	broad := design(click([3]float64{400, -8, 1.4}))
	if g := realised(broad, 400); g < 5.5 || g > 6.5 {
		t.Errorf("400 Hz broad dip: gain %.2f dB, want the 6 dB limit", g)
	}
	if len(broad.NotFilled) != 0 {
		t.Errorf("a broad dip is not a null: %+v", broad.NotFilled)
	}
	alone := realised(design(click([3]float64{300, -3, 0.7})), 300)
	if g := realised(design(click([3]float64{300, -25, 30}, [3]float64{300, -3, 0.7})), 300); g > alone+2 {
		t.Errorf("the null inside the broad dip got %.2f dB, the broad dip alone %.2f", g, alone)
	}
}

// Below the band the filter fades to 0 dB over a third of an octave and stays there down to DC, the band reaching as
// low as it may (10 Hz): a cut at its bottom edge is not held to DC.
func TestRoomGainFadesToZeroBelowTheBand(t *testing.T) {
	p := roomParams()
	p.LowHz = 10
	f, err := correct.DesignRoom([][]float64{click([3]float64{12, 8, 2})}, roomFS, nil, p)
	if err != nil {
		t.Fatal(err)
	}
	if g := realised(f, 12); g > -4 {
		t.Fatalf("12 Hz: %.2f dB, the cut should be there", g)
	}
	var dc float64
	for _, v := range f.Taps {
		dc += float64(v)
	}
	// Held, it was −5 dB. The design is 0 dB at DC now; what is left (0.7 dB) is 85 ms of taps realising a cut
	// one bin (11.7 Hz) from DC.
	if d := 20 * math.Log10(math.Abs(dc)); math.Abs(d) > 1 {
		t.Errorf("DC gain %.2f dB, want 0: the edge's cut is held below the band", d)
	}
}

// The filter is minimum phase (no correction ahead of the lobe), with its lobe where the speaker correction has
// its own (DefaultDelay): swapping profiles does not move the sound in time.
func TestRoomFilterIsMinimumPhaseAtTheUsualDelay(t *testing.T) {
	f, err := correct.DesignRoom([][]float64{seat([3]float64{45, 9, 5}, [3]float64{90, 6, 6})}, roomFS, nil, roomParams())
	if err != nil {
		t.Fatal(err)
	}
	var pre, total float64
	pk := 0
	for i, v := range f.Taps {
		e := float64(v) * float64(v)
		total += e
		if i < correct.DefaultDelay {
			pre += e
		}
		if math.Abs(float64(v)) > math.Abs(float64(f.Taps[pk])) {
			pk = i
		}
	}
	if pk < correct.DefaultDelay || pk > correct.DefaultDelay+2 {
		t.Errorf("largest tap at %d, want %d", pk, correct.DefaultDelay)
	}
	if r := 10 * math.Log10(pre/total); r > -60 {
		t.Errorf("energy ahead of the lobe %.1f dB, want none to speak of", r)
	}
}

// What 4096 taps can do in the bass. The filter is 85 ms long (bins 11.7 Hz apart); a mode of quality Q at f rings
// for τ = Q/(π·f). Two things take from a +10 dB mode's cut. The window: 14 cycles at 40 Hz is 350 ms, which holds
// a Q 4 mode's ringing but not all of a Q 16 one's, so the design sees the narrow mode lower than its steady
// state (−8.3 dB at Q 8, −6.5 at Q 16). The taps: a cut whose ringing outlasts the filter is realised shallower
// than designed. Measured here:
//
//	              designed   realised   lost
//	40 Hz Q 4      −9.4       −9.3      0.1 dB   (τ 32 ms)
//	60 Hz Q 8      −8.2       −8.2      0        (τ 42 ms)
//	40 Hz Q 8      −8.3       −7.3      1.0      (τ 64 ms)
//	30 Hz Q 8      −8.3       −6.3      2.0      (τ 85 ms, the whole filter)
//	25 Hz Q 16     −6.1       −3.2      2.9      (τ 204 ms)
//
// So the FIR handles the broad modes of 40 Hz and up; narrow modes below 40 Hz keep half their peak or more, and
// belong in the PEQ (an IIR band has no length limit), which room EQ already does.
func TestRoomLowFrequencyResolutionOf4096Taps(t *testing.T) {
	for _, c := range []struct {
		hz, q            float64
		minLost, maxLost float64 // dB of the designed cut the taps do not realise
	}{
		{40, 4, -0.5, 0.5},
		{60, 8, -0.5, 0.5},
		{40, 8, 0.5, 1.5},
		{30, 8, 1.5, 2.5},
		{25, 16, 2.5, 3.5},
	} {
		p := roomParams()
		p.CutDB = 20
		f, err := correct.DesignRoom([][]float64{click([3]float64{c.hz, 10, c.q})}, roomFS, nil, p)
		if err != nil {
			t.Fatal(err)
		}
		d, g := designedAt(f, p, c.hz), realised(f, c.hz)
		t.Logf("%g Hz Q %g: designed %.2f dB, realised %.2f", c.hz, c.q, d, g)
		if lost := g - d; lost < c.minLost || lost > c.maxLost {
			t.Errorf("%g Hz Q %g: %.2f dB of the cut lost, want %g..%g", c.hz, c.q, lost, c.minLost, c.maxLost)
		}
	}
}

// Several positions: the magnitude is their power average, so a peak at one position only is cut by less than a
// mode all of them share.
func TestRoomAveragesPositions(t *testing.T) {
	common := [3]float64{50, 8, 4}
	a := seat(common, [3]float64{150, 8, 5})
	b := seat(common)
	c := seat(common)
	p := roomParams()
	one, err := correct.DesignRoom([][]float64{a}, roomFS, nil, p)
	if err != nil {
		t.Fatal(err)
	}
	all, err := correct.DesignRoom([][]float64{a, b, c}, roomFS, nil, p)
	if err != nil {
		t.Fatal(err)
	}
	if g1, g3 := realised(one, 150), realised(all, 150); !(g3 > g1+2) {
		t.Errorf("150 Hz, at one position only: cut %.2f dB from it alone, %.2f dB from three", g1, g3)
	}
	if g := realised(all, 50); g > -5 {
		t.Errorf("50 Hz, common: cut only %.2f dB", g)
	}
	p.Weights = []float64{1, 1}
	if _, err := correct.DesignRoom([][]float64{a, b, c}, roomFS, nil, p); err == nil {
		t.Error("two weights for three positions accepted")
	}
}

// Stacked on a speaker correction (the seat measured through it), the installed filter is the product: its gain
// is the speaker correction's plus the room filter's, within a fraction of a dB, and the lobe stays put.
func TestRoomStacksOnTheSpeakerCorrection(t *testing.T) {
	base := speakerCorrection(t)["left"]
	h := seat([3]float64{50, 8, 4}, [3]float64{90, 5, 5})
	p := roomParams()
	alone, err := correct.DesignRoom([][]float64{h}, roomFS, nil, p)
	if err != nil {
		t.Fatal(err)
	}
	stacked, err := correct.DesignRoom([][]float64{h}, roomFS, base, p)
	if err != nil {
		t.Fatal(err)
	}
	var worst, worstHz float64
	for hz := 30.0; hz <= 18000; hz *= math.Pow(2, 1.0/12) {
		d := realised(stacked, hz) - (magDB(base, hz) + realised(alone, hz))
		if math.Abs(d) > math.Abs(worst) {
			worst, worstHz = d, hz
		}
	}
	t.Logf("product vs sum of gains: worst %.2f dB at %.0f Hz; ahead loss %.1f dB", worst, worstHz, stacked.AheadLossDB)
	if math.Abs(worst) > 0.5 {
		t.Errorf("stacked gain off the sum by %.2f dB at %.0f Hz", worst, worstHz)
	}
	// The preview's gain is the change at the seat: what is installed against what was measured through, exactly.
	for _, pt := range stacked.Gain {
		if pt.Hz < 30 || pt.Hz > 18000 {
			continue
		}
		if d := pt.DB - (magDB(stacked.Taps, pt.Hz) - magDB(base, pt.Hz)); math.Abs(d) > 0.02 {
			t.Fatalf("%.0f Hz: the preview's gain is %.2f dB off the installed filter's change", pt.Hz, d)
		}
	}
	// A unit impulse as the base changes nothing.
	unit := make([]float32, correct.DefaultTaps)
	unit[correct.DefaultDelay] = 1
	same, err := correct.DesignRoom([][]float64{h}, roomFS, unit, p)
	if err != nil {
		t.Fatal(err)
	}
	for i := range same.Taps {
		if math.Abs(float64(same.Taps[i]-alone.Taps[i])) > 1e-5 {
			t.Fatalf("tap %d: %g stacked on a unit impulse, %g alone", i, same.Taps[i], alone.Taps[i])
		}
	}
	if _, err := correct.DesignRoom([][]float64{h}, roomFS, make([]float32, 10), p); err == nil {
		t.Error("a base filter of the wrong length accepted")
	}
	// The base is centred on its own lobe: a pass-through a few samples early is still a pass-through.
	early := make([]float32, correct.DefaultTaps)
	early[236] = 1
	if same, err := correct.DesignRoom([][]float64{h}, roomFS, early, p); err != nil {
		t.Fatal(err)
	} else {
		for i := range same.Taps {
			if math.Abs(float64(same.Taps[i]-alone.Taps[i])) > 1e-5 {
				t.Fatalf("tap %d: %g on a pass-through at 236, %g alone", i, same.Taps[i], alone.Taps[i])
			}
		}
	}
	// A seat sweep at another rate (a live measurement at 44.1 or 96 kHz) is designed at its rate, with the base
	// resampled to it: its length and lobe follow the rate (240 taps at 48 kHz is 5 ms: 220 at 44.1, 480 at 96).
	for _, fs := range []int{44100, 96000} {
		rb := make([]float32, correct.DefaultTaps*fs/48000)
		rb[correct.DefaultDelay*fs/48000] = 0.5
		h := make([]float64, fs/2)
		h[fs*3/1000] = 1
		if _, err := correct.DesignRoom([][]float64{h}, fs, rb, p); err != nil {
			t.Errorf("%d Hz: %v", fs, err)
		}
	}
	// A lobe far from DefaultDelay (a linear-phase filter's, at the middle) has response ahead of it that 240 samples
	// cannot hold: refused, saying where its lobe is.
	linear := make([]float32, correct.DefaultTaps)
	linear[2048] = 1
	if _, err := correct.DesignRoom([][]float64{h}, roomFS, linear, p); err == nil || !strings.Contains(err.Error(), "2048") {
		t.Errorf("a base with its lobe at 2048: %v", err)
	}
}

func TestRoomRefusesNonsense(t *testing.T) {
	h := seat()
	for name, mod := range map[string]func(*correct.RoomParams){
		"boost":    func(p *correct.RoomParams) { p.BoostDB = 7 },
		"cut":      func(p *correct.RoomParams) { p.CutDB = -1 },
		"band":     func(p *correct.RoomParams) { p.LowHz, p.HighHz = 200, 300 },
		"low":      func(p *correct.RoomParams) { p.LowHz = 5 },
		"high":     func(p *correct.RoomParams) { p.HighHz = 30000 },
		"window":   func(p *correct.RoomParams) { p.Window.Low = 0 },
		"target":   func(p *correct.RoomParams) { p.Target.TiltDBPerOct = 9 },
		"weights":  func(p *correct.RoomParams) { p.Weights = []float64{-1} },
		"no taper": func(p *correct.RoomParams) { p.Target.HighHz = 0 },
	} {
		p := roomParams()
		mod(&p)
		if _, err := correct.DesignRoom([][]float64{h}, roomFS, nil, p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := correct.DesignRoom(nil, roomFS, nil, roomParams()); err == nil {
		t.Error("no positions accepted")
	}
	if _, err := correct.DesignRoom([][]float64{make([]float64, 1000)}, roomFS, nil, roomParams()); err == nil {
		t.Error("a silent measurement accepted")
	}
}

// loadRoom is the author's seat sweeps of 2026-11-08, taken through the installed speaker corrections.
func loadRoom(t *testing.T) (left, right []float64) {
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

// rmsOff is the RMS distance from the target of a curve over lo..hi Hz.
func rmsOff(pts []correct.RoomPoint, lo, hi float64, db func(correct.RoomPoint) float64) float64 {
	var s float64
	n := 0
	for _, pt := range pts {
		if pt.Hz >= lo && pt.Hz <= hi {
			d := db(pt) - pt.Target
			s += d * d
			n++
		}
	}
	return math.Sqrt(s / float64(n))
}

// The author's room with the defaults: the corrected seat response is closer to the target than the measured one, the
// filter keeps to its limits and the profile it makes passes the unit's upload rules. The sweeps were taken
// through a speaker correction (here ours for the same speakers), so the filter installed is the product with it.
func TestRoomOnRealSeatSweeps(t *testing.T) {
	left, right := loadRoom(t)
	speaker := speakerCorrection(t)
	for _, side := range []struct {
		name string
		h    []float64
		out  int
	}{{"left", left, 2}, {"right", right, 3}} {
		p := correct.DefaultRoom()
		f, err := correct.DesignRoom([][]float64{side.h}, roomFS, speaker[side.name], p)
		if err != nil {
			t.Fatal(err)
		}
		before := rmsOff(f.Measured, p.LowHz, p.HighHz, func(pt correct.RoomPoint) float64 { return pt.DB })
		after := rmsOff(f.Corrected, p.LowHz, p.HighHz, func(pt correct.RoomPoint) float64 { return pt.DB })
		lo, hi := 0.0, -100.0
		for _, pt := range f.Gain {
			lo, hi = math.Min(lo, pt.DB), math.Max(hi, pt.DB)
		}
		t.Logf("%s: %g–%g Hz off the target %.2f dB RMS measured, %.2f corrected; gain %.1f to %+.1f dB; extension %.0f Hz; ahead loss %.1f dB; nulls left %v",
			side.name, p.LowHz, p.HighHz, before, after, lo, hi, f.ExtensionHz, f.AheadLossDB, f.NotFilled)
		if !(after < before*0.6) {
			t.Errorf("%s: corrected %.2f dB RMS off the target, measured %.2f", side.name, after, before)
		}
		if hi > p.BoostDB+0.5 {
			t.Errorf("%s: gain up to %.2f dB", side.name, hi)
		}
		doc, err := correct.Profile(map[int][]float32{side.out: f.Taps}, roomFS)
		if err != nil {
			t.Fatal(err)
		}
		wav := decode(t, doc, "fir")
		if problems := fir.Check(wav, fir.DefaultRules()); len(problems) > 0 {
			t.Errorf("%s: upload rules: %v", side.name, problems)
		}
	}
}
