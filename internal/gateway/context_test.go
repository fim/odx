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

	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/measure"
	"github.com/fim/odx/internal/measure/measuretest"
	"github.com/fim/odx/internal/wavio"
)

// enterSetup puts the gateway's unit into setup mode and waits until the gateway sees it.
func enterSetup(t *testing.T, h *harness) {
	t.Helper()
	h.do("POST", "/api/setup", `{"on":true}`)
	h.waitFor(func(s gateway.Snapshot) bool { return s.Source == "setup" })
}

func ctxOf(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	c, ok := m["context"].(map[string]any)
	if !ok {
		t.Fatalf("no context on %v", m["id"])
	}
	return c
}

func TestASweepRecordsItsPlaybackContext(t *testing.T) {
	h, _ := startMeasuring(t, t.TempDir())
	// The unit's bands are a saved set's: the context names the set.
	if code, out := h.do("PUT", "/api/peq/sets/room", `{"bands":[{"Fc":40,"dB":-6,"Q":4,"channel":"L"}]}`); code != 200 {
		t.Fatalf("set: %d %v", code, out)
	}
	if code, out := h.do("PUT", "/api/peq", `{"bands":[{"Fc":40,"dB":-6,"Q":4,"channel":"L"}]}`); code != 200 {
		t.Fatalf("peq: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return len(s.PEQ) == 1 })
	enterSetup(t, h)

	code, m := h.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-32,"name":"L","tag":"  ab-7f3 ","purpose":"validation","subject":"speaker"}`)
	if code != 200 {
		t.Fatalf("sweep: %d %v", code, m)
	}
	c := ctxOf(t, m)
	if c["purpose"] != "validation" || c["tag"] != "ab-7f3" || c["subject"] != "speaker" || c["profile"] != "tweeter_protected_allpass" || c["eqSet"] != "room" ||
		c["volumeDb"] != -32.0 || c["chain"] != "driver" || c["eq"] != "unverified" || c["source"] != nil { // a setup sweep comes from no input
		t.Fatalf("context %v", c)
	}
	if b, _ := c["bands"].([]any); len(b) != 1 {
		t.Fatalf("bands %v", c["bands"])
	}
	// The listing carries it; a sweep without a purpose is a design measurement.
	_, st := h.do("GET", "/api/measure", "")
	if c := ctxOf(t, st["measurements"].([]any)[0].(map[string]any)); c["tag"] != "ab-7f3" {
		t.Fatalf("listing context %v", c)
	}
	code, m = h.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-32,"name":"L2","filter":"flat","filterChannels":[2]}`)
	if code != 200 {
		t.Fatalf("sweep: %d %v", code, m)
	}
	if c := ctxOf(t, m); c["purpose"] != "design" || c["chain"] != "flat" || c["tag"] != nil || c["subject"] != nil || fmt.Sprint(c["outputs"]) != "[2]" {
		t.Fatalf("default context %v", c)
	}
}

func TestBadPurposeOrTagIsRefusedBeforeTheUnit(t *testing.T) {
	h, fm := startMeasuring(t, "")
	enterSetup(t, h)
	for _, body := range []string{
		`{"channel":2,"levelDb":-32,"purpose":"verify"}`,
		`{"channel":2,"levelDb":-32,"tag":"` + strings.Repeat("x", 200) + `"}`,
		`{"channel":2,"levelDb":-32,"tag":"a\nb"}`,
		`{"channel":2,"levelDb":-32,"subject":"room"}`,
	} {
		if code, out := h.do("POST", "/api/measure/sweep", body); code != 400 {
			t.Errorf("%s: %d %v", body, code, out)
		}
	}
	if n := len(fm.Methods()); n != 0 {
		t.Fatalf("refused sweeps reached the measurement server: %v", fm.Methods())
	}
}

// savedFilter is the hInv the last saveFile2 wrote to fir-measure, and the outputs it went on.
func savedFilter(t *testing.T, calls []string) ([]float32, string) {
	t.Helper()
	if len(calls) == 0 {
		t.Fatal("nothing was written to the measurement filter")
	}
	var args []json.RawMessage
	if err := json.Unmarshal([]byte(calls[len(calls)-1]), &args); err != nil {
		t.Fatal(err)
	}
	var docText, chs, name string
	_ = json.Unmarshal(args[0], &name)
	_ = json.Unmarshal(args[1], &docText)
	_ = json.Unmarshal(args[2], &chs)
	if name != "fir-measure" {
		t.Fatalf("wrote %q", name)
	}
	var doc struct{ HInv []int }
	if err := json.Unmarshal([]byte(docText), &doc); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, len(doc.HInv))
	for i, v := range doc.HInv {
		b[i] = byte(v)
	}
	taps, fs, err := measure.DecodeBlob(b)
	if err != nil || fs != 48000 {
		t.Fatalf("blob: %v fs %d", err, fs)
	}
	return taps, chs
}

