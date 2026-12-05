package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fim/odx/internal/validate"
)

// The run inference against fixtures shaped like the author's real data of 11 Nov 2026 (148 measurements in two days): five
// Room Auto runs named "auto <stamp> …" (one started during comparison b6fda34d, so tagged with it), the unattended
// seat loop stored as speaker validation sweeps under tag seat-loop-1111, a Validate run, speaker takes, a manual seat
// session saved as a group, a live single, imports and a sweep from before contexts were kept.

var runDay = time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)

func at(h, m, s int) time.Time {
	return runDay.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(s)*time.Second)
}

func ctxRun(purpose, subject, tag, eqSet string) *MeasureContext {
	return &MeasureContext{Purpose: purpose, Subject: subject, Tag: tag, EQSet: eqSet, Profile: "maple_a1_room", Chain: ChainProfile, EQ: EQApplied}
}

// autoRun is a Room Auto run as tuneflow.js names its sweeps: repeats L/R takes, the EQ-off pair, then the target
// rounds, every 30 s from start. Contexts change within it (EQ off, the round's bands): it is still one run.
func autoRun(start time.Time, tag string, repeats, rounds int) []*Measurement {
	stamp := start.Format("2006-01-02 15:04")
	group := "auto " + stamp
	var out []*Measurement
	t := start
	add := func(name string, ch int, eqSet string) {
		c := ctxRun(validate.Design, validate.Seat, tag, eqSet)
		if tag != "" {
			c.Compare = tag
		}
		out = append(out, &Measurement{ID: fmt.Sprintf("%s-%02d", t.Format("150405"), len(out)), Name: group + " " + name, Channel: ch, At: t, Context: c})
		t = t.Add(30 * time.Second)
	}
	for i := 1; i <= repeats; i++ {
		add(fmt.Sprintf("L %d", i), -1, "micstand + mid dip")
		add(fmt.Sprintf("R %d", i), -2, "micstand + mid dip")
	}
	add("EQ off L", -1, EQSetOff)
	add("EQ off R", -2, EQSetOff)
	for r := 1; r <= rounds; r++ {
		add(fmt.Sprintf("target %d L", r), -1, EQSetCustom)
		add(fmt.Sprintf("target %d R", r), -2, EQSetCustom)
	}
	return out
}

