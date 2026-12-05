package gateway_test

import (
	"math"
	"net/http"
	"testing"
)

// POST /api/compare/preview predicts the level offsets before a comparison starts, so the page can show them (and
// the seat sweeps they come from) up front. It changes nothing.
func TestComparePreviewPredictsWithoutStarting(t *testing.T) {
	h := startCompare(t)
	code, out := h.do("POST", "/api/compare/preview", flatLoud)
	if code != 200 {
		t.Fatalf("preview: %d %v", code, out)
	}
	seat := out["seat"].(map[string]any)
	if seat["left"] != "seat-L" || seat["right"] != "seat-R" {
		t.Fatalf("seat %v", seat)
	}
	off := out["offsetDb"].([]any)
	if len(off) != 2 || off[0] != 0.0 || math.Abs(off[1].(float64)+3) > 1e-4 {
		t.Fatalf("offsets %v", off)
	}
	if _, st := h.do("GET", "/api/state", ""); st["compare"] != nil {
		t.Fatalf("a preview started a comparison: %v", st["compare"])
	}
	if n := len(h.unit.calls("FilterManager.switchToFilter")); n != 0 {
		t.Fatalf("a preview switched profiles %d times", n)
	}
	// A named seat is used as given.
	_, out = h.do("POST", "/api/compare/preview", `{"contenders":[{"profile":"flat","eq":"off"},{"profile":"loud","eq":"off"}],"seat":{"left":"seat-old-L","right":"seat-old-R"}}`)
	if out["seat"].(map[string]any)["left"] != "seat-old-L" {
		t.Fatalf("named seat %v", out)
	}
}

func TestComparePreviewRefusesWhatCreateRefuses(t *testing.T) {
	h := startCompare(t)
	if code, _ := h.do("POST", "/api/compare/preview", `{"contenders":[{"profile":"flat"}]}`); code != http.StatusBadRequest {
		t.Fatalf("one contender: %d", code)
	}
	if code, _ := h.do("POST", "/api/compare/preview", `{"contenders":[{"profile":"flat","eq":"off"},{"profile":"nope","eq":"off"}]}`); code != http.StatusNotFound {
		t.Fatalf("unknown profile: %d", code)
	}
	// While a comparison runs, a preview could hint at what plays: refused.
	create(t, h, `{"mode":"blind","contenders":[{"profile":"flat","eq":"off"},{"profile":"loud","eq":"off"}]}`)
	if code, _ := h.do("POST", "/api/compare/preview", flatLoud); code != http.StatusConflict {
		t.Fatalf("preview during a comparison: %d", code)
	}
}
