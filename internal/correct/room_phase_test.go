package correct_test

import (
	"math"
	"math/cmplx"
	"strings"
	"testing"

	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/dsp"
	"github.com/fim/odx/internal/validate"
)

// allpass runs x through an RBJ second-order all-pass at hz (quality q): the phase a passive crossover leaves at
// its frequency, flat in magnitude, a group-delay bump of about 2q/(2π·hz) at hz.
func allpass(x []float64, hz, q float64) []float64 {
	w := 2 * math.Pi * hz / roomFS
	alpha := math.Sin(w) / (2 * q)
	b0, b1, b2 := 1-alpha, -2*math.Cos(w), 1+alpha
	a0, a1, a2 := 1+alpha, -2*math.Cos(w), 1-alpha
	out := make([]float64, len(x))
	var x1, x2, y1, y2 float64
	for i, v := range x {
		y := (b0*v + b1*x1 + b2*x2 - a1*y1 - a2*y2) / a0
		out[i], x2, x1, y2, y1 = y, x1, v, y1, y
	}
	return out
}

func taps64(taps []float32) []float64 {
	out := make([]float64, len(taps))
	for i, v := range taps {
		out[i] = float64(v)
	}
	return out
}

// output is what the seat hears through the room filter: h convolved with its taps.
func output(h []float64, taps []float32) []float64 {
	t := make([]float64, len(taps))
	for i, v := range taps {
		t[i] = float64(v)
	}
	return dsp.Convolve(h, t)
}

// groupDelaySpread is the spread (max − min, ms) of h's group delay over lo..hi Hz, from a long FFT.
func groupDelaySpread(h []float64, lo, hi float64) float64 {
	n := dsp.NextPow2(len(h)) * 2
	spec := make([]complex128, n)
	for i, v := range h {
		spec[i] = complex(v, 0)
	}
	dsp.FFT(spec)
	binHz := float64(roomFS) / float64(n)
	minGD, maxGD := math.Inf(1), math.Inf(-1)
	for k := int(lo / binHz); float64(k)*binHz <= hi; k++ {
		d := cmplx.Phase(spec[k+1] / spec[k]) // phase step over one bin
		gd := -d / (2 * math.Pi * binHz) * 1000
		minGD, maxGD = math.Min(minGD, gd), math.Max(maxGD, gd)
	}
	return maxGD - minGD
}

func phaseParams() correct.RoomParams {
	p := roomParams()
	p.Phase = correct.DefaultPhase()
	p.Phase.On = true
	return p
}

