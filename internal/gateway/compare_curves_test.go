package gateway_test

import (
	"math"
	"net/http"
	"strings"
	"testing"
)

// curveAt reads a contender's curve (kind "atSeat" or "filter", side "left", "right" or "both") at the grid point
// nearest f.
func curveAt(t *testing.T, curves map[string]any, i int, kind, side string, f float64) float64 {
	t.Helper()
	hz := curves["hz"].([]any)
	best := 0
	for k, x := range hz {
		if math.Abs(math.Log(x.(float64)/f)) < math.Abs(math.Log(hz[best].(float64)/f)) {
			best = k
		}
	}
	c := curves["contenders"].([]any)[i].(map[string]any)
	return c[kind].(map[string]any)[side].([]any)[best].(float64)
}

func curveLabels(curves map[string]any) []string {
	var out []string
	for _, c := range curves["contenders"].([]any) {
		out = append(out, c.(map[string]any)["label"].(string))
	}
	return out
}

func nearly(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if math.Abs(got-want) > tol {
		t.Fatalf("%s = %.3f, want %.3f ± %g", what, got, want, tol)
	}
}

// The preview carries each contender's predicted curves, level-matched: flat against +3 dB broadband, once matched,
// sound the same, and the bass set's +6 dB at 50 Hz stands 6 dB above its mids.
func TestComparePreviewCarriesLevelMatchedCurves(t *testing.T) {
	h := startCompare(t)
	code, out := h.do("POST", "/api/compare/preview", flatLoud)
	if code != 200 {
		t.Fatalf("preview: %d %v", code, out)
	}
	if out["seat"].(map[string]any)["left"] != "seat-L" || len(out["offsetDb"].([]any)) != 2 {
		t.Fatalf("the preview lost its fields: %v", out)
	}
	cv := out["curves"].(map[string]any)
	if got := strings.Join(curveLabels(cv), ","); got != "A,B" {
		t.Fatalf("labels %s", got)
	}
	if b := cv["contenders"].([]any)[1].(map[string]any); b["name"] != "loud@off" || math.Abs(b["offsetDb"].(float64)+3) > 1e-3 {
		t.Fatalf("B %v", b["name"])
	}
	nearly(t, "loud's filter alone, matched, at 1 kHz", curveAt(t, cv, 1, "filter", "both", 1000), 0, 0.02)
	nearly(t, "B − A at the seat, 1 kHz", curveAt(t, cv, 1, "atSeat", "both", 1000)-curveAt(t, cv, 0, "atSeat", "both", 1000), 0, 0.02)

	_, out = h.do("POST", "/api/compare/preview", `{"contenders":[{"profile":"flat","eq":"off"},{"profile":"flat","eq":"bass"}]}`)
	cv = out["curves"].(map[string]any)
	d := func(f float64) float64 {
		return curveAt(t, cv, 1, "atSeat", "both", f) - curveAt(t, cv, 0, "atSeat", "both", f)
	}
	nearly(t, "bass set: 50 Hz over 1 kHz", d(50)-d(1000), 6, 0.3)
}

// A labelled comparison's curves can be read any time, from its own seat, contenders, offsets and trims.
func TestCompareCurvesOfALabelledComparison(t *testing.T) {
	h := startCompare(t)
	id := create(t, h, flatLoud)
	if code, out := h.do("POST", "/api/compare/"+id+"/trim", `{"label":"B","db":1.5}`); code != 200 {
		t.Fatalf("trim: %d %v", code, out)
	}
	code, cv := h.do("GET", "/api/compare/"+id+"/curves", "")
	if code != 200 {
		t.Fatalf("curves: %d %v", code, cv)
	}
	if got := strings.Join(curveLabels(cv), ","); got != "A,B" {
		t.Fatalf("labels %s", got)
	}
	b := cv["contenders"].([]any)[1].(map[string]any)
	nearly(t, "B's offset, predicted and trimmed", b["offsetDb"].(float64), -1.5, 1e-3)
	nearly(t, "B − A at 1 kHz is the trim", curveAt(t, cv, 1, "atSeat", "both", 1000)-curveAt(t, cv, 0, "atSeat", "both", 1000), 1.5, 0.02)
	if code, _ := h.do("GET", "/api/compare/nope/curves", ""); code != http.StatusNotFound {
		t.Fatalf("unknown comparison: %d", code)
	}
}

