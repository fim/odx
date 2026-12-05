package gateway_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/writes"
)

// Write gating (docs/DESIGN.md, "Write classes"): a gateway allows only the classes of writes it was started with
// (serve --writes); everything else that would reach the unit or its streamer is refused before it does.

// registeredWrites reads the package's own source for every route that is not a read: what the table must cover.
func registeredWrites(t *testing.T) []string {
	t.Helper()
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`HandleFunc\("((?:POST|PUT|DELETE|PATCH) [^"]+)"`)
	var out []string
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		b, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			out = append(out, m[1])
		}
	}
	if len(out) < 50 {
		t.Fatalf("found only %d write routes: the scan is broken", len(out))
	}
	return out
}

func TestEveryWriteRouteIsInTheClassTable(t *testing.T) {
	routes := registeredWrites(t)
	for _, r := range routes {
		if _, ok := gateway.WriteRoutes[r]; !ok {
			t.Errorf("%s: not in writeRoutes; give it its classes, or nil if it touches only the gateway's own files", r)
		}
	}
	for r := range gateway.WriteRoutes {
		if !slices.Contains(routes, r) {
			t.Errorf("writeRoutes has %s, which is not a registered route", r)
		}
	}
}

// The classes of docs/DESIGN.md, "Write classes", which the table must keep (it may add routes, never move these).
func TestTheClassTableKeepsThePublishedClasses(t *testing.T) {
	want := map[string]writes.Class{
		"POST /api/volume": writes.Level, "POST /api/mute": writes.Level, "POST /api/source": writes.Level,
		"POST /api/stream/{cmd}": writes.Stream, "POST /api/streamer/output": writes.Stream, "POST /api/streamer/control": writes.Stream,
		"POST /api/streamer/volume-mode": writes.Stream, "POST /api/streamer/frontend": writes.Stream,
		"POST /api/play": writes.Stream, "POST /api/play/stop": writes.Stream,
		"PUT /api/peq": writes.Tone, "POST /api/peq/import": writes.Tone, "POST /api/peq/sets/{name}/apply": writes.Tone,
		"POST /api/peq/off": writes.Tone, "POST /api/peq/on": writes.Tone, "POST /api/delay": writes.Tone, "POST /api/trim": writes.Tone,
		"POST /api/roomeq/apply": writes.Tone, "POST /api/undo": writes.Tone,
		"POST /api/profile": writes.Profile, "POST /api/profile/bypass": writes.Profile, "POST /api/profile/duplicate": writes.Profile,
		"POST /api/profile/rename": writes.Profile, "POST /api/profile/delete": writes.Profile, "POST /api/profile/import": writes.Profile,
		"POST /api/correct/install": writes.Profile, "POST /api/import/fir": writes.Profile,
		"POST /api/setup": writes.Measure, "POST /api/measure/sweep": writes.Measure, "POST /api/measure/auto": writes.Measure,
		"POST /api/measure/stop": writes.Measure, "POST /api/live": writes.Measure, "POST /api/validate/now": writes.Measure,
		"POST /api/streamer/test": writes.Measure, "POST /api/restore-point/restore": writes.Measure, "POST /api/compare": writes.Measure,
		"POST /api/compare/{id}/select": writes.Measure, "POST /api/compare/{id}/trim": writes.Measure,
	}
	for r, c := range want {
		if got := gateway.WriteRoutes[r]; !got.Has(c) {
			t.Errorf("%s: classes %s, want %s among them", r, got, c)
		}
	}
}

// Playback, whatever the route (docs/DESIGN.md, "Write classes"): a test signal is measure, playing through a
// streamer is stream, and setting Master for it is level.
func TestPlaybackClassesAreTheSameOnEveryRoute(t *testing.T) {
	for r, want := range map[string]writes.Set{
		"POST /api/measure/sweep":      writes.Only(writes.Measure, writes.Level),
		"POST /api/measure/auto":       writes.Only(writes.Measure, writes.Stream, writes.Level),
		"POST /api/validate/now":       writes.Only(writes.Measure, writes.Stream, writes.Level),
		"POST /api/streamer/test":      writes.Only(writes.Measure, writes.Stream),
		"POST /api/play":               writes.Only(writes.Stream), // and by its body, below
		"POST /api/live":               writes.Only(writes.Measure),
		"POST /api/peq/import/preview": 0,
	} {
		if got, ok := gateway.WriteRoutes[r]; !ok || got != want {
			t.Errorf("%s: %s (listed %v), want %s", r, got, ok, want)
		}
	}
}

