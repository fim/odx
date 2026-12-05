package mcpserver_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/fim/odx/internal/mcpserver"
)

func TestSweepInfoAsksForTheGivenParametersOnly(t *testing.T) {
	st := newStub(t)
	st.answer("GET /api/sweep", 200, `{"params":{"fs":48000,"seconds":2},"duration":2.07,"sweepStart":0.5,"total":3.57,"rates":[44100,48000]}`)
	cs := connect(t, st, mcpserver.Full)
	res, text := callTool(t, cs, "odx_sweep_info", map[string]any{"seconds": 2, "level": 0, "marker": true})
	if res.IsError || !strings.Contains(text, `"total":3.57`) || !strings.Contains(text, "/api/sweep.wav?") {
		t.Fatalf("%v %s", res.IsError, text)
	}
	// level 0 dBFS is a value, not "unset"; fs left out takes the gateway's default.
	if got := st.requests(); len(got) != 1 || got[0] != "GET /api/sweep?level=0&marker=true&seconds=2" {
		t.Fatalf("requests %v", got)
	}
	callTool(t, cs, "odx_sweep_info", map[string]any{})
	if got := st.requests(); got[1] != "GET /api/sweep" {
		t.Fatalf("defaults: %v", got)
	}
}

func TestMeasureRecordingUploadsAndCapsTheSize(t *testing.T) {
	st := newStub(t)
	resp := make([]any, 400)
	for i := range resp {
		resp[i] = map[string]any{"hz": 20 + float64(i), "db": -30.123456}
	}
	b, _ := json.Marshal(map[string]any{"id": "r1", "origin": "recording", "response": resp})
	st.answer("POST /api/measure/recording", 200, string(b))
	cs := connect(t, st, mcpserver.Full)
	res, text := callTool(t, cs, "odx_measure_recording", map[string]any{
		"name": "umik left", "channel": -1, "wavBase64": "UklGRg==", "cal": "7012345-0", "seconds": 5, "marker": true, "fileChannel": 1,
	})
	if res.IsError {
		t.Fatal(text)
	}
	var out struct {
		ID       string
		Response []map[string]float64
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.ID != "r1" || len(out.Response) != 96 || out.Response[0]["db"] != -30.12 {
		t.Fatalf("result %.300s (%v)", text, err)
	}
	reqs := st.requests()
	want := `POST /api/measure/recording {"cal":"7012345-0","channel":-1,"fileChannel":1,"name":"umik left","sweep":{"marker":true,"seconds":5},"wav":"UklGRg=="}`
	if len(reqs) != 1 || reqs[0] != want {
		t.Fatalf("requests\n%v\nwant\n%s", reqs, want)
	}
	// Over the cap: refused before anything is sent.
	big := strings.Repeat("A", mcpserver.MaxRecordingBase64+4)
	if res, text := callTool(t, cs, "odx_measure_recording", map[string]any{"name": "x", "channel": 2, "wavBase64": big}); !res.IsError || !strings.Contains(text, "MB") {
		t.Fatalf("oversized: %v %.100s", res.IsError, text)
	}
	if res, _ := callTool(t, cs, "odx_measure_recording", map[string]any{"name": "x", "channel": 9, "wavBase64": "UklGRg=="}); !res.IsError {
		t.Fatal("channel 9 accepted")
	}
	if n := len(st.requests()); n != 1 {
		t.Fatalf("refused calls reached the gateway: %v", st.requests())
	}
}

func TestMicCalTools(t *testing.T) {
	st := newStub(t)
	st.answer("GET /api/mic/cal", 200, `{"cals":[{"id":"7012345-0","angle":0}]}`)
	st.answer("POST /api/mic/cal", 200, `{"id":"7012345-90","angle":90}`)
	cs := connect(t, st, mcpserver.Full)
	if _, text := callTool(t, cs, "odx_mic_cal_list", map[string]any{}); !strings.Contains(text, "7012345-0") {
		t.Fatal(text)
	}
	if res, text := callTool(t, cs, "odx_mic_cal_add", map[string]any{"text": "\"Sens Factor =-1dB, SERNO: 7012345\"\n20 0\n20000 1\n", "fileName": "7012345_90deg.txt", "angle": 90}); res.IsError || !strings.Contains(text, "7012345-90") {
		t.Fatal(text)
	}
	if res, _ := callTool(t, cs, "odx_mic_cal_add", map[string]any{"text": "20 0\n", "angle": 45}); !res.IsError {
		t.Fatal("angle 45 accepted")
	}
	callTool(t, cs, "odx_mic_cal_remove", map[string]any{"id": "7012345-90"})
	want := []string{
		"GET /api/mic/cal",
		`POST /api/mic/cal {"angle":90,"fileName":"7012345_90deg.txt","text":"\"Sens Factor =-1dB, SERNO: 7012345\"\n20 0\n20000 1\n"}`,
		"DELETE /api/mic/cal/7012345-90 {}",
	}
	if got := st.requests(); !slices.Equal(got, want) {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestDistortionIsThinnedAndLeavesTheImpulsesOut(t *testing.T) {
	st := newStub(t)
	pts := make([]any, 120)
	for i := range pts {
		pts[i] = map[string]any{"hz": 20 * float64(i+1), "fundDb": -30.0, "h": []any{-50.123456, nil}, "noise": []any{-90.0, nil}, "thdPct": 0.3141592, "thdNoisePct": 0.001}
	}
	b, _ := json.Marshal(map[string]any{"id": "r1", "orders": []int{2, 3}, "harmonics": []any{map[string]any{"order": 2, "ir": make([]float64, 4800)}}, "points": pts})
	st.answer("GET /api/measure/r1/distortion", 200, string(b))
	cs := connect(t, st, mcpserver.Full)
	_, text := callTool(t, cs, "odx_measure_distortion", map[string]any{"id": "r1"})
	var out struct {
		Orders    []int
		Harmonics []map[string]any
		Points    []map[string]any
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Points) != 48 || out.Points[0]["thdPct"] != 0.3142 || out.Harmonics[0]["ir"] != nil || fmt.Sprint(out.Orders) != "[2 3]" {
		t.Fatalf("%.400s", text)
	}
	callTool(t, cs, "odx_measure_distortion", map[string]any{"id": "r1", "order": 3, "maxPoints": 0, "includeImpulses": true})
	if got := st.requests(); got[1] != "GET /api/measure/r1/distortion?order=3" {
		t.Fatalf("requests %v", got)
	}
}