// A crossover's all-pass at 250 Hz (its group delay 0.9 ms higher there than an octave up) is excess phase the
// magnitude correction cannot see. Undoing it fully takes an anticipation that the seat's own all-pass cancels but
// the filter alone rings with at about −16 dB, so at the default −25 dB limit, which both the seat's predicted
// response and the filter alone must keep (3 dB under), about a third of it is corrected; at a −10 dB limit all of
// it is, and the group delay is flat.
func TestRoomPhaseStraightensACrossoversAllPass(t *testing.T) {
	h := allpass(click([3]float64{50, 6, 4}), 250, 0.7)
	p := phaseParams()
	p.Phase.LowHz, p.Phase.HighHz = 100, 1000
	off, err := correct.DesignRoom([][]float64{h}, roomFS, nil, roomParams())
	if err != nil {
		t.Fatal(err)
	}
	on, err := correct.DesignRoom([][]float64{h}, roomFS, nil, p)
	if err != nil {
		t.Fatal(err)
	}
	before, after := groupDelaySpread(output(h, off.Taps), 150, 700), groupDelaySpread(output(h, on.Taps), 150, 700)
	t.Logf("group delay spread 150–700 Hz: %.3f ms minimum phase, %.3f ms phase corrected (strength %.2f, pre-ring %.1f dB)",
		before, after, on.Phase.Strength, on.Phase.PreRing.PreEnergyDB)
	if !(after < before*0.8) || !(on.Phase.Strength > 0.2 && on.Phase.Strength < 0.6) {
		t.Errorf("group delay spread %.3f ms corrected, %.3f ms without, strength %.2f", after, before, on.Phase.Strength)
	}
	lenient := p
	lenient.Phase.PreRing.LimitDB = -10
	full, err := correct.DesignRoom([][]float64{h}, roomFS, nil, lenient)
	if err != nil {
		t.Fatal(err)
	}
	if s := groupDelaySpread(output(h, full.Taps), 150, 700); full.Phase.Strength != 1 || !(s < before/3) {
		t.Errorf("at a -10 dB limit: strength %.2f, group delay spread %.3f ms (%.3f without)", full.Phase.Strength, s, before)
	}
	// The design's own reading of it: the main seat's excess group delay over the band, before and after.
	if b, a := on.Phase.ExcessBeforeMs, on.Phase.ExcessAfterMs; !(b > 0.2 && a < b*0.8) {
		t.Errorf("excess group delay %.3f ms RMS before, %.3f after", b, a)
	}
	pr, err := validate.PreRinging(output(h, on.Taps), roomFS, validate.DefaultPreRing())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("filter alone: pre-ring %.1f dB", on.Phase.FilterPreRing.PreEnergyDB)
	// The room filter alone, as a seat whose own phase does not cancel its anticipation hears it, keeps within the
	// limit too.
	fpr, err := validate.PreRinging(taps64(on.RoomTaps), roomFS, validate.DefaultPreRing())
	if err != nil {
		t.Fatal(err)
	}
	if !fpr.Pass || fpr.PreEnergyDB > validate.DefaultPreRing().LimitDB-3+0.01 || math.Abs(fpr.PreEnergyDB-on.Phase.FilterPreRing.PreEnergyDB) > 0.01 {
		t.Errorf("pre-ring of the filter alone %+.1f dB (pass %v), reported %+.1f", fpr.PreEnergyDB, fpr.Pass, on.Phase.FilterPreRing.PreEnergyDB)
	}
	if !pr.Pass || math.Abs(pr.PreEnergyDB-on.Phase.PreRing.PreEnergyDB) > 0.01 {
		t.Errorf("pre-ring of the output %+.1f dB (pass %v), reported %+.1f", pr.PreEnergyDB, pr.Pass, on.Phase.PreRing.PreEnergyDB)
	}
	if off.Phase != nil {
		t.Error("phase correction reported while off")
	}
	// The magnitude correction is the same either way.
	for _, hz := range []float64{40, 50, 80, 300, 2000} {
		if d := realised(on, hz) - realised(off, hz); math.Abs(d) > 0.5 {
			t.Errorf("%.0f Hz: phase correction moved the gain by %.2f dB", hz, d)
		}
	}
}

// A large excess phase low down (an all-pass at 60 Hz, Q 2: 10 ms of group delay, twice the filter's 5 ms ahead
// of its lobe) cannot be corrected in full. The design corrects as much of it as keeps the seat's pre-ringing
// within the limit: less for a strict limit than for a lenient one, and the output passes the check either way.
func TestRoomPhaseKeepsPreRingingWithinTheLimit(t *testing.T) {
	h := allpass(click(), 60, 2)
	strength := map[float64]float64{}
	for _, limit := range []float64{-40, -15} {
		p := phaseParams()
		p.Phase.LowHz, p.Phase.HighHz = 30, 500
		p.Phase.PreRing.LimitDB = limit
		f, err := correct.DesignRoom([][]float64{h}, roomFS, nil, p)
		if err != nil {
			t.Fatal(err)
		}
		pr, err := validate.PreRinging(output(h, f.Taps), roomFS, p.Phase.PreRing)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("limit %g dB: strength %.2f (anticipation allows %.2f), pre-ring %.1f dB, %.2f ms ahead at most",
			limit, f.Phase.Strength, f.Phase.MaxStrength, pr.PreEnergyDB, f.Phase.AdvanceMs)
		if !pr.Pass {
			t.Errorf("limit %g dB: the output's pre-ring is %.1f dB", limit, pr.PreEnergyDB)
		}
		if f.Phase.AdvanceMs > float64(correct.DefaultDelay)*1000/roomFS {
			t.Errorf("limit %g dB: asks %.2f ms of anticipation, more than the lobe's delay", limit, f.Phase.AdvanceMs)
		}
		strength[limit] = f.Phase.Strength
	}
	if !(strength[-40] < strength[-15]) || strength[-15] == 0 {
		t.Errorf("strength %.2f at −40 dB, %.2f at −15 dB", strength[-40], strength[-15])
	}
}