// A blind or ABX test's curves would tell which is which: refused until it has ended, then given under its labels.
func TestCompareCurvesOfABlindTestWaitForTheReveal(t *testing.T) {
	h := startCompare(t)
	id := create(t, h, `{"mode":"blind","contenders":[{"profile":"flat","eq":"off"},{"profile":"loud","eq":"off"}]}`)
	if code, out := h.do("GET", "/api/compare/"+id+"/curves", ""); code != http.StatusConflict {
		t.Fatalf("curves during a blind test: %d %v", code, out)
	}
	_, view := h.do("POST", "/api/compare/"+id+"/end", `{}`)
	code, cv := h.do("GET", "/api/compare/"+id+"/curves", "")
	if code != 200 {
		t.Fatalf("curves after the reveal: %d %v", code, cv)
	}
	if got := strings.Join(curveLabels(cv), ","); got != "1,2" {
		t.Fatalf("labels %s", got)
	}
	for i, l := range labels(view) {
		c := cv["contenders"].([]any)[i].(map[string]any)
		if c["name"] != l["name"] || math.Abs(c["offsetDb"].(float64)-l["offsetDb"].(float64)) > 1e-9 {
			t.Fatalf("label %v: curves for %v (%v)", l["label"], c["name"], c["offsetDb"])
		}
	}

	abx := create(t, h, `{"mode":"abx","trials":5,"contenders":[{"profile":"flat","eq":"off"},{"profile":"loud","eq":"off"}]}`)
	if code, _ := h.do("GET", "/api/compare/"+abx+"/curves", ""); code != http.StatusConflict {
		t.Fatalf("curves during ABX: %d", code)
	}
	h.do("POST", "/api/compare/"+abx+"/end", `{}`)
	_, cv = h.do("GET", "/api/compare/"+abx+"/curves", "")
	if got := strings.Join(curveLabels(cv), ","); got != "A,B" {
		t.Fatalf("ABX labels (X aside) %s", got)
	}
}

// A contender "as stored" is drawn with the bands the comparison played for it (the variant's bands when it first
// switched to it), not whatever the unit holds now.
func TestCompareCurvesUseTheBandsTheComparisonPlayed(t *testing.T) {
	h := startCompare(t)
	h.unit.setUnitPEQ(map[string]any{"Fc": 100.0, "dB": -2.0, "Q": 1.0})
	id := create(t, h, `{"contenders":[{"profile":"flat"},{"profile":"flat","eq":"off"}]}`)
	sel(t, h, id, "A")
	sel(t, h, id, "B")
	h.unit.setUnitPEQ(map[string]any{"Fc": 1000.0, "dB": 6.0, "Q": 1.0}) // the unit moved on
	code, cv := h.do("GET", "/api/compare/"+id+"/curves", "")
	if code != 200 {
		t.Fatalf("curves: %d %v", code, cv)
	}
	off := cv["contenders"].([]any)[0].(map[string]any)["offsetDb"].(float64)
	if a := curveAt(t, cv, 0, "filter", "both", 100) - off; !(a < -1.5) {
		t.Fatalf("A at 100 Hz: %.2f dB, want the stored −2 dB cut", a)
	}
	nearly(t, "A at 1 kHz", curveAt(t, cv, 0, "filter", "both", 1000)-off, 0, 0.2)
}

// What a stored comparison was made from can be gone since: the reply says what.
func TestCompareCurvesSayWhatIsGone(t *testing.T) {
	h := startCompare(t)
	id := create(t, h, `{"contenders":[{"profile":"flat","eq":"off"},{"profile":"flat","eq":"bass"}]}`)
	// A set the comparison in progress plays cannot be deleted; once it has ended it can.
	if code, out := h.do("POST", "/api/compare/"+id+"/end", `{}`); code != 200 {
		t.Fatalf("end: %d %v", code, out)
	}
	if code, out := h.do("DELETE", "/api/peq/sets/bass", ""); code != 200 {
		t.Fatalf("delete set: %d %v", code, out)
	}
	code, out := h.do("GET", "/api/compare/"+id+"/curves", "")
	if code != http.StatusNotFound || !strings.Contains(out["error"].(string), "bass") {
		t.Fatalf("set gone: %d %v", code, out)
	}
	id = create(t, h, flatLoud)
	if code, out := h.do("DELETE", "/api/measure/seat-R", ""); code != 200 {
		t.Fatalf("delete measurement: %d %v", code, out)
	}
	code, out = h.do("GET", "/api/compare/"+id+"/curves", "")
	if code != http.StatusNotFound || !strings.Contains(out["error"].(string), "seat-R") {
		t.Fatalf("seat measurement gone: %d %v", code, out)
	}
}
