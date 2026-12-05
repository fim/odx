package gateway_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/fim/odx/internal/gateway"
)

// setTarget is the listed target of set name (nil without one).
func setTarget(t *testing.T, h *harness, name string) map[string]any {
	t.Helper()
	code, out := h.do("GET", "/api/peq/sets", "")
	if code != 200 {
		t.Fatalf("list: %d %v", code, out)
	}
	for _, s := range out["sets"].([]any) {
		m := s.(map[string]any)
		if m["name"] == name {
			tg, _ := m["target"].(map[string]any)
			return tg
		}
	}
	t.Fatalf("no set %q in %v", name, out)
	return nil
}

const oneBand = `[{"Fc":40,"dB":-4,"Q":3,"channel":"L"}]`

// A set designed to a target remembers it: a preset (an alias is kept under today's id, with the preset's name) or
// a custom curve with its points. It follows a rename, goes with a delete, and is dropped when the set is saved
// again without one.
func TestEQSetRemembersItsTarget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	h := startSets(t, path)
	code, out := h.do("PUT", "/api/peq/sets/room", `{"bands":`+oneBand+`,"target":{"id":"harman-like"}}`)
	if code != 200 {
		t.Fatalf("save: %d %v", code, out)
	}
	if tg, _ := out["target"].(map[string]any); tg == nil || tg["id"] != "harman2013" {
		t.Fatalf("reply target = %v", out["target"])
	}
	tg := setTarget(t, h, "room")
	if tg["id"] != "harman2013" || tg["name"] != "Harman (Olive, Welti & McMullin 2013)" || tg["inferred"] != nil {
		t.Fatalf("listed target = %v", tg)
	}
	// Parametric settings go with the default preset.
	if code, out := h.do("PUT", "/api/peq/sets/warm", `{"bands":`+oneBand+`,"target":{"id":"default","roomGainDb":6,"kneeHz":80,"tiltDbPerOct":-0.5,"highHz":500}}`); code != 200 {
		t.Fatalf("save default: %d %v", code, out)
	}
	if tg := setTarget(t, h, "warm"); tg["roomGainDb"] != 6.0 || tg["kneeHz"] != 80.0 || tg["tiltDbPerOct"] != -0.5 || tg["highHz"] != 500.0 {
		t.Fatalf("parametric target = %v", tg)
	}
	// A custom curve keeps its points.
	if code, out := h.do("PUT", "/api/peq/sets/house", `{"bands":`+oneBand+`,"target":{"id":"custom","name":"my house curve","points":[{"hz":20,"db":6},{"hz":200,"db":0},{"hz":20000,"db":-4}]}}`); code != 200 {
		t.Fatalf("save custom: %d %v", code, out)
	}
	if tg := setTarget(t, h, "house"); tg["id"] != "custom" || tg["name"] != "my house curve" || len(tg["points"].([]any)) != 3 {
		t.Fatalf("custom target = %v", tg)
	}
	// Renamed: the target follows; the old name has none.
	if code, out := h.do("POST", "/api/peq/sets/room/rename", `{"to":"living"}`); code != 200 {
		t.Fatalf("rename: %d %v", code, out)
	}
	if tg := setTarget(t, h, "living"); tg == nil || tg["id"] != "harman2013" {
		t.Fatalf("after rename = %v", tg)
	}
	// It is on disk, and read back by the next gateway.
	b, _ := os.ReadFile(path)
	var file struct {
		Targets map[string]map[string]any `json:"targets"`
	}
	if err := json.Unmarshal(b, &file); err != nil || file.Targets["living"]["id"] != "harman2013" || file.Targets["room"] != nil {
		t.Fatalf("file targets = %v (%v)", file.Targets, err)
	}
	h.stop()
	h = startSets(t, path)
	if tg := setTarget(t, h, "house"); tg == nil || tg["id"] != "custom" {
		t.Fatalf("after restart = %v", tg)
	}
	// Saved again without a target: the bands changed and nothing says what they were designed to.
	h.do("PUT", "/api/peq/sets/living", `{"bands":`+oneBand+`}`)
	if tg := setTarget(t, h, "living"); tg != nil {
		t.Fatalf("a re-save kept the old target: %v", tg)
	}
	// Deleted, then made again under the name: no target left over.
	h.do("DELETE", "/api/peq/sets/house", `{}`)
	h.do("PUT", "/api/peq/sets/house", `{"bands":[]}`)
	if tg := setTarget(t, h, "house"); tg != nil {
		t.Fatalf("a deleted set's target came back: %v", tg)
	}
}

// A target must be a preset or a valid custom curve, and a curve's bass cannot also be set by room gain.
func TestEQSetRefusesABadTarget(t *testing.T) {
	h := startSets(t, "")
	for _, body := range []string{
		`{"bands":[],"target":{"id":"nope"}}`,
		`{"bands":[],"target":{}}`,
		`{"bands":[],"target":{"id":"custom"}}`,
		`{"bands":[],"target":{"id":"custom","points":[{"hz":200,"db":0},{"hz":100,"db":0}]}}`,
		`{"bands":[],"target":{"id":"harman2013","points":[{"hz":20,"db":0},{"hz":200,"db":0}]}}`,
		`{"bands":[],"target":{"id":"harman2013","roomGainDb":4}}`,
		`{"bands":[],"target":{"id":"flat","kneeHz":80}}`,
		`{"bands":[],"target":{"id":"default","tiltDbPerOct":9}}`,
		`{"bands":[],"target":{"id":"harman2013","inferred":true}}`,
	} {
		if code, out := h.do("PUT", "/api/peq/sets/x", body); code != 400 {
			t.Errorf("%s: %d %v", body, code, out)
		}
	}
	if names, _ := setNames(t, h); len(names) != 0 {
		t.Fatalf("a refused save stored %v", names)
	}
}

// A set saved before sets kept their target is read by its name, and said to be inferred.
func TestEQSetTargetInferredFromAnOlderSetsName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	old := `{"sets":{"target Harman 2026-11-11 21:04":[],"target B&K 1974 2026-11-10 20:00":[],"room":[]}}`
	if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	h := startWith(t, newFakeUnit(t), gateway.Config{EQSetsPath: path})
	if tg := setTarget(t, h, "target Harman 2026-11-11 21:04"); tg["id"] != "harman2013" || tg["inferred"] != true || tg["name"] == nil {
		t.Fatalf("harman = %v", tg)
	}
	if tg := setTarget(t, h, "target B&K 1974 2026-11-10 20:00"); tg["id"] != "bk1974" || tg["inferred"] != true {
		t.Fatalf("bk = %v", tg)
	}
	if tg := setTarget(t, h, "room"); tg != nil {
		t.Fatalf("room = %v", tg)
	}
}
