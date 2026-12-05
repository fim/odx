package gateway_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/gateway"
)

func startPrefs(t *testing.T, path string) *harness {
	t.Helper()
	return startWith(t, newFakeUnit(t), gateway.Config{PrefsPath: path, EQSetsPath: filepath.Join(filepath.Dir(path), "eq-sets.json")})
}

func getPrefs(t *testing.T, h *harness) map[string]any {
	t.Helper()
	code, out := h.do("GET", "/api/prefs", "")
	if code != 200 {
		t.Fatalf("GET /api/prefs: %d %v", code, out)
	}
	return out
}

// notesOf lists the texts of an item's notes in /api/prefs.
func notesOf(p map[string]any, kind, name string) []string {
	var out []string
	byKind, _ := p["notes"].(map[string]any)
	byName, _ := byKind[kind].(map[string]any)
	list, _ := byName[name].([]any)
	for _, n := range list {
		out = append(out, n.(map[string]any)["text"].(string))
	}
	return out
}

func favsOf(p map[string]any, kind string) []string {
	var out []string
	f, _ := p["favourites"].(map[string]any)
	list, _ := f[kind].([]any)
	for _, n := range list {
		out = append(out, n.(string))
	}
	return out
}

func orphanNames(p map[string]any) []string {
	var out []string
	list, _ := p["orphans"].([]any)
	for _, o := range list {
		m := o.(map[string]any)
		out = append(out, m["kind"].(string)+":"+m["name"].(string))
	}
	return out
}

func addNote(t *testing.T, h *harness, kind, name, text string) string {
	t.Helper()
	code, out := h.do("POST", "/api/prefs/notes", `{"kind":"`+kind+`","name":`+jsonString(name)+`,"text":`+jsonString(text)+`}`)
	if code != 200 {
		t.Fatalf("note on %s %s: %d %v", kind, name, code, out)
	}
	return out["id"].(string)
}

func favourite(t *testing.T, h *harness, kind, name string, on bool) {
	t.Helper()
	on2 := "false"
	if on {
		on2 = "true"
	}
	if code, out := h.do("PUT", "/api/prefs/favourite", `{"kind":"`+kind+`","name":`+jsonString(name)+`,"on":`+on2+`}`); code != 200 {
		t.Fatalf("favourite %s %s: %d %v", kind, name, code, out)
	}
}

func TestFavouritesAndNotesSurviveARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prefs.json")
	h := startPrefs(t, path)
	if code, out := h.do("PUT", "/api/peq/sets/micstand", `{"bands":[]}`); code != 200 {
		t.Fatalf("set: %d %v", code, out)
	}
	favourite(t, h, "profile", "listening room", true)
	favourite(t, h, "eqset", "micstand", true)
	code, n := h.do("POST", "/api/prefs/notes", `{"kind":"profile","name":"listening room","text":"warmer than the micstand","author":"Alex's phone"}`)
	if code != 200 || n["text"] != "warmer than the micstand" || n["author"] != "Alex's phone" || n["at"] == nil {
		t.Fatalf("note: %d %v", code, n)
	}
	h2 := startPrefs(t, path) // a second gateway on the same file: what a restart reads
	p := getPrefs(t, h2)
	if got := favsOf(p, "profile"); len(got) != 1 || got[0] != "listening room" {
		t.Fatalf("favourite profiles %v", got)
	}
	if got := favsOf(p, "eqset"); len(got) != 1 || got[0] != "micstand" {
		t.Fatalf("favourite sets %v", got)
	}
	if got := notesOf(p, "profile", "listening room"); len(got) != 1 || got[0] != "warmer than the micstand" {
		t.Fatalf("notes %v", got)
	}
}

