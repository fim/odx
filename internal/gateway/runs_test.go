package gateway_test

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/wavio"
)

// Runs over HTTP: what clients send (context.run), GET /api/runs over stored data shaped like the real 11 Nov runs,
// the EQ sets' creation time and run, the seat loop's subject as read, and PATCH of a measurement's subject.

func TestARunIsStoredWithEveryKindOfMeasurement(t *testing.T) {
	h, _, _ := startRecording(t)
	p := twoSecondSweep()
	rec := recordSweep(p, 48000, 120, 143, -0.35, 0, 0.4)
	wav := b64(wavio.EncodePCM24(48000, rec))
	run := `{"id":"auto-20261111-182810","kind":"auto","pos":1,"take":2,"step":"target-1"}`
	code, m := h.do("POST", "/api/measure/recording", fmt.Sprintf(`{"name":"x","channel":-1,"wav":%q,"sweep":%s,"subject":"seat","run":%s}`, wav, sweepJSON(p), run))
	if code != 200 {
		t.Fatalf("recording: %d %v", code, m)
	}
	r, _ := ctxOf(t, m)["run"].(map[string]any)
	if r["id"] != "auto-20261111-182810" || r["kind"] != "auto" || r["pos"] != 1.0 || r["take"] != 2.0 || r["step"] != "target-1" {
		t.Fatalf("run %v", r)
	}
	// Kept: the listing and a restart read it back.
	_, st := h.do("GET", "/api/measure/"+m["id"].(string), "")
	if r, _ := ctxOf(t, st)["run"].(map[string]any); r["id"] != "auto-20261111-182810" {
		t.Fatalf("stored run %v", r)
	}
	// A take left out is the first.
	code, m = h.do("POST", "/api/measure/recording", fmt.Sprintf(`{"name":"y","channel":-2,"wav":%q,"sweep":%s,"run":{"id":"manual-20261111-120000","kind":"manual","pos":3}}`, wav, sweepJSON(p)))
	if r, _ := ctxOf(t, m)["run"].(map[string]any); code != 200 || r["take"] != 1.0 || r["pos"] != 3.0 {
		t.Fatalf("default take: %d %v", code, m)
	}
	for _, bad := range []string{
		`{"id":"auto-20261111-182810","kind":"sweep","pos":1,"take":1}`,
		`{"id":"validate-20261111-182810","kind":"auto","pos":1,"take":1}`,
		`{"id":"auto-11-11","kind":"auto","pos":1,"take":1}`,
		`{"id":"auto-20261111-182810","kind":"auto","pos":-1,"take":1}`,
		`{"id":"auto-20261111-182810","kind":"auto","pos":1,"take":1,"step":"Round 2"}`,
	} {
		if code, out := h.do("POST", "/api/measure/recording", fmt.Sprintf(`{"name":"z","channel":-1,"wav":%q,"sweep":%s,"run":%s}`, wav, sweepJSON(p), bad)); code != 400 || !strings.Contains(fmt.Sprint(out["error"]), "run") {
			t.Errorf("%s: %d %v", bad, code, out)
		}
	}
}

func TestASweepAndAnImportTakeARun(t *testing.T) {
	h, _ := startMeasuring(t, t.TempDir())
	enterSetup(t, h)
	code, m := h.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-32,"name":"L","subject":"speaker","run":{"id":"manual-20261111-120000","kind":"manual","pos":2,"take":1}}`)
	if code != 200 {
		t.Fatalf("sweep: %d %v", code, m)
	}
	if r, _ := ctxOf(t, m)["run"].(map[string]any); r["pos"] != 2.0 {
		t.Fatalf("sweep run %v", ctxOf(t, m))
	}
	if code, out := h.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-32,"run":{"id":"x","kind":"manual","pos":1,"take":1}}`); code != 400 {
		t.Fatalf("bad run on a sweep: %d %v", code, out)
	}
	ir := make([]float64, 4800)
	ir[100] = 0.5
	code, m = h.do("POST", "/api/import/measurement", fmt.Sprintf(`{"name":"rew L","channel":-1,"wav":%q,"run":{"id":"import-20261111-120500","kind":"import","pos":1,"take":1}}`, b64(floatWAV(48000, ir))))
	if code != 200 {
		t.Fatalf("import: %d %v", code, m)
	}
	c := ctxOf(t, m)
	if r, _ := c["run"].(map[string]any); r["id"] != "import-20261111-120500" || c["chain"] != "import" || c["purpose"] != "design" {
		t.Fatalf("import context %v", c)
	}
	// Without anything said about it, an import still has no context.
	code, m = h.do("POST", "/api/import/measurement", fmt.Sprintf(`{"name":"rew R","channel":-2,"wav":%q}`, b64(floatWAV(48000, ir))))
	if code != 200 || m["context"] != nil {
		t.Fatalf("plain import: %d %v", code, m["context"])
	}
}

