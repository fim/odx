package gateway_test

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/fim/odx/internal/roomeq"
)

// scoredReport is the part of the report about what is scored and against which target.
type scoredReport struct {
	Target struct {
		ID       string  `json:"id"`
		Name     string  `json:"name"`
		Set      string  `json:"set"`
		Inferred bool    `json:"inferred"`
		RefLowHz float64 `json:"refLowHz"`
	} `json:"target"`
	Tolerances     []map[string]float64 `json:"tolerances"`
	FullTolerances []map[string]float64 `json:"fullTolerances"`
	Sides          []struct {
		Channel  string    `json:"channel"`
		Hz       []float64 `json:"hz"`
		Target   []float64 `json:"target"`
		Pass     bool      `json:"pass"`
		FullPass bool      `json:"fullPass"`
		Bands    []struct {
			Hz, TargetDB, ToleranceDB float64
		} `json:"bands"`
		FullBands []struct {
			Hz, TargetDB, ToleranceDB float64
		} `json:"fullBands"`
	} `json:"sides"`
	LR      []map[string]any `json:"lr"`
	Summary []string         `json:"summary"`
	Notes   []string         `json:"notes"`
}

func getScored(t *testing.T, h *harness, q string) scoredReport {
	t.Helper()
	code, _, b := h.raw("GET", "/api/validate?"+q)
	if code != 200 {
		t.Fatalf("validate %s: %d %s", q, code, b)
	}
	var r scoredReport
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

// at is c at the grid point nearest hz.
func at(hz, c []float64, f float64) float64 {
	best := 0
	for i, x := range hz {
		if math.Abs(math.Log(x/f)) < math.Abs(math.Log(hz[best]/f)) {
			best = i
		}
	}
	return c[best]
}

// The verdict scores the range the room EQ changes, 25–500 Hz at ±3 dB, and says so; the full range 20 Hz–20 kHz is
// reported beside it with its own looser tolerance and does not decide the verdict. The old tol key still sets the
// scored range, fullTol the full one.
func TestValidationReportScoresTheRoomEQsRangeAndShowsTheFullRange(t *testing.T) {
	h := startValidation(t)
	r := getScored(t, h, "left=vL1,vL2&right=vR1,vR2")
	for _, s := range r.Sides {
		if len(s.Bands) != 14 || s.Bands[0].Hz != 25 || s.Bands[13].Hz != 500 || s.Bands[0].ToleranceDB != 3 {
			t.Fatalf("%s scored bands %+v", s.Channel, s.Bands)
		}
		if len(s.FullBands) != 30 || s.FullBands[29].Hz != 20000 || s.FullBands[20].ToleranceDB != 4 {
			t.Fatalf("%s full bands %+v", s.Channel, s.FullBands)
		}
	}
	if len(r.Tolerances) != 1 || len(r.FullTolerances) != 3 || len(r.LR) != 14 {
		t.Fatalf("tolerances %v full %v lr %d", r.Tolerances, r.FullTolerances, len(r.LR))
	}
	text := strings.Join(r.Summary, "\n")
	if !strings.Contains(r.Summary[0], "25–500 Hz") || !strings.Contains(r.Summary[0], "±3 dB") {
		t.Errorf("the verdict does not name its range: %q", r.Summary[0])
	}
	if !strings.Contains(text, "full range 20 Hz–20 kHz (not what the room EQ changes)") {
		t.Errorf("no full-range line:\n%s", text)
	}
	// The old key: the old ranges, scored.
	old := getScored(t, h, "left=vL1&tol=30-200:3,200-10000:2&fullTol=20-20000:5")
	if len(old.Sides[0].Bands) != 26 || len(old.Sides[0].FullBands) != 30 || old.Sides[0].FullBands[0].ToleranceDB != 5 {
		t.Fatalf("tol/fullTol: %d bands, %+v", len(old.Sides[0].Bands), old.Sides[0].FullBands)
	}
	if code, _, b := h.raw("GET", "/api/validate?left=vL1&fullTol=1-2:3"); code != 400 {
		t.Errorf("a bad fullTol: %d %s", code, b)
	}
}

// The target is the curve the EQ was designed to: a preset by id (the same function the designer and Tune's target
// matching use, aligned the same way: 0 dB over the 300–600 Hz reference band, as the measured curve is), or the
// target an EQ set records (or its name implies), not only the parametric default.
func TestValidationReportChecksAgainstAPresetTarget(t *testing.T) {
	h := startValidation(t)
	def := getScored(t, h, "left=vL1")
	if def.Target.ID != "default" || def.Target.Name != "Default room gain" {
		t.Fatalf("default target %+v", def.Target)
	}
	r := getScored(t, h, "left=vL1&target=harman2013")
	if r.Target.ID != "harman2013" || !strings.HasPrefix(r.Target.Name, "Harman") {
		t.Fatalf("target %+v", r.Target)
	}
	p, _ := roomeq.WithPreset(roomeq.Defaults(), "harman2013")
	s := r.Sides[0]
	for _, f := range []float64{30, 63, 1000, 5000, 16000} {
		if got, want := at(s.Hz, s.Target, f), roomeq.Target(p, f); math.Abs(got-want) > 0.1 { // the nearest 1/24-octave point, on a slope
			t.Errorf("target at %g Hz = %.2f, want %.2f", f, got, want)
		}
	}
	// Harman's bass shelf and treble slope, against the default's flat treble.
	if at(s.Hz, s.Target, 30) < 5 || at(s.Hz, s.Target, 16000) > -1.5 || at(def.Sides[0].Hz, def.Sides[0].Target, 16000) != 0 {
		t.Errorf("harman 30 Hz %.1f, 16 kHz %.1f; default 16 kHz %.1f", at(s.Hz, s.Target, 30), at(s.Hz, s.Target, 16000), at(def.Sides[0].Hz, def.Sides[0].Target, 16000))
	}
	// The bands are read against that curve too.
	for _, b := range s.FullBands {
		if b.Hz == 40 && math.Abs(b.TargetDB-roomeq.Target(p, 40)) > 0.3 {
			t.Errorf("40 Hz band target %.2f, curve %.2f", b.TargetDB, roomeq.Target(p, 40))
		}
	}

	// An EQ set's recorded target.
	if code, out := h.do("PUT", "/api/peq/sets/evening", `{"bands":[],"target":{"id":"bk1974"}}`); code != 200 {
		t.Fatalf("save: %d %v", code, out)
	}
	r = getScored(t, h, "left=vL1&targetSet=evening")
	if r.Target.ID != "bk1974" || r.Target.Set != "evening" || r.Target.Inferred {
		t.Fatalf("set target %+v", r.Target)
	}
	// One an older set's name implies, said to be inferred.
	h.do("PUT", "/api/peq/sets/target%20Harman%202026-11-01%2020:00", `{"bands":[]}`)
	r = getScored(t, h, "left=vL1&targetSet=target%20Harman%202026-11-01%2020:00")
	if r.Target.ID != "harman2013" || !r.Target.Inferred || !strings.Contains(strings.Join(r.Notes, " "), "name") {
		t.Fatalf("inferred target %+v notes %q", r.Target, r.Notes)
	}
	// A set that says nothing: the default target, and a note saying so.
	h.do("PUT", "/api/peq/sets/plain", `{"bands":[]}`)
	r = getScored(t, h, "left=vL1&targetSet=plain")
	if r.Target.ID != "default" || !strings.Contains(strings.Join(r.Notes, " "), "plain") {
		t.Fatalf("plain set target %+v notes %q", r.Target, r.Notes)
	}

	for q, want := range map[string]int{
		"left=vL1&target=nope":                         400,
		"left=vL1&target=harman2013&roomGainDb=4":      400,
		"left=vL1&target=flat&kneeHz=80":               400,
		"left=vL1&target=harman2013&targetSet=evening": 400,
		"left=vL1&targetSet=no-such-set":               404,
	} {
		if code, _, b := h.raw("GET", "/api/validate?"+q); code != want {
			t.Errorf("%q: %d %s, want %d", q, code, b, want)
		}
	}
	// The default's parameters still apply to it.
	if r := getScored(t, h, "left=vL1&target=default&roomGainDb=6"); math.Abs(at(r.Sides[0].Hz, r.Sides[0].Target, 30)-6) > 0.01 {
		t.Errorf("default with room gain 6: %.2f at 30 Hz", at(r.Sides[0].Hz, r.Sides[0].Target, 30))
	}
}