// correctionDoc is a profile as correct.Profile builds it: different filters on outputs 2 and 3.
func correctionDoc(t *testing.T) (map[string]any, []float32, []float32) {
	t.Helper()
	l, r := make([]float32, 4096), make([]float32, 4096)
	for i := range l {
		k := float64(i - 240)
		l[i] = float32(0.6 * math.Exp(-math.Abs(k)/3) * math.Cos(k/2))
		r[i] = float32(0.5 * math.Exp(-math.Abs(k)/4) * math.Cos(k/3))
	}
	doc, err := correct.Profile(map[int][]float32{2: l, 3: r}, 48000)
	if err != nil {
		t.Fatal(err)
	}
	return doc, l, r
}

func TestAProfileSweepLoadsTheActiveProfilesFilter(t *testing.T) {
	fu := newFakeUnit(t)
	doc, l, _ := correctionDoc(t)
	fu.profileDoc = doc
	fm := measuretest.New(t)
	h := startWith(t, fu, gateway.Config{MeasureURL: fm.URL(), SetupResync: 50 * time.Millisecond, MeasurePoll: 10 * time.Millisecond})
	enterSetup(t, h)

	code, m := h.do("POST", "/api/measure/sweep", `{"channel":2,"levelDb":-32,"name":"L corrected","filter":"profile","filterChannels":[2],"purpose":"validation"}`)
	if code != 200 {
		t.Fatalf("sweep: %d %v", code, m)
	}
	var calls []string
	for _, c := range fm.Srv.Calls() {
		if c.Method == "FilterManager.saveFile2" {
			parts := make([]string, len(c.Args))
			for i, a := range c.Args {
				parts[i] = string(a)
			}
			calls = append(calls, "["+strings.Join(parts, ",")+"]")
		}
	}
	taps, chs := savedFilter(t, calls)
	if chs != "2" || len(taps) != len(l) {
		t.Fatalf("wrote %d taps on %q", len(taps), chs)
	}
	for i := range l { // the file's int32 packing quantises to about 1e-9 of full scale
		if math.Abs(float64(taps[i]-l[i])) > 1e-6 {
			t.Fatalf("tap %d is %v, the profile's is %v", i, taps[i], l[i])
		}
	}
	c := ctxOf(t, m)
	if m["filter"] != "profile" || c["chain"] != "profile-fir" || c["filterProfile"] != "tweeter_protected_allpass" || c["eq"] != "unverified" {
		t.Fatalf("measurement %v context %v", m["filter"], c)
	}

	// One measurement filter cannot carry two different filters, and a silent output has none to load.
	for body, want := range map[string]string{
		`{"channel":2,"levelDb":-32,"filter":"profile","filterChannels":[2,3]}`:                      "different filters",
		`{"channel":0,"levelDb":-32,"filter":"profile","filterChannels":[0]}`:                        "no filter on output 0",
		`{"channel":2,"levelDb":-32,"filter":"profile","filterChannels":[2],"filterProfile":"nope"}`: "nope",
	} {
		code, out := h.do("POST", "/api/measure/sweep", body)
		if code != 400 && code != 404 || !strings.Contains(fmt.Sprint(out["error"]), want) {
			t.Errorf("%s: %d %v", body, code, out)
		}
	}
}