// What a request's body asks for counts: POST /api/play's test signal is measure, its levelDb or volumeDb level;
// POST /api/live plays a track (stream) unless it listens to the network player, and its volumeDb is level.
func TestABodyThatAsksForMoreNeedsMore(t *testing.T) {
	for _, c := range []struct {
		allowed writes.Set
		path    string
		body    string
		missing string // the refusal's classes, or "" for not refused here
	}{
		{writes.Only(writes.Stream), "/api/play", `{"kind":"sweep","levelDb":-40,"side":"L"}`, "level,measure"},
		{writes.Only(writes.Stream, writes.Measure), "/api/play", `{"kind":"noise","levelDb":-40}`, "level"},
		{writes.Only(writes.Stream, writes.Level), "/api/play", `{"kind":"tone","levelDb":-40}`, "measure"},
		{writes.Only(writes.Stream), "/api/play", `{"kind":"music","path":"x.flac","volumeDb":-40}`, "level"},
		{writes.Only(writes.Stream), "/api/play", `{"kind":"music","path":"x.flac"}`, ""},
		{writes.Only(writes.Measure), "/api/live", `{"source":"streamer"}`, ""},
		{writes.Only(writes.Measure), "/api/live", `{"path":"x.flac"}`, "stream"},
		{writes.Only(writes.Measure, writes.Stream), "/api/live", `{"path":"x.flac","volumeDb":-30}`, "level"},
		{0, "/api/play", `not json`, "stream"},
	} {
		fu := newFakeUnit(t)
		h := startWrites(t, fu, gateway.Config{}, c.allowed)
		before := len(fu.srv.Calls())
		code, out := h.do("POST", c.path, c.body)
		got := ""
		if code == http.StatusForbidden {
			cls, _ := out["classes"].([]any)
			for i, x := range cls {
				if i > 0 {
					got += ","
				}
				got += x.(string)
			}
		}
		if got != c.missing {
			t.Errorf("%s %s with %s: %d %v, want refused for %q", c.path, c.body, c.allowed, code, out, c.missing)
		}
		if c.missing != "" && len(fu.srv.Calls()) != before {
			t.Errorf("%s %s: the refusal reached the unit", c.path, c.body)
		}
		h.stop()
	}
}

// The DEQX's streamer reaches the wireless output's stream by itself; while that output is off (no stream class)
// it is refused, and nobody holds the unit's Master for it.
func TestTheWirelessStreamIsRefusedWithoutTheStreamClass(t *testing.T) {
	fu := newFakeUnit(t)
	cfg := gateway.Config{}
	cfg.Streamer.WirelessOut = true
	cfg.VolumioURL = newFakeVolumio(t).srv.URL
	h := startWrites(t, fu, cfg, writes.Only(writes.Measure))
	for _, p := range []string{"/api/streamer/live.flac", "/api/streamer/live.wav"} {
		code, _, body := h.raw("GET", p)
		if code != http.StatusForbidden || !strings.Contains(string(body), "--writes") {
			t.Errorf("GET %s: %d %s", p, code, body)
		}
	}
	if w := writeCalls(fu); len(w) != 0 {
		t.Errorf("unit writes %v", w)
	}
}

// The REW import's preview writes nothing: it needs no class, so a read-only gateway still shows what an import
// would leave on the unit.
func TestTheEQImportPreviewNeedsNoClass(t *testing.T) {
	fu := newFakeUnit(t)
	h := startWrites(t, fu, gateway.Config{}, 0)
	code, out := h.do("POST", "/api/peq/import/preview", `{"text":"Filter 1: ON PK Fc 100 Hz Gain -3.0 dB Q 2.00","channel":"L"}`)
	if code != 200 || out["imported"] != float64(1) {
		t.Fatalf("preview: %d %v", code, out)
	}
	if w := writeCalls(fu); len(w) != 0 {
		t.Errorf("unit writes %v", w)
	}
	if code, out := h.do("POST", "/api/peq/import", `{"text":"Filter 1: ON PK Fc 100 Hz Gain -3.0 dB Q 2.00","dryRun":true}`); code != http.StatusForbidden {
		t.Errorf("the import itself on a read-only gateway: %d %v", code, out)
	}
}

