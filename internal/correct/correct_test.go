package correct_test

import (
	"encoding/json"
	"math"
	"math/cmplx"
	"os"
	"testing"

	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/fir"
)

type fixtures struct {
	h map[string][]float64
}

func load(t *testing.T) fixtures {
	t.Helper()
	var mi struct {
		Left, Right struct{ H []float64 }
	}
	b, err := os.ReadFile("../../fixtures/measure-impulse-2026-11-08.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &mi); err != nil {
		t.Fatal(err)
	}
	return fixtures{h: map[string][]float64{"left": mi.Left.H, "right": mi.Right.H}}
}

// speakerCorrection is our design for the fixture's speakers with calibrationParams, per side: the speaker correction
// the room tests stack on.
func speakerCorrection(t *testing.T) map[string][]float32 {
	t.Helper()
	fx := load(t)
	out := map[string][]float32{}
	for side, h := range fx.h {
		f, err := correct.Design(h, 48000, calibrationParams)
		if err != nil {
			t.Fatal(err)
		}
		out[side] = f.Taps
	}
	return out
}

// The parameters the author's 2026-11-08 calibration ran with (Chirp Config: trunc 0.0032, boost 3, cut 20, fa 20000).
var calibrationParams = correct.Params{GateMs: 3.2, MaxHz: 20000, BoostDB: 3, CutDB: 20}

var thirdOct = []float64{400, 500, 630, 800, 1000, 1250, 1600, 2000, 2500, 3150, 4000, 5000, 6300, 8000, 10000, 12500, 16000}

func magDB(taps []float32, hz float64) float64 {
	f := &fir.FIR{Rate: 48000, Channels: [][]float32{taps}}
	return f.MagnitudeDB(0, hz)
}

// gated is the test's own reading of a measurement, apart from Design's: h from 3 ms before its peak to gateMs
// after it, faded in over the first 2 ms and out over the second half of the gate. It returns where the peak sits.
func gated(h []float64, gateMs float64) (seg []float64, peakAt int) {
	pk := 0
	for i, v := range h {
		if math.Abs(v) > math.Abs(h[pk]) {
			pk = i
		}
	}
	pre, post := 144, int(math.Round(gateMs*48))
	seg = append([]float64(nil), h[pk-pre:pk+post]...)
	fadeIn, fadeOut := pre*2/3, post-post/2
	for i := range seg {
		if i < fadeIn {
			seg[i] *= 0.5 * (1 - math.Cos(math.Pi*float64(i)/float64(fadeIn)))
		}
		if a := i - pre - post/2; a > 0 {
			seg[i] *= 0.5 * (1 + math.Cos(math.Pi*float64(a)/float64(fadeOut)))
		}
	}
	return seg, pre
}

// dtft is x's complex response at hz (48 kHz) with a delay of delay samples taken out.
func dtft[T float32 | float64](x []T, hz float64, delay int) complex128 {
	w := 2 * math.Pi * hz / 48000
	var sum complex128
	for k, v := range x {
		sum += complex(float64(v), 0) * cmplx.Rect(1, -w*float64(k-delay))
	}
	return sum
}

// sixthOctaveDB is the power of the product of the responses of a and b, averaged over 1/6 octave around hz, in
// dB: what a played through b measures there. A nil b is a alone.
func sixthOctaveDB(a []float64, b []float32, hz float64) float64 {
	var sum float64
	n := 0
	for q := hz * math.Pow(2, -1.0/12); q <= hz*math.Pow(2, 1.0/12); q *= math.Pow(2, 1.0/96) {
		m := cmplx.Abs(dtft(a, q, 0))
		if b != nil {
			m *= cmplx.Abs(dtft(b, q, 0))
		}
		sum += m * m
		n++
	}
	return 10 * math.Log10(sum/float64(n))
}

// atALimit is whether the filter's gain comes within 0.25 dB of the boost or the cut limit anywhere in the
// quarter octave either side of hz: there the correction is not free to reach the target.
func atALimit(taps []float32, hz float64, p correct.Params) bool {
	for q := hz * math.Pow(2, -0.25); q <= hz*math.Pow(2, 0.25); q *= math.Pow(2, 1.0/48) {
		if g := magDB(taps, q); g > p.BoostDB-0.25 || g < -p.CutDB+0.25 {
			return true
		}
	}
	return false
}

