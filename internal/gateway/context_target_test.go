package gateway_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/fim/odx/internal/wavio"
)

// A validation run records the target it checks against with each measurement (context.target: the preset's id and
// name, and the EQ set it was read from), so a history of validations can say what each was checked against.
func TestAMeasurementRecordsTheTargetItIsCheckedAgainst(t *testing.T) {
	r := startPlayback(t, nil)
	body := `{"side":"L","levelDb":-30,"name":"v","purpose":"validation","subject":"seat","target":{"id":"harman-like","set":"room"},"sweep":` + quickSweep + `}`
	code, out := r.do("POST", "/api/measure/auto", body)
	if code != 200 {
		t.Fatalf("auto: %d %v", code, out)
	}
	c := out["measurements"].([]any)[0].(map[string]any)["context"].(map[string]any)
	tg, _ := c["target"].(map[string]any)
	if tg == nil || tg["id"] != "harman2013" || !strings.HasPrefix(fmt.Sprint(tg["name"]), "Harman") || tg["set"] != "room" {
		t.Fatalf("context target %v", c["target"])
	}
	for _, bad := range []string{`{"id":"nope"}`, `{"id":"custom"}`, `{"id":"harman2013","set":"a/b"}`} {
		b := strings.Replace(body, `{"id":"harman-like","set":"room"}`, bad, 1)
		if code, out := r.do("POST", "/api/measure/auto", b); code != 400 {
			t.Errorf("%s: %d %v", bad, code, out)
		}
	}
	// Without one, none.
	code, out = r.do("POST", "/api/measure/auto", `{"side":"L","levelDb":-30,"name":"d","sweep":`+quickSweep+`}`)
	if code != 200 || out["measurements"].([]any)[0].(map[string]any)["context"].(map[string]any)["target"] != nil {
		t.Fatalf("no target asked: %d %v", code, out)
	}
}

func TestARecordingRecordsACustomTarget(t *testing.T) {
	h, _, _ := startRecording(t)
	p := twoSecondSweep()
	rec := recordSweep(p, 48000, 120, 143, -0.35, 0, 0.4)
	body := fmt.Sprintf(`{"name":"seat","channel":-1,"wav":%q,"sweep":%s,"purpose":"validation","subject":"seat","target":{"id":"custom","name":"my curve","set":"house"}}`, b64(wavio.EncodePCM24(48000, rec)), sweepJSON(p))
	code, m := h.do("POST", "/api/measure/recording", body)
	if code != 200 {
		t.Fatalf("recording: %d %v", code, m)
	}
	if tg, _ := ctxOf(t, m)["target"].(map[string]any); tg == nil || tg["id"] != "custom" || tg["name"] != "my curve" || tg["set"] != "house" {
		t.Fatalf("context target %v", ctxOf(t, m)["target"])
	}
}