func TestNotesCanBeEditedAndDeleted(t *testing.T) {
	h := startPrefs(t, filepath.Join(t.TempDir(), "prefs.json"))
	id := addNote(t, h, "profile", "listening room", "first")
	before := h.gw.Snapshot().PrefsRev
	code, out := h.do("PUT", "/api/prefs/notes/"+id, `{"text":"first, edited"}`)
	if code != 200 || out["text"] != "first, edited" || out["edited"] == nil {
		t.Fatalf("edit: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.PrefsRev > before }) // clients learn of the change from the snapshot
	if got := notesOf(getPrefs(t, h), "profile", "listening room"); len(got) != 1 || got[0] != "first, edited" {
		t.Fatalf("after edit %v", got)
	}
	if code, out := h.do("DELETE", "/api/prefs/notes/"+id, `{}`); code != 200 {
		t.Fatalf("delete: %d %v", code, out)
	}
	if code, _ := h.do("DELETE", "/api/prefs/notes/"+id, `{}`); code != http.StatusNotFound {
		t.Fatalf("delete again: %d", code)
	}
	if code, _ := h.do("PUT", "/api/prefs/notes/"+id, `{"text":"x"}`); code != http.StatusNotFound {
		t.Fatalf("edit a deleted note: %d", code)
	}
}

func TestPrefsNeedAnExistingItemAndValidInput(t *testing.T) {
	h := startPrefs(t, filepath.Join(t.TempDir(), "prefs.json"))
	for _, c := range []struct {
		method, path, body string
		want               int
	}{
		{"PUT", "/api/prefs/favourite", `{"kind":"profile","name":"no such profile","on":true}`, 404},
		{"PUT", "/api/prefs/favourite", `{"kind":"eqset","name":"no such set","on":true}`, 404},
		{"PUT", "/api/prefs/favourite", `{"kind":"measurement","name":"m1","on":true}`, 400},
		{"PUT", "/api/prefs/favourite", `{"kind":"speaker","name":"x","on":true}`, 400},
		{"PUT", "/api/prefs/favourite", `{"kind":"profile","name":"listening room"}`, 400}, // on is required
		{"POST", "/api/prefs/notes", `{"kind":"profile","name":"no such profile","text":"x"}`, 404},
		{"POST", "/api/prefs/notes", `{"kind":"measurement","name":"m404","text":"x"}`, 404},
		{"POST", "/api/prefs/notes", `{"kind":"compare","name":"c404","text":"x"}`, 404},
		{"POST", "/api/prefs/notes", `{"kind":"profile","name":"listening room","text":""}`, 400},
		{"POST", "/api/prefs/notes", `{"kind":"profile","name":"listening room","text":` + jsonString(strings.Repeat("x", 501)) + `}`, 400},
		{"POST", "/api/prefs/notes", `{"kind":"profile","name":"listening room","text":"x","colour":"red"}`, 400},
	} {
		if code, out := h.do(c.method, c.path, c.body); code != c.want {
			t.Errorf("%s %s %s: %d %v, want %d", c.method, c.path, c.body, code, out, c.want)
		}
	}
	// The write guard covers these like every write.
	if code, _ := h.doWith("PUT", "/api/prefs/favourite", `{"kind":"profile","name":"listening room","on":true}`, map[string]string{"Content-Type": "text/plain"}); code != http.StatusUnsupportedMediaType {
		t.Errorf("non-JSON write: %d", code)
	}
}

func TestRenamingAProfileMovesItsFavouriteAndNotes(t *testing.T) {
	h := startPrefs(t, filepath.Join(t.TempDir(), "prefs.json"))
	favourite(t, h, "profile", "listening room", true)
	addNote(t, h, "profile", "listening room", "the good one")
	h.do("POST", "/api/profile/rename", `{"from":"listening room","to":"lounge"}`) // the unit answers -2 but renames
	h.waitFor(hasProfile("lounge"))
	p := getPrefs(t, h)
	if got := favsOf(p, "profile"); len(got) != 1 || got[0] != "lounge" {
		t.Fatalf("favourites %v", got)
	}
	if got := notesOf(p, "profile", "lounge"); len(got) != 1 {
		t.Fatalf("notes under the new name %v", got)
	}
	if got := notesOf(p, "profile", "listening room"); len(got) != 0 {
		t.Fatalf("notes left under the old name %v", got)
	}
}

// A deleted profile's notes are kept aside, not lost, and a new profile that takes its name starts clean.
func TestDeletingAProfileOrphansItsNotesAndANewOneOfThatNameStartsClean(t *testing.T) {
	h := startPrefs(t, filepath.Join(t.TempDir(), "prefs.json"))
	favourite(t, h, "profile", "listening room", true)
	addNote(t, h, "profile", "listening room", "about the old one")
	if code, out := h.do("POST", "/api/profile/delete", `{"name":"listening room"}`); code != 200 {
		t.Fatalf("delete: %d %v", code, out)
	}
	p := getPrefs(t, h)
	if got := orphanNames(p); len(got) != 1 || got[0] != "profile:listening room" {
		t.Fatalf("orphans %v", got)
	}
	if len(favsOf(p, "profile")) != 0 || len(notesOf(p, "profile", "listening room")) != 0 {
		t.Fatalf("still attached: %v", p)
	}
	// The vendor app (or a rename) brings a profile of that name back: it inherits nothing.
	setFake(h, func(f *fakeUnit) { f.files = append(f.files, "listening room.wav") })
	h.unit.push("FilterManager.refreshProfile", "listening room.wav")
	h.waitFor(hasProfile("listening room"))
	p = getPrefs(t, h)
	if len(notesOf(p, "profile", "listening room")) != 0 || len(favsOf(p, "profile")) != 0 {
		t.Fatalf("the new profile inherited: %v", p)
	}
	// The orphan can be restored onto it on request.
	id := p["orphans"].([]any)[0].(map[string]any)["id"].(string)
	if code, out := h.do("POST", "/api/prefs/orphans/"+id+"/restore", `{}`); code != 200 {
		t.Fatalf("restore: %d %v", code, out)
	}
	p = getPrefs(t, h)
	if len(notesOf(p, "profile", "listening room")) != 1 || len(favsOf(p, "profile")) != 1 || len(orphanNames(p)) != 0 {
		t.Fatalf("after restore: %v", p)
	}
}

// A profile that disappears from the unit without going through the gateway (the vendor app deleted or renamed
// it) has its notes set aside too.
func TestAProfileGoneFromTheUnitOutsideTheGatewayIsOrphaned(t *testing.T) {
	h := startPrefs(t, filepath.Join(t.TempDir(), "prefs.json"))
	addNote(t, h, "profile", "listening room", "note")
	setFake(h, func(f *fakeUnit) {
		f.files = []string{"tweeter_protected_allpass.wav", "headphones.wav"}
	})
	h.unit.push("FilterManager.refreshProfile", "x")
	h.waitFor(func(s gateway.Snapshot) bool { return !hasProfile("listening room")(s) })
	deadline := time.Now().Add(3 * time.Second)
	for len(orphanNames(getPrefs(t, h))) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("not orphaned: %v", getPrefs(t, h))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDuplicatingAProfileDoesNotCopyItsNotes(t *testing.T) {
	h := startPrefs(t, filepath.Join(t.TempDir(), "prefs.json"))
	favourite(t, h, "profile", "listening room", true)
	addNote(t, h, "profile", "listening room", "x")
	if code, out := h.do("POST", "/api/profile/duplicate", `{"name":"listening room"}`); code != 200 {
		t.Fatalf("dup: %d %v", code, out)
	}
	p := getPrefs(t, h)
	if len(notesOf(p, "profile", "listening room-copy")) != 0 || len(favsOf(p, "profile")) != 1 || len(notesOf(p, "profile", "listening room")) != 1 {
		t.Fatalf("%v", p)
	}
}

func TestEQSetRenameDeleteAndANewSetOfAnOldName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "prefs.json")
	// Notes left in the file under a set name that no longer exists (say, the sets file was replaced).
	if err := os.WriteFile(path, []byte(`{"version":1,"notes":{"eqset":{"room":[{"id":"nold","text":"old room","at":"2026-11-01T10:00:00Z"}]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startPrefs(t, path)
	if code, out := h.do("PUT", "/api/peq/sets/room", `{"bands":[]}`); code != 200 {
		t.Fatalf("save: %d %v", code, out)
	}
	p := getPrefs(t, h)
	if len(notesOf(p, "eqset", "room")) != 0 || len(orphanNames(p)) != 1 {
		t.Fatalf("a new set inherited old notes: %v", p)
	}
	favourite(t, h, "eqset", "room", true)
	addNote(t, h, "eqset", "room", "tight bass")
	// Saving over an existing set keeps its notes: it is the same set, edited.
	if code, out := h.do("PUT", "/api/peq/sets/room", `{"bands":[{"Fc":50,"dB":-3,"Q":2}]}`); code != 200 {
		t.Fatalf("resave: %d %v", code, out)
	}
	if got := notesOf(getPrefs(t, h), "eqset", "room"); len(got) != 1 {
		t.Fatalf("resaving dropped the notes: %v", got)
	}
	// Rename: the set and its notes and favourite move.
	code, out := h.do("POST", "/api/peq/sets/room/rename", `{"to":"room 9 Nov"}`)
	if code != 200 || out["name"] != "room 9 Nov" {
		t.Fatalf("rename: %d %v", code, out)
	}
	names, _ := setNames(t, h)
	if strings.Join(names, ",") != "room 9 Nov:1" {
		t.Fatalf("sets %v", names)
	}
	p = getPrefs(t, h)
	if got := favsOf(p, "eqset"); len(got) != 1 || got[0] != "room 9 Nov" || len(notesOf(p, "eqset", "room 9 Nov")) != 1 {
		t.Fatalf("after rename %v", p)
	}
	for _, c := range []struct {
		path, body string
		want       int
	}{
		{"/api/peq/sets/nope/rename", `{"to":"x"}`, 404},
		{"/api/peq/sets/room%209%20Nov/rename", `{"to":"off"}`, 400},
		{"/api/peq/sets/room%209%20Nov/rename", `{"to":""}`, 400},
	} {
		if code, out := h.do("POST", c.path, c.body); code != c.want {
			t.Errorf("%s %s: %d %v", c.path, c.body, code, out)
		}
	}
	if code, out := h.do("PUT", "/api/peq/sets/other", `{"bands":[]}`); code != 200 {
		t.Fatalf("save: %d %v", code, out)
	}
	if code, _ := h.do("POST", "/api/peq/sets/other/rename", `{"to":"room 9 Nov"}`); code != http.StatusConflict {
		t.Errorf("renaming onto an existing set: %d", code)
	}
	// Delete: the notes go to the orphans, the favourite goes.
	if code, out := h.do("DELETE", "/api/peq/sets/room%209%20Nov", `{}`); code != 200 {
		t.Fatalf("delete: %d %v", code, out)
	}
	p = getPrefs(t, h)
	if len(favsOf(p, "eqset")) != 0 || len(orphanNames(p)) != 2 {
		t.Fatalf("after delete %v", p)
	}
	// Orphans can be cleared, one or all.
	if code, out := h.do("DELETE", "/api/prefs/orphans", `{}`); code != 200 {
		t.Fatalf("clear: %d %v", code, out)
	}
	if got := orphanNames(getPrefs(t, h)); len(got) != 0 {
		t.Fatalf("after clearing %v", got)
	}
}

func TestADeletedMeasurementsNotesAreOrphaned(t *testing.T) {
	dir := t.TempDir()
	storeSeat(t, dir, "m1", -1, time.Now())
	h := startWith(t, newFakeUnit(t), gateway.Config{DataDir: dir, PrefsPath: filepath.Join(t.TempDir(), "prefs.json")})
	addNote(t, h, "measurement", "m1", "mic 10 cm low")
	if code, out := h.do("DELETE", "/api/measure/m1", `{}`); code != 200 {
		t.Fatalf("delete: %d %v", code, out)
	}
	p := getPrefs(t, h)
	if got := orphanNames(p); len(got) != 1 || got[0] != "measurement:m1" || len(notesOf(p, "measurement", "m1")) != 0 {
		t.Fatalf("%v", p)
	}
}

func TestComparisonNotesAndAbandon(t *testing.T) {
	h := startCompareWith(t, gateway.Config{PrefsPath: filepath.Join(t.TempDir(), "prefs.json")})
	id := create(t, h, flatLoud)
	addNote(t, h, "compare", id, "B sounded wider")
	if code, out := h.do("DELETE", "/api/compare/"+id, `{}`); code != 200 {
		t.Fatalf("abandon: %d %v", code, out)
	}
	if got := orphanNames(getPrefs(t, h)); len(got) != 1 || got[0] != "compare:"+id {
		t.Fatalf("orphans %v", got)
	}
}

// Favourites and notes say nothing about what is playing, so a blind test cannot be read from them: the answers
// are the same whichever contender plays, and nothing in the snapshot that clients see changes with it beyond what
// the comparison itself shows.
func TestPrefsDoNotRevealTheBlindContender(t *testing.T) {
	h := startCompareWith(t, gateway.Config{PrefsPath: filepath.Join(t.TempDir(), "prefs.json")})
	favourite(t, h, "profile", "loud", true)
	addNote(t, h, "profile", "flat", "reference")
	addNote(t, h, "eqset", "bass", "boomy")
	id := create(t, h, `{"mode":"blind","contenders":[{"profile":"flat","eq":"bass"},{"profile":"loud","eq":"bass"}]}`)
	answers := map[string]string{}
	for _, l := range []string{"1", "2"} {
		sel(t, h, id, l)
		h.waitFor(func(s gateway.Snapshot) bool { return s.Compare != nil && s.Compare.Current == l })
		_, p := h.do("GET", "/api/prefs", "")
		_, st := h.do("GET", "/api/state", "")
		pb, _ := json.Marshal(p)
		lb, _ := json.Marshal(map[string]any{"sourceLabels": st["sourceLabels"], "prefsRev": st["prefsRev"]})
		answers[l] = string(pb) + string(lb)
	}
	if answers["1"] != answers["2"] {
		t.Fatalf("the answers differ with the contender:\n1: %s\n2: %s", answers["1"], answers["2"])
	}
	// Notes and favourites may still be written during the test (they change nothing that is heard) ...
	addNote(t, h, "compare", id, "2 is brighter")
	// ... but renaming a set a comparison may play is refused, as every EQ-set write is.
	if code, _ := h.do("POST", "/api/peq/sets/bass/rename", `{"to":"bass 2"}`); code != http.StatusConflict {
		t.Fatalf("set rename during a blind test: %d", code)
	}
}

func TestAnUnreadablePrefsFileIsReportedAndNeverOverwritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prefs.json")
	const bad = `{"favourites": [`
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	h := startPrefs(t, path)
	code, out := h.do("GET", "/api/prefs", "")
	if code != 500 || !strings.Contains(out["error"].(string), path) {
		t.Fatalf("GET: %d %v", code, out)
	}
	if code, _ := h.do("PUT", "/api/prefs/favourite", `{"kind":"profile","name":"listening room","on":true}`); code != 500 {
		t.Fatalf("write: %d", code)
	}
	// Profile operations still work; they just cannot file anything.
	if code, out := h.do("POST", "/api/profile/duplicate", `{"name":"listening room"}`); code != 200 {
		t.Fatalf("duplicate: %d %v", code, out)
	}
	if code, out := h.do("POST", "/api/profile/delete", `{"name":"listening room-copy"}`); code != 200 {
		t.Fatalf("delete: %d %v", code, out)
	}
	if b, _ := os.ReadFile(path); string(b) != bad {
		t.Fatalf("the file was rewritten: %s", b)
	}
}
