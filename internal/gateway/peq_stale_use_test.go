package gateway_test

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
)

// staleAfterSwitch leaves the snapshot's bands stale: the read after a switch to profile fails, so the snapshot
// holds profile's name and the bands of whatever was active before.
func staleAfterSwitch(t *testing.T, h *harness, profile string) {
	t.Helper()
	setFake(h, func(f *fakeUnit) { f.failPEQRead = true })
	if code, out := h.do("POST", "/api/profile", `{"name":"`+profile+`","bypass":false}`); code != 200 {
		t.Fatalf("profile: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Profile == profile && s.PEQStale })
}

func wantStaleRefusal(t *testing.T, what string, code int, out map[string]any) {
	t.Helper()
	msg, _ := out["error"].(string)
	if code != http.StatusConflict || !strings.Contains(msg, "could not be read after the last profile switch") || !strings.Contains(msg, "switch profile again or reconnect") {
		t.Fatalf("%s while the unit's EQ is stale: %d %v, want 409 and what to do", what, code, out)
	}
}

// The finding: clients are told not to use the snapshot's bands while they are stale (peqStale), and the gateway
// used them itself. A measurement taken then recorded the previous profile's bands as what played.
func TestAMeasurementTakenWhileTheBandsAreStaleRecordsTheEQAsUnknown(t *testing.T) {
	h, _ := startMeasuring(t, t.TempDir())
	selectProfile(t, h, "listening room", false)
	if code, out := h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2}]}`); code != 200 {
		t.Fatalf("put: %d %v", code, out)
	}
	staleAfterSwitch(t, h, "tweeter_protected_allpass")
	h.do("POST", "/api/setup", `{"on":true}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == "setup" && s.PEQStale })
	code, m := h.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-32,"name":"left"}`)
	if code != 200 {
		t.Fatalf("sweep: %d %v", code, m)
	}
	_, one := h.do("GET", "/api/measure/"+m["id"].(string), "")
	c, _ := one["context"].(map[string]any)
	if c == nil {
		t.Fatalf("no context: %v", one)
	}
	if bands, has := c["bands"]; has {
		t.Fatalf("the context records bands that were not read from this profile: %v", bands)
	}
	if c["eqSet"] != "unknown" || c["profile"] != "tweeter_protected_allpass" {
		t.Fatalf("context %v, want eqSet unknown on the profile that plays", c)
	}

	// Once the bands are read again, a measurement records them as before.
	setFake(h, func(f *fakeUnit) { f.failPEQRead = false })
	if code, out := h.do("PUT", "/api/peq", `{"bands":[]}`); code != 200 {
		t.Fatalf("put: %d %v", code, out)
	}
	_, m = h.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-32,"name":"left"}`)
	_, one = h.do("GET", "/api/measure/"+m["id"].(string), "")
	if c, _ := one["context"].(map[string]any); c["eqSet"] != "off" {
		t.Fatalf("context once the bands are read: %v", c)
	}
}

// A report on "the unit's EQ" computed its prediction from the stale bands.
func TestAReportOnTheUnitsEQIsRefusedWhileItIsStale(t *testing.T) {
	h := startValidation(t)
	q := "left=vL1,vL2&right=vR1,vR2&designLeft=dL1,dL2&designRight=dR1,dR2"
	if code, _, b := h.raw("GET", "/api/validate?"+q+"&eq=unit"); code != 200 {
		t.Fatalf("eq=unit with the bands read: %d %s", code, b)
	}
	staleAfterSwitch(t, h, "tweeter_protected_allpass")
	code, out := h.do("GET", "/api/validate?"+q+"&eq=unit", "")
	wantStaleRefusal(t, "a report with eq=unit", code, out)
	// The measurements' own EQ and a named set need nothing of the unit: they still report.
	if code, _, b := h.raw("GET", "/api/validate?"+q); code != 200 {
		t.Fatalf("eq=context while stale: %d %s", code, b)
	}
	if code, _, b := h.raw("GET", "/api/validate?"+q+"&eq=off"); code != 200 {
		t.Fatalf("eq=off while stale: %d %s", code, b)
	}
}