func realDay() ([]*Measurement, []measureGroup) {
	var ms []*Measurement
	var groups []measureGroup
	group := func(name string, ms []*Measurement) {
		g := measureGroup{Name: name, At: ms[len(ms)-1].At}
		for _, m := range ms {
			if m.Channel == -1 {
				g.Left = append(g.Left, m.ID)
			} else {
				g.Right = append(g.Right, m.ID)
			}
		}
		groups = append(groups, g)
	}
	// Speaker takes at 1 m, a minute apart.
	ms = append(ms,
		&Measurement{ID: "spk-L", Name: "speaker left 1 m", Channel: 2, At: at(14, 0, 0), Context: ctxRun(validate.Design, validate.Speaker, "", "off")},
		&Measurement{ID: "spk-R", Name: "speaker right 1 m", Channel: 3, At: at(14, 1, 0), Context: ctxRun(validate.Design, validate.Speaker, "", "off")})
	// Five auto runs; the group holds the seat takes only.
	for _, r := range []struct {
		h, m           int
		tag            string
		repeats, round int
	}{{15, 3, "", 3, 0}, {15, 50, "", 3, 3}, {16, 40, "", 3, 3}, {18, 28, "b6fda34d", 3, 3}, {20, 50, "dc5473c7", 3, 3}} {
		run := autoRun(at(r.h, r.m, 10), r.tag, r.repeats, r.round)
		group("auto "+at(r.h, r.m, 10).Format("2006-01-02 15:04"), run[:r.repeats*2])
		ms = append(ms, run...)
	}
	// The seat loop: 24 single-position pairs, two minutes apart, stored as speaker validation sweeps.
	for i := 1; i <= 24; i++ {
		t := at(19, 0, 0).Add(time.Duration(i-1) * 2 * time.Minute)
		for _, ch := range []int{-1, -2} {
			side := map[int]string{-1: "L", -2: "R"}[ch]
			ms = append(ms, &Measurement{ID: fmt.Sprintf("loop-%s%02d", side, i), Name: fmt.Sprintf("v4 -20 %s %d", side, i), Channel: ch, At: t.Add(time.Duration(-ch-1) * 20 * time.Second),
				Context: ctxRun(validate.Validation, validate.Speaker, "seat-loop-1111", "target B&K 1974 2026-11-11 18:35")})
		}
	}
	// A Validate run, two positions, tagged and grouped by its name.
	vt := "validate 2026-11-11 21:40"
	var val []*Measurement
	for i, p := range []string{"", " · pos 2"} {
		for j, ch := range []int{-1, -2} {
			side := map[int]string{-1: "L", -2: "R"}[ch]
			val = append(val, &Measurement{ID: fmt.Sprintf("val-%d%s", i+1, side), Name: "Validate · B&K · maple a1 room · " + side + p, Channel: ch, At: at(21, 40+i, j*20),
				Context: ctxRun(validate.Validation, validate.Seat, vt, "target B&K 1974 2026-11-11 18:35")})
		}
	}
	group(vt, val)
	ms = append(ms, val...)
	// A manual seat session of 10 Nov, saved as a group, with a 6-minute pause between positions 2 and 3.
	var seat []*Measurement
	for i, min := range []int{0, 2, 9} {
		for j, ch := range []int{-1, -2} {
			side := map[int]string{-1: "L", -2: "R"}[ch]
			seat = append(seat, &Measurement{ID: fmt.Sprintf("seat-%d%s", i+1, side), Name: fmt.Sprintf("seat pos %d %s", i+1, side), Channel: ch,
				At: time.Date(2026, 11, 10, 21, min, j*20, 0, time.UTC), Context: ctxRun(validate.Design, validate.Seat, "", "off")})
		}
	}
	group("seat 10 Nov", seat)
	ms = append(ms, seat...)
	// A live single, a pair of imports and a sweep from before contexts.
	ms = append(ms,
		&Measurement{ID: "live1", Name: "live A", Channel: -1, Origin: "live", At: at(22, 0, 0), Context: ctxRun(validate.Validation, validate.Seat, "live:ab12", "room")},
		&Measurement{ID: "imp-L", Name: "seat left (8 Nov)", Channel: -1, Origin: "import", At: time.Date(2026, 11, 8, 18, 40, 13, 0, time.UTC)},
		&Measurement{ID: "imp-R", Name: "seat right (8 Nov)", Channel: -2, Origin: "import", At: time.Date(2026, 11, 8, 18, 40, 14, 0, time.UTC)},
		&Measurement{ID: "old", Name: "seat left", Channel: -1, At: time.Date(2026, 11, 9, 22, 53, 54, 0, time.UTC)},
	)
	// Measure this during comparison dc5473c7, before the auto run started in it: a compare run of its own.
	c := ctxRun(validate.Validation, validate.Seat, "dc5473c7", "room")
	c.Compare, c.CompareLabel = "dc5473c7", "A"
	ms = append(ms, &Measurement{ID: "cmpA", Name: "A pos 1 L", Channel: -1, At: at(20, 30, 0), Context: c})
	return ms, groups
}

func runByID(t *testing.T, runs []*runView, id string) *runView {
	t.Helper()
	for _, r := range runs {
		if r.ID == id {
			return r
		}
	}
	var ids []string
	for _, r := range runs {
		ids = append(ids, r.ID)
	}
	t.Fatalf("no run %s in %v", id, ids)
	return nil
}

