package mcpserver_test

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/fim/odx/internal/mcpserver"
	"github.com/fim/odx/internal/validate"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMeasurementsFindPassesTheFilters(t *testing.T) {
	st := newStub(t)
	st.answer("GET /api/measurements", 200, `{"measurements":[{"id":"a","context":{"purpose":"validation","tag":"cmp-1","volumeDb":-32.123456}}],"sessions":[{"id":"s-a","count":1}],"gapMin":30}`)
	cs := connect(t, st, mcpserver.Read)
	res, text := callTool(t, cs, "odx_measurements_find", map[string]any{"profile": "maple_v3", "purpose": "validation", "tag": "cmp-1", "eqSet": "room", "since": "2026-11-10T20:00:00Z", "gap": 45})
	if res.IsError {
		t.Fatalf("error: %s", text)
	}
	reqs := st.requests()
	u, _ := url.Parse(strings.TrimPrefix(reqs[len(reqs)-1], "GET "))
	q := u.Query()
	if u.Path != "/api/measurements" || q.Get("profile") != "maple_v3" || q.Get("purpose") != "validation" || q.Get("tag") != "cmp-1" ||
		q.Get("eqSet") != "room" || q.Get("since") != "2026-11-10T20:00:00Z" || q.Get("gap") != "45" {
		t.Fatalf("request %s", reqs[len(reqs)-1])
	}
	if !strings.Contains(text, `"volumeDb":-32.12`) || !strings.Contains(text, `"s-a"`) {
		t.Errorf("result %s", text)
	}
	// The schema says what the gateway accepts.
	tool := listTools(t, cs)["odx_measurements_find"]
	props := tool.InputSchema.(map[string]any)["properties"].(map[string]any)
	if e, _ := props["purpose"].(map[string]any)["enum"].([]any); len(e) != len(validate.Purposes) {
		t.Errorf("purpose enum %v", e)
	}
	if n, _ := props["tag"].(map[string]any)["maxLength"].(float64); int(n) != validate.MaxTagLen {
		t.Errorf("tag maxLength %v", n)
	}
	if res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "odx_measurements_find", Arguments: map[string]any{"purpose": "maybe"}}); err == nil && !res.IsError {
		t.Error("a purpose outside the enum was accepted")
	}
}

func TestValidateReportCallsTheGatewayAndThinsCurves(t *testing.T) {
	st := newStub(t)
	hz := make([]float64, 240)
	db := make([]float64, 240)
	for i := range hz {
		hz[i], db[i] = 20+float64(i)*10, 0.123456*float64(i)
	}
	side := map[string]any{"channel": "L", "hz": hz, "measured": db, "min": db, "max": db, "std": db, "target": db, "predicted": db,
		"positions": []any{map[string]any{"id": "a", "db": db}}, "bands": []any{map[string]any{"hz": 40, "deviationDb": 3.456789, "pass": false}}}
	b, _ := json.Marshal(map[string]any{"sides": []any{side}, "summary": []string{"Not yet"}, "pass": false})
	st.answer("GET /api/validate", 200, string(b))
	cs := connect(t, st, mcpserver.Read)
	res, text := callTool(t, cs, "odx_validate_report", map[string]any{
		"group": "after", "both": []string{"b1", "b2"}, "designLeft": []string{"x", "y"}, "simulateEq": true, "speakerLeft": "spk",
		"tolerances":     []map[string]any{{"lowHz": 30, "highHz": 200, "db": 3}, {"lowHz": 200, "highHz": 10000, "db": 2}},
		"preRingLimitDb": -30, "points": 24,
	})
	if res.IsError {
		t.Fatalf("error: %s", text)
	}
	reqs := st.requests()
	u, _ := url.Parse(strings.TrimPrefix(reqs[len(reqs)-1], "GET "))
	q := u.Query()
	if u.Path != "/api/validate" || q.Get("group") != "after" || q.Get("both") != "b1,b2" || q.Get("designLeft") != "x,y" || q.Get("simulateEq") != "true" ||
		q.Get("speakerLeft") != "spk" || q.Get("tol") != "30-200:3,200-10000:2" || q.Get("preRingLimitDb") != "-30" {
		t.Fatalf("request %s", reqs[len(reqs)-1])
	}
	var out struct {
		Sides []struct {
			Hz, Measured, Predicted []float64
			Positions               []struct{ DB []float64 }
			Bands                   []map[string]any
		}
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	s := out.Sides[0]
	if len(s.Hz) != 24 || len(s.Measured) != 24 || len(s.Predicted) != 24 || len(s.Positions[0].DB) != 24 {
		t.Errorf("not thinned: %d/%d/%d/%d", len(s.Hz), len(s.Measured), len(s.Predicted), len(s.Positions[0].DB))
	}
	if s.Bands[0]["deviationDb"] != 3.457 {
		t.Errorf("not rounded: %v", s.Bands[0])
	}
	// Tolerances are bounded from the validate package.
	tool := listTools(t, cs)["odx_validate_report"]
	tol := tool.InputSchema.(map[string]any)["properties"].(map[string]any)["tolerances"].(map[string]any)
	item := tol["items"].(map[string]any)["properties"].(map[string]any)
	if tol["maxItems"] != float64(validate.MaxTolerances) || item["db"].(map[string]any)["maximum"] != float64(validate.MaxToleranceDB) ||
		item["lowHz"].(map[string]any)["minimum"] != float64(validate.MinHz) || item["highHz"].(map[string]any)["maximum"] != float64(validate.MaxHz) {
		t.Errorf("tolerance schema %v", tol)
	}
	if validate.CheckTolerances([]validate.Tolerance{{LowHz: validate.MinHz, HighHz: validate.MaxHz, DB: validate.MaxToleranceDB}}) != nil {
		t.Error("the schema's bounds are not legal to the validator")
	}
}
