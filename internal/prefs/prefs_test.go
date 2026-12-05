package prefs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 10, 20, 0, 0, 0, time.UTC)

// open returns a store on a fresh file whose clock starts at t0 and moves a minute per call.
func open(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "prefs.json")
	s := New(path)
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	now := t0
	s.now = func() time.Time { now = now.Add(time.Minute); return now }
	return s, path
}

func reopen(t *testing.T, path string) *Store {
	t.Helper()
	s := New(path)
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFavouritesPersistSortedAndOnlyForProfilesAndSets(t *testing.T) {
	s, path := open(t)
	for _, c := range []struct {
		k    Kind
		name string
	}{{Profile, "listening room"}, {Profile, "headphones"}, {EQSet, "micstand"}} {
		if err := s.SetFavourite(c.k, c.name, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetFavourite(Profile, "headphones", true); err != nil { // again: no duplicate
		t.Fatal(err)
	}
	if err := s.SetFavourite(Measurement, "m1", true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a favourite measurement: %v", err)
	}
	d := reopen(t, path).Data()
	if got := strings.Join(d.Favourites[Profile], ","); got != "headphones,listening room" {
		t.Fatalf("profiles %q", got)
	}
	if got := strings.Join(d.Favourites[EQSet], ","); got != "micstand" {
		t.Fatalf("sets %q", got)
	}
	if err := s.SetFavourite(Profile, "headphones", false); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(reopen(t, path).Data().Favourites[Profile], ","); got != "listening room" {
		t.Fatalf("after removing: %q", got)
	}
}

func TestNotesAddEditDelete(t *testing.T) {
	s, path := open(t)
	n, err := s.AddNote(Profile, "listening room", "  warmer than the micstand  ", "Alex's phone")
	if err != nil {
		t.Fatal(err)
	}
	if n.ID == "" || n.Text != "warmer than the micstand" || n.Author != "Alex's phone" || !n.At.After(t0) || n.Edited != nil {
		t.Fatalf("note %+v", n)
	}
	n2, _ := s.AddNote(Profile, "listening room", "second", "")
	edited, ref, err := s.EditNote(n.ID, "warmer, and the bass is tighter")
	if err != nil {
		t.Fatal(err)
	}
	if ref != (Ref{Profile, "listening room"}) || edited.Text != "warmer, and the bass is tighter" || edited.Edited == nil || !edited.At.Equal(n.At) {
		t.Fatalf("edited %+v at %+v", edited, ref)
	}
	if _, err := s.DeleteNote(n2.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteNote(n2.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleting twice: %v", err)
	}
	if _, _, err := s.EditNote("nope", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("editing a missing note: %v", err)
	}
	notes := reopen(t, path).Data().Notes[Profile]["listening room"]
	if len(notes) != 1 || notes[0].ID != n.ID || notes[0].Text != "warmer, and the bass is tighter" || notes[0].Author != "Alex's phone" {
		t.Fatalf("persisted %+v", notes)
	}
}

func TestNoteTextAndAuthorAreChecked(t *testing.T) {
	s, _ := open(t)
	for _, c := range []struct{ text, author string }{
		{"", ""},
		{"   ", ""},
		{strings.Repeat("x", MaxNoteLen+1), ""},
		{"bell\a", ""},
		{"ok", strings.Repeat("a", MaxAuthorLen+1)},
		{"ok", "tab\tbed"},
		{string([]byte{0xff, 0xfe}), ""},
	} {
		if _, err := s.AddNote(Profile, "p", c.text, c.author); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q by %q: %v", c.text, c.author, err)
		}
	}
	if _, err := s.AddNote(Profile, "p", strings.Repeat("é", MaxNoteLen), ""); err != nil {
		t.Errorf("%d characters (not bytes) must fit: %v", MaxNoteLen, err)
	}
	if _, err := s.AddNote(Profile, "p", "line one\nline two", ""); err != nil {
		t.Errorf("a line break is text: %v", err)
	}
	if _, err := s.AddNote(Kind("speaker"), "p", "x", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("unknown kind: %v", err)
	}
	if _, err := s.AddNote(Profile, " ", "x", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("no name: %v", err)
	}
}

func TestParseKindTakesAliases(t *testing.T) {
	for in, want := range map[string]Kind{"profile": Profile, "EQ": EQSet, "eq-set": EQSet, "eqset": EQSet, "set": EQSet,
		"compare": Compare, "comparison": Compare, "measurement": Measurement, "measure": Measurement} {
		if k, err := ParseKind(in); err != nil || k != want {
			t.Errorf("%q: %v %v", in, k, err)
		}
	}
	if _, err := ParseKind("speaker"); !errors.Is(err, ErrInvalid) {
		t.Errorf("speaker: %v", err)
	}
}

func TestRenameMovesFavouriteAndNotes(t *testing.T) {
	s, path := open(t)
	_ = s.SetFavourite(EQSet, "micstand", true)
	n, _ := s.AddNote(EQSet, "micstand", "best so far", "")
	if err := s.Rename(EQSet, "micstand", "micstand 9 Nov"); err != nil {
		t.Fatal(err)
	}
	d := reopen(t, path).Data()
	if strings.Join(d.Favourites[EQSet], ",") != "micstand 9 Nov" {
		t.Fatalf("favourites %v", d.Favourites)
	}
	if got := d.Notes[EQSet]["micstand 9 Nov"]; len(got) != 1 || got[0].ID != n.ID {
		t.Fatalf("notes %v", d.Notes)
	}
	if _, ok := d.Notes[EQSet]["micstand"]; ok {
		t.Fatal("notes left under the old name")
	}
}

// A name that becomes a new item's must never bring along what an earlier item of that name left: it goes to the
// orphans, where it can be read, restored or cleared.
func TestARenameOntoANameWithOldDataOrphansThatDataFirst(t *testing.T) {
	s, _ := open(t)
	_, _ = s.AddNote(Profile, "b", "about the old b", "")
	_ = s.SetFavourite(Profile, "b", true)
	_, _ = s.AddNote(Profile, "a", "about a", "")
	if err := s.Rename(Profile, "a", "b"); err != nil {
		t.Fatal(err)
	}
	d := s.Data()
	if got := d.Notes[Profile]["b"]; len(got) != 1 || got[0].Text != "about a" {
		t.Fatalf("b's notes %+v", got)
	}
	if len(d.Favourites[Profile]) != 0 {
		t.Fatalf("a was not a favourite, so b is not one: %v", d.Favourites)
	}
	if len(d.Orphans) != 1 || d.Orphans[0].Name != "b" || !d.Orphans[0].Favourite || d.Orphans[0].Notes[0].Text != "about the old b" {
		t.Fatalf("orphans %+v", d.Orphans)
	}
}

func TestRemoveOrphansNotesAndDropsAFavouriteAlone(t *testing.T) {
	s, path := open(t)
	_ = s.SetFavourite(Profile, "gone", true)
	_, _ = s.AddNote(Profile, "gone", "it was bright", "mac")
	_ = s.SetFavourite(Profile, "fav only", true)
	if err := s.Remove(Profile, "gone", "deleted"); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(Profile, "fav only", "deleted"); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(Profile, "never had anything", "deleted"); err != nil {
		t.Fatal(err)
	}
	d := reopen(t, path).Data()
	if len(d.Favourites[Profile]) != 0 || len(d.Notes[Profile]) != 0 {
		t.Fatalf("left behind: %+v %+v", d.Favourites, d.Notes)
	}
	if len(d.Orphans) != 1 {
		t.Fatalf("orphans %+v", d.Orphans)
	}
	o := d.Orphans[0]
	if o.ID == "" || o.Kind != Profile || o.Name != "gone" || !o.Favourite || o.Reason != "deleted" || o.Removed.IsZero() || len(o.Notes) != 1 {
		t.Fatalf("orphan %+v", o)
	}
}

func TestClaimNewOrphansWhatAnEarlierItemLeft(t *testing.T) {
	s, _ := open(t)
	_, _ = s.AddNote(EQSet, "room", "old room", "")
	if err := s.ClaimNew(EQSet, "room", "a new set took this name"); err != nil {
		t.Fatal(err)
	}
	d := s.Data()
	if len(d.Notes[EQSet]["room"]) != 0 || len(d.Orphans) != 1 || d.Orphans[0].Reason != "a new set took this name" {
		t.Fatalf("%+v", d)
	}
	if err := s.ClaimNew(EQSet, "fresh", "x"); err != nil || len(s.Data().Orphans) != 1 {
		t.Fatalf("claiming a clean name must change nothing: %v %+v", err, s.Data().Orphans)
	}
}

func TestRemoveAbsentOrphansEveryNameNotPresent(t *testing.T) {
	s, _ := open(t)
	_, _ = s.AddNote(Profile, "kept", "k", "")
	_, _ = s.AddNote(Profile, "vanished", "v", "")
	_ = s.SetFavourite(Profile, "fav vanished", true)
	_, _ = s.AddNote(EQSet, "vanished", "a set, not a profile", "")
	gone, err := s.RemoveAbsent(Profile, func(n string) bool { return n == "kept" }, "no longer on the unit")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(gone, ",") != "fav vanished,vanished" {
		t.Fatalf("gone %v", gone)
	}
	d := s.Data()
	if len(d.Notes[Profile]) != 1 || len(d.Notes[EQSet]) != 1 || len(d.Orphans) != 1 || len(d.Favourites[Profile]) != 0 {
		t.Fatalf("%+v", d)
	}
}

func TestOrphansCanBeRestoredOrCleared(t *testing.T) {
	s, path := open(t)
	_, _ = s.AddNote(Profile, "a", "one", "")
	_ = s.SetFavourite(Profile, "a", true)
	_ = s.Remove(Profile, "a", "deleted")
	_, _ = s.AddNote(Profile, "b", "two", "")
	_ = s.Remove(Profile, "b", "deleted")
	_, _ = s.AddNote(Profile, "c", "already here", "")
	orphans := s.Data().Orphans
	if len(orphans) != 2 {
		t.Fatalf("%+v", orphans)
	}
	// Restore a's under another name: its notes join that item's, oldest first, and the favourite comes back.
	if err := s.RestoreOrphan(orphans[0].ID, "c"); err != nil {
		t.Fatal(err)
	}
	d := s.Data()
	if got := d.Notes[Profile]["c"]; len(got) != 2 || got[0].Text != "one" || got[1].Text != "already here" {
		t.Fatalf("c's notes %+v", got)
	}
	if strings.Join(d.Favourites[Profile], ",") != "c" || len(d.Orphans) != 1 {
		t.Fatalf("%+v", d)
	}
	if err := s.RestoreOrphan("nope", "c"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("restoring a missing orphan: %v", err)
	}
	if err := s.ClearOrphans(orphans[1].ID); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearOrphans(orphans[1].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("clearing twice: %v", err)
	}
	_, _ = s.AddNote(Profile, "d", "x", "")
	_ = s.Remove(Profile, "d", "deleted")
	_, _ = s.AddNote(Profile, "e", "y", "")
	_ = s.Remove(Profile, "e", "deleted")
	if err := s.ClearOrphans(""); err != nil {
		t.Fatal(err)
	}
	if got := reopen(t, path).Data().Orphans; len(got) != 0 {
		t.Fatalf("after clearing all: %+v", got)
	}
}

func TestOrphanFor(t *testing.T) {
	s, _ := open(t)
	_, _ = s.AddNote(EQSet, "x", "n", "")
	_ = s.Remove(EQSet, "x", "deleted")
	o := s.Data().Orphans[0]
	if got, ok := s.Orphan(o.ID); !ok || got.Kind != EQSet || got.Name != "x" {
		t.Fatalf("%+v %v", got, ok)
	}
	if _, ok := s.Orphan("nope"); ok {
		t.Fatal("found a missing orphan")
	}
}

func TestSourceLabels(t *testing.T) {
	s, path := open(t)
	if err := s.SetSourceLabel("optical1", "  MiniDisc pro "); err != nil {
		t.Fatal(err)
	}
	if got := reopen(t, path).Data().SourceLabels["optical1"]; got != "MiniDisc pro" {
		t.Fatalf("label %q", got)
	}
	for _, bad := range []string{strings.Repeat("x", MaxLabelLen+1), "t\nv"} {
		if err := s.SetSourceLabel("optical1", bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if err := s.SetSourceLabel("optical1", ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := reopen(t, path).Data().SourceLabels["optical1"]; ok {
		t.Fatal("a cleared label is still stored")
	}
}

func TestDataIsACopy(t *testing.T) {
	s, _ := open(t)
	_, _ = s.AddNote(Profile, "p", "x", "")
	_ = s.SetFavourite(Profile, "p", true)
	d := s.Data()
	d.Notes[Profile]["p"][0].Text = "changed"
	d.Favourites[Profile][0] = "changed"
	if s.Data().Notes[Profile]["p"][0].Text != "x" || s.Data().Favourites[Profile][0] != "p" {
		t.Fatal("Data shares memory with the store")
	}
}

func TestAnUnreadableFileIsReportedAndNeverOverwritten(t *testing.T) {
	for name, doc := range map[string]string{
		"not json":      `{"favourites": `,
		"newer version": `{"version": 2}`,
		"unknown kind":  `{"version": 1, "notes": {"speaker": {"x": []}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "prefs.json")
			if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}
			s := New(path)
			if err := s.Load(); err == nil || !strings.Contains(err.Error(), path) {
				t.Fatalf("load: %v", err)
			}
			if s.LoadError() == nil {
				t.Fatal("LoadError is nil")
			}
			if err := s.SetFavourite(Profile, "p", true); !errors.Is(err, ErrStorage) {
				t.Fatalf("write: %v", err)
			}
			if b, _ := os.ReadFile(path); string(b) != doc {
				t.Fatalf("the file was rewritten: %s", b)
			}
		})
	}
}

func TestMissingFileIsEmptyAndMemoryOnlyWorks(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "absent", "prefs.json"))
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	if d := s.Data(); len(d.Orphans) != 0 || d.Notes == nil || d.Favourites == nil || d.SourceLabels == nil {
		t.Fatalf("%+v", d)
	}
	if err := s.SetFavourite(Profile, "p", true); err != nil { // creates the directory
		t.Fatal(err)
	}
	m := New("")
	if err := m.Load(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.AddNote(Compare, "c1", "x", ""); err != nil {
		t.Fatal(err)
	}
}

func TestNotesPerItemAreCapped(t *testing.T) {
	s, _ := open(t)
	for i := 0; i < MaxNotesPerItem; i++ {
		if _, err := s.AddNote(Measurement, "m", "x", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AddNote(Measurement, "m", "x", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("over the cap: %v", err)
	}
}

func TestWritesAreAtomic(t *testing.T) {
	s, path := open(t)
	_ = s.SetFavourite(Profile, "p", true)
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temporary file left: %v", err)
	}
	// A directory where the file should be: the save fails and memory keeps the old data.
	dir := filepath.Join(t.TempDir(), "prefs.json")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	b := New(dir)
	b.loadErr = nil
	if err := b.SetFavourite(Profile, "p", true); err == nil {
		t.Fatal("a failed save reported success")
	}
	if len(b.Data().Favourites[Profile]) != 0 {
		t.Fatal("memory changed although the save failed")
	}
}

func TestStreamerChoicesAreKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prefs.json")
	s := New(path)
	if err := s.SetStreamer(func(st *Streamer) {
		st.Output, st.Device, st.VolumeMode = "wired", "DEQX USB", "down"
		st.Frontends["airplay"] = false
	}); err != nil {
		t.Fatal(err)
	}
	// What Data returns is a copy: changing it changes nothing.
	d := s.Data()
	d.Streamer.Frontends["airplay"] = true
	again := New(path)
	if err := again.Load(); err != nil {
		t.Fatal(err)
	}
	got := again.Data().Streamer
	if got.Output != "wired" || got.Device != "DEQX USB" || got.VolumeMode != "down" || got.Frontends["airplay"] || len(got.Frontends) != 1 {
		t.Fatalf("%+v", got)
	}
	if s.Data().Streamer.Frontends["airplay"] {
		t.Fatal("Data handed out the store's own map")
	}
}