// What the design is for, shown without anyone else's filter to compare with: the measurement played through the
// filter (their responses multiplied, the measurement gated by the test itself) is flat at the measurement's own
// level over the corrected band, within half a dB in 1/6 octave wherever the limits leave the correction free,
// where the measurement alone is several dB off. The gain keeps to the boost and cut limits at every frequency
// (within the 0.3 dB that realising the design in 4096 taps adds; it measures +0.18 at most here), and below the
// band it is the one hold the design reports, which is neither limit nor 0 dB.
func TestDesignFlattensTheMeasuredResponse(t *testing.T) {
	fx := load(t)
	for side, wantFree := range map[string]int{"left": 30, "right": 8} {
		f, err := correct.Design(fx.h[side], 48000, calibrationParams)
		if err != nil {
			t.Fatal(err)
		}
		if len(f.Taps) != 4096 {
			t.Fatalf("%s: %d taps", side, len(f.Taps))
		}
		seg, _ := gated(fx.h[side], calibrationParams.GateMs)
		var worst, worstHz, before float64
		free := 0
		for hz := f.LowHz * 1.5; hz <= 18000; hz *= math.Pow(2, 1.0/12) {
			if atALimit(f.Taps, hz, calibrationParams) {
				continue
			}
			free++
			before = math.Max(before, math.Abs(sixthOctaveDB(seg, nil, hz)-f.LevelDB))
			if d := sixthOctaveDB(seg, f.Taps, hz) - f.LevelDB; math.Abs(d) > math.Abs(worst) {
				worst, worstHz = d, hz
			}
		}
		t.Logf("%s: %d free points; measured up to %.2f dB off its level, corrected %+.2f dB at worst (%.0f Hz); hold %+.2f dB", side, free, before, worst, worstHz, f.HoldDB)
		if free < wantFree {
			t.Errorf("%s: only %d points where the limits leave the correction free, want %d", side, free, wantFree)
		}
		if math.Abs(worst) > 0.5 {
			t.Errorf("%s: the corrected response is %+.2f dB off the level at %.0f Hz", side, worst, worstHz)
		}
		if before < 3 {
			t.Errorf("%s: the measurement is within %.2f dB of flat already; the check proves nothing", side, before)
		}
		for hz := 20.0; hz <= 24000; hz *= math.Pow(2, 1.0/48) {
			if g := magDB(f.Taps, hz); g > calibrationParams.BoostDB+0.3 || g < -calibrationParams.CutDB-0.3 {
				t.Errorf("%s: gain %+.2f dB at %.0f Hz is outside +%g/−%g dB", side, g, hz, calibrationParams.BoostDB, calibrationParams.CutDB)
			}
		}
		if !(f.HoldDB > 0.5 && f.HoldDB < calibrationParams.BoostDB-0.5) {
			t.Errorf("%s: hold %+.2f dB; for these speakers it lies between 0 dB and the boost limit", side, f.HoldDB)
		}
		for _, hz := range []float64{30, 100, 200} {
			if d := magDB(f.Taps, hz) - f.HoldDB; math.Abs(d) > 0.2 {
				t.Errorf("%s: %+.2f dB off the hold at %.0f Hz, below the corrected band", side, d, hz)
			}
		}
	}
}

// response is the filter's complex gain at hz with the DefaultDelay lobe delay taken out.
func response(taps []float32, hz float64) complex128 {
	w := 2 * math.Pi * hz / 48000
	var sum complex128
	for k, v := range taps {
		sum += complex(float64(v), 0) * cmplx.Rect(1, -w*float64(k-correct.DefaultDelay))
	}
	return sum
}

// phaseSpread is how far the phase of the measurement played through the filter strays from one constant over
// lo..hi Hz (1/24 octave), in degrees, with the two delays taken out (the measurement's peak, the filter's lobe):
// zero is a linear-phase result. Frequencies where the filter sits at its boost limit are skipped (the speaker's
// notches, which the filter does not invert).
func phaseSpread(seg []float64, peakAt int, taps []float32, lo, hi float64) (worst, worstHz float64) {
	var hzs []float64
	var at []complex128
	var mean complex128
	for hz := lo; hz <= hi; hz *= math.Pow(2, 1.0/24) {
		if magDB(taps, hz) > calibrationParams.BoostDB-0.25 {
			continue
		}
		c := dtft(seg, hz, peakAt) * dtft(taps, hz, correct.DefaultDelay)
		c /= complex(cmplx.Abs(c), 0)
		hzs, at, mean = append(hzs, hz), append(at, c), mean+c
	}
	for i, c := range at {
		if d := cmplx.Phase(c/mean) * 180 / math.Pi; math.Abs(d) > math.Abs(worst) {
			worst, worstHz = d, hzs[i]
		}
	}
	return worst, worstHz
}

