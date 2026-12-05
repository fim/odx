package gateway_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/gateway"
)

// A measurement of both speakers together (channel analysis.Both, stored by a live measurement of music with both
// playing): what can show it does, labelled as both; what needs one side refuses it and says why.

// startWithBoth is startValidation with two positions of both speakers together through the fix (vB1, vB2: each
// side through its own EQ, heard together) and one through the fix without the EQ's one-sided bands mattering
// (vC1: taken with only bands for both sides).
func startWithBoth(t *testing.T) *harness {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/room-impulse-2026-11-08.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct{ Left, Right []float64 }
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	return startValidationWith(t, func(dir string) {
		t0 := time.Date(2026, 11, 10, 22, 0, 0, 0, time.UTC)
		installed := &gateway.MeasureContext{Purpose: "validation", Subject: "seat", Profile: "listening room", EQSet: "custom", Bands: fixEQ,
			Chain: gateway.ChainProfile, EQ: gateway.EQApplied, Tag: "live:s1"}
		for i, gain := range []float64{1, 0.8} {
			l, r := throughFix(t, fx.Left, "L", true), throughFix(t, fx.Right, "R", true)
			h := make([]float64, min(len(l), len(r)))
			for k := range h {
				h[k] = gain * 0.5 * (l[k] + r[k])
			}
			id := []string{"vB1", "vB2"}[i]
			putBoth(t, dir, id, t0.Add(time.Duration(i)*time.Minute), h, installed)
		}
	})
}