// A minimum-phase seat has no excess phase: the correction leaves the filter as it was.
func TestRoomPhaseLeavesAMinimumPhaseSeatAlone(t *testing.T) {
	h := click([3]float64{45, 8, 5}, [3]float64{140, -5, 2})
	off, err := correct.DesignRoom([][]float64{h}, roomFS, nil, roomParams())
	if err != nil {
		t.Fatal(err)
	}
	on, err := correct.DesignRoom([][]float64{h}, roomFS, nil, phaseParams())
	if err != nil {
		t.Fatal(err)
	}
	var diff, total float64
	for i := range on.Taps {
		d := float64(on.Taps[i] - off.Taps[i])
		diff += d * d
		total += float64(off.Taps[i]) * float64(off.Taps[i])
	}
	if r := 10 * math.Log10(diff/total); r > -30 {
		t.Errorf("phase correction changed a minimum-phase seat's filter by %.1f dB", r)
	}
}

// Several positions: only the excess phase they share is corrected. The crossover's all-pass at 250 Hz is the same
// at every seat and is corrected; a rotation at 600 Hz at one seat only (whatever makes it: a strong late arrival
// there) is not imposed on the others, as it would be by a design from that seat alone.
func TestRoomPhaseCorrectsWhatThePositionsShare(t *testing.T) {
	shared := func(h []float64) []float64 { return allpass(h, 250, 0.7) }
	b, c := shared(click()), shared(click())
	a := allpass(shared(click()), 600, 3)
	p := phaseParams()
	p.Phase.LowHz, p.Phase.HighHz = 100, 1000
	all, err := correct.DesignRoom([][]float64{b, c, a}, roomFS, nil, p)
	if err != nil {
		t.Fatal(err)
	}
	fromA, err := correct.DesignRoom([][]float64{a}, roomFS, nil, p)
	if err != nil {
		t.Fatal(err)
	}
	lowBefore, lowAfter := groupDelaySpread(b, 150, 400), groupDelaySpread(output(b, all.Taps), 150, 400)
	highBefore, highAfter, highFromA := groupDelaySpread(b, 450, 800), groupDelaySpread(output(b, all.Taps), 450, 800), groupDelaySpread(output(b, fromA.Taps), 450, 800)
	t.Logf("agreement %.2f, strength %.2f; seat b: 150–400 Hz %.3f → %.3f ms; 450–800 Hz %.3f → %.3f ms (%.3f designed from a alone)",
		all.Phase.Agreement, all.Phase.Strength, lowBefore, lowAfter, highBefore, highAfter, highFromA)
	if !(lowAfter < lowBefore*0.8) {
		t.Errorf("the shared all-pass: group delay spread %.3f ms after, %.3f before", lowAfter, lowBefore)
	}
	if !(highAfter < highBefore+0.3) || !(highFromA > highAfter+0.5) {
		t.Errorf("one seat's rotation imposed on another: 450–800 Hz spread %.3f ms after, %.3f before, %.3f from that seat alone", highAfter, highBefore, highFromA)
	}
	if !(all.Phase.Agreement > 0.5 && all.Phase.Agreement < 0.98) {
		t.Errorf("agreement %.2f", all.Phase.Agreement)
	}
}

