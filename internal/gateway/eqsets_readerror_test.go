package gateway_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The finding: any error reading the sets file other than "no such file" (EACCES, EIO, EMFILE: nothing to do with
// what the file holds) loaded the backup, which is one save behind; no copy of the file was kept, because nothing
// had been read; and the next save renamed the backup's sets over the good file. The last change made to the sets
// was lost to a read that failed once.
//
// A file that cannot be read is now a store that is unavailable, and nothing is saved over it. The backup is for a
// file whose bytes were read and do not parse.
func TestASetsFileThatCannotBeReadIsNotReplacedByItsBackup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "eq-sets.json")
	h := startSets(t, path)
	for _, set := range []string{"one", "two"} { // the file holds both, the backup only "one"
		if code, out := h.do("PUT", "/api/peq/sets/"+set, `{"bands":[{"Fc":50,"dB":-3,"Q":2}]}`); code != 200 {
			t.Fatalf("save: %d %v", code, out)
		}
	}
	h.stop()
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	bak, err := os.ReadFile(path + ".bak")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0o600) })

	h = startSets(t, path)
	code, out := h.do("GET", "/api/peq/sets", "")
	if msg, _ := out["error"].(string); code < 500 || !strings.Contains(msg, path) || !strings.Contains(msg, "permission denied") {
		t.Fatalf("the list with a file that cannot be read: %d %v, want the store unavailable and the reason", code, out)
	}
	if code, out := h.do("PUT", "/api/peq/sets/three", `{"bands":[]}`); code == 200 {
		t.Fatalf("a save went through over a sets file that could not be read: %v", out)
	}
	h.stop()

	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != string(good) {
		t.Fatalf("the sets file was replaced:\n%s\nwant it as it was:\n%s", b, good)
	}
	if b, _ := os.ReadFile(path + ".bak"); string(b) != string(bak) {
		t.Fatalf("the backup was replaced:\n%s", b)
	}
	if kept, _ := filepath.Glob(path + ".unreadable-*"); len(kept) != 0 {
		t.Fatalf("copies of a file nothing was read from: %v", kept)
	}
	// Readable again, it is the store it was: both sets, no warning.
	h = startSets(t, path)
	if names, _ := setNames(t, h); len(names) != 2 {
		t.Fatalf("sets once the file reads again: %v", names)
	}
	if w := setsWarning(t, h); w != "" {
		t.Errorf("a warning with nothing wrong: %s", w)
	}
}

// The same while the gateway runs: a save reads the file it is about to replace (to keep it as the backup), and
// when that read fails the save does not go ahead.
func TestASaveDoesNotReplaceAFileItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	path := filepath.Join(t.TempDir(), "eq-sets.json")
	h := startSets(t, path)
	for _, set := range []string{"one", "two"} {
		if code, out := h.do("PUT", "/api/peq/sets/"+set, `{"bands":[{"Fc":50,"dB":-3,"Q":2}]}`); code != 200 {
			t.Fatalf("save: %d %v", code, out)
		}
	}
	good, _ := os.ReadFile(path)
	bak, _ := os.ReadFile(path + ".bak")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0o600) })
	code, out := h.do("PUT", "/api/peq/sets/three", `{"bands":[]}`)
	if msg, _ := out["error"].(string); code == 200 || !strings.Contains(msg, "not saved") {
		t.Fatalf("a save over a file that could not be read: %d %v", code, out)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); string(b) != string(good) {
		t.Fatalf("the sets file was replaced:\n%s", b)
	}
	if b, _ := os.ReadFile(path + ".bak"); string(b) != string(bak) {
		t.Fatalf("the backup was replaced:\n%s", b)
	}
	// The store still holds what it held, and saves again once the file reads.
	if names, _ := setNames(t, h); len(names) != 2 {
		t.Fatalf("sets after the refused save: %v", names)
	}
	if code, out := h.do("PUT", "/api/peq/sets/three", `{"bands":[]}`); code != 200 {
		t.Fatalf("a save once the file reads again: %d %v", code, out)
	}
}
