package correct_test

import (
	"encoding/base64"
	"math"
	"slices"
	"testing"

	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/unit"
)

// sinc is a linear-phase windowed-sinc (Blackman) filter of n taps, centred at tap c: a low-pass at fc, or with hp
// the high-pass that is its complement. About 74 dB of stopband and a transition about 5.5×48000/m wide, m being
// the window's length (1025 here).
func sinc(n, c int, fc float64, hp bool) []float32 {
	const m = 1025
	out := make([]float32, n)
	for k := 0; k < m; k++ {
		x := float64(k - m/2)
		lp := 2 * fc / 48000
		if x != 0 {
			lp = math.Sin(2*math.Pi*fc/48000*x) / (math.Pi * x)
		}
		w := 0.42 - 0.5*math.Cos(2*math.Pi*float64(k)/(m-1)) + 0.08*math.Cos(4*math.Pi*float64(k)/(m-1))
		v := lp * w
		if hp {
			v = -v
			if x == 0 {
				v++
			}
		}
		out[c-m/2+k] = float32(v)
	}
	return out
}

// decode is one of a profile document's two FIRs.
func decode(t *testing.T, doc map[string]any, key string) *fir.FIR {
	t.Helper()
	sub := doc[key].(map[string]any)
	b, err := base64.StdEncoding.DecodeString(sub["wav"].(string))
	if err != nil {
		t.Fatal(err)
	}
	f, err := fir.ParseScaled(b, sub["maxCoeff"].(float64))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// near is whether a and b agree to the 32-bit integer packing's resolution.
func near(a, b []float32, scale float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if math.Abs(float64(a[i]-b[i])) > 2*scale/math.MaxInt32 {
			return false
		}
	}
	return true
}

// An imported two-way (woofer low-passed on 2, tweeter high-passed on 6) is accepted with the tweeter rule on,
// and its bypass keeps each band-limited output's filter: a unit impulse there would be full range into the
// tweeter the moment the bypass is selected (Tune selects it by itself to measure a speaker "uncorrected").
func TestAnImportedCrossoverKeepsItsBandLimitsInTheBypass(t *testing.T) {
	woofer, tweeter := sinc(4096, 600, 2500, false), sinc(4096, 600, 2500, true)
	mid := sinc(4096, 600, 300, true) // a high-passed driver on an output with no rule of its own
	doc, err := correct.ProfileWith(map[int][]float32{2: woofer, 6: tweeter, 4: mid}, 48000, fir.DefaultRules())
	if err != nil {
		t.Fatalf("a high-passed tweeter filter on output 6 was refused: %v", err)
	}
	if _, err := unit.ValidateImport(doc, "two way", fir.DefaultRules()); err != nil {
		t.Fatalf("the import rules, tweeter check on, refuse the crossover or its bypass: %v", err)
	}
	main, bypass := decode(t, doc, "fir"), decode(t, doc, "firBypass")
	mc := doc["firBypass"].(map[string]any)["maxCoeff"].(float64)
	for _, ch := range []int{2, 4, 6} {
		if !near(bypass.Channels[ch], main.Channels[ch], mc) {
			t.Errorf("output %d: the bypass is not the band-limited main filter", ch)
		}
	}
	for _, ch := range []int{0, 1, 3, 5, 7} {
		if slices.ContainsFunc(bypass.Channels[ch], func(v float32) bool { return v != 0 }) {
			t.Errorf("output %d is driven in the bypass but by nothing in the main filter", ch)
		}
	}
}

// A full-range import on one output per side (today's passive case) keeps the bypass it always had: a unit
// impulse at tap 0 on the driven outputs, maxCoeff 1, exactly what the cloud install writes.
func TestAFullRangeImportKeepsAUnitImpulseBypass(t *testing.T) {
	l, r := make([]float32, 4096), make([]float32, 4096)
	l[300], r[300] = 1.2, 0.9 // +1.6 and -0.9 dB, flat: full range
	l[301] = -0.1             // a gentle tilt, still full range
	doc, err := correct.ProfileWith(map[int][]float32{2: l, 3: r}, 48000, fir.DefaultRules())
	if err != nil {
		t.Fatal(err)
	}
	ref, err := correct.Profile(map[int][]float32{2: l, 3: r}, 48000)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := doc["firBypass"], ref["firBypass"]; got.(map[string]any)["wav"] != want.(map[string]any)["wav"] || got.(map[string]any)["maxCoeff"] != 1.0 {
		t.Fatal("a full-range import's bypass is not the unit impulse correct.Profile writes")
	}
	bypass := decode(t, doc, "firBypass")
	for _, ch := range []int{2, 3} {
		if bypass.Channels[ch][0] != 1 {
			t.Errorf("output %d bypass tap 0 is %v, want 1", ch, bypass.Channels[ch][0])
		}
	}
}

// A full-range filter on a tweeter output gets no unit-impulse bypass either: the tweeter outputs always keep
// their main filter in the bypass, so the bypass can never be looser than the filter the rules judged. Only a
// statement that outputs 6 and 7 drive full-range speakers turns that off.
func TestATweeterOutputsBypassIsAlwaysItsMainFilter(t *testing.T) {
	flat := make([]float32, 4096)
	flat[0] = 0.5
	doc, err := correct.ProfileWith(map[int][]float32{6: flat}, 48000, fir.DefaultRules())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unit.ValidateImport(doc, "bad", fir.DefaultRules()); err == nil {
		t.Fatal("a full-range filter on output 6 passed the import rules")
	}
	if b := decode(t, doc, "firBypass"); b.Channels[6][0] != 0.5 {
		t.Errorf("output 6 bypass tap 0 is %v, want the main filter's 0.5", b.Channels[6][0])
	}
	full := fir.DefaultRules()
	full.FullRangeOnHighOutputs = true
	doc, err = correct.ProfileWith(map[int][]float32{6: flat}, 48000, full)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unit.ValidateImport(doc, "fullrange", full); err != nil {
		t.Fatal(err)
	}
	if b := decode(t, doc, "firBypass"); b.Channels[6][0] != 1 {
		t.Errorf("full-range speaker on output 6: bypass tap 0 is %v, want the unit impulse", b.Channels[6][0])
	}
}