func TestARecordingRecordsTheNormalChain(t *testing.T) {
	h, _, _ := startRecording(t)
	if code, out := h.do("PUT", "/api/peq", `{"bands":[{"Fc":90,"dB":-5,"Q":5}]}`); code != 200 {
		t.Fatalf("peq: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return len(s.PEQ) == 1 })
	p := twoSecondSweep()
	rec := recordSweep(p, 48000, 120, 143, -0.35, 0, 0.4)
	body := fmt.Sprintf(`{"name":"seat","channel":-1,"wav":%q,"sweep":%s,"purpose":"validation","tag":"cmp-1","subject":"seat"}`, b64(wavio.EncodePCM24(48000, rec)), sweepJSON(p))
	code, m := h.do("POST", "/api/measure/recording", body)
	if code != 200 {
		t.Fatalf("recording: %d %v", code, m)
	}
	c := ctxOf(t, m)
	if c["chain"] != "profile" || c["eq"] != "applied" || c["eqSet"] != "custom" || c["purpose"] != "validation" || c["tag"] != "cmp-1" || c["volumeDb"] != -32.5 || c["subject"] != "seat" {
		t.Fatalf("context %v", c)
	}
	// Through the normal chain the sweep came in on an input: which one is part of what was measured.
	if c["source"] != string(h.gw.Snapshot().Source) || c["source"] == "" {
		t.Fatalf("source %v, unit on %s", c["source"], h.gw.Snapshot().Source)
	}
	if code, out := h.do("POST", "/api/measure/recording", strings.Replace(body, `"validation"`, `"x"`, 1)); code != 400 {
		t.Fatalf("bad purpose: %d %v", code, out)
	}
}

// storeWithContext writes measurements with the given contexts (nil: an older one without) into dir.
func storeWithContext(t *testing.T, dir string, items []gateway.Measurement) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	h := make([]float64, 2000)
	h[100] = 1
	for _, m := range items {
		m.FS, m.H = 48000, h
		b, _ := json.Marshal(m)
		if err := os.WriteFile(filepath.Join(dir, m.ID+".json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMeasurementsAreFoundByContextAndGroupedIntoSessions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "m")
	t0 := time.Date(2026, 11, 10, 20, 0, 0, 0, time.UTC)
	at := func(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }
	ctx := func(purpose, profile, set, tag string) *gateway.MeasureContext {
		return &gateway.MeasureContext{Purpose: purpose, Profile: profile, EQSet: set, Tag: tag, Chain: gateway.ChainProfile, EQ: gateway.EQApplied}
	}
	storeWithContext(t, dir, []gateway.Measurement{
		{ID: "old", Name: "old seat", Channel: -1, At: at(-600)},
		{ID: "d1", Name: "design L", Channel: -1, At: at(0), Context: ctx("design", "maple_v3", "off", "")},
		{ID: "d2", Name: "design R", Channel: -2, At: at(1), Context: ctx("design", "maple_v3", "off", "")},
		{ID: "a1", Name: "A L", Channel: -1, At: at(30), Context: ctx("validation", "maple_v3", "room", "cmp-9")},
		{ID: "a2", Name: "A R", Channel: -2, At: at(31), Context: ctx("validation", "maple_v3", "room", "cmp-9")},
		{ID: "b1", Name: "B L", Channel: -1, At: at(33), Context: ctx("validation", "theirs", "room", "cmp-9")},
		{ID: "late", Name: "late L", Channel: -1, At: at(200), Context: ctx("validation", "theirs", "room", "cmp-9")},
	})
	h := startWith(t, newFakeUnit(t), gateway.Config{DataDir: dir})

	ids := func(out map[string]any) string {
		var s []string
		for _, m := range out["measurements"].([]any) {
			s = append(s, m.(map[string]any)["id"].(string))
		}
		return strings.Join(s, ",")
	}
	for q, want := range map[string]string{
		"":                          "late,b1,a2,a1,d2,d1,old",
		"?purpose=validation":       "late,b1,a2,a1",
		"?tag=cmp-9&profile=theirs": "late,b1",
		"?eqSet=off":                "d2,d1",
		"?since=2026-11-10T20:30:00Z&until=2026-11-10T21:00:00Z": "b1,a2,a1",
		"?profile=nobody": "",
	} {
		code, out := h.do("GET", "/api/measurements"+q, "")
		if code != 200 {
			t.Fatalf("%s: %d %v", q, code, out)
		}
		if got := ids(out); got != want {
			t.Errorf("%s: %s, want %s", q, got, want)
		}
	}
	// Sessions: a change of profile, EQ set or tag, or a gap over the limit (default 30 min), starts a new one.
	_, out := h.do("GET", "/api/measurements", "")
	var sess []string
	for _, s := range out["sessions"].([]any) {
		sm := s.(map[string]any)
		var members []string
		for _, id := range sm["ids"].([]any) {
			members = append(members, id.(string))
		}
		sess = append(sess, strings.Join(members, "+"))
		if sm["id"] == "s-a1" && (sm["profile"] != "maple_v3" || sm["tag"] != "cmp-9" || sm["eqSet"] != "room" || sm["count"] != 2.0 ||
			fmt.Sprint(sm["validationLeft"]) != "[a1]" || fmt.Sprint(sm["validationRight"]) != "[a2]") {
			t.Errorf("session a1: %v", sm)
		}
		if sm["id"] == "s-d1" && (len(sm["validationLeft"].([]any)) != 0 || len(sm["left"].([]any)) != 1) {
			t.Errorf("a design session offers nothing to validate: %v", sm)
		}
	}
	if got := strings.Join(sess, " "); got != "late b1 a1+a2 d1+d2 old" {
		t.Errorf("sessions %s", got)
	}
	_, out = h.do("GET", "/api/measurements?gap=300&tag=cmp-9", "")
	if n := len(out["sessions"].([]any)); n != 2 { // a1+a2, then b1 and late (profile theirs, joined by the long gap)
		t.Errorf("%d sessions with a 300 min gap: %v", n, out["sessions"])
	}
	for _, q := range []string{"?since=yesterday", "?purpose=maybe", "?gap=-1", "?gap=x"} {
		if code, _ := h.do("GET", "/api/measurements"+q, ""); code != 400 {
			t.Errorf("%s: %d", q, code)
		}
	}
}