var pathParam = regexp.MustCompile(`\{[a-z]+\}`)

// writeCalls is every call the unit received that is not a read.
func writeCalls(fu *fakeUnit) []string {
	var out []string
	for _, c := range fu.srv.Calls() {
		if !strings.Contains(c.Method, ".get") {
			out = append(out, c.Method)
		}
	}
	return out
}

func TestAReadOnlyGatewayRefusesEveryClassedWriteBeforeTheUnit(t *testing.T) {
	fu := newFakeUnit(t)
	h := startWrites(t, fu, gateway.Config{}, writes.Set(0))
	before := len(fu.srv.Calls())
	snap := h.gw.Snapshot()
	for route, need := range gateway.WriteRoutes {
		if need == 0 {
			continue
		}
		method, path, _ := strings.Cut(route, " ")
		path = pathParam.ReplaceAllString(path, "x")
		code, out := h.do(method, path, `{}`)
		if code != http.StatusForbidden {
			t.Errorf("%s: %d %v, want 403", route, code, out)
			continue
		}
		// Every class the route needs is named (a body may add more), the first of them in "class".
		var named []string
		for _, c := range out["classes"].([]any) {
			named = append(named, c.(string))
		}
		msg, _ := out["error"].(string)
		for _, c := range need.List() {
			if !slices.Contains(named, string(c)) || !strings.Contains(msg, string(c)) {
				t.Errorf("%s: refusal %v does not name class %s", route, out, c)
			}
		}
		if !strings.Contains(msg, "--writes") || len(named) == 0 || out["class"] != named[0] {
			t.Errorf("%s: refusal %v", route, out)
		}
	}
	if after := fu.srv.Calls(); len(after) != before {
		t.Errorf("refused writes reached the unit: %d calls before, %d after (%v)", before, len(after), writeCalls(fu))
	}
	if s := h.gw.Snapshot(); s.Source != snap.Source || s.VolumeDB != snap.VolumeDB || s.Profile != snap.Profile || s.Activity != nil {
		t.Errorf("the state moved under refused writes: %+v", s)
	}
}

func TestAnAllowedClassPassesAndTheOthersDoNot(t *testing.T) {
	fu := newFakeUnit(t)
	h := startWrites(t, fu, gateway.Config{}, writes.Only(writes.Level))
	if code, out := h.do("POST", "/api/volume", `{"db":-30}`); code != 200 {
		t.Fatalf("volume with level allowed: %d %v", code, out)
	}
	if code, out := h.do("POST", "/api/trim", `{"channel":2,"db":-1}`); code != http.StatusForbidden || out["class"] != "tone" {
		t.Fatalf("trim with only level allowed: %d %v", code, out)
	}
	if got := writeCalls(fu); len(got) != 1 || !strings.Contains(got[0], "Vol") {
		t.Errorf("unit writes %v, want the one volume write", got)
	}
}

func TestWritesToTheGatewaysOwnFilesNeedNoClass(t *testing.T) {
	h := startWrites(t, newFakeUnit(t), gateway.Config{}, writes.Set(0))
	if code, out := h.do("PUT", "/api/prefs/favourite", `{"kind":"profile","name":"listening room","on":true}`); code == http.StatusForbidden {
		t.Fatalf("a favourite on a read-only gateway: %d %v", code, out)
	}
}

func TestReadsAreNeverGated(t *testing.T) {
	h := startWrites(t, newFakeUnit(t), gateway.Config{}, writes.Set(0))
	for _, p := range []string{"/api/state", "/api/info", "/api/peq/sets", "/api/measure"} {
		if code, out := h.do("GET", p, ""); code != 200 {
			t.Errorf("GET %s on a read-only gateway: %d %v", p, code, out)
		}
	}
}