func TestRunsAreInferredFromTheRealDataShapes(t *testing.T) {
	ms, groups := realDay()
	runs := inferRuns(correctedAll(ms), groups, time.UTC)
	var ids []string
	for _, r := range runs {
		ids = append(ids, r.ID+"/"+r.Kind+"/"+fmt.Sprint(r.Count))
	}
	want := []string{
		"live-20261111-220000/live/1",
		"validate-20261111-214000/validate/4",
		"auto-20261111-205010/auto/14",
		"compare-20261111-203000/compare/1",
		"loop-20261111-190000/loop/48",
		"auto-20261111-182810/auto/14",
		"auto-20261111-164010/auto/14",
		"auto-20261111-155010/auto/14",
		"auto-20261111-150310/auto/8",
		"speaker-20261111-140000/speaker/2",
		"manual-20261110-210000/manual/6",
		"manual-20261109-225354/manual/1",
		"import-20261108-184013/import/2",
	}
	if strings.Join(ids, " ") != strings.Join(want, " ") {
		t.Fatalf("runs\n got %v\nwant %v", ids, want)
	}
	for _, r := range runs {
		if !r.Inferred {
			t.Errorf("%s: not marked inferred", r.ID)
		}
	}

	// The 18:28 auto run, started during comparison b6fda34d: ONE run of 14 sweeps, though its contexts changed three
	// times (the EQ that played, off, the target rounds), in the order the run took them.
	r := runByID(t, runs, "auto-20261111-182810")
	if r.Label != "Auto run · 11 Nov 18:28" || r.Positions != 1 || r.InferredFrom != "name" || fmt.Sprint(r.Tags) != "[b6fda34d]" || fmt.Sprint(r.Groups) != "[auto 2026-11-11 18:28]" {
		t.Errorf("18:28 run: %+v", r)
	}
	if !r.End.Equal(at(18, 34, 40)) || r.Subject != validate.Seat || r.Purpose != validate.Design {
		t.Errorf("18:28 run end %v subject %q purpose %q", r.End, r.Subject, r.Purpose)
	}
	var sweeps []string
	for _, s := range r.Sweeps {
		sweeps = append(sweeps, fmt.Sprintf("%d%s%d%s", s.Pos, s.Side, s.Take, map[string]string{"": "", "eq-off": ":off", "target-1": ":t1", "target-2": ":t2", "target-3": ":t3"}[s.Step]))
	}
	if got := strings.Join(sweeps, " "); got != "1L1 1R1 1L2 1R2 1L3 1R3 1L1:off 1R1:off 1L1:t1 1R1:t1 1L1:t2 1R1:t2 1L1:t3 1R1:t3" {
		t.Errorf("18:28 sweeps %s", got)
	}

	// The seat loop: one run, seat takes at one position (the stored subject corrected from the tag), takes 1–24.
	loop := runByID(t, runs, "loop-20261111-190000")
	if loop.Subject != validate.Seat || loop.Positions != 1 || loop.Purpose != validate.Validation || loop.InferredFrom != "tag" || loop.EQSet != "target B&K 1974 2026-11-11 18:35" {
		t.Errorf("loop: %+v", loop)
	}
	if last := loop.Sweeps[len(loop.Sweeps)-1]; last.Side != "R" || last.Take != 24 || last.Pos != 1 {
		t.Errorf("loop's last sweep %+v", last)
	}
	if !strings.Contains(strings.Join(loop.Notes, " "), "stored as speaker") {
		t.Errorf("loop notes %v", loop.Notes)
	}

	// Validate: positions read from the names.
	v := runByID(t, runs, "validate-20261111-214000")
	if v.Positions != 2 || v.Sweeps[2].Pos != 2 || v.Sweeps[2].Side != "L" {
		t.Errorf("validate: %+v", v.Sweeps)
	}
	// The manual seat session stays one run across its 6-minute pause, because the group holds it; positions by the
	// group's order.
	man := runByID(t, runs, "manual-20261110-210000")
	if man.Positions != 3 || man.InferredFrom != "group" || man.Sweeps[5].Pos != 3 {
		t.Errorf("manual: %+v", man)
	}
	sp := runByID(t, runs, "speaker-20261111-140000")
	if sp.Positions != 0 || sp.Sweeps[0].Pos != 0 || sp.Subject != validate.Speaker || sp.InferredFrom != "time" {
		t.Errorf("speaker: %+v", sp)
	}
}

// Deterministic: the same measurements in any order give the same runs.
func TestRunInferenceIsDeterministic(t *testing.T) {
	ms, groups := realDay()
	a := inferRuns(correctedAll(ms), groups, time.UTC)
	rev := make([]*Measurement, len(ms))
	for i, m := range ms {
		rev[len(ms)-1-i] = m
	}
	b := inferRuns(correctedAll(rev), groups, time.UTC)
	if fmt.Sprintf("%+v", flat(a)) != fmt.Sprintf("%+v", flat(b)) {
		t.Fatal("order changed the runs")
	}
}

func flat(rs []*runView) []runView {
	out := make([]runView, len(rs))
	for i, r := range rs {
		out[i] = *r
	}
	return out
}

