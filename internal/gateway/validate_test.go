package gateway_test

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/dsp"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/unit"
)

// The installed fix in these tests: a short low-pass-ish filter on outputs 2 and 3 (profile "listening room") and this
// EQ, a cut per side's room mode plus one for both.
var fixEQ = []unit.Band{{Fc: 40, DB: -6, Q: 4, Channel: "L"}, {Fc: 39, DB: -8, Q: 4, Channel: "R"}, {Fc: 90, DB: -5, Q: 5}}

var fixTaps = []float32{0.5, 0.3, 0.1}

func fixProfile(t *testing.T) map[string]any {
	t.Helper()
	doc, err := correct.ProfileWith(map[int][]float32{2: fixTaps, 3: fixTaps}, 48000, fir.DefaultRules())
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

// throughFix is what the speakers' measurement h becomes through the installed profile filter and, with eq, the EQ
// for side.
func throughFix(t *testing.T, h []float64, side string, eq bool) []float64 {
	t.Helper()
	taps := make([]float64, len(fixTaps))
	for i, v := range fixTaps {
		taps[i] = float64(v)
	}
	out := dsp.Convolve(h, taps)[:len(h)]
	if !eq {
		return out
	}
	ch := -1
	if side == "R" {
		ch = -2
	}
	out, _, err := analysis.ApplyEQ(out, 48000, analysis.BandsFor(fixEQ, ch))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func putMeasurement(t *testing.T, dir, id string, ch int, at time.Time, h []float64, c *gateway.MeasureContext) {
	t.Helper()
	m := gateway.Measurement{ID: id, Name: id, Channel: ch, LevelDB: -32, At: at, FS: 48000, H: h, Context: c}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, id+".json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// startValidation stores design positions (the 2026-11-08 seat sweeps at two mic gains, flat filter) and validation
// positions made from them through the fix, as a recording through the unit would measure them.
func startValidation(t *testing.T) *harness {
	t.Helper()
	return startValidationWith(t, nil)
}

// startValidationWith is startValidation with more measurements stored by extra(dir) before the gateway starts.
func startValidationWith(t *testing.T, extra func(dir string)) *harness {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/room-impulse-2026-11-08.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct{ Left, Right []float64 }
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	dir := filepath.Join(root, "m")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 10, 20, 0, 0, 0, time.UTC)
	design := &gateway.MeasureContext{Purpose: "design", Profile: "tweeter_protected_allpass", EQSet: "off", Chain: gateway.ChainFlat, EQ: gateway.EQUnverified, Outputs: []int{2}}
	installed := &gateway.MeasureContext{Purpose: "validation", Profile: "listening room", EQSet: "custom", Bands: fixEQ, Chain: gateway.ChainProfile, EQ: gateway.EQApplied, Tag: "cmp-1"}
	setup := &gateway.MeasureContext{Purpose: "validation", Profile: "listening room", EQSet: "custom", Bands: fixEQ, Chain: gateway.ChainProfileFIR, EQ: gateway.EQUnverified, FilterProfile: "listening room", Outputs: []int{2}}
	for i, gain := range []float64{1, 0.8} {
		for _, s := range []struct {
			name string
			ch   int
			h    []float64
		}{{"L", -1, fx.Left}, {"R", -2, fx.Right}} {
			h := make([]float64, len(s.h))
			for k, v := range s.h {
				h[k] = v * gain
			}
			n := fmt.Sprint(i + 1)
			putMeasurement(t, dir, "d"+s.name+n, s.ch, t0.Add(time.Duration(i)*time.Minute), h, design)
			putMeasurement(t, dir, "v"+s.name+n, s.ch, t0.Add(time.Hour+time.Duration(i)*time.Minute), throughFix(t, h, s.name, true), installed)
			// Through the profile's filter in setup mode, without the EQ (the unit's own path, EQ unverified).
			putMeasurement(t, dir, "s"+s.name+n, s.ch, t0.Add(2*time.Hour+time.Duration(i)*time.Minute), throughFix(t, h, s.name, false), setup)
		}
	}
	// A speaker at 1 m through a flat filter, for the pre-ringing check.
	spk := make([]float64, 16000)
	for k := 144; k < len(spk); k++ {
		x := float64(k - 144)
		spk[k] = math.Exp(-x/20) * math.Cos(x/4)
	}
	putMeasurement(t, dir, "spkL", 2, t0.Add(-time.Hour), spk, design)
	if extra != nil {
		extra(dir)
	}
	fu := newFakeUnit(t)
	fu.profileDoc = fixProfile(t)
	return startWith(t, fu, gateway.Config{DataDir: dir, GroupsPath: filepath.Join(root, "groups.json")})
}

type report struct {
	Profile struct {
		Name    string `json:"name"`
		Applied bool   `json:"applied"`
	} `json:"profile"`
	EQ struct {
		Source string      `json:"source"`
		Bands  []unit.Band `json:"bands"`
	} `json:"eq"`
	Sides []struct {
		Channel   string    `json:"channel"`
		Hz        []float64 `json:"hz"`
		Measured  []float64 `json:"measured"`
		Predicted []float64 `json:"predicted"`
		Before    []float64 `json:"before"`
		Target    []float64 `json:"target"`
		Min, Max  []float64
		Positions []struct {
			ID string    `json:"id"`
			DB []float64 `json:"db"`
		} `json:"positions"`
		Simulated bool `json:"simulated"`
		Bands     []struct {
			Hz          float64  `json:"hz"`
			DeviationDB float64  `json:"deviationDb"`
			ErrorDB     *float64 `json:"errorDb"`
			Pass        bool     `json:"pass"`
		} `json:"bands"`
		Decay struct {
			Before *analysis.DecayResult `json:"before"`
			After  *analysis.DecayResult `json:"after"`
		} `json:"decay"`
		PreRing *struct {
			Source      string  `json:"source"`
			PreEnergyDB float64 `json:"preEnergyDb"`
		} `json:"preRing"`
	} `json:"sides"`
	LR      []map[string]any `json:"lr"`
	Summary []string         `json:"summary"`
	Notes   []string         `json:"notes"`
	Pass    bool             `json:"pass"`
}

func getReport(t *testing.T, h *harness, q string) report {
	t.Helper()
	code, _, b := h.raw("GET", "/api/validate?"+q)
	if code != 200 {
		t.Fatalf("validate %s: %d %s", q, code, b)
	}
	var r report
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func worstError(t *testing.T, r report, below float64) float64 {
	t.Helper()
	worst := 0.0
	for _, s := range r.Sides {
		for _, b := range s.Bands {
			if b.ErrorDB == nil {
				t.Fatalf("%s %v Hz: no prediction", s.Channel, b.Hz)
			}
			if b.Hz < below {
				worst = math.Max(worst, math.Abs(*b.ErrorDB))
			}
		}
	}
	return worst
}

func TestValidationReportPredictsWhatTheFixDoes(t *testing.T) {
	h := startValidation(t)
	r := getReport(t, h, "left=vL1,vL2&right=vR1,vR2&designLeft=dL1,dL2&designRight=dR1,dR2")
	// The profile and the EQ come from the validation measurements' context.
	if r.Profile.Name != "listening room" || !r.Profile.Applied || r.EQ.Source != "context" || len(r.EQ.Bands) != 3 {
		t.Fatalf("profile %+v eq %+v", r.Profile, r.EQ)
	}
	if len(r.Sides) != 2 || r.Sides[0].Channel != "L" || r.Sides[1].Channel != "R" {
		t.Fatalf("sides %+v", r.Sides)
	}
	// Measured through the fix = design ⊛ filter + EQ: the prediction must agree everywhere.
	if w := worstError(t, r, 20000); w > 0.2 {
		t.Errorf("measured and predicted differ by %.2f dB", w)
	}
	for _, s := range r.Sides {
		n := len(s.Hz)
		if n < 200 || len(s.Measured) != n || len(s.Predicted) != n || len(s.Before) != n || len(s.Target) != n || len(s.Min) != n || len(s.Max) != n {
			t.Fatalf("%s: curves of %d/%d/%d/%d points", s.Channel, n, len(s.Measured), len(s.Predicted), len(s.Before))
		}
		if len(s.Positions) != 2 || s.Positions[0].ID != "v"+s.Channel+"1" || len(s.Positions[0].DB) != n {
			t.Fatalf("%s positions %+v", s.Channel, s.Positions)
		}
		if len(s.Bands) != 14 { // 25–500 Hz, the scored range
			t.Fatalf("%s: %d bands", s.Channel, len(s.Bands))
		}
		if s.Decay.Before == nil || s.Decay.After == nil {
			t.Fatalf("%s: decay %+v", s.Channel, s.Decay)
		}
		if s.Simulated {
			t.Errorf("%s: nothing was simulated", s.Channel)
		}
		// The room mode the EQ cuts is lower after than before, relative to each curve's level.
		at := func(c []float64, hz float64) float64 {
			best := 0
			for i, f := range s.Hz {
				if math.Abs(math.Log(f/hz)) < math.Abs(math.Log(s.Hz[best]/hz)) {
					best = i
				}
			}
			return c[best]
		}
		if after, before := at(s.Measured, 40), at(s.Before, 40); after > before-3 {
			t.Errorf("%s: 40 Hz %.1f after, %.1f before: the cut does not show", s.Channel, after, before)
		}
	}
	if len(r.LR) != 14 || len(r.Summary) < 3 || !strings.Contains(strings.Join(r.Summary, " "), "prediction") {
		t.Fatalf("lr %d, summary %q", len(r.LR), r.Summary)
	}

	// A wide tolerance passes; the default one reports per band either way.
	if r := getReport(t, h, "left=vL1,vL2&right=vR1,vR2&tol=20-12500:20"); !r.Pass {
		t.Errorf("±20 dB everywhere still fails: %q", r.Summary)
	}

	// A group of validation positions is the same as naming them.
	if code, out := h.do("PUT", "/api/measure-groups/after", `{"left":["vL1","vL2"],"right":["vR1","vR2"]}`); code != 200 {
		t.Fatalf("group: %d %v", code, out)
	}
	if code, out := h.do("PUT", "/api/measure-groups/before", `{"left":["dL1","dL2"],"right":["dR1","dR2"]}`); code != 200 {
		t.Fatalf("group: %d %v", code, out)
	}
	g := getReport(t, h, "group=after&designGroup=before")
	if w := worstError(t, g, 20000); w > 0.2 || len(g.Sides) != 2 {
		t.Errorf("group report: %.2f dB, %d sides", w, len(g.Sides))
	}
}

func TestValidationReportSimulatesTheEQOnSetupSweeps(t *testing.T) {
	h := startValidation(t)
	// Setup-mode sweeps through the profile's filter: whether the unit ran the EQ is unknown, and here it did not.
	r := getReport(t, h, "left=sL1,sL2&right=sR1,sR2&designLeft=dL1,dL2&designRight=dR1,dR2")
	if w := worstError(t, r, 125); w < 2 {
		t.Errorf("without the EQ the bass should miss the prediction, worst %.2f dB", w)
	}
	if !strings.Contains(strings.Join(r.Notes, " "), "unverified") {
		t.Errorf("notes do not say the EQ is unverified: %q", r.Notes)
	}
	r = getReport(t, h, "left=sL1,sL2&right=sR1,sR2&designLeft=dL1,dL2&designRight=dR1,dR2&simulateEq=true")
	if w := worstError(t, r, 20000); w > 0.2 {
		t.Errorf("with the EQ simulated the prediction should hold, worst %.2f dB", w)
	}
	for _, s := range r.Sides {
		if !s.Simulated {
			t.Errorf("%s: not marked simulated", s.Channel)
		}
	}
	if !strings.Contains(strings.Join(r.Summary, " "), "simulated") {
		t.Errorf("summary does not say simulated: %q", r.Summary)
	}
}

func TestValidationReportChecksTheCorrectedSpeakerForPreRinging(t *testing.T) {
	h := startValidation(t)
	r := getReport(t, h, "left=vL1&speakerLeft=spkL")
	if len(r.Sides) != 1 || r.Sides[0].PreRing == nil || r.Sides[0].PreRing.Source != "predicted" {
		t.Fatalf("pre-ringing %+v", r.Sides)
	}
	if !strings.Contains(strings.Join(r.Notes, " "), "design") { // no design measurements: no prediction, said so
		t.Errorf("notes %q", r.Notes)
	}
}

func TestValidationReportNotesAProfileFromContextItCannotRead(t *testing.T) {
	dir := t.TempDir()
	h2 := make([]float64, 4800)
	h2[100] = 1
	putMeasurement(t, dir, "gone1", -1, time.Now(), h2, &gateway.MeasureContext{Purpose: "validation", Profile: "deleted since", Chain: gateway.ChainProfile, EQ: gateway.EQApplied})
	h := startWith(t, newFakeUnit(t), gateway.Config{DataDir: dir})
	r := getReport(t, h, "left=gone1")
	if r.Profile.Applied || !strings.Contains(strings.Join(r.Notes, " "), "could not be read") {
		t.Fatalf("profile %+v notes %q", r.Profile, r.Notes)
	}
}

func TestValidationReportRefusesBadRequests(t *testing.T) {
	h := startValidation(t)
	for q, want := range map[string]int{
		"":                                      400,
		"left=nope":                             404,
		"group=after&left=vL1":                  400,
		"group=nobody":                          404,
		"left=vL1&tol=30-20:3":                  400,
		"left=vL1&eq=no-such-set":               404,
		"left=vL1&profile=no-such-profile":      404,
		"left=vL1&designGroup=x&designLeft=dL1": 400,
		"left=vL1&smooth=3":                     400,
		"left=vL1&preRingLimitDb=0":             400,
		"left=vL1&frobnicate=1":                 400,
	} {
		if code, _, b := h.raw("GET", "/api/validate?"+q); code != want {
			t.Errorf("%q: %d %s, want %d", q, code, b, want)
		}
	}
}
