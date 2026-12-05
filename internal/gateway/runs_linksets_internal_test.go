package gateway

import (
	"testing"
	"time"
)

// A set is linked to an auto run by time only when its time was read from the stamp its name ends with, and never
// when it is the "before …" copy of the EQ a run replaced: a set saved now (its time stored with it) says nothing
// about which run made it. After an Auto run that was not kept, Compare saves the new set and then the previous EQ
// as "before …"; the later one took the run. A set that stores its run always wins. (Code review, 2026-11-14.)
func TestSetsAreLinkedByTimeOnlyFromTheirNamesStamp(t *testing.T) {
	ms, groups := realDay()
	const run = "auto-20261111-182810"
	stamp := func(name string) *time.Time {
		t, ok := nameStamp(name, time.UTC)
		if !ok {
			return nil
		}
		return &t
	}
	saved := func(h, m, s int) *time.Time { v := at(h, m, s); return &v }

	// Compare, pressed after the 18:28 run: the new set, then the EQ it replaced.
	runs := inferRuns(correctedAll(ms), groups, time.UTC)
	links := linkSets(runs, []eqSet{
		{Name: "auto B&K 1974", Created: saved(18, 33, 0)},
		{Name: "before 2026-11-11 18:33", Created: saved(18, 33, 1)},
	})
	if len(links) != 0 {
		t.Fatalf("sets saved without a run or a stamp were linked by when they were saved: %v", links)
	}
	if s := runByID(t, runs, run).Set; s != nil {
		t.Fatalf("the run took %+v", s)
	}

	// The same with stamped names: the stamped set is the run's, the "before" copy is nobody's.
	runs = inferRuns(correctedAll(ms), groups, time.UTC)
	const made, before = "target B&K 1974 2026-11-11 18:33", "before 2026-11-11 18:34" // as the result page names it
	links = linkSets(runs, []eqSet{
		{Name: made, Created: stamp(made), CreatedFrom: "name"},
		{Name: before, Created: stamp(before), CreatedFrom: "name"},
	})
	if len(links) != 1 || links[made] != run {
		t.Fatalf("links %v, want only %q", links, made)
	}
	if s := runByID(t, runs, run).Set; s == nil || s.Name != made || !s.Inferred {
		t.Fatalf("the run's set %+v", s)
	}

	// A set that stores the run wins over a later one linked by its stamp, and over an earlier one.
	runs = inferRuns(correctedAll(ms), groups, time.UTC)
	const later = "target Harman-like 2026-11-11 18:36"
	linkSets(runs, []eqSet{
		{Name: "kept", Run: run, Created: saved(18, 32, 0)},
		{Name: made, Created: stamp(made), CreatedFrom: "name"},
		{Name: later, Created: stamp(later), CreatedFrom: "name"},
	})
	if s := runByID(t, runs, run).Set; s == nil || s.Name != "kept" || s.Inferred {
		t.Fatalf("the run's set %+v, want the one that stores the run", s)
	}
}