// The time rule: sweeps of one purpose and subject at most 5 minutes apart are one run; a longer pause starts the
// next. Interleaved sweeps of another subject do not break it.
func TestTimeGapsSplitRuns(t *testing.T) {
	mk := func(id string, min int, subject string) *Measurement {
		return &Measurement{ID: id, Name: id, Channel: -1, At: at(10, min, 0), Context: ctxRun(validate.Design, subject, "", "off")}
	}
	runs := inferRuns([]*Measurement{mk("a", 0, "seat"), mk("s", 2, "speaker"), mk("b", 5, "seat"), mk("c", 11, "seat")}, nil, time.UTC)
	var got []string
	for _, r := range runs {
		var ids []string
		for _, s := range r.Sweeps {
			ids = append(ids, s.ID)
		}
		got = append(got, strings.Join(ids, "+"))
	}
	if strings.Join(got, " ") != "c s a+b" {
		t.Fatalf("runs %v", got)
	}
}

// A stored run is used as given: its ID, kind, positions and takes; not inferred. A sweep of another run in between
// stays in its own.
func TestStoredRunsAreUsedAsGiven(t *testing.T) {
	mk := func(id string, sec int, ch int, run *MeasureRun) *Measurement {
		c := ctxRun(validate.Design, validate.Seat, "", "off")
		c.Run = run
		return &Measurement{ID: id, Name: "x", Channel: ch, At: at(12, 0, sec), Context: c}
	}
	r1 := func(pos, take int) *MeasureRun {
		return &MeasureRun{ID: "manual-20261111-120000", Kind: RunManual, Pos: pos, Take: take}
	}
	runs := inferRuns([]*Measurement{
		mk("a", 0, -1, r1(1, 1)), mk("b", 20, -2, r1(1, 1)), mk("c", 40, -1, r1(2, 1)), mk("d", 60, -1, r1(2, 2)),
		mk("e", 30, -1, nil), // inferred, and alone
	}, nil, time.UTC)
	if len(runs) != 2 {
		t.Fatalf("%d runs", len(runs))
	}
	r := runByID(t, runs, "manual-20261111-120000")
	if r.Inferred || r.Positions != 2 || r.Count != 4 || r.Sweeps[3].Take != 2 || r.Sweeps[3].Pos != 2 {
		t.Fatalf("stored run %+v", r)
	}
	// An inferred run never takes a stored run's ID.
	other := runByID(t, runs, "manual-20261111-120030")
	if !other.Inferred {
		t.Fatalf("other %+v", other)
	}
}

// Sets link to runs: a stored run first, else a set made within 10 minutes after an auto run ended (its creation
// time from its name's stamp), marked inferred. A set whose time comes only from the file is not linked.
func TestSetsLinkToTheRunsThatMadeThem(t *testing.T) {
	ms, groups := realDay()
	runs := inferRuns(correctedAll(ms), groups, time.UTC)
	created := func(name string) *time.Time {
		t, ok := nameStamp(name, time.UTC)
		if !ok {
			return nil
		}
		return &t
	}
	file := at(23, 0, 0)
	sets := []eqSet{
		{Name: "target B&K 1974 2026-11-11 18:35", Created: created("target B&K 1974 2026-11-11 18:35"), CreatedFrom: "name"},
		{Name: "target Harman-like 2026-11-11 15:59", Created: created("target Harman-like 2026-11-11 15:59"), CreatedFrom: "name"},
		{Name: "micstand + mid dip", CreatedBefore: &file, CreatedFrom: "file"},
		{Name: "late 2026-11-11 17:30", Created: created("late 2026-11-11 17:30"), CreatedFrom: "name"}, // 30 min after 16:40's end
		{Name: "mine", Run: "auto-20261111-164010"},
	}
	links := linkSets(runs, sets)
	if links["target B&K 1974 2026-11-11 18:35"] != "auto-20261111-182810" || links["target Harman-like 2026-11-11 15:59"] != "auto-20261111-155010" {
		t.Fatalf("links %v", links)
	}
	if _, ok := links["micstand + mid dip"]; ok {
		t.Fatalf("a file time linked: %v", links)
	}
	if _, ok := links["late 2026-11-11 17:30"]; ok {
		t.Fatalf("a set 50 min after the run linked: %v", links)
	}
	if _, ok := links["mine"]; ok {
		t.Fatalf("a stored link is not an inferred one: %v", links)
	}
	r := runByID(t, runs, "auto-20261111-182810")
	if r.Set == nil || r.Set.Name != "target B&K 1974 2026-11-11 18:35" || !r.Set.Inferred {
		t.Fatalf("18:28 run's set %+v", r.Set)
	}
	if s := runByID(t, runs, "auto-20261111-164010").Set; s == nil || s.Name != "mine" || s.Inferred {
		t.Fatalf("16:40 run's stored set %+v", s)
	}
	if s := runByID(t, runs, "auto-20261111-150310").Set; s != nil {
		t.Fatalf("15:03 made no set: %+v", s)
	}
}