// eq=context falls back on the unit's EQ when the measurements carry none: refused the same way. And a measurement
// whose context says the EQ was unknown carries none.
func TestAReportThatFallsBackOnTheUnitsEQIsRefusedWhileItIsStale(t *testing.T) {
	h := startValidationWith(t, func(dir string) {
		b, err := os.ReadFile("../../fixtures/room-impulse-2026-11-08.json")
		if err != nil {
			t.Fatal(err)
		}
		var fx struct{ Left, Right []float64 }
		if err := json.Unmarshal(b, &fx); err != nil {
			t.Fatal(err)
		}
		at := time.Date(2026, 11, 11, 20, 0, 0, 0, time.UTC)
		unknown := &gateway.MeasureContext{Purpose: "validation", Profile: "listening room", EQSet: gateway.EQSetUnknown, Chain: gateway.ChainProfile, EQ: gateway.EQApplied}
		putMeasurement(t, dir, "uL", -1, at, fx.Left, unknown)
		putMeasurement(t, dir, "uR", -2, at, fx.Right, unknown)
		putMeasurement(t, dir, "nL", -1, at.Add(time.Minute), fx.Left, nil)
		putMeasurement(t, dir, "nR", -2, at.Add(time.Minute), fx.Right, nil)
	})
	for _, q := range []string{"left=uL&right=uR", "left=nL&right=nR"} {
		r := getReport(t, h, q) // the bands are read: the unit's EQ now, and the report says so
		said := false
		for _, n := range r.Notes {
			said = said || strings.Contains(n, "the report uses the unit's EQ now")
		}
		if !said {
			t.Fatalf("%s: the report does not say it used the unit's EQ: %v", q, r.Notes)
		}
	}
	// A design measurement whose EQ is unknown cannot have that EQ taken out: no prediction is made from it.
	code, out := h.do("GET", "/api/validate?left=vL1&right=vR1&designLeft=uL&designRight=uR", "")
	if msg, _ := out["error"].(string); code != http.StatusConflict || !strings.Contains(msg, "uL") || !strings.Contains(msg, "could not be read") {
		t.Fatalf("a prediction from a design measurement with unknown EQ: %d %v", code, out)
	}

	staleAfterSwitch(t, h, "tweeter_protected_allpass")
	for _, q := range []string{"left=uL&right=uR", "left=nL&right=nR"} {
		code, out := h.do("GET", "/api/validate?"+q, "")
		wantStaleRefusal(t, "a report that falls back on the unit's EQ ("+q+")", code, out)
	}
}

// A comparison's contender "as stored" on the active profile plays, and is predicted from, the unit's own bands.
func TestAComparisonOfTheActiveProfileAsStoredIsRefusedWhileItsBandsAreStale(t *testing.T) {
	h := startCompare(t)
	asStored := `{"contenders":[{"profile":"flat"},{"profile":"loud","eq":"off"}]}`
	selectProfile(t, h, "loud", false)
	if code, out := h.do("PUT", "/api/peq", `{"bands":[{"Fc":80,"dB":-9,"Q":1}]}`); code != 200 {
		t.Fatalf("put: %d %v", code, out)
	}
	staleAfterSwitch(t, h, "flat") // the snapshot: profile flat, loud's bands
	code, out := h.do("POST", "/api/compare/preview", asStored)
	wantStaleRefusal(t, "a preview", code, out)
	code, out = h.do("POST", "/api/compare", asStored)
	wantStaleRefusal(t, "a comparison", code, out)
	if _, st := h.do("GET", "/api/state", ""); st["compare"] != nil {
		t.Fatalf("a comparison was started: %v", st["compare"])
	}
	// Contenders that name their EQ need nothing of the unit's.
	if code, out := h.do("POST", "/api/compare/preview", flatLoud); code != 200 {
		t.Fatalf("a preview with every EQ named, while stale: %d %v", code, out)
	}
}