// fixtureImpulses are the 8 Nov seat sweeps, for validation sweeps that score like the room does.
func fixtureImpulses(t *testing.T) (left, right []float64) {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/room-impulse-2026-11-08.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx struct{ Left, Right []float64 }
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	return fx.Left, fx.Right
}

// storeRaw writes measurements as they are (their H included) into dir.
func storeRaw(t *testing.T, dir string, items []gateway.Measurement) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, m := range items {
		if m.FS == 0 {
			m.FS = 48000
		}
		if m.H == nil {
			m.H = make([]float64, 2000)
			m.H[100] = 1
		}
		b, _ := json.Marshal(m)
		if err := os.WriteFile(filepath.Join(dir, m.ID+".json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

const bk = "target B&K 1974 2026-11-11 18:35"

// runsData stores, in local time: the 18:28 auto run started during comparison b6fda34d (14 sweeps, its context
// changing), the set it made (named by Tune's stamp, saved before sets kept a run), a Validate run of that set, and
// two pairs of the seat loop stored as speaker sweeps.
func runsData(t *testing.T) *harness {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "m")
	l, r := fixtureImpulses(t)
	day := func(h, m, s int) time.Time { return time.Date(2026, 11, 11, h, m, s, 0, time.Local) }
	ctx := func(purpose, subject, tag, set string) *gateway.MeasureContext {
		return &gateway.MeasureContext{Purpose: purpose, Subject: subject, Tag: tag, EQSet: set, Profile: "maple_a1_room", Chain: gateway.ChainProfile, EQ: gateway.EQApplied}
	}
	var ms []gateway.Measurement
	var left, right []string
	at := day(18, 28, 10)
	add := func(name string, ch int, set string) {
		c := ctx("design", "seat", "b6fda34d", set)
		c.Compare = "b6fda34d"
		id := fmt.Sprintf("a%02d", len(ms))
		ms = append(ms, gateway.Measurement{ID: id, Name: "auto 2026-11-11 18:28 " + name, Channel: ch, At: at, Context: c})
		at = at.Add(30 * time.Second)
	}
	for i := 1; i <= 3; i++ {
		add(fmt.Sprintf("L %d", i), -1, "micstand + mid dip")
		left = append(left, ms[len(ms)-1].ID)
		add(fmt.Sprintf("R %d", i), -2, "micstand + mid dip")
		right = append(right, ms[len(ms)-1].ID)
	}
	add("EQ off L", -1, "off")
	add("EQ off R", -2, "off")
	for k := 1; k <= 3; k++ {
		add(fmt.Sprintf("target %d L", k), -1, "custom")
		add(fmt.Sprintf("target %d R", k), -2, "custom")
	}
	ms = append(ms,
		gateway.Measurement{ID: "vL", Name: "Validate · B&K · maple a1 room · L", Channel: -1, At: day(18, 50, 0), H: l, Context: ctx("validation", "seat", "validate 2026-11-11 18:50", bk)},
		gateway.Measurement{ID: "vR", Name: "Validate · B&K · maple a1 room · R", Channel: -2, At: day(18, 50, 20), H: r, Context: ctx("validation", "seat", "validate 2026-11-11 18:50", bk)},
		gateway.Measurement{ID: "loopL1", Name: "v4 -20 L 1", Channel: -1, At: day(19, 0, 0), H: l, Context: ctx("validation", "speaker", "seat-loop-1111", bk)},
		gateway.Measurement{ID: "loopR1", Name: "v4 -20 R 1", Channel: -2, At: day(19, 0, 20), H: r, Context: ctx("validation", "speaker", "seat-loop-1111", bk)},
		gateway.Measurement{ID: "loopL2", Name: "v4 -20 L 2", Channel: -1, At: day(19, 2, 0), H: l, Context: ctx("validation", "speaker", "seat-loop-1111", bk)},
		gateway.Measurement{ID: "loopR2", Name: "v4 -20 R 2", Channel: -2, At: day(19, 2, 20), H: r, Context: ctx("validation", "speaker", "seat-loop-1111", bk)},
	)
	storeRaw(t, dir, ms)
	groups := filepath.Join(root, "groups.json")
	gb, _ := json.Marshal(map[string]any{"groups": map[string]any{"auto 2026-11-11 18:28": map[string]any{"name": "auto 2026-11-11 18:28", "left": left, "right": right, "at": day(18, 31, 0)}}})
	if err := os.WriteFile(groups, gb, 0o644); err != nil {
		t.Fatal(err)
	}
	sets := filepath.Join(root, "eq-sets.json")
	sb, _ := json.Marshal(map[string]any{"sets": map[string]any{bk: []map[string]any{{"Fc": 45, "dB": -5, "Q": 4, "channel": "L"}}, "micstand + mid dip": []map[string]any{}}})
	if err := os.WriteFile(sets, sb, 0o644); err != nil {
		t.Fatal(err)
	}
	return startWith(t, newFakeUnit(t), gateway.Config{DataDir: dir, GroupsPath: groups, EQSetsPath: sets})
}

func listRuns(t *testing.T, h *harness, q string) []map[string]any {
	t.Helper()
	code, out := h.do("GET", "/api/runs"+q, "")
	if code != 200 {
		t.Fatalf("runs%s: %d %v", q, code, out)
	}
	var rs []map[string]any
	for _, r := range out["runs"].([]any) {
		rs = append(rs, r.(map[string]any))
	}
	return rs
}

func findRun(t *testing.T, rs []map[string]any, id string) map[string]any {
	t.Helper()
	for _, r := range rs {
		if r["id"] == id {
			return r
		}
	}
	t.Fatalf("no run %s in %v", id, rs)
	return nil
}

func TestRunsListTheRealShapesAsOneRunEach(t *testing.T) {
	h := runsData(t)
	rs := listRuns(t, h, "")
	var ids []string
	for _, r := range rs {
		ids = append(ids, r["id"].(string))
	}
	if strings.Join(ids, " ") != "loop-20261111-190000 validate-20261111-185000 auto-20261111-182810" {
		t.Fatalf("runs %v", ids)
	}
	auto := findRun(t, rs, "auto-20261111-182810")
	if auto["kind"] != "auto" || auto["count"] != 14.0 || auto["inferred"] != true || auto["label"] != "Auto run · 11 Nov 18:28" || len(auto["sweeps"].([]any)) != 14 {
		t.Fatalf("auto run %v", auto)
	}
	set, _ := auto["set"].(map[string]any)
	if set["name"] != bk || set["inferred"] != true {
		t.Fatalf("the set it made %v", set)
	}
	// Its score is the validation of that set, read from the validation run's sweeps against the set's target.
	val := findRun(t, rs, "validate-20261111-185000")
	vs, _ := val["score"].(map[string]any)
	as, _ := auto["score"].(map[string]any)
	if vs == nil || as == nil || as["run"] != "validate-20261111-185000" || as["pct"] != vs["pct"] || val["validates"] != bk {
		t.Fatalf("scores: validate %v, auto %v (validates %v)", vs, as, val["validates"])
	}
	// The score is the report's: the share of scored third octaves within tolerance, both sides.
	code, rep := h.do("GET", "/api/validate?"+vs["query"].(string)+"&profile=none&eq=off", "")
	if code != 200 {
		t.Fatalf("report: %d %v", code, rep)
	}
	within, of := 0, 0
	for _, s := range rep["sides"].([]any) {
		for _, b := range s.(map[string]any)["bands"].([]any) {
			of++
			if b.(map[string]any)["pass"] == true {
				within++
			}
		}
	}
	if want := int(math.Round(100 * float64(within) / float64(of))); vs["pct"] != float64(want) || of == 0 {
		t.Fatalf("score %v, report %d of %d", vs["pct"], within, of)
	}
	if tg := vs["target"].(map[string]any); tg["set"] != bk || tg["id"] != "bk1974" {
		t.Fatalf("score target %v (query %v)", tg, vs["query"])
	}
	// The seat loop: one run, its takes read as seat sweeps (they were stored as speaker ones).
	loop := findRun(t, rs, "loop-20261111-190000")
	if loop["kind"] != "loop" || loop["subject"] != "seat" || loop["positions"] != 1.0 || loop["score"] == nil {
		t.Fatalf("loop %v", loop)
	}

	// Filters: kind, tag; scores left out when asked.
	if rs := listRuns(t, h, "?kind=loop"); len(rs) != 1 || rs[0]["id"] != "loop-20261111-190000" {
		t.Fatalf("kind=loop: %v", rs)
	}
	if rs := listRuns(t, h, "?tag=b6fda34d"); len(rs) != 1 || rs[0]["id"] != "auto-20261111-182810" {
		t.Fatalf("tag: %v", rs)
	}
	for _, r := range listRuns(t, h, "?scores=0") {
		if r["score"] != nil {
			t.Fatalf("scores=0 scored %v", r["id"])
		}
	}
	for _, q := range []string{"?kind=sweep", "?purpose=maybe", "?since=yesterday"} {
		if code, _ := h.do("GET", "/api/runs"+q, ""); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}

	// The set lists the run that made it, inferred, and when it was made, from its name.
	code, out := h.do("GET", "/api/peq/sets", "")
	if code != 200 {
		t.Fatalf("sets: %d %v", code, out)
	}
	for _, s := range out["sets"].([]any) {
		sm := s.(map[string]any)
		switch sm["name"] {
		case bk:
			want := time.Date(2026, 11, 11, 18, 35, 0, 0, time.Local)
			got, _ := time.Parse(time.RFC3339, fmt.Sprint(sm["created"]))
			if sm["run"] != "auto-20261111-182810" || sm["runInferred"] != true || sm["createdFrom"] != "name" || !got.Equal(want) {
				t.Fatalf("set %v", sm)
			}
		case "micstand + mid dip":
			if sm["run"] != nil || sm["createdFrom"] != "file" || sm["created"] != nil || sm["createdBefore"] == nil {
				t.Fatalf("set %v", sm)
			}
		}
	}
}

// The seat loop's takes are seat takes when read; the files keep what was sent. A measurement's subject can be put
// right for good with PATCH.
func TestTheSeatLoopIsReadAsSeatTakesAndASubjectCanBePatched(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "m")
	c := &gateway.MeasureContext{Purpose: "validation", Subject: "speaker", Tag: "seat-loop-1111", Chain: gateway.ChainProfile, EQ: gateway.EQApplied}
	storeRaw(t, dir, []gateway.Measurement{
		{ID: "loop1", Name: "v4 -20 L 1", Channel: -1, At: time.Now().Add(-time.Hour), Context: c},
		{ID: "spk", Name: "speaker L", Channel: 2, At: time.Now().Add(-time.Hour), Context: &gateway.MeasureContext{Purpose: "design", Subject: "seat", Chain: gateway.ChainFlat, EQ: gateway.EQUnverified}},
		{ID: "old", Name: "old", Channel: -1, At: time.Now().Add(-2 * time.Hour)},
	})
	h := startWith(t, newFakeUnit(t), gateway.Config{DataDir: dir})
	_, st := h.do("GET", "/api/measure", "")
	for _, m := range st["measurements"].([]any) {
		mm := m.(map[string]any)
		if mm["id"] == "loop1" {
			if c := ctxOf(t, mm); c["subject"] != "seat" || c["subjectFrom"] != "tag" {
				t.Fatalf("listed loop context %v", c)
			}
		}
	}
	_, one := h.do("GET", "/api/measure/loop1", "")
	if c := ctxOf(t, one); c["subject"] != "seat" {
		t.Fatalf("loop context %v", c)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "loop1.json"))
	if !strings.Contains(string(b), `"subject":"speaker"`) {
		t.Fatal("the file was rewritten")
	}

	// PATCH: the subject of a measurement with a context.
	code, out := h.do("PATCH", "/api/measure/spk", `{"context":{"subject":"speaker"}}`)
	if code != 200 || ctxOf(t, out)["subject"] != "speaker" || out["name"] != "speaker L" {
		t.Fatalf("patch: %d %v", code, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "spk.json")); !strings.Contains(string(b), `"subject":"speaker"`) {
		t.Fatal("not saved")
	}
	for body, want := range map[string]int{
		`{"context":{"subject":"car"}}`:    400,
		`{"context":{"purpose":"design"}}`: 400,
		`{"context":{}}`:                   400,
	} {
		if code, out := h.do("PATCH", "/api/measure/spk", body); code != want {
			t.Errorf("%s: %d %v", body, code, out)
		}
	}
	if code, out := h.do("PATCH", "/api/measure/old", `{"context":{"subject":"seat"}}`); code != 409 {
		t.Errorf("no context: %d %v", code, out)
	}
	// Patching the loop's subject to seat stores it; it no longer needs reading right.
	if code, out := h.do("PATCH", "/api/measure/loop1", `{"context":{"subject":"seat"}}`); code != 200 || ctxOf(t, out)["subjectFrom"] != nil {
		t.Fatalf("loop patch: %d %v", code, out)
	}
}