// The design corrects the phase too: the measurement played through the filter has one constant phase from 600 Hz
// to 10 kHz, within ±3°, on both sides, i.e. the result is linear phase there (a pure delay of the measurement's
// peak plus the filter's lobe). The transition from 300 to 600 Hz is logged, not asserted. The magnitude-only
// design shows what the check sees when the phase is left alone: the speaker's own, tens of degrees from constant.
func TestDesignLinearisesThePhaseOverTheBand(t *testing.T) {
	fx := load(t)
	linear := calibrationParams
	linear.LinearPhase = true
	for _, side := range []string{"left", "right"} {
		f, err := correct.Design(fx.h[side], 48000, calibrationParams)
		if err != nil {
			t.Fatal(err)
		}
		seg, peakAt := gated(fx.h[side], calibrationParams.GateMs)
		w, wHz := phaseSpread(seg, peakAt, f.Taps, 600, 10000)
		lw, lwHz := phaseSpread(seg, peakAt, f.Taps, 300, 600)
		t.Logf("%s: phase of the result within %+.1f° of constant 600 Hz–10 kHz (worst at %.0f Hz); 300–600 Hz %+.1f° at %.0f Hz", side, w, wHz, lw, lwHz)
		if math.Abs(w) > 3 {
			t.Errorf("%s: the result's phase is %+.1f° off constant at %.0f Hz", side, w, wHz)
		}
		m, err := correct.Design(fx.h[side], 48000, linear)
		if err != nil {
			t.Fatal(err)
		}
		if w, _ := phaseSpread(seg, peakAt, m.Taps, 600, 10000); math.Abs(w) < 30 {
			t.Errorf("%s: with the phase left alone the result is within %.1f° of constant; the check proves nothing", side, w)
		}
	}
	// The magnitude-only design is still there for whoever wants it, and is linear phase: its lobe is a pure
	// 240-sample delay.
	f, err := correct.Design(fx.h["left"], 48000, linear)
	if err != nil {
		t.Fatal(err)
	}
	for _, hz := range []float64{100, 1000, 10000} {
		if d := cmplx.Phase(response(f.Taps, hz)) * 180 / math.Pi; math.Abs(d) > 1 {
			t.Errorf("linear-phase design has %+.1f° at %.0f Hz", d, hz)
		}
	}
}

// edgeFigures measures the realised filter where the gain changes from the hold to the inverse: the worst ripple
// in the hold just below lowHz and just above MaxHz (|gain − hold|), and the worst overshoot above the boost limit
// in the octave around each edge.
func edgeFigures(f *correct.Filter, p correct.Params) (rippleLow, rippleLowHz, rippleHigh, overshoot float64) {
	for hz := f.LowHz / 2; hz <= f.LowHz*math.Pow(2, -1.0/12); hz *= math.Pow(2, 1.0/96) {
		if d := math.Abs(magDB(f.Taps, hz) - f.HoldDB); d > rippleLow {
			rippleLow, rippleLowHz = d, hz
		}
	}
	for hz := p.MaxHz * 1.03; hz <= 23500; hz *= math.Pow(2, 1.0/192) {
		rippleHigh = math.Max(rippleHigh, math.Abs(magDB(f.Taps, hz)-f.HoldDB))
	}
	overshoot = math.Inf(-1)
	for _, r := range [][2]float64{{f.LowHz / math.Sqrt2, f.LowHz * math.Sqrt2}, {p.MaxHz / math.Sqrt2, 24000}} {
		for hz := r[0]; hz <= r[1]; hz *= math.Pow(2, 1.0/192) {
			overshoot = math.Max(overshoot, magDB(f.Taps, hz)-p.BoostDB)
		}
	}
	return
}

