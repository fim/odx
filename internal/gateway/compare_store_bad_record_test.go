package gateway_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fim/odx/internal/secret"
)

// A preference followed by turning the comparison into an ABX test must not make the store unreadable at the next
// restart. (Code review, 2026-11-14: the record was saved with both, the restore refused it, and with it the whole
// file, so no comparison could start until the file was removed.)
func TestAPreferenceThenABXStillRestoresAfterARestart(t *testing.T) {
	sc, h := newStoredCompare(t, &secret.Memory{})
	id := create(t, h, flatLoud)
	if code, out := h.do("POST", "/api/compare/"+id+"/prefer", `{"label":"B"}`); code != 200 {
		t.Fatalf("prefer: %d %v", code, out)
	}
	if code, out := h.do("POST", "/api/compare/"+id+"/abx", `{"trials":5}`); code != 200 {
		t.Fatalf("abx: %d %v", code, out)
	}
	h2, _ := sc.restart(h)
	_, list := h2.do("GET", "/api/compare", "")
	if list["storeError"] != nil {
		t.Fatalf("the store is unreadable after the restart: %v", list["storeError"])
	}
	active, _ := list["active"].(map[string]any)
	if active == nil || active["id"] != id || active["mode"] != "abx" || active["preference"] != nil {
		t.Fatalf("active after the restart: %v", list["active"])
	}
	if code, out := h2.do("POST", "/api/compare/"+id+"/end", `{}`); code != 200 {
		t.Fatalf("end: %d %v", code, out)
	}
	if code, out := h2.do("POST", "/api/compare", flatLoud); code != 200 {
		t.Fatalf("a new comparison: %d %v", code, out)
	}
}

// threeComparisons leaves a plain store holding two ended comparisons and one in progress, stops the gateway and
// returns the file's content and the three IDs, oldest first.
func threeComparisons(t *testing.T) (*storedCompare, *harness, map[string]any, []string) {
	t.Helper()
	sc, h := newStoredCompare(t, nil)
	var ids []string
	for i := 0; i < 3; i++ {
		id := create(t, h, flatLoud)
		ids = append(ids, id)
		if i < 2 {
			if code, out := h.do("POST", "/api/compare/"+id+"/end", `{}`); code != 200 {
				t.Fatalf("end: %d %v", code, out)
			}
		}
	}
	raw, err := os.ReadFile(sc.cfg.CompareStorePath)
	if err != nil {
		t.Fatal(err)
	}
	var f map[string]any
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f["comparisons"].([]any)) != 3 {
		t.Fatalf("the file holds %d comparisons", len(f["comparisons"].([]any)))
	}
	return sc, h, f, ids
}

// unreadableCopies are the copies of a comparisons file kept beside it when a record was dropped.
func unreadableCopies(t *testing.T, path string) []string {
	t.Helper()
	m, err := filepath.Glob(path + ".unreadable-*")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// One record that does not add up costs that comparison only: the others are restored, the one in progress resumes,
// comparisons can start, and the file as it was found is kept beside the store (the next save writes it without the
// record). The list says so.
func TestOneBadComparisonRecordIsDroppedAndTheRestKept(t *testing.T) {
	sc, h, f, ids := threeComparisons(t)
	f["comparisons"].([]any)[1].(map[string]any)["trims"] = []any{99.0, 0.0} // no session can reach a 99 dB trim
	bad, _ := json.Marshal(f)
	if err := os.WriteFile(sc.cfg.CompareStorePath, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	h2, _ := sc.restart(h)
	_, list := h2.do("GET", "/api/compare", "")
	if list["storeError"] != nil {
		t.Fatalf("the whole store was refused: %v", list["storeError"])
	}
	var got []string
	for _, c := range list["comparisons"].([]any) {
		got = append(got, c.(map[string]any)["id"].(string))
	}
	if len(got) != 2 || got[0] != ids[2] || got[1] != ids[0] {
		t.Fatalf("comparisons %v, want %s and %s", got, ids[2], ids[0])
	}
	if a, _ := list["active"].(map[string]any); a == nil || a["id"] != ids[2] {
		t.Fatalf("active %v, want %s", list["active"], ids[2])
	}
	if w, _ := list["storeWarning"].(string); !strings.Contains(w, ids[1]) || !strings.Contains(w, "trim") {
		t.Fatalf("the list does not say what was dropped: %v", list["storeWarning"])
	}
	copies := unreadableCopies(t, sc.cfg.CompareStorePath)
	if len(copies) != 1 {
		t.Fatalf("copies of the file as found: %v", copies)
	}
	if b, _ := os.ReadFile(copies[0]); !bytes.Equal(b, bad) {
		t.Fatal("the copy is not the file as it was found")
	}
	if st, _ := os.Stat(copies[0]); st.Mode().Perm() != 0o600 {
		t.Fatalf("the copy's mode is %v", st.Mode().Perm())
	}
	// The store works again: the comparison in progress ends, and a new one starts and is saved.
	if code, out := h2.do("POST", "/api/compare/"+ids[2]+"/end", `{}`); code != 200 {
		t.Fatalf("end: %d %v", code, out)
	}
	create(t, h2, flatLoud)
	now, _ := os.ReadFile(sc.cfg.CompareStorePath)
	if bytes.Contains(now, []byte(ids[1])) || !bytes.Contains(now, []byte(ids[0])) {
		t.Fatalf("the store after a save: %s", now)
	}
}

// When the record dropped is the comparison in progress, nothing is resumed; the others are kept.
func TestABadRecordOfTheComparisonInProgressEndsItOnly(t *testing.T) {
	sc, h, f, ids := threeComparisons(t)
	f["comparisons"].([]any)[2].(map[string]any)["ratings"] = []any{9.0, 0.0}
	bad, _ := json.Marshal(f)
	if err := os.WriteFile(sc.cfg.CompareStorePath, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	h2, _ := sc.restart(h)
	_, list := h2.do("GET", "/api/compare", "")
	if list["storeError"] != nil || list["active"] != nil || len(list["comparisons"].([]any)) != 2 {
		t.Fatalf("list %v", list)
	}
	if w, _ := list["storeWarning"].(string); !strings.Contains(w, ids[2]) || !strings.Contains(w, "in progress") {
		t.Fatalf("warning %v", list["storeWarning"])
	}
	if h2.gw.Snapshot().Compare != nil {
		t.Fatal("the dropped comparison was resumed")
	}
	if len(unreadableCopies(t, sc.cfg.CompareStorePath)) != 1 {
		t.Fatal("no copy of the file as found")
	}
	create(t, h2, flatLoud)
}

// A store with nothing wrong leaves no copy behind.
func TestAGoodComparisonStoreLeavesNoCopy(t *testing.T) {
	sc, h, _, _ := threeComparisons(t)
	h2, _ := sc.restart(h)
	_, list := h2.do("GET", "/api/compare", "")
	if list["storeWarning"] != nil || len(unreadableCopies(t, sc.cfg.CompareStorePath)) != 0 {
		t.Fatalf("warning %v, copies %v", list["storeWarning"], unreadableCopies(t, sc.cfg.CompareStorePath))
	}
}