// A set saved by a run stores that run and when it was made; both follow a rename and go with a delete. A save
// without a run drops it. A bad run is refused.
func TestASetStoresTheRunThatMadeIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	h := startSets(t, path)
	before := time.Now().Add(-time.Second)
	code, out := h.do("PUT", "/api/peq/sets/"+strings.ReplaceAll(bk, " ", "%20"), `{"bands":`+oneBand+`,"target":{"id":"bk1974"},"run":"auto-20261111-182810"}`)
	if code != 200 || out["run"] != "auto-20261111-182810" || out["runInferred"] != nil || out["createdFrom"] != nil {
		t.Fatalf("save: %d %v", code, out)
	}
	created, err := time.Parse(time.RFC3339, fmt.Sprint(out["created"]))
	if err != nil || created.Before(before) {
		t.Fatalf("created %v (%v)", out["created"], err)
	}
	if code, out := h.do("POST", "/api/peq/sets/"+strings.ReplaceAll(bk, " ", "%20")+"/rename", `{"to":"bk room"}`); code != 200 || out["run"] != "auto-20261111-182810" || out["created"] == nil {
		t.Fatalf("rename: %d %v", code, out)
	}
	b, _ := os.ReadFile(path)
	var file struct {
		Created map[string]string `json:"created"`
		Runs    map[string]string `json:"runs"`
	}
	if err := json.Unmarshal(b, &file); err != nil || file.Runs["bk room"] != "auto-20261111-182810" || file.Created["bk room"] == "" || file.Runs[bk] != "" {
		t.Fatalf("file %s (%v)", b, err)
	}
	h.stop()
	h = startSets(t, path)
	if code, out := h.do("PUT", "/api/peq/sets/bk%20room", `{"bands":`+oneBand+`}`); code != 200 || out["run"] != nil {
		t.Fatalf("save without run: %d %v", code, out)
	}
	for _, bad := range []string{`"x"`, `"auto-20261111"`, `"sweep-20261111-182810"`} {
		if code, out := h.do("PUT", "/api/peq/sets/other", `{"bands":`+oneBand+`,"run":`+bad+`}`); code != 400 {
			t.Errorf("run %s: %d %v", bad, code, out)
		}
	}
	if code, _ := h.do("DELETE", "/api/peq/sets/bk%20room", ""); code != 200 {
		t.Fatal("delete")
	}
	b, _ = os.ReadFile(path)
	if strings.Contains(string(b), "bk room") {
		t.Fatalf("delete left %s", b)
	}
}
