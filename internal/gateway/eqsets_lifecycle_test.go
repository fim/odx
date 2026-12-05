package gateway_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/fim/odx/internal/fir/firtest"
	"github.com/fim/odx/internal/gateway"
	"github.com/fim/odx/internal/unit"
)

// stashesOnDisk lists the persisted stashes as "profile:bands" ("profile (bypassed):bands"), sorted.
func stashesOnDisk(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Off []struct {
			Profile  string `json:"profile"`
			Bypassed bool   `json:"bypassed"`
			Bands    []any  `json:"bands"`
		} `json:"off"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, st := range f.Off {
		name := st.Profile
		if st.Bypassed {
			name += " (bypassed)"
		}
		out = append(out, name+":"+strconv.Itoa(len(st.Bands)))
	}
	slices.Sort(out)
	return out
}

// offOn selects a variant, gives it bands and turns its EQ off.
func offOn(t *testing.T, h *harness, profile string, bypass bool, bands string) {
	t.Helper()
	selectProfile(t, h, profile, bypass)
	if code, out := h.do("PUT", "/api/peq", `{"bands":`+bands+`}`); code != 200 {
		t.Fatalf("PUT: %d %v", code, out)
	}
	if code, out := h.do("POST", "/api/peq/off", `{}`); code != 200 {
		t.Fatalf("off: %d %v", code, out)
	}
}

func writeEQFile(t *testing.T, path, doc string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
}

func hasProfile(name string) func(gateway.Snapshot) bool {
	return func(s gateway.Snapshot) bool {
		return slices.ContainsFunc(s.Profiles, func(p unit.Profile) bool { return p.Name == name })
	}
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestRenamingAProfileMovesBothVariantsStashes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	h := startSets(t, path)
	offOn(t, h, "listening room", false, `[{"Fc":120,"dB":-3,"Q":2}]`)
	offOn(t, h, "listening room", true, `[{"Fc":200,"dB":-2,"Q":2},{"Fc":300,"dB":-2,"Q":2}]`)
	selectProfile(t, h, "tweeter_protected_allpass", false)
	h.do("POST", "/api/profile/rename", `{"from":"listening room","to":"lounge"}`) // the unit answers -2 but renames
	h.waitFor(hasProfile("lounge"))
	if got := strings.Join(stashesOnDisk(t, path), ","); got != "lounge (bypassed):2,lounge:1" {
		t.Fatalf("stashes after rename: %s", got)
	}
	selectProfile(t, h, "lounge", true)
	if !h.gw.Snapshot().PEQOff {
		t.Fatal("the renamed bypass variant is not off")
	}
	if code, out := h.do("POST", "/api/peq/on", `{}`); code != 200 || len(out["bands"].([]any)) != 2 {
		t.Fatalf("on (bypassed): %d %v", code, out)
	}
	selectProfile(t, h, "lounge", false)
	if code, out := h.do("POST", "/api/peq/on", `{}`); code != 200 || len(out["bands"].([]any)) != 1 {
		t.Fatalf("on: %d %v", code, out)
	}
}

func TestRenamingOntoANameWithAnOrphanedStashDropsTheOrphan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	writeEQFile(t, path, `{"sets":{},"off":[{"profile":"lounge","bypassed":false,"bands":[{"Fc":50,"dB":-1,"Q":1}]}]}`)
	h := startSets(t, path)
	h.do("POST", "/api/profile/rename", `{"from":"listening room","to":"lounge"}`)
	h.waitFor(hasProfile("lounge"))
	if got := stashesOnDisk(t, path); len(got) != 0 {
		t.Fatalf("stashes after rename: %v", got)
	}
}

func TestDeletingAProfileDropsItsStashes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	h := startSets(t, path)
	offOn(t, h, "listening room", false, `[{"Fc":120,"dB":-3,"Q":2}]`)
	offOn(t, h, "listening room", true, `[{"Fc":200,"dB":-2,"Q":2}]`)
	offOn(t, h, "tweeter_protected_allpass", false, `[{"Fc":90,"dB":-2,"Q":2}]`)
	if code, out := h.do("POST", "/api/profile/delete", `{"name":"listening room"}`); code != 200 {
		t.Fatalf("delete: %d %v", code, out)
	}
	if got := strings.Join(stashesOnDisk(t, path), ","); got != "tweeter_protected_allpass:1" {
		t.Fatalf("stashes after delete: %s", got)
	}
}

func TestImportingAProfileDropsAnOrphanedStashForItsName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	writeEQFile(t, path, `{"sets":{},"off":[{"profile":"lounge","bypassed":false,"bands":[{"Fc":50,"dB":-1,"Q":1}]},`+
		`{"profile":"lounge","bypassed":true,"bands":[]},{"profile":"listening room","bypassed":false,"bands":[]}]}`)
	h := startSets(t, path)
	b := firtest.Profile()
	var p map[string]any
	_ = json.Unmarshal(b, &p)
	req, _ := json.Marshal(map[string]any{"profile": p, "name": "lounge"})
	if code, out := h.do("POST", "/api/profile/import", string(req)); code != 200 {
		t.Fatalf("import: %d %v", code, out)
	}
	if got := strings.Join(stashesOnDisk(t, path), ","); got != "listening room:0" {
		t.Fatalf("stashes after import: %s", got)
	}
	selectProfile(t, h, "lounge", false)
	if h.gw.Snapshot().PEQOff {
		t.Fatal("the new profile inherited an old off state")
	}
}

func TestDuplicatingAProfileDoesNotCopyItsStash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	// An orphan left under the name the copy will get ("<name>-copy") must not become the copy's.
	writeEQFile(t, path, `{"sets":{},"off":[{"profile":"listening room-copy","bypassed":false,"bands":[{"Fc":50,"dB":-1,"Q":1}]}]}`)
	h := startSets(t, path)
	offOn(t, h, "listening room", false, `[{"Fc":120,"dB":-3,"Q":2}]`)
	if code, out := h.do("POST", "/api/profile/duplicate", `{"name":"listening room"}`); code != 200 {
		t.Fatalf("duplicate: %d %v", code, out)
	}
	h.waitFor(hasProfile("listening room-copy"))
	if got := strings.Join(stashesOnDisk(t, path), ","); got != "listening room:1" {
		t.Fatalf("stashes after duplicate: %s", got)
	}
	selectProfile(t, h, "listening room-copy", false)
	if h.gw.Snapshot().PEQOff {
		t.Fatal("the copy shows an off state")
	}
}

// An EQ sets file that cannot be read holds no stash the gateway knows of: profile operations go ahead without it.
func TestProfileOperationsDoNotDependOnAReadableEQFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	writeEQFile(t, path, "{not json")
	h := startSets(t, path)
	if code, out := h.do("POST", "/api/profile/duplicate", `{"name":"listening room"}`); code != 200 {
		t.Fatalf("duplicate: %d %v", code, out)
	}
	b := firtest.Profile()
	var p map[string]any
	_ = json.Unmarshal(b, &p)
	req, _ := json.Marshal(map[string]any{"profile": p, "name": "lounge"})
	if code, out := h.do("POST", "/api/profile/import", string(req)); code != 200 {
		t.Fatalf("import: %d %v", code, out)
	}
	if b, _ := os.ReadFile(path); string(b) != "{not json" {
		t.Fatalf("file changed: %q", b)
	}
}

// When the unit cannot say which variant is active, a write still happens but no stash is touched: dropping a
// guessed variant's stash could destroy the only copy of its bands.
func TestAWriteWithAnUnknownVariantLeavesEveryStashAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	h := startSets(t, path)
	offOn(t, h, "tweeter_protected_allpass", false, `[{"Fc":120,"dB":-3,"Q":2}]`)
	setFake(h, func(f *fakeUnit) { f.current = "" })
	if code, out := h.do("PUT", "/api/peq", `{"bands":[{"Fc":800,"dB":1,"Q":1}]}`); code != 200 {
		t.Fatalf("PUT: %d %v", code, out)
	}
	if ub := h.unit.unitPEQ(); len(ub) != 1 || ub[0]["Fc"] != 800.0 {
		t.Fatalf("the write did not happen: %v", ub)
	}
	if got := strings.Join(stashesOnDisk(t, path), ","); got != "tweeter_protected_allpass:1" {
		t.Fatalf("stashes: %s", got)
	}
}

// While off, the unit's EQ is empty and the real bands are in the stash: a read-modify-write must merge with those,
// or the channel it does not touch loses its bands.
func TestAREWImportWhileOffMergesWithTheStashedBands(t *testing.T) {
	h := startSets(t, "")
	h.do("PUT", "/api/peq", `{"bands":[{"Fc":120,"dB":-3,"Q":2,"channel":"R"},{"Fc":60,"dB":-2,"Q":5,"channel":"R"}]}`)
	h.do("POST", "/api/peq/off", `{}`)
	code, out := h.do("POST", "/api/peq/import", `{"channel":"L","text":`+jsonString("Filter 1: ON PK Fc 100 Hz Gain -1 dB Q 1\n")+`}`)
	if code != 200 {
		t.Fatalf("import: %d %v", code, out)
	}
	ub := h.unit.unitPEQ()
	if len(ub) != 3 || ub[0]["channel"] != "R" || ub[1]["channel"] != "R" || ub[2]["channel"] != "L" {
		t.Fatalf("unit bands = %v", ub)
	}
	if _, off := setNames(t, h); off || h.gw.Snapshot().PEQOff {
		t.Fatal("the EQ is back on with the merged bands, but the gateway still says off")
	}
	if code, _ := h.do("POST", "/api/peq/on", `{}`); code != http.StatusConflict {
		t.Fatalf("the stash survived the merge: %d", code)
	}
}

func TestSetNamesReservedByTheAnalysisEQParameterAreRefused(t *testing.T) {
	h := startSets(t, "")
	for _, name := range []string{"off", "unit", "OFF", "Unit", "%20unit%20"} {
		if code, out := h.do("PUT", "/api/peq/sets/"+name, `{"bands":[]}`); code != 400 {
			t.Errorf("%q: %d %v", name, code, out)
		}
	}
	if code, _ := h.do("PUT", "/api/peq/sets/units", `{"bands":[]}`); code != 200 {
		t.Fatal("a name merely containing a reserved word was refused")
	}
}

func eqSetsOff(t *testing.T, gw *gateway.Gateway) any {
	t.Helper()
	srv := httptest.NewServer(gw.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/peq/sets")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out["off"]
}

// A gateway that starts while the unit is offline must not say the EQ is on when the variant it last saw has a
// stash.
func TestOffStateIsKnownAtStartupFromTheLastSeenVariant(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	h := startSets(t, path)
	offOn(t, h, "listening room", true, `[{"Fc":120,"dB":-3,"Q":2}]`)

	gw := gateway.New(gateway.Config{EQSetsPath: path, Logger: quietLog()}) // never runs: the unit stays offline
	if !gw.Snapshot().PEQOff {
		t.Fatal("offline at startup, the snapshot says the EQ is on")
	}
	if off := eqSetsOff(t, gw); off != true {
		t.Fatalf("GET /api/peq/sets offline at startup: off = %v", off)
	}

	// The last variant seen has no stash: off is false.
	selectProfile(t, h, "tweeter_protected_allpass", false)
	gw2 := gateway.New(gateway.Config{EQSetsPath: path, Logger: quietLog()})
	if gw2.Snapshot().PEQOff || eqSetsOff(t, gw2) != false {
		t.Fatal("off reported for a variant without a stash")
	}
}

func TestNoOffClaimAtStartupWithoutALastSeenVariant(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	writeEQFile(t, path, `{"sets":{},"off":[{"profile":"lounge","bypassed":false,"bands":[]}]}`)
	gw := gateway.New(gateway.Config{EQSetsPath: path, Logger: quietLog()})
	if gw.Snapshot().PEQOff {
		t.Fatal("off claimed without knowing which variant was active")
	}
}