// The realised 4096-tap filter, not just the design, must hold flat outside the band and stay within the boost
// limit across the edges: the gain changes from the hold to the inverse over a ramp, as the cloud's does, rather
// than in one step that the truncation turns into ripple. Measured on these speakers: with the old step, left
// 0.26 dB of ripple in the hold and +0.04 dB over the limit; with the ramp, 0.17 dB and +0.01. What remains is
// not the edge (a wider ramp leaves it at 0.15): it is the zero-phase low end being longer than the 240 samples
// the filter has ahead of its lobe (AheadLossDB, about −44 dB, is enough for 0.1–0.2 dB at 200–300 Hz). The cloud's
// hold is flat to 0.05 dB; its low end is not zero phase, which is the way to close that gap.
func TestRealisedFilterIsCleanAtTheBandEdges(t *testing.T) {
	fx := load(t)
	for _, side := range []string{"left", "right"} {
		f, err := correct.Design(fx.h[side], 48000, calibrationParams)
		if err != nil {
			t.Fatal(err)
		}
		lo, loHz, hi, over := edgeFigures(f, calibrationParams)
		t.Logf("%s: ripple %.2f dB below lowHz (at %.0f Hz), %.2f dB above MaxHz; peak %+.2f dB over the boost limit near the edges", side, lo, loHz, hi, over)
		if lo > 0.2 || hi > 0.05 || over > 0.03 {
			t.Errorf("%s: ripple %.2f / %.2f dB, overshoot %+.2f dB", side, lo, hi, over)
		}
	}
}

// The filter has DefaultDelay samples ahead of its lobe for the phase correction's anticipation; what the ideal
// filter puts earlier is lost. Design reports that share, and for these speakers it must be negligible.
func TestDesignReportsTheEnergyItCannotAnticipate(t *testing.T) {
	fx := load(t)
	for _, side := range []string{"left", "right"} {
		f, err := correct.Design(fx.h[side], 48000, calibrationParams)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: energy ahead of the %d-sample budget %.1f dB", side, correct.DefaultDelay, f.AheadLossDB)
		if f.AheadLossDB > -40 {
			t.Errorf("%s: %.1f dB of the filter's energy is lost ahead of the lobe", side, f.AheadLossDB)
		}
	}
}

// The preview shows what the installed filter does: Gain is the realised taps' magnitude, Corrected the measured
// response plus it.
func TestPreviewCurvesComeFromTheRealisedTaps(t *testing.T) {
	fx := load(t)
	f, err := correct.Design(fx.h["left"], 48000, calibrationParams)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Gain) != len(f.Measured) || len(f.Corrected) != len(f.Measured) {
		t.Fatalf("%d gain, %d corrected, %d measured points", len(f.Gain), len(f.Corrected), len(f.Measured))
	}
	for i := 0; i < len(f.Gain); i += 7 {
		g := f.Gain[i]
		if d := g.DB - magDB(f.Taps, g.Hz); math.Abs(d) > 0.02 {
			t.Fatalf("gain at %.0f Hz is %.3f dB, the taps give %.3f", g.Hz, g.DB, magDB(f.Taps, g.Hz))
		}
		if d := f.Corrected[i].DB - f.Measured[i].DB - g.DB; math.Abs(d) > 1e-9 {
			t.Fatalf("corrected at %.0f Hz is not measured + gain (%.3f off)", g.Hz, d)
		}
	}
}

func TestDesignRespectsTheLimitsAndHoldsOutsideTheBand(t *testing.T) {
	fx := load(t)
	f, err := correct.Design(fx.h["right"], 48000, calibrationParams)
	if err != nil {
		t.Fatal(err)
	}
	if f.LowHz < 312 || f.LowHz > 313 {
		t.Fatalf("low limit %.1f Hz, want 1/3.2 ms = 312.5", f.LowHz)
	}
	hold := magDB(f.Taps, 100)
	for _, hz := range []float64{30, 60, 150, 250} {
		if d := magDB(f.Taps, hz) - hold; math.Abs(d) > 0.4 {
			t.Errorf("below the band the gain must hold: %.1f Hz is %+.2f dB off the 100 Hz level", hz, d)
		}
	}
	// The filter's own gain is the correction: 0 dB leaves the speaker as it is.
	for hz := 320.0; hz <= 20000; hz *= math.Pow(2, 1.0/24) {
		g := magDB(f.Taps, hz)
		if g > calibrationParams.BoostDB+0.3 {
			t.Errorf("boost %+.2f dB at %.0f Hz exceeds the %.0f dB limit", g, hz, calibrationParams.BoostDB)
		}
		if g < -calibrationParams.CutDB-0.3 {
			t.Errorf("cut %+.2f dB at %.0f Hz exceeds the %.0f dB limit", g, hz, calibrationParams.CutDB)
		}
	}
	// Latency: the main lobe sits at the design delay, and nothing rings ahead of it.
	pk := 0
	for i, v := range f.Taps {
		if math.Abs(float64(v)) > math.Abs(float64(f.Taps[pk])) {
			pk = i
		}
	}
	if pk != correct.DefaultDelay {
		t.Errorf("peak at tap %d, want %d", pk, correct.DefaultDelay)
	}
	if f.Taps[0] != 0 || f.Taps[len(f.Taps)-1] != 0 {
		t.Error("filter does not start and end at zero")
	}
}

