package gateway_test

import (
	"encoding/json"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/measure"
)

func (f *fakeUnit) exportCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exports
}

// The speaker in these tests: an inverted one-pole low-pass at about 1.7 kHz, its direct sound at 3 ms, measured on
// output 2 (bass / main left). Its exact inverse is a two-tap FIR, which a profile can carry.
const spkPole = 0.8

func invertedLowPass(n, at int) []float64 {
	h := make([]float64, n)
	v := -(1 - spkPole)
	for i := at; i < n; i++ {
		h[i] = v
		v *= spkPole
	}
	return h
}

// inverseTaps undo invertedLowPass: (1 − a·z⁻¹)/(−(1 − a)).
var inverseTaps = []float32{float32(-1 / (1 - spkPole)), float32(spkPole / (1 - spkPole))}

func startDetail(t *testing.T, filters map[int][]float32) (*harness, *fakeUnit) {
	t.Helper()
	root := t.TempDir()
	at := time.Date(2026, 11, 9, 22, 23, 0, 0, time.UTC)
	spk := gateway.Measurement{ID: "spk", Name: "speaker left 1 m", Channel: 2, At: at, FS: 48000, H: invertedLowPass(16000, 144),
		Analysis: measure.Analysis{PeakIndex: 144, PeakMs: 3, Polarity: -1, ReflectionMs: 2.5, GateMs: 2.4}}
	b, _ := json.Marshal(spk)
	if err := os.WriteFile(filepath.Join(root, "spk.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	// A whole-side seat sweep: the same speaker played on the left outputs.
	putMeasurement(t, root, "seat", -1, at, invertedLowPass(16000, 144), &gateway.MeasureContext{Purpose: "design", Profile: "listening room", EQSet: "off", Chain: gateway.ChainFlat, EQ: gateway.EQUnverified, Outputs: []int{0, 2}})
	fu := newFakeUnit(t)
	doc, err := correct.ProfileWith(filters, 48000, fir.DefaultRules())
	if err != nil {
		t.Fatal(err)
	}
	fu.profileDoc = doc
	return startWith(t, fu, gateway.Config{DataDir: root, GroupsPath: filepath.Join(root, "groups.json")}), fu
}

func detailOf(t *testing.T, h *harness, id, q string) map[string]any {
	t.Helper()
	code, d := h.do("GET", "/api/measure/"+id+"/detail?"+q, "")
	if code != 200 {
		t.Fatalf("detail %s?%s: %d %v", id, q, code, d)
	}
	return d
}

func valueAt(t *testing.T, d map[string]any, key string, f float64) float64 {
	t.Helper()
	return floats(t, d[key])[nearest(floats(t, d["freqs"]), f)]
}

// stepPeakNorm is the step response divided by its largest magnitude.
func stepPeakNorm(t *testing.T, d map[string]any) (times, step []float64) {
	t.Helper()
	times, step = floats(t, d["stepTimes"]), floats(t, d["step"])
	pk := 0.0
	for _, v := range step {
		pk = math.Max(pk, math.Abs(v))
	}
	for i := range step {
		step[i] /= pk
	}
	return times, step
}

// The inverted speaker reads upright by default, its delay fitted; through a profile carrying its exact inverse it
// becomes an impulse: flat phase and a clean step.
func TestDetailWithACorrectionThatUndoesTheSpeaker(t *testing.T) {
	h, fu := startDetail(t, map[int][]float32{2: inverseTaps})
	before := detailOf(t, h, "spk", "gate=20")
	if before["polarityFlipped"] != true || before["delayMethod"] != "fit" || before["phase"] != "measured" {
		t.Fatalf("before: flipped %v, delay %v, phase %v", before["polarityFlipped"], before["delayMethod"], before["phase"])
	}
	if before["correction"] != nil {
		t.Fatalf("correction %v without a profile", before["correction"])
	}
	if v := valueAt(t, before, "phaseDeg", 5000); v > -20 {
		t.Fatalf("the low-pass lags by only %v° at 5 kHz", v)
	}
	if tf := before["trustedFromHz"].(float64); math.Abs(tf-50) > 1e-9 {
		t.Fatalf("trusted from %v Hz, want 1/20 ms", tf)
	}

	after := detailOf(t, h, "spk", "gate=20&profile="+url.QueryEscape("listening room"))
	c, _ := after["correction"].(map[string]any)
	if c == nil || c["name"] != "listening room" || c["bypassed"] != false || len(c["outputs"].([]any)) != 1 || c["outputs"].([]any)[0] != 2.0 {
		t.Fatalf("correction %v", after["correction"])
	}
	if after["polarityFlipped"] != false {
		t.Fatal("the corrected speaker is upright; nothing to flip")
	}
	freqs, phase := floats(t, after["freqs"]), floats(t, after["phaseDeg"])
	for i, f := range freqs {
		if f >= 50 && f <= 15000 && math.Abs(phase[i]) > 1 {
			t.Fatalf("corrected phase at %.0f Hz: %v°", f, phase[i])
		}
	}
	times, step := stepPeakNorm(t, after)
	for i, tm := range times {
		if (tm < -0.05 && math.Abs(step[i]) > 0.01) || (tm > 0.05 && math.Abs(step[i]-1) > 0.01) {
			t.Fatalf("corrected step at %.3f ms: %.3f, want a clean rise to 1", tm, step[i])
		}
	}
	// The filter is read from the unit once and kept.
	n := fu.exportCount()
	detailOf(t, h, "spk", "gate=20&profile="+url.QueryEscape("listening room"))
	if fu.exportCount() != n {
		t.Fatal("the profile was exported again for the same view")
	}
}

// A whole-side sweep takes the side's filter when every output carries the same one, and refuses a multi-way profile
// whose outputs carry different filters: their acoustic sum would need per-driver measurements.
func TestDetailWithACorrectionOnAWholeSideSweep(t *testing.T) {
	h, _ := startDetail(t, map[int][]float32{0: inverseTaps, 2: inverseTaps, 1: inverseTaps})
	d := detailOf(t, h, "seat", "gate=20&profile="+url.QueryEscape("listening room"))
	c := d["correction"].(map[string]any)
	if outs := c["outputs"].([]any); len(outs) != 2 || outs[0] != 0.0 || outs[1] != 2.0 {
		t.Fatalf("outputs %v", outs)
	}

	h, _ = startDetail(t, map[int][]float32{0: {1, 0.5}, 2: inverseTaps})
	code, out := h.do("GET", "/api/measure/seat/detail?profile="+url.QueryEscape("listening room"), "")
	if msg, _ := out["error"].(string); code != 422 || !strings.Contains(msg, "different filters") || !strings.Contains(msg, "per-driver") {
		t.Fatalf("multi-way profile on a seat sweep: %d %v", code, out)
	}
	// One output of that same profile is fine: it is what was measured.
	if code, out := h.do("GET", "/api/measure/spk/detail?gate=20&profile="+url.QueryEscape("listening room"), ""); code != 200 {
		t.Fatalf("one output of a multi-way profile: %d %v", code, out)
	}
}

func TestDetailWithACorrectionRefusals(t *testing.T) {
	h, _ := startDetail(t, map[int][]float32{4: inverseTaps})
	for q, want := range map[string]struct {
		code int
		msg  string
	}{
		"profile=" + url.QueryEscape("listening room"): {422, "output 2"}, // silent where the measurement was taken
		"profile=nope":                {404, "no profile"},
		"profile=headphones&bypass=1": {404, "no bypass"},
		"bypass=1":                    {400, "bypass"},
		"delay=guess":                 {400, "delay"},
		"phase=group":                 {400, "phase"},
		"polarity=upside":             {400, "polarity"},
		"profile=" + url.QueryEscape("listening room") + "&bypass=maybe": {400, "bypass"},
	} {
		code, out := h.do("GET", "/api/measure/spk/detail?"+q, "")
		if msg, _ := out["error"].(string); code != want.code || !strings.Contains(msg, want.msg) {
			t.Errorf("%s: %d %v, want %d with %q", q, code, out, want.code, want.msg)
		}
	}
}

// The options reach the analysis: the peak's delay, the excess phase, the polarity as measured, a longer step; the
// first reflection is placed on the step's axis.
func TestDetailOptions(t *testing.T) {
	h, _ := startDetail(t, map[int][]float32{2: inverseTaps})
	d := detailOf(t, h, "spk", "gate=20&delay=peak&phase=excess&polarity=asis&step=8")
	if d["delayMethod"] != "peak" || d["phase"] != "excess" || d["polarityFlipped"] != false || d["delayMs"] != 3.0 {
		t.Fatalf("delay %v %v, phase %v, flipped %v", d["delayMethod"], d["delayMs"], d["phase"], d["polarityFlipped"])
	}
	// A minimum-phase speaker has no excess phase beyond its polarity.
	if v := math.Abs(valueAt(t, d, "phaseDeg", 1000)); math.Abs(v-180) > 2 {
		t.Fatalf("excess phase of the inverted minimum-phase speaker at 1 kHz: %v°, want ±180°", v)
	}
	if r, _ := d["reflectionMs"].(float64); r != 2.5 {
		t.Fatalf("reflection at %v ms, want the analysis' 2.5 ms after the peak (time zero here)", d["reflectionMs"])
	}
	times := floats(t, d["stepTimes"])
	if last := times[len(times)-1]; last < 7.9 {
		t.Fatalf("step to %v ms", last)
	}
	if len(floats(t, d["stepMinPhase"])) != len(times) || len(d["trusted"].([]any)) != len(floats(t, d["freqs"])) {
		t.Fatal("ideal step or trust flags missing")
	}
	// Default: a 5 ms step.
	d = detailOf(t, h, "spk", "gate=20")
	if times := floats(t, d["stepTimes"]); times[len(times)-1] > 5.01 || times[len(times)-1] < 4.9 {
		t.Fatalf("default step to %v ms", times[len(times)-1])
	}
}