func TestRoomPhaseRefusesNonsense(t *testing.T) {
	h := click()
	for name, mod := range map[string]func(*correct.RoomParams){
		"band":    func(p *correct.RoomParams) { p.Phase.LowHz, p.Phase.HighHz = 300, 400 },
		"low":     func(p *correct.RoomParams) { p.Phase.LowHz = 5 },
		"high":    func(p *correct.RoomParams) { p.Phase.HighHz = 30000 },
		"window":  func(p *correct.RoomParams) { p.Phase.Window.High = 0 },
		"limit":   func(p *correct.RoomParams) { p.Phase.PreRing.LimitDB = 0 },
		"guard":   func(p *correct.RoomParams) { p.Phase.PreRing.GuardMs = 10 },
		"no band": func(p *correct.RoomParams) { p.Phase.LowHz = 0 },
	} {
		p := phaseParams()
		mod(&p)
		if _, err := correct.DesignRoom([][]float64{h}, roomFS, nil, p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// The filter-alone check reads the 5 ms ahead of the lobe (240 samples at 48 kHz) and needs 0.5 ms of it before
	// the guard: a guard up to 4.5 ms is fine, a longer one (validate allows 5) is refused, saying why.
	p := phaseParams()
	p.Phase.PreRing.GuardMs = 4.5
	if _, err := correct.DesignRoom([][]float64{allpass(click(), 250, 0.7)}, roomFS, nil, p); err != nil {
		t.Errorf("guard 4.5 ms: %v", err)
	}
	p.Phase.PreRing.GuardMs = 4.6
	if _, err := correct.DesignRoom([][]float64{h}, roomFS, nil, p); err == nil || !strings.Contains(err.Error(), "4.5 ms") {
		t.Errorf("guard 4.6 ms: %v", err)
	}
	// Off, the phase settings are not looked at.
	p = roomParams()
	p.Phase.LowHz = 5
	if _, err := correct.DesignRoom([][]float64{h}, roomFS, nil, p); err != nil {
		t.Errorf("phase off: %v", err)
	}
}

// The author's seat sweeps with the phase correction on (the defaults): the output passes the pre-ringing check.
func TestRoomPhaseOnRealSeatSweeps(t *testing.T) {
	left, right := loadRoom(t)
	speaker := speakerCorrection(t)
	for name, h := range map[string][]float64{"left": left, "right": right} {
		p := correct.DefaultRoom()
		p.Phase.On = true
		f, err := correct.DesignRoom([][]float64{h}, roomFS, speaker[name], p)
		if err != nil {
			t.Fatal(err)
		}
		// What the room filter rings ahead, not the record's own start (correct.FromGuard).
		pr, err := validate.PreRinging(output(correct.FromGuard(h, roomFS, 0.5), f.RoomTaps), roomFS, validate.DefaultPreRing())
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: strength %.2f (anticipation allows %.2f), %.2f ms ahead; pre-ring %.1f dB (minimum phase %.1f); excess group delay %g–%g Hz %.3f → %.3f ms RMS; ahead loss %.1f dB",
			name, f.Phase.Strength, f.Phase.MaxStrength, f.Phase.AdvanceMs, pr.PreEnergyDB, f.Phase.MinPhasePreRing.PreEnergyDB,
			p.Phase.LowHz, p.Phase.HighHz, f.Phase.ExcessBeforeMs, f.Phase.ExcessAfterMs, f.AheadLossDB)
		if !pr.Pass || !f.Phase.PreRing.Pass {
			t.Errorf("%s: pre-ring %.1f dB", name, pr.PreEnergyDB)
		}
		if !(f.Phase.ExcessAfterMs < f.Phase.ExcessBeforeMs) {
			t.Errorf("%s: excess group delay %.3f ms RMS after, %.3f before", name, f.Phase.ExcessAfterMs, f.Phase.ExcessBeforeMs)
		}
	}
}