func TestRunContractIsChecked(t *testing.T) {
	ok := []MeasureRun{
		{ID: "auto-20261111-182810", Kind: "auto", Pos: 1, Take: 3},
		{ID: "speaker-20261111-140000", Kind: "speaker", Pos: 0, Take: 1},
		{ID: "auto-20261111-182810", Kind: "auto", Pos: 1, Take: 1, Step: "target-2"},
		{ID: "validate-20261111-214000", Kind: "validate", Pos: 2}, // take defaults to 1
	}
	for _, r := range ok {
		r := r
		if err := r.check(); err != nil {
			t.Errorf("%+v: %v", r, err)
		}
		if r.Take < 1 {
			t.Errorf("%+v: take not defaulted", r)
		}
	}
	bad := []MeasureRun{
		{ID: "auto-20261111-182810", Kind: "sweep", Pos: 1, Take: 1},
		{ID: "validate-20261111-182810", Kind: "auto", Pos: 1, Take: 1},
		{ID: "auto-2026111-182810", Kind: "auto", Pos: 1, Take: 1},
		{ID: "auto-20261341-182810", Kind: "auto", Pos: 1, Take: 1},
		{ID: "auto-20261111-182810", Kind: "auto", Pos: -1, Take: 1},
		{ID: "auto-20261111-182810", Kind: "auto", Pos: 1, Take: -2},
		{ID: "auto-20261111-182810", Kind: "auto", Pos: 100, Take: 1},
		{ID: "auto-20261111-182810", Kind: "auto", Pos: 1, Take: 1, Step: "Target 2"},
	}
	for _, r := range bad {
		r := r
		if err := r.check(); err == nil {
			t.Errorf("%+v accepted", r)
		}
	}
}

func TestNameStamps(t *testing.T) {
	for name, want := range map[string]string{
		"target Harman 2026-11-11 18:21": "2026-11-11 18:21",
		"before 2026-11-10T21:04":        "2026-11-10 21:04",
		"micstand + mid dip":             "",
		"2026-11-11 18:21 notes":         "",
	} {
		got, ok := nameStamp(name, time.UTC)
		if (want == "") == ok || ok && got.Format("2006-01-02 15:04") != want {
			t.Errorf("%q: %v %v", name, got, ok)
		}
	}
}

// Live captures taken in one sitting are one run: each carries its own "live:<id>" tag, and listing nine singles for
// an afternoon's listening hid them. A pause longer than tagGap starts another sitting.
func TestLiveCapturesOfOneSittingAreOneRun(t *testing.T) {
	mk := func(id string, h, min int) *Measurement {
		return &Measurement{ID: id, Name: "live " + id, Channel: -1, Origin: "live", At: at(h, min, 0),
			Context: ctxRun(validate.Validation, validate.Seat, "live:"+id, "room")}
	}
	runs := inferRuns([]*Measurement{mk("a", 14, 13), mk("b", 14, 24), mk("c", 14, 27), mk("d", 15, 14), mk("e", 15, 23)}, nil, time.UTC)
	var got []string
	for _, r := range runs {
		if r.Kind != RunLive || !r.Inferred {
			t.Fatalf("run %+v", r)
		}
		var ids []string
		for _, s := range r.Sweeps {
			ids = append(ids, s.ID)
		}
		got = append(got, strings.Join(ids, "+"))
	}
	if strings.Join(got, " ") != "d+e a+b+c" {
		t.Fatalf("runs %v", got)
	}
}
