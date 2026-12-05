package compare

import (
	"encoding/json"
	"strings"
	"testing"
)

// A labelled comparison's preference does not survive its turning into an ABX test (which is scored by its answers):
// kept, the saved record was one Restore refuses, and the whole store with it at the next restart. (Code review,
// 2026-11-14.)
func TestStartingABXDropsThePreference(t *testing.T) {
	s := mustNew(t, Labelled, []Contender{theirs, ours}, 0, seq(1, 0, 0, 1, 1))
	if err := s.Prefer("B"); err != nil {
		t.Fatal(err)
	}
	if err := s.StartABX(5); err != nil {
		t.Fatal(err)
	}
	if v := s.Save(); v.Preference != nil {
		t.Fatalf("the ABX test kept the preference %d", *v.Preference)
	}
	if strings.Contains(viewJSON(t, s), `"preference"`) {
		t.Fatalf("the ABX view shows a preference: %s", viewJSON(t, s))
	}
	r := roundTrip(t, s, seq(0))
	if got, want := viewJSON(t, r), viewJSON(t, s); got != want {
		t.Fatalf("view after restore:\n%s\nwant\n%s", got, want)
	}
}

// Records written before that was put right hold an ABX test with a preference: they restore, without it.
func TestAnABXRecordWithAPreferenceRestoresWithoutIt(t *testing.T) {
	s := mustNew(t, ABX, []Contender{theirs, ours}, 5, seq(1, 0, 0, 1, 1))
	v := s.Save()
	one := 1
	v.Preference = &one
	b, _ := json.Marshal(v)
	var back Saved
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	r, err := Restore(back, seq(0))
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if r.Save().Preference != nil {
		t.Fatal("the restored ABX test has a preference")
	}
	// Out of range is still refused, in any mode.
	bad := 7
	back.Preference = &bad
	if _, err := Restore(back, seq(0)); err == nil {
		t.Fatal("a preference for contender 8 of 2 was restored")
	}
}