// A run's own write passes through the restore point's bookkeeping, which reads the unit and may mark the run
// disturbed. A refused write must not get that far.
func TestARefusedRunWriteLeavesTheRestorePointAlone(t *testing.T) {
	fu := newFakeUnit(t)
	fu.perVariantPEQ = true
	h := startWrites(t, fu, gateway.Config{EQSetsPath: t.TempDir() + "/sets.json", RestorePointPath: t.TempDir() + "/rp.json", RestoreIdle: -1},
		writes.Only(writes.Measure))
	p := h.ok("POST", "/api/restore-point", `{"reason":"auto","run":"a1"}`)
	before := len(fu.srv.Calls())
	if code, out := h.as("a1", "PUT", "/api/peq", `{"bands":[`+bandA+`]}`); code != http.StatusForbidden {
		t.Fatalf("the run's EQ write with tone off: %d %v", code, out)
	}
	if after := len(fu.srv.Calls()); after != before {
		t.Errorf("a refused run write reached the unit (%d calls, were %d)", after, before)
	}
	if code, out := h.do("POST", "/api/restore-point/touch", `{"id":"`+p["id"].(string)+`"}`); code != 200 {
		t.Errorf("the run's touch after a refused write: %d %v (marked disturbed?)", code, out)
	}
}

func TestInfoAndStateSayWhichClassesAreAllowed(t *testing.T) {
	h := startWrites(t, newFakeUnit(t), gateway.Config{}, writes.Only(writes.Level, writes.Tone))
	_, info := h.do("GET", "/api/info", "")
	if got, _ := json.Marshal(info["writes"]); string(got) != `["level","tone"]` {
		t.Errorf("info writes = %s", got)
	}
	_, st := h.do("GET", "/api/state", "")
	if got, _ := json.Marshal(st["writes"]); string(got) != `["level","tone"]` {
		t.Errorf("state writes = %s", got)
	}
	ro := startWrites(t, newFakeUnit(t), gateway.Config{}, writes.Set(0))
	_, info = ro.do("GET", "/api/info", "")
	if got, _ := json.Marshal(info["writes"]); string(got) != `[]` {
		t.Errorf("read-only info writes = %s, want []", got)
	}
}

// The zero Config is read-only: a gateway built without saying what it may write writes nothing.
func TestTheZeroConfigIsReadOnly(t *testing.T) {
	gw := gateway.New(gateway.Config{RPCURL: "ws://127.0.0.1:1", Logger: quietLog()})
	srv := gw.Handler()
	req, _ := http.NewRequest("POST", "/api/volume", strings.NewReader(`{"db":-30}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("volume on a zero-Config gateway: %d %s", rec.Code, rec.Body)
	}
}

// The wireless output starts the DEQX's own streamer, which sets the unit's volume as it starts: a stream write that
// no route asks for (a test signal, a network player's music). Without the stream class it is not used, even when
// it was the output chosen before.
func TestTheWirelessOutputNeedsTheStreamClass(t *testing.T) {
	vol := newFakeVolumio(t)
	prefs := t.TempDir() + "/prefs.json"
	if err := os.WriteFile(prefs, []byte(`{"streamer":{"output":"wireless"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	spk := &speakers{}
	cfg := gateway.Config{PrefsPath: prefs, DataDir: t.TempDir(), CalDir: t.TempDir(), VolumioURL: vol.srv.URL}
	cfg.Streamer.Wired = spk
	cfg.Streamer.Restart = 50 * time.Millisecond
	cfg.Streamer.WirelessOut = true
	r := &streamerRig{harness: startWrites(t, newFakeUnit(t), cfg, writes.Only(writes.Measure)), spk: spk, prefs: prefs}
	st := r.state()
	if dig(st, "output", "selected") != "" || dig(st, "output", "wireless", "available") != false {
		t.Fatalf("output %v", st["output"])
	}
	if e, _ := dig(st, "output", "wireless", "error").(string); !strings.Contains(e, "--writes") || !strings.Contains(e, "stream") {
		t.Fatalf("wireless error %q", e)
	}
	// A test signal through the network player is a stream write itself now; refused, it plays nowhere.
	if code, out := r.do("POST", "/api/streamer/test", `{"signal":"sine","seconds":1}`); code != http.StatusForbidden {
		t.Fatalf("%d %v", code, out)
	}
	time.Sleep(300 * time.Millisecond)
	if p, _, _ := vol.snapshot(); len(p) != 0 {
		t.Fatalf("the DEQX's streamer was told to play %v", p)
	}
}
