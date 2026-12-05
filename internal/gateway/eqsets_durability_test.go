package gateway_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fim/odx/internal/secret"
)

// A set the comparison in progress plays cannot be deleted under it, as it cannot be renamed: the comparison plays
// its sets by name, and the next switch would fail. Once it has ended the set can go. (Code review, 2026-11-14.)
func TestDeletingASetTheComparisonInProgressPlaysIsRefused(t *testing.T) {
	for _, mode := range []string{"ab", "blind"} {
		t.Run(mode, func(t *testing.T) {
			_, h := newStoredCompare(t, &secret.Memory{})
			if code, out := h.do("PUT", "/api/peq/sets/other", `{"bands":[]}`); code != 200 {
				t.Fatalf("set: %d %v", code, out)
			}
			id := create(t, h, `{"mode":"`+mode+`","contenders":[{"profile":"flat","eq":"bass"},{"profile":"loud","eq":"off"}]}`)
			code, out := h.do("DELETE", "/api/peq/sets/bass", "")
			msg, _ := out["error"].(string)
			if code != 409 || !strings.Contains(msg, `the comparison in progress plays EQ set "bass"`) {
				t.Fatalf("delete of a set in use: %d %v", code, out)
			}
			// Nothing in the refusal says which label plays it.
			for _, leak := range []string{"flat", "loud", "label"} {
				if strings.Contains(msg, leak) {
					t.Fatalf("the refusal names %q: %s", leak, msg)
				}
			}
			if names, _ := setNames(t, h); len(names) != 2 {
				t.Fatalf("sets after the refusal: %v", names)
			}
			// A set it does not play goes as usual.
			if code, out := h.do("DELETE", "/api/peq/sets/other", ""); code != 200 {
				t.Fatalf("delete of a set not in use: %d %v", code, out)
			}
			if code, out := h.do("POST", "/api/compare/"+id+"/end", `{}`); code != 200 {
				t.Fatalf("end: %d %v", code, out)
			}
			if code, out := h.do("DELETE", "/api/peq/sets/bass", ""); code != 200 {
				t.Fatalf("delete after the comparison ended: %d %v", code, out)
			}
		})
	}
}

func setsWarning(t *testing.T, h *harness) string {
	t.Helper()
	code, out := h.do("GET", "/api/peq/sets", "")
	if code != 200 {
		t.Fatalf("list: %d %v", code, out)
	}
	w, _ := out["warning"].(string)
	return w
}

// Every save keeps the previous good file as <file>.bak, and neither is ever left half-written (a 0600 temporary
// file, synced, then renamed: no stray temporary file stays behind).
func TestSavingSetsKeepsThePreviousFileAsBak(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "eq-sets.json")
	h := startSets(t, path)
	if code, out := h.do("PUT", "/api/peq/sets/one", `{"bands":[{"Fc":50,"dB":-3,"Q":2}]}`); code != 200 {
		t.Fatalf("save: %d %v", code, out)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if code, out := h.do("PUT", "/api/peq/sets/two", `{"bands":[]}`); code != 200 {
		t.Fatalf("save: %d %v", code, out)
	}
	bak, err := os.ReadFile(path + ".bak")
	if err != nil || string(bak) != string(first) {
		t.Fatalf(".bak is not the previous file (%v):\n%s\nwant\n%s", err, bak, first)
	}
	var now struct {
		Sets map[string]any `json:"sets"`
	}
	b, _ := os.ReadFile(path)
	if err := json.Unmarshal(b, &now); err != nil || len(now.Sets) != 2 {
		t.Fatalf("the file after the second save (%v): %s", err, b)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != "eq-sets.json" && e.Name() != "eq-sets.json.bak" {
			t.Errorf("left behind: %s", e.Name())
		}
	}
	if w := setsWarning(t, h); w != "" {
		t.Errorf("a warning with nothing wrong: %s", w)
	}
}

// A sets file found empty or corrupt (a crash or a full disk mid-write, before saves were synced) is replaced by the
// backup when there is a readable one, and the gateway says so: in the list's warning, never silently. The file as it
// was found is kept beside it, and the sets can be changed again.
func TestAnEmptyOrCorruptSetsFileLoadsTheBackupAndSaysSo(t *testing.T) {
	for name, content := range map[string]string{"empty": "", "corrupt": `{"sets":{"one":[{"Fc":50`} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "eq-sets.json")
			h := startSets(t, path)
			for _, set := range []string{"one", "two"} {
				if code, out := h.do("PUT", "/api/peq/sets/"+set, `{"bands":[{"Fc":50,"dB":-3,"Q":2}]}`); code != 200 {
					t.Fatalf("save: %d %v", code, out)
				}
			}
			h.stop()
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			h = startSets(t, path)
			names, _ := setNames(t, h)
			if len(names) != 1 || names[0] != "one:1" { // the backup is one save behind
				t.Fatalf("sets from the backup: %v", names)
			}
			w := setsWarning(t, h)
			if !strings.Contains(w, path+".bak") || !strings.Contains(w, "could not be read") {
				t.Fatalf("the list does not say the backup was loaded: %q", w)
			}
			kept, _ := filepath.Glob(path + ".unreadable-*")
			if content != "" {
				if len(kept) != 1 {
					t.Fatalf("copies of the file as found: %v", kept)
				}
				if b, _ := os.ReadFile(kept[0]); string(b) != content {
					t.Fatalf("the copy holds %q", b)
				}
				if !strings.Contains(w, kept[0]) {
					t.Errorf("the warning does not name the copy: %q", w)
				}
			} else if len(kept) != 0 {
				t.Fatalf("an empty file was kept: %v", kept)
			}
			// The store works: a save goes through, and the backup stays the good file it was (never the corrupt one).
			if code, out := h.do("PUT", "/api/peq/sets/three", `{"bands":[]}`); code != 200 {
				t.Fatalf("save after loading the backup: %d %v", code, out)
			}
			var bak struct {
				Sets map[string]any `json:"sets"`
			}
			b, _ := os.ReadFile(path + ".bak")
			if err := json.Unmarshal(b, &bak); err != nil || len(bak.Sets) != 1 {
				t.Fatalf("the backup after a save (%v): %s", err, b)
			}
			if names, _ := setNames(t, h); len(names) != 2 {
				t.Fatalf("sets after a save: %v", names)
			}
		})
	}
}

// With no readable backup an unreadable file is refused as before, the backup's own fault included in the message.
func TestACorruptSetsFileWithACorruptBackupIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	for p, c := range map[string]string{path: "{not json", path + ".bak": ""} {
		if err := os.WriteFile(p, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	h := startSets(t, path)
	code, out := h.do("GET", "/api/peq/sets", "")
	if msg, _ := out["error"].(string); code < 500 || !strings.Contains(msg, path) || !strings.Contains(msg, ".bak") {
		t.Fatalf("list: %d %v", code, out)
	}
	if code, _ := h.do("PUT", "/api/peq/sets/x", `{"bands":[]}`); code == 200 {
		t.Fatal("a save replaced a sets file the gateway could not read")
	}
	if b, _ := os.ReadFile(path); string(b) != "{not json" {
		t.Fatalf("file changed: %q", b)
	}
}
