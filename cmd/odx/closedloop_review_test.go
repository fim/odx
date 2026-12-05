package main

import (
	"encoding/json"
	"testing"
)

func TestJSONModePrintsOnlyJSON(t *testing.T) {
	gw, _ := fakeGateway(t, map[string]string{"POST /api/measure/auto": `{"measurements":[{"id":"m1"}]}`})
	code, out, errs := runCLI(t, gw.URL, "--json", "measure", "auto", "L")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("--json printed more than JSON: %q (%v)", out, err)
	}
}

func TestValidateNowAndMeasureAutoTakeTheComparison(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{"POST /api/validate/now": `{"measurements":[]}`, "POST /api/measure/auto": `{"measurements":[]}`})
	if code, _, errs := runCLI(t, gw.URL, "validate", "now", "--compare", "c9"); code != 0 {
		t.Fatalf("validate now: %s", errs)
	}
	if code, _, errs := runCLI(t, gw.URL, "measure", "auto", "both", "--compare", "c9"); code != 0 {
		t.Fatalf("measure auto: %s", errs)
	}
	if len(*got) != 2 {
		t.Fatalf("requests %v", *got)
	}
	for i, r := range *got {
		if b := bodyOf(t, r); b["compare"] != "c9" {
			t.Errorf("request %d body %v", i, b)
		}
	}
}