func TestDesignOfAPerfectSpeakerIsFlat(t *testing.T) {
	h := make([]float64, 16000)
	h[144] = 0.02
	f, err := correct.Design(h, 48000, calibrationParams)
	if err != nil {
		t.Fatal(err)
	}
	for _, hz := range thirdOct {
		if d := magDB(f.Taps, hz); math.Abs(d) > 0.1 {
			t.Errorf("a flat speaker got %+.2f dB at %.0f Hz", d, hz)
		}
	}
	if math.Abs(f.LevelDB-20*math.Log10(0.02)) > 0.1 {
		t.Errorf("level %.2f dB, want the impulse's %.2f", f.LevelDB, 20*math.Log10(0.02))
	}
}

func TestDesignRefusesNonsense(t *testing.T) {
	fx := load(t)
	for _, p := range []correct.Params{
		{GateMs: 0, MaxHz: 20000, BoostDB: 3, CutDB: 20},
		{GateMs: 3.2, MaxHz: 100, BoostDB: 3, CutDB: 20},    // top below the low limit
		{GateMs: 3.2, MaxHz: 20000, BoostDB: 20, CutDB: 20}, // more boost than the unit's +12 dB rule could ever pass
		{GateMs: 3.2, MaxHz: 20000, BoostDB: -1, CutDB: 20},
	} {
		if _, err := correct.Design(fx.h["left"], 48000, p); err == nil {
			t.Errorf("%+v accepted", p)
		}
	}
	if _, err := correct.Design(make([]float64, 100), 48000, calibrationParams); err == nil {
		t.Error("a silent measurement was accepted")
	}
}

// Evaluate shows a filter made elsewhere the way Design shows its own: given Design's taps it gives Design's
// curves, and given another filter for the same speaker (here the magnitude-only design, whose taps differ from
// ours throughout) a corrected response close to ours in the band.
func TestEvaluateDescribesAFilterAsDesignDoes(t *testing.T) {
	fx := load(t)
	ours, err := correct.Design(fx.h["left"], 48000, calibrationParams)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := correct.Evaluate(fx.h["left"], 48000, calibrationParams, ours.Taps)
	if err != nil {
		t.Fatal(err)
	}
	if ev.LowHz != ours.LowHz || ev.LevelDB != ours.LevelDB || len(ev.Gain) != len(ours.Gain) {
		t.Fatalf("low %v/%v level %v/%v points %d/%d", ev.LowHz, ours.LowHz, ev.LevelDB, ours.LevelDB, len(ev.Gain), len(ours.Gain))
	}
	for i := range ours.Gain {
		if ev.Gain[i] != ours.Gain[i] || ev.Measured[i] != ours.Measured[i] || ev.Corrected[i] != ours.Corrected[i] {
			t.Fatalf("point %d differs: %v vs %v", i, ev.Corrected[i], ours.Corrected[i])
		}
	}
	linear := calibrationParams
	linear.LinearPhase = true
	other, err := correct.Design(fx.h["left"], 48000, linear)
	if err != nil {
		t.Fatal(err)
	}
	el, err := correct.Evaluate(fx.h["left"], 48000, calibrationParams, other.Taps)
	if err != nil {
		t.Fatal(err)
	}
	for i, p := range el.Corrected {
		if p.Hz > 1000 && p.Hz < 10000 && math.Abs(p.DB-ours.Corrected[i].DB) > 1.5 {
			t.Errorf("at %.0f Hz the other filter corrects to %.2f dB, ours to %.2f", p.Hz, p.DB, ours.Corrected[i].DB)
		}
	}
	if _, err := correct.Evaluate(fx.h["left"], 48000, calibrationParams, nil); err == nil {
		t.Error("an empty filter was described")
	}
}