func putBoth(t *testing.T, dir, id string, at time.Time, h []float64, c *gateway.MeasureContext) {
	t.Helper()
	m := gateway.Measurement{ID: id, Name: id + " Both", Channel: analysis.Both, Origin: gateway.OriginLive, Method: gateway.MethodTransferFunction,
		At: at, FS: 48000, H: h, Context: c, Live: &gateway.LiveInfo{Session: "s1", State: "x", Inputs: 2, UsableFromHz: 22, UsableToHz: 16000}}
	b, _ := json.Marshal(m)
	if err := os.WriteFile(filepath.Join(dir, id+".json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestABothMeasurementLoadsAndListsAsItself(t *testing.T) {
	h := startWithBoth(t)
	_, m := h.do("GET", "/api/measure/vB1?h=0", "")
	if m["channel"] != -3.0 || m["origin"] != "live" || dig(m, "live", "usableFromHz") != 22.0 || len(m["response"].([]any)) == 0 {
		t.Fatalf("both: channel %v origin %v live %v", m["channel"], m["origin"], m["live"])
	}
	if code, _, b := h.raw("GET", "/api/measure/vB1/wav"); code != 200 || len(b) < 1000 {
		t.Fatalf("wav: %d, %d bytes", code, len(b))
	}
	if code, out := h.do("GET", "/api/measure/vB1/response", ""); code != 200 {
		t.Fatalf("response: %d %v", code, out)
	}
}

func TestValidateScoresBothSpeakersTogether(t *testing.T) {
	h := startWithBoth(t)
	r := getReport(t, h, "both=vB1,vB2")
	if len(r.Sides) != 1 || r.Sides[0].Channel != "LR" {
		t.Fatalf("sides %+v", r.Sides)
	}
	s := r.Sides[0]
	if len(s.Positions) != 2 || len(s.Bands) == 0 || s.Predicted != nil || s.Before != nil || r.LR != nil {
		t.Fatalf("both side: %d positions, %d bands, predicted %v, lr %v", len(s.Positions), len(s.Bands), s.Predicted != nil, r.LR)
	}
	if !strings.Contains(strings.Join(r.Summary, " "), "Both speakers") {
		t.Fatalf("summary %q", r.Summary)
	}
	_, raw := h.do("GET", "/api/validate?both=vB1,vB2", "")
	if got := dig(raw, "validation", "both").([]any); len(got) != 2 || got[0] != "vB1" {
		t.Fatalf("validation %v", raw["validation"])
	}
	// The roll-off: no 1 m speaker sweep, and the seat's EQ has one-sided bands that cannot be taken out of both.
	if !slices.ContainsFunc(r.Notes, func(n string) bool { return strings.Contains(n, "vB1") && strings.Contains(n, "one side only") }) {
		t.Fatalf("notes %q", r.Notes)
	}

	// Beside the sides: left, right and both; left against right stays the two sides; a design measurement predicts
	// each side and never the two together.
	r = getReport(t, h, "left=vL1&right=vR1&both=vB1&designLeft=dL1&designRight=dR1")
	var chans []string
	for _, s := range r.Sides {
		chans = append(chans, s.Channel)
	}
	if strings.Join(chans, ",") != "L,R,LR" || r.LR == nil || r.Sides[0].Predicted == nil || r.Sides[2].Predicted != nil {
		t.Fatalf("sides %v, lr %v, predicted L %v LR %v", chans, r.LR != nil, r.Sides[0].Predicted != nil, r.Sides[2].Predicted != nil)
	}
	if !slices.ContainsFunc(r.Notes, func(n string) bool { return strings.Contains(n, "Both") && strings.Contains(n, "prediction") }) {
		t.Fatalf("notes %q", r.Notes)
	}
	// Left alone with both: no left-against-right.
	if r := getReport(t, h, "left=vL1&both=vB1"); len(r.Sides) != 2 || r.LR != nil {
		t.Fatalf("left and both: %d sides, lr %v", len(r.Sides), r.LR)
	}
}

// A live measurement reads only where the music did: the report says so when that starts above the scored range,
// as a side's bass with both speakers playing does (mono in the music).
func TestValidateSaysWhereALiveMeasurementRead(t *testing.T) {
	h := startValidationWith(t, func(dir string) {
		h := make([]float64, 16384)
		h[144] = 1
		c := &gateway.MeasureContext{Purpose: "validation", Subject: "seat", Chain: gateway.ChainProfile, EQ: gateway.EQApplied, EQSet: "off"}
		putBoth(t, dir, "vB9", time.Date(2026, 11, 10, 23, 0, 0, 0, time.UTC), h, c)
		m := gateway.Measurement{ID: "vL9", Name: "vL9", Channel: -1, Origin: gateway.OriginLive, At: time.Date(2026, 11, 10, 23, 0, 0, 0, time.UTC),
			FS: 48000, H: h, Context: c, Live: &gateway.LiveInfo{Inputs: 2, UsableFromHz: 160, UsableToHz: 12000}}
		b, _ := json.Marshal(m)
		if err := os.WriteFile(filepath.Join(dir, "vL9.json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	})
	r := getReport(t, h, "left=vL9&both=vB9&rollOff=off")
	read := func(id string) bool {
		return slices.ContainsFunc(r.Notes, func(n string) bool { return strings.Contains(n, id) && strings.Contains(n, "read only from") })
	}
	if !read("vL9") || read("vB9") {
		t.Fatalf("notes %q", r.Notes)
	}
}

func TestPerSideValidateRefusesBothSpeakersTogether(t *testing.T) {
	h := startWithBoth(t)
	for q, want := range map[string]string{
		"left=vB1":                "both speakers together",
		"right=vL1,vB2":           "both speakers together",
		"left=vL1&designLeft=vB1": "both speakers together",
		"both=vL1":                "left side",
		"both=vR1":                "right side",
		"both=spkL":               "left side",
		"both=nope":               "no measurement",
		"left=vL1&both=vB1,vB1,vB1&designRight=vB2": "both speakers together",
	} {
		code, out := h.do("GET", "/api/validate?"+q, "")
		if code < 400 || !strings.Contains(out["error"].(string), want) {
			t.Errorf("%s: %d %v, want an error saying %q", q, code, out["error"], want)
		}
	}
}

func TestGroupsAndRoomEQRefuseBothSpeakersTogether(t *testing.T) {
	h := startWithBoth(t)
	for _, body := range []string{`{"left":["vB1"]}`, `{"right":["vR1","vB1"]}`} {
		code, out := h.do("PUT", "/api/measure-groups/x", body)
		if code != 400 || !strings.Contains(out["error"].(string), "both speakers together") {
			t.Errorf("group %s: %d %v", body, code, out["error"])
		}
	}
	for _, body := range []string{`{"left":"vB1"}`, `{"right":"vB1"}`} {
		code, out := h.do("POST", "/api/roomeq/preview", body)
		if code != 400 || !strings.Contains(out["error"].(string), "both speakers together") {
			t.Errorf("room EQ %s: %d %v", body, code, out["error"])
		}
	}
}

func TestAnalysingBothTakesOnlyEQForBothSides(t *testing.T) {
	h := startWithBoth(t)
	if code, out := h.do("PUT", "/api/peq/sets/sided", `{"bands":[{"Fc":40,"dB":-8,"Q":4,"channel":"L"},{"Fc":90,"dB":-4,"Q":5}]}`); code != 200 {
		t.Fatalf("save set: %d %v", code, out)
	}
	if code, out := h.do("PUT", "/api/peq/sets/common", `{"bands":[{"Fc":90,"dB":-4,"Q":5}]}`); code != 200 {
		t.Fatalf("save set: %d %v", code, out)
	}
	code, out := h.do("GET", "/api/measure/vB1/response?eq=sided", "")
	if code != 422 || !strings.Contains(out["error"].(string), "40 Hz (left)") {
		t.Fatalf("one-sided EQ on both: %d %v", code, out)
	}
	code, out = h.do("GET", "/api/measure/vB1/response?eq=common", "")
	if code != 200 || len(dig(out, "eq", "bands").([]any)) != 1 {
		t.Fatalf("EQ for both on both: %d %v", code, out["eq"])
	}
	code, out = h.do("GET", "/api/measure/vB1/detail?profile=listening%20room", "")
	if code != 422 || !strings.Contains(out["error"].(string), "both speakers together") {
		t.Fatalf("a profile's filter on both: %d %v", code, out)
	}
}

// A comparison predicts loudness from each side's seat sweep: the newest measurement of both together is passed
// over, and one named for a side is refused.
func TestCompareTakesTheSidesNotBothTogether(t *testing.T) {
	fu, dir := compareUnit(t)
	storeSeat(t, dir, "seat-B", analysis.Both, time.Now().Add(2*time.Minute))
	h := startWith(t, fu, gateway.Config{DataDir: dir})
	code, out := h.do("POST", "/api/compare", flatLoud)
	if code != 200 || dig(out, "seat", "left") != "seat-L" || dig(out, "seat", "right") != "seat-R" {
		t.Fatalf("create: %d %v", code, out["seat"])
	}
	code, out = h.do("POST", "/api/compare/preview", `{"contenders":[{"profile":"flat","eq":"off"},{"profile":"loud","eq":"off"}],"seat":{"left":"seat-B","right":"seat-R"}}`)
	if code != 400 || !strings.Contains(out["error"].(string), "both speakers together") {
		t.Fatalf("both as the left seat: %d %v", code, out)
	}
}

// A run holding each side and both together (validation positions, as a live session stores them): the runs say
// "LR" for the sum and score it beside the sides, and the sessions list it apart from left and right.
func TestRunsAndSessionsKeepBothTogetherApart(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "m")
	l, r := fixtureImpulses(t)
	sum := make([]float64, min(len(l), len(r)))
	for i := range sum {
		sum[i] = 0.5 * (l[i] + r[i])
	}
	at := time.Date(2026, 11, 14, 18, 48, 9, 0, time.Local)
	c := &gateway.MeasureContext{Purpose: "validation", Subject: "seat", Tag: "validate-both", EQSet: "off", Profile: "p", Chain: gateway.ChainProfile, EQ: gateway.EQApplied}
	info := &gateway.LiveInfo{Session: "s1", State: "x", Inputs: 2, UsableFromHz: 20, UsableToHz: 16000}
	storeRaw(t, dir, []gateway.Measurement{
		{ID: "20261114-174809-chL", Name: "t x L", Channel: -1, Origin: gateway.OriginLive, At: at, H: l, Context: c, Live: info},
		{ID: "20261114-174809-chR", Name: "t x R", Channel: -2, Origin: gateway.OriginLive, At: at, H: r, Context: c, Live: info},
		{ID: "20261114-174809-chLR", Name: "t x Both", Channel: analysis.Both, Origin: gateway.OriginLive, At: at, H: sum, Context: c, Live: info},
	})
	h := startWith(t, newFakeUnit(t), gateway.Config{DataDir: dir, GroupsPath: filepath.Join(root, "groups.json")})
	rs := listRuns(t, h, "")
	if len(rs) != 1 || rs[0]["kind"] != "validate" {
		t.Fatalf("runs %v", rs)
	}
	sides := map[string]string{}
	var order []string
	for _, s := range rs[0]["sweeps"].([]any) {
		sides[dig(s, "id").(string)] = dig(s, "side").(string)
		order = append(order, dig(s, "side").(string))
	}
	if strings.Join(order, ",") != "L,R,LR" {
		t.Fatalf("sweep order %v", order)
	}
	if sides["20261114-174809-chLR"] != "LR" || sides["20261114-174809-chL"] != "L" || sides["20261114-174809-chR"] != "R" {
		t.Fatalf("sweep sides %v", sides)
	}
	sc, _ := rs[0]["score"].(map[string]any)
	if sc == nil || dig(sc, "both", "of") == nil || dig(sc, "left", "of") == nil || !strings.Contains(sc["query"].(string), "both=20261114-174809-chLR") {
		t.Fatalf("score %v (note %v)", sc, rs[0]["scoreNote"])
	}
	_, out := h.do("GET", "/api/measurements", "")
	ss := out["sessions"].([]any)
	if len(ss) != 1 {
		t.Fatalf("sessions %v", ss)
	}
	s := ss[0].(map[string]any)
	if got := s["both"].([]any); len(got) != 1 || got[0] != "20261114-174809-chLR" || len(s["right"].([]any)) != 1 || len(s["validationBoth"].([]any)) != 1 || len(s["validationRight"].([]any)) != 1 {
		t.Fatalf("session %v", s)
	}
}
