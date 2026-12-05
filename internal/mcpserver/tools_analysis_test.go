package mcpserver_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/mcpserver"
)

// The detail tool passes the phase and step options through, and its schema offers exactly what the analysis
// accepts.
func TestAnalysisDetailOptions(t *testing.T) {
	st := newStub(t)
	st.answer("GET /api/measure/m1/detail", 200, `{"id":"m1","freqs":[1000],"phaseDeg":[12.34],"stepTimes":[0],"step":[1]}`)
	cs := connect(t, st, mcpserver.Full)
	res, text := callTool(t, cs, "odx_analysis_detail", map[string]any{
		"id": "m1", "delay": "peak", "phase": "excess", "polarity": "asis", "profile": "maple a1", "bypass": true, "stepMs": 8,
	})
	if res.IsError {
		t.Fatal(text)
	}
	reqs := st.requests()
	for _, want := range []string{"delay=peak", "phase=excess", "polarity=asis", "profile=maple+a1", "bypass=1", "step=8"} {
		if !strings.Contains(reqs[0], want) {
			t.Errorf("request %s lacks %s", reqs[0], want)
		}
	}
	callTool(t, cs, "odx_analysis_detail", map[string]any{"id": "m1"})
	if r := st.requests()[1]; strings.Contains(r, "bypass") || strings.Contains(r, "delay") || strings.Contains(r, "profile") {
		t.Fatalf("defaults sent: %s", r)
	}

	tools := listTools(t, cs)
	props := tools["odx_analysis_detail"].InputSchema.(map[string]any)["properties"].(map[string]any)
	enumOf := func(name string) []string {
		var out []string
		for _, v := range props[name].(map[string]any)["enum"].([]any) {
			out = append(out, v.(string))
		}
		return out
	}
	for name, want := range map[string][]string{
		"delay":    {string(analysis.DelayFit), string(analysis.DelayPeak)},
		"phase":    {string(analysis.PhaseMeasured), string(analysis.PhaseExcess)},
		"polarity": {string(analysis.PolarityAuto), string(analysis.PolarityAsIs)},
	} {
		if got := enumOf(name); !slices.Equal(got, want) {
			t.Errorf("%s enum %v, want %v", name, got, want)
		}
	}
	if mx := props["points"].(map[string]any)["maximum"].(float64); mx != analysis.MaxPoints {
		t.Errorf("points maximum %v, want %v", mx, analysis.MaxPoints)
	}
	if d := props["stepMs"].(map[string]any)["default"].(float64); d != analysis.DefaultStepMs {
		t.Errorf("stepMs default %v, want %v", d, analysis.DefaultStepMs)
	}
	n := len(st.requests())
	if res, _ := callTool(t, cs, "odx_analysis_detail", map[string]any{"id": "m1", "delay": "guess"}); !res.IsError {
		t.Fatal("an unknown delay method was accepted")
	}
	if len(st.requests()) != n {
		t.Fatal("an invalid call reached the gateway")
	}
}
