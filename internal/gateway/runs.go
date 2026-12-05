package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/validate"
)

// Runs: the unit of work people browse (Library › Runs). A run is one go at something — a Room Auto run with its
// takes, EQ-off pair and target rounds; a Validate run; speaker takes; a manual seat session; an unattended loop —
// and its sweeps by position, side and take, the EQ set it made and its validation score.
//
// New measurements carry their run in the context (MeasureContext.Run, sent by the client that ran it). Older ones
// have none, so their runs are inferred when read (inferRuns), deterministically, and marked inferred; nothing is
// written back. See docs/DESIGN.md, "Runs".

// Run kinds.
const (
	RunAuto     = "auto"     // Tune › Room, Auto: takes, EQ off, target rounds
	RunValidate = "validate" // Tune › Validate
	RunSpeaker  = "speaker"  // speaker (or driver) takes
	RunManual   = "manual"   // a manual seat session
	RunLoop     = "loop"     // an unattended repeated loop at one position
	RunCompare  = "compare"  // measured during a comparison ("Measure this")
	RunLive     = "live"     // a live (music) session's states
	RunImport   = "import"   // imported files
)

// RunKinds lists the kinds, in the order the pages filter them.
var RunKinds = []string{RunAuto, RunValidate, RunSpeaker, RunManual, RunLoop, RunCompare, RunLive, RunImport}

// MeasureRun is the run a measurement belongs to, as the client that ran it says: ID "<kind>-<YYYYMMDD-HHMMSS>" (the
// run's start, local time), the kind, the seat position (1…; 0 for a speaker or none), the take at that position and
// side (1…), and optionally the step within the run ("eq-off", "target-2", "level": lower-case letters, digits and
// dashes).
type MeasureRun struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Pos  int    `json:"pos"`
	Take int    `json:"take"`
	Step string `json:"step,omitempty"`
}

var (
	runIDPattern   = regexp.MustCompile(`^([a-z]+)-(\d{8}-\d{6})$`)
	runStepPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
)

// Bounds of a run's position and take.
const (
	maxRunPos  = 64
	maxRunTake = 999
)

// check validates a run a client sends; a missing take is the first.
func (r *MeasureRun) check() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: run: %s", errBadRequest, fmt.Sprintf(format, a...))
	}
	if !slices.Contains(RunKinds, r.Kind) {
		return bad("kind must be one of %s", strings.Join(RunKinds, ", "))
	}
	m := runIDPattern.FindStringSubmatch(r.ID)
	if m == nil || m[1] != r.Kind {
		return bad("id must be %s-YYYYMMDD-HHMMSS (the run's start, local time), not %q", r.Kind, r.ID)
	}
	if _, err := time.ParseInLocation("20060102-150405", m[2], time.Local); err != nil {
		return bad("id %q does not hold a valid time", r.ID)
	}
	if r.Pos < 0 || r.Pos > maxRunPos {
		return bad("pos must be 0 (none) to %d", maxRunPos)
	}
	if r.Take == 0 {
		r.Take = 1
	}
	if r.Take < 1 || r.Take > maxRunTake {
		return bad("take must be 1 to %d", maxRunTake)
	}
	if r.Step != "" && !runStepPattern.MatchString(r.Step) {
		return bad("step must be lower-case letters, digits and dashes (e.g. eq-off, target-2), at most 32")
	}
	return nil
}

// checkRunID accepts a run's ID of any kind (what an EQ set stores of the run that made it).
func checkRunID(id string) error {
	m := runIDPattern.FindStringSubmatch(id)
	if m == nil {
		return fmt.Errorf("%w: run must be a run's ID, <kind>-YYYYMMDD-HHMMSS, not %q", errBadRequest, id)
	}
	r := MeasureRun{ID: id, Kind: m[1], Take: 1}
	return r.check()
}

// runID is the ID a run of kind started at t has.
func runID(kind string, t time.Time, loc *time.Location) string {
	return kind + "-" + t.In(loc).Format("20060102-150405")
}

// ---- reading: the subject a seat loop's takes really have -------------------------------------------------------

// seatLoopTag starts the tag of an unattended seat loop. Its takes were stored as speaker sweeps (the loop sent the
// wrong subject); they are seat takes, and are read as such.
const seatLoopTag = "seat-loop-"

// corrected is the context as it is read: c itself, or a copy with what is known to have been stored wrong put
// right (SubjectFrom says so). Nothing is rewritten on disk. A subject set by hand (SubjectSet) is what the person
// said the take is, and stays.
func (c *MeasureContext) corrected() *MeasureContext {
	if c == nil || c.SubjectSet || !strings.HasPrefix(c.Tag, seatLoopTag) || c.Subject == validate.Seat {
		return c
	}
	cp := *c
	cp.Subject, cp.SubjectFrom = validate.Seat, "tag"
	return &cp
}

// correctedAll is ms with every context as it is read.
func correctedAll(ms []*Measurement) []*Measurement {
	out := make([]*Measurement, len(ms))
	for i, m := range ms {
		out[i] = m
		if c := m.Context.corrected(); c != m.Context {
			cp := *m
			cp.Context = c
			out[i] = &cp
		}
	}
	return out
}

// ---- the runs -------------------------------------------------------------------------------------------------------

// runSweep is one sweep of a run.
type runSweep struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Side     string    `json:"side"` // L or R, LR for both speakers together (analysis.Both)
	Channel  int       `json:"channel"`
	Pos      int       `json:"pos"`
	Take     int       `json:"take"`
	Step     string    `json:"step,omitempty"`
	At       time.Time `json:"at"`
	Purpose  string    `json:"purpose,omitempty"`
	Subject  string    `json:"subject,omitempty"`
	Archived bool      `json:"archived,omitempty"`
}

// runSet is the EQ set a run made.
type runSet struct {
	Name     string     `json:"name"`
	Target   *setTarget `json:"target,omitempty"`
	Created  *time.Time `json:"created,omitempty"`
	Inferred bool       `json:"inferred,omitempty"` // linked by time, not stored with the set
}

// sideScore is one side's share of scored bands within tolerance.
type sideScore struct {
	Pct    int `json:"pct"`
	Within int `json:"within"`
	Of     int `json:"of"`
}

// runScore is a validation's answer: every scored part's bands together, each side and both speakers together (a
// live run's sum), against which target.
type runScore struct {
	Pct    int        `json:"pct"`
	Pass   bool       `json:"pass"`
	Left   *sideScore `json:"left,omitempty"`
	Right  *sideScore `json:"right,omitempty"`
	Both   *sideScore `json:"both,omitempty"`
	Target struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Set  string `json:"set,omitempty"`
	} `json:"target"`
	Tolerance string `json:"tolerance"` // the scored range, in words
	Run       string `json:"run"`       // the run whose sweeps were scored (this one, or the validation that checked its set)
	Query     string `json:"query"`     // validate.html's query for the full report
}

// runView is one run as GET /api/runs lists it.
type runView struct {
	ID    string    `json:"id"`
	Kind  string    `json:"kind"`
	Label string    `json:"label"` // "Auto run · 11 Nov 18:28", gateway-local time
	At    time.Time `json:"at"`
	End   time.Time `json:"end"`
	// Inferred: the sweeps carry no run, so it was read from what they do carry; InferredFrom says what ("name",
	// "group", "tag", "time").
	Inferred     bool       `json:"inferred"`
	InferredFrom string     `json:"inferredFrom,omitempty"`
	Count        int        `json:"count"`
	Positions    int        `json:"positions"`         // distinct seat positions (0 for speaker runs)
	Purpose      string     `json:"purpose,omitempty"` // design, validation or "mixed"
	Subject      string     `json:"subject,omitempty"` // seat, speaker, driver or "" (mixed or unknown)
	Tags         []string   `json:"tags"`
	Groups       []string   `json:"groups"`
	Profile      string     `json:"profile,omitempty"` // what played at its first sweep
	EQSet        string     `json:"eqSet,omitempty"`
	Sweeps       []runSweep `json:"sweeps"`
	Set          *runSet    `json:"set,omitempty"`
	Score        *runScore  `json:"score,omitempty"`
	Validates    string     `json:"validates,omitempty"` // the EQ set this validation checked, when it is a run's
	Archived     bool       `json:"archived,omitempty"`  // every sweep is archived
	Notes        []string   `json:"notes"`
}

var runWords = map[string]string{
	RunAuto: "Auto run", RunValidate: "Validation", RunSpeaker: "Speaker run", RunManual: "Manual run",
	RunLoop: "Seat loop", RunCompare: "During a comparison", RunLive: "Live music", RunImport: "Imported",
}

// runLabel is a run as people read it: what plus when.
func runLabel(kind string, t time.Time, loc *time.Location) string {
	return runWords[kind] + " · " + t.In(loc).Format("2 Jan 15:04")
}

// The gaps that end an inferred run: sweeps of one purpose and subject further apart than runGap are two runs (a run
// pauses only for a mic move); a free tag reused after tagGap is used again.
const (
	runGap = 5 * time.Minute
	tagGap = 30 * time.Minute
	// groupSpan: a group whose members span more than this was put together by hand from several runs (a "best of"),
	// so it does not define a run.
	groupSpan = 2 * time.Hour
	// setAfterRun: a set made within this after an auto run ended (by its name's stamp) is the one the run made.
	setAfterRun = 10 * time.Minute
)

var (
	autoName    = regexp.MustCompile(`^auto (\d{4}-\d{2}-\d{2} \d{2}:\d{2})(?:\s+(.*))?$`)
	posName     = regexp.MustCompile(`(?i)\bpos(?:ition)?\s*(\d{1,2})\b`)
	targetRound = regexp.MustCompile(`(?i)^target (\d+)\b`)
)

// subjectOfMeasurement is what m measured: its context's subject, else read from its output and level as the pages
// do (a whole side is the seat; a near-field take runs some 20 dB quieter).
func subjectOfMeasurement(m *Measurement) string {
	if c := m.Context; c != nil && c.Subject != "" {
		return c.Subject
	}
	n := strings.ToLower(m.Name)
	switch {
	case strings.Contains(n, "near-field") || strings.Contains(n, "nearfield") || strings.Contains(n, "woofer") || strings.Contains(n, "tweeter"):
		return validate.Driver
	case strings.Contains(n, "seat") || posName.MatchString(n):
		return validate.Seat
	case strings.Contains(n, "1 m") || strings.Contains(n, "speaker"):
		return validate.Speaker
	case m.Channel < 0:
		return validate.Seat
	case m.Origin != "import" && m.Origin != "recording" && m.LevelDB <= -50:
		return validate.Driver
	}
	return validate.Speaker
}

func purposeOf(m *Measurement) string {
	if m.Context != nil && m.Context.Purpose != "" {
		return m.Context.Purpose
	}
	return validate.Design
}

// kindFor is the kind of an inferred run of these sweeps by what they measured.
func kindFor(subject string) string {
	if subject == validate.Speaker || subject == validate.Driver {
		return RunSpeaker
	}
	return RunManual
}

// assignment is where inference put one measurement.
type assignment struct {
	key, kind, from string
}

// inferRuns groups measurements (any order; contexts as read, see correctedAll) into runs, newest first. A stored
// run is used as given. The rest, in this order: an auto run's name stamp ("auto 2026-11-11 18:28 …": its takes,
// EQ-off pair and target rounds, whatever the context did meanwhile); a seat loop's, a Validate run's or a live
// session's tag; membership of a group (an auto group is its run; any other spanning at most two hours is a manual
// or speaker run); a comparison's ID as tag; an import burst; any other tag (reused after 30 minutes: another run);
// else time: sweeps of one purpose and subject at most 5 minutes apart. Run IDs come from the kind and the first
// sweep's time in loc.
func inferRuns(ms []*Measurement, groups []measureGroup, loc *time.Location) []*runView {
	sorted := slices.Clone(ms)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].At.Equal(sorted[j].At) {
			return sorted[i].At.Before(sorted[j].At)
		}
		return sorted[i].ID < sorted[j].ID
	})
	// Groups by member: auto-named first, then the oldest; one spanning too long is no run.
	byID := map[string]*Measurement{}
	for _, m := range sorted {
		byID[m.ID] = m
	}
	gs := slices.Clone(groups)
	sort.Slice(gs, func(i, j int) bool {
		ai, aj := autoName.MatchString(gs[i].Name), autoName.MatchString(gs[j].Name)
		if ai != aj {
			return ai
		}
		if !gs[i].At.Equal(gs[j].At) {
			return gs[i].At.Before(gs[j].At)
		}
		return gs[i].Name < gs[j].Name
	})
	groupOf := map[string]string{}    // the group defining a member's run
	memberOf := map[string][]string{} // every group a measurement is in
	posInGroup := map[string]int{}
	for _, g := range gs {
		var lo, hi time.Time
		for _, id := range slices.Concat(g.Left, g.Right) {
			memberOf[id] = append(memberOf[id], g.Name)
			if m := byID[id]; m != nil {
				if lo.IsZero() || m.At.Before(lo) {
					lo = m.At
				}
				if m.At.After(hi) {
					hi = m.At
				}
			}
		}
		if hi.Sub(lo) > groupSpan && !autoName.MatchString(g.Name) {
			continue
		}
		for _, side := range [][]string{g.Left, g.Right} {
			for i, id := range side {
				if _, taken := groupOf[id]; !taken {
					groupOf[id] = g.Name
					posInGroup[id] = i + 1
				}
			}
		}
	}

	// Chains: a key that a pause longer than gap ends.
	type chain struct {
		last time.Time
		n    int
	}
	chains := map[string]*chain{}
	chained := func(key string, t time.Time, gap time.Duration) string {
		c := chains[key]
		if c == nil {
			c = &chain{n: 1}
			chains[key] = c
		} else if t.Sub(c.last) > gap {
			c.n++
		}
		c.last = t
		return fmt.Sprintf("%s#%d", key, c.n)
	}

	asg := make([]assignment, len(sorted))
	for i, m := range sorted {
		c := m.Context
		tag := ""
		if c != nil {
			tag = c.Tag
		}
		subject := subjectOfMeasurement(m)
		switch {
		case c != nil && c.Run != nil:
			asg[i] = assignment{"id:" + c.Run.ID, c.Run.Kind, ""}
		case autoName.MatchString(m.Name):
			asg[i] = assignment{"auto:" + autoName.FindStringSubmatch(m.Name)[1], RunAuto, "name"}
		case strings.HasPrefix(tag, seatLoopTag):
			asg[i] = assignment{"tag:" + tag, RunLoop, "tag"}
		case strings.HasPrefix(tag, "validate-") || strings.HasPrefix(tag, "validate "):
			asg[i] = assignment{"tag:" + tag, RunValidate, "tag"}
		case strings.HasPrefix(tag, "live:") || m.Origin == "live":
			// Every live capture has a tag of its own: one sitting's captures are chained by time instead.
			asg[i] = assignment{chained("live", m.At, tagGap), RunLive, "time"}
		case groupOf[m.ID] != "":
			g := groupOf[m.ID]
			if a := autoName.FindStringSubmatch(g); a != nil {
				asg[i] = assignment{"auto:" + a[1], RunAuto, "group"}
			} else {
				asg[i] = assignment{"group:" + g, kindFor(subject), "group"}
			}
		case c != nil && c.Compare != "" && tag == c.Compare:
			asg[i] = assignment{"tag:" + tag, RunCompare, "tag"}
		case m.Origin == "import":
			asg[i] = assignment{chained("import", m.At, runGap), RunImport, "time"}
		case tag != "":
			asg[i] = assignment{chained("tag:"+tag+"\x00"+kindFor(subject), m.At, tagGap), kindFor(subject), "tag"}
		default:
			asg[i] = assignment{chained("time:"+purposeOf(m)+"\x00"+subject, m.At, runGap), kindFor(subject), "time"}
		}
	}

	// Collect, in order of each run's first sweep.
	type acc struct {
		a  assignment
		ms []*Measurement
	}
	var order []string
	runs := map[string]*acc{}
	for i, m := range sorted {
		k := asg[i].key
		if runs[k] == nil {
			runs[k] = &acc{a: asg[i]}
			order = append(order, k)
		}
		runs[k].ms = append(runs[k].ms, m)
	}
	// IDs: stored ones first, so an inferred run never takes one.
	taken := map[string]bool{}
	for _, k := range order {
		if r := runs[k]; r.a.from == "" {
			taken[r.ms[0].Context.Run.ID] = true
		}
	}
	var out []*runView
	for _, k := range order {
		r := runs[k]
		v := buildRun(r.ms, r.a, memberOf, posInGroup, groupOf, loc)
		if v.Inferred {
			id := v.ID
			for n := 2; taken[id]; n++ {
				id = fmt.Sprintf("%s-%d", v.ID, n)
			}
			v.ID = id
			taken[id] = true
		}
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.After(out[j].At)
		}
		return out[i].ID > out[j].ID
	})
	return out
}

// stepOf reads a sweep's step within an inferred run from its name: an auto run's "EQ off", "target N" or level
// probe.
func stepOf(m *Measurement) string {
	rest := m.Name
	if a := autoName.FindStringSubmatch(m.Name); a != nil {
		rest = a[2]
	}
	low := strings.ToLower(rest)
	switch {
	case strings.HasPrefix(low, "eq off") || strings.Contains(low, " eq off"):
		return "eq-off"
	case targetRound.MatchString(rest):
		return "target-" + targetRound.FindStringSubmatch(rest)[1]
	case strings.HasPrefix(low, "level "):
		return "level"
	}
	return ""
}

// stepRank orders steps as a run takes them: level probes, the takes, EQ off, the target rounds.
func stepRank(s string) int {
	switch {
	case s == "level":
		return 0
	case s == "":
		return 1
	case s == "eq-off":
		return 2
	case strings.HasPrefix(s, "target-"):
		n, _ := strconv.Atoi(strings.TrimPrefix(s, "target-"))
		return 3 + n
	}
	return 1000
}

func buildRun(ms []*Measurement, a assignment, memberOf map[string][]string, posInGroup map[string]int, groupOf map[string]string, loc *time.Location) *runView {
	first := ms[0]
	v := &runView{Kind: a.kind, At: first.At, End: ms[len(ms)-1].At, Count: len(ms), Tags: []string{}, Groups: []string{}, Sweeps: []runSweep{}, Notes: []string{}}
	if a.from == "" {
		v.ID = first.Context.Run.ID
	} else {
		v.ID, v.Inferred, v.InferredFrom = runID(a.kind, first.At, loc), true, a.from
	}
	v.Label = runLabel(v.Kind, v.At, loc)
	purposes, subjects := map[string]int{}, map[string]int{}
	corrected := false
	archived := true
	for _, m := range ms {
		c := m.Context
		subject := subjectOfMeasurement(m)
		purposes[purposeOf(m)]++
		subjects[subject]++
		if c != nil {
			if c.Tag != "" && !slices.Contains(v.Tags, c.Tag) {
				v.Tags = append(v.Tags, c.Tag)
			}
			if c.SubjectFrom != "" {
				corrected = true
			}
			if v.Profile == "" && v.EQSet == "" && !c.Offline && !c.Hidden {
				v.Profile, v.EQSet = c.Profile, c.EQSet
			}
		}
		for _, g := range memberOf[m.ID] {
			if !slices.Contains(v.Groups, g) {
				v.Groups = append(v.Groups, g)
			}
		}
		archived = archived && m.Archived
		s := runSweep{ID: m.ID, Name: m.Name, Side: analysis.Side(m.Channel), Channel: m.Channel, At: m.At, Purpose: purposeOf(m), Subject: subject, Archived: m.Archived}
		if c != nil && c.Run != nil {
			s.Pos, s.Take, s.Step = c.Run.Pos, c.Run.Take, c.Run.Step
		} else {
			s.Step = stepOf(m)
			switch p := posName.FindStringSubmatch(m.Name); {
			case v.Kind == RunSpeaker || subject == validate.Speaker || subject == validate.Driver:
				s.Pos = 0
			case v.Kind == RunAuto || v.Kind == RunLoop:
				s.Pos = 1
			case p != nil:
				s.Pos, _ = strconv.Atoi(p[1])
			case groupOf[m.ID] != "" && !autoName.MatchString(groupOf[m.ID]):
				s.Pos = posInGroup[m.ID]
			default:
				s.Pos = 1
			}
		}
		v.Sweeps = append(v.Sweeps, s)
	}
	v.Archived = archived
	// Takes of an inferred run: in time order per position, side and step.
	if v.Inferred {
		n := map[string]int{}
		for i := range v.Sweeps {
			s := &v.Sweeps[i]
			k := fmt.Sprintf("%d|%s|%s", s.Pos, s.Side, s.Step)
			n[k]++
			s.Take = n[k]
		}
	}
	sort.SliceStable(v.Sweeps, func(i, j int) bool {
		a, b := v.Sweeps[i], v.Sweeps[j]
		if a.Pos != b.Pos {
			return a.Pos < b.Pos
		}
		if ra, rb := stepRank(a.Step), stepRank(b.Step); ra != rb {
			return ra < rb
		}
		if a.Step != b.Step {
			return a.Step < b.Step
		}
		if a.Take != b.Take {
			return a.Take < b.Take
		}
		if a.Side != b.Side { // L, R, then both together (LR)
			return sideRank[a.Side] < sideRank[b.Side]
		}
		return a.At.Before(b.At)
	})
	positions := map[int]bool{}
	for _, s := range v.Sweeps {
		if s.Pos > 0 {
			positions[s.Pos] = true
		}
	}
	v.Positions = len(positions)
	v.Purpose = majority(purposes, "mixed")
	v.Subject = majority(subjects, "")
	sort.Strings(v.Groups)
	switch v.InferredFrom {
	case "name":
		v.Notes = append(v.Notes, "Grouped by the stamp in its sweeps' names: they were stored before runs were recorded.")
	case "group":
		v.Notes = append(v.Notes, fmt.Sprintf("Grouped by the measurement group %q: its sweeps were stored before runs were recorded.", groupOf[first.ID]))
	case "tag":
		v.Notes = append(v.Notes, fmt.Sprintf("Grouped by the tag %q: its sweeps were stored before runs were recorded.", firstTag(ms)))
	case "time":
		v.Notes = append(v.Notes, "Grouped by time (no pause over 5 minutes): its sweeps were stored before runs were recorded.")
	}
	if corrected {
		v.Notes = append(v.Notes, "Read as seat takes: they were stored as speaker sweeps, but the seat loop's tag says what they are.")
	}
	return v
}

func firstTag(ms []*Measurement) string {
	for _, m := range ms {
		if m.Context != nil && m.Context.Tag != "" {
			return m.Context.Tag
		}
	}
	return ""
}

// majority is the only key of counts, or mixed when there are several.
func majority(counts map[string]int, mixed string) string {
	if len(counts) == 1 {
		for k := range counts {
			return k
		}
	}
	return mixed
}

// ---- the set a run made ---------------------------------------------------------------------------------------------

// stampPattern is the stamp Tune's runs end set and group names with: "2026-11-11 18:21", local time.
var stampPattern = regexp.MustCompile(`(\d{4}-\d{2}-\d{2})[ T](\d{2}:\d{2})\s*$`)

// nameStamp is the time stamped at the end of a name, in loc.
func nameStamp(name string, loc *time.Location) (time.Time, bool) {
	m := stampPattern.FindStringSubmatch(name)
	// A name that is only a stamp names nothing made at that time.
	if m == nil || strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(name), strings.TrimSpace(m[0]))) == "" {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("2006-01-02 15:04", m[1]+" "+m[2], loc)
	return t, err == nil
}

// beforeSetPrefix starts the name the result page gives the copy of the EQ a run replaced ("before 2026-11-11
// 18:34"): made just after a run, and not by it.
const beforeSetPrefix = "before "

// linkSets puts on each run the set it made: the set that stores the run's ID, which always wins, else (auto runs
// only) the set made within setAfterRun after it ended, by the stamp the set's name ends with (CreatedFrom "name").
// No other time links a set: one stored with it says when it was saved, by whatever page, and one read from the file
// says nothing about when the set was made; and a "before …" set is the EQ a run replaced, not what it made. It
// returns the inferred links, set name → run ID.
func linkSets(runs []*runView, sets []eqSet) map[string]string {
	links := map[string]string{}
	byID := map[string]*runView{}
	for _, r := range runs {
		byID[r.ID] = r
	}
	for _, s := range sets {
		if r := byID[s.Run]; s.Run != "" && r != nil && (r.Set == nil || r.Set.Created != nil && s.Created != nil && s.Created.After(*r.Set.Created)) {
			r.Set = &runSet{Name: s.Name, Target: s.Target, Created: s.Created}
		}
	}
	for _, s := range sets {
		if s.Run != "" || s.Created == nil || s.CreatedFrom != "name" || strings.HasPrefix(s.Name, beforeSetPrefix) {
			continue
		}
		var best *runView
		for _, r := range runs {
			if r.Kind != RunAuto || s.Created.Before(r.At.Add(-time.Minute)) || s.Created.After(r.End.Add(setAfterRun)) {
				continue
			}
			if best == nil || r.At.After(best.At) {
				best = r
			}
		}
		if best == nil {
			continue
		}
		links[s.Name] = best.ID
		if best.Set == nil || best.Set.Inferred && best.Set.Created != nil && s.Created.After(*best.Set.Created) {
			best.Set = &runSet{Name: s.Name, Target: s.Target, Created: s.Created, Inferred: true}
		}
	}
	return links
}

// ---- the gateway's runs ---------------------------------------------------------------------------------------------

// runsNow infers the runs of every stored measurement as clients may see them, with the sets they made. The sets
// are returned with their inferred links filled in.
func (g *Gateway) runsNow() ([]*runView, []eqSet) {
	list := g.measure.store.list()
	ms := make([]*Measurement, len(list))
	for i, m := range list {
		ms[i] = g.shown(m)
	}
	groups, _ := g.groups.list()
	runs := inferRuns(ms, groups, time.Local)
	sets := g.eq.list()
	links := linkSets(runs, sets)
	for i := range sets {
		if id, ok := links[sets[i].Name]; ok {
			sets[i].Run, sets[i].RunInferred = id, true
		}
	}
	return runs, sets
}

// sideRank orders a run's sweeps at one position and take: left, right, then both speakers together.
var sideRank = map[string]int{"L": 0, "R": 1, "LR": 2}

// scoreKinds are the runs scored when they hold validation sweeps.
var scoreKinds = []string{RunValidate, RunLoop, RunManual}

// loopScored is how many of a loop's newest takes per side its score reads.
const loopScored = 8

// runScoreCache keeps scores by the sweeps and the target they were computed from. A score depends on more than
// those (the range it is scored over starts at the speakers' roll-off, read from the newest 1 m speaker sweeps, which
// are passed over while taken during the blind comparison in progress), so the cache holds only while nothing a
// score can depend on has changed: stamp names the state of the measurements, the EQ sets and the blind comparison
// it was filled in, and anything else empties it.
type runScoreCache struct {
	mu    sync.Mutex
	stamp string
	m     map[string]*runScore
}

// scoreStamp names the state every cached score was computed in: it changes with any measurement stored, changed
// (renamed, archived, its subject put right) or deleted, any change to the EQ sets, and the blind comparison in
// progress.
func (g *Gateway) scoreStamp() string {
	return fmt.Sprintf("%d|%d|%s", g.measure.store.generation(), g.eq.generation(), g.blindCompare())
}

const maxScoreCache = 512

// scoreRuns scores every validation run (and gives an auto run the score of the newest validation of the set it
// made).
func (g *Gateway) scoreRuns(ctx context.Context, runs []*runView, sets []eqSet) {
	setByName := map[string]eqSet{}
	for _, s := range sets {
		setByName[s.Name] = s
	}
	for _, r := range runs {
		if !slices.Contains(scoreKinds, r.Kind) {
			continue
		}
		sc, note := g.scoreRun(ctx, r, setByName)
		r.Score = sc
		if note != "" {
			r.Notes = append(r.Notes, note)
		}
	}
	// A validation checks the set that played; the auto run that made the set takes the score of its newest Validate
	// run, else of the newest other validation (a loop, a manual one) of it.
	for _, a := range runs {
		if a.Kind != RunAuto || a.Set == nil {
			continue
		}
		var best *runView
		for _, v := range runs {
			if v.Score == nil || v.EQSet != a.Set.Name || v.At.Before(a.End) {
				continue
			}
			if best == nil {
				best = v
				continue
			}
			vv, bv := v.Kind == RunValidate, best.Kind == RunValidate
			if vv && !bv || vv == bv && v.At.After(best.At) {
				best = v
			}
		}
		if best != nil {
			sc := *best.Score
			a.Score = &sc
			best.Validates = a.Set.Name
		}
	}
}

// scoreRun is run r's validation score: its whole-side validation sweeps (a loop's newest few) against the target
// they recorded, else the target of the set that played, else the default; nil with a note when it has none or
// cannot be scored.
func (g *Gateway) scoreRun(ctx context.Context, r *runView, sets map[string]eqSet) (*runScore, string) {
	var left, right, both []string
	eqSets := map[string]bool{}
	var target *contextTarget
	for _, s := range r.Sweeps {
		if s.Purpose != validate.Validation || s.Channel >= 0 || s.Step != "" || s.Archived {
			continue
		}
		m, ok := g.measure.store.get(s.ID)
		if !ok {
			continue
		}
		if c := m.Context; c != nil {
			eqSets[c.EQSet] = true
			if target == nil && c.Target != nil {
				target = c.Target
			}
		}
		switch s.Side {
		case "L":
			left = append(left, s.ID)
		case "R":
			right = append(right, s.ID)
		default: // both speakers together: the report's own part, never a side's position
			both = append(both, s.ID)
		}
	}
	if len(left)+len(right)+len(both) == 0 {
		return nil, ""
	}
	if len(eqSets) > 1 {
		return nil, "Not scored: its sweeps were taken with different EQ."
	}
	limit := maxGroupMembers
	if r.Kind == RunLoop {
		limit = loopScored
	}
	newest := func(ids []string) []string { // sweeps are in take order, so the newest are last
		if len(ids) > limit {
			return ids[len(ids)-limit:]
		}
		return ids
	}
	left, right, both = newest(left), newest(right), newest(both)
	req := &validateRequest{Left: left, Right: right, Both: both, Profile: "none", EQ: "off",
		Tolerances: validate.DefaultTolerances(), FullTolerances: validate.DefaultFullTolerances(), Smooth: 1.0 / 6, PreRing: validate.DefaultPreRing()}
	q := url.Values{}
	if len(left) > 0 {
		q.Set("left", strings.Join(left, ","))
	}
	if len(right) > 0 {
		q.Set("right", strings.Join(right, ","))
	}
	if len(both) > 0 {
		q.Set("both", strings.Join(both, ","))
	}
	_, setExists := sets[r.EQSet]
	switch {
	case target != nil && target.Set != "" && sets[target.Set].Name != "":
		req.TargetSet = target.Set
	case target != nil && target.ID != customTarget:
		req.TargetRef = &setTarget{ID: target.ID}
	case setExists:
		req.TargetSet = r.EQSet
	}
	if req.TargetSet != "" {
		q.Set("targetSet", req.TargetSet)
	} else if req.TargetRef != nil {
		q.Set("target", req.TargetRef.ID)
	}
	var err error
	if req.Target, err = req.target(req.TargetRef); err != nil {
		return nil, fmt.Sprintf("Not scored: %v.", err)
	}
	key := q.Encode()
	if req.TargetSet != "" { // a set's target can change when it is saved again
		t, _ := g.eq.target(req.TargetSet)
		b, _ := json.Marshal(t)
		key += "|" + string(b)
	}
	stamp := g.scoreStamp() // read before the score is computed: one computed across a change is not kept
	g.runScores.mu.Lock()
	if g.runScores.stamp != stamp {
		g.runScores.stamp, g.runScores.m = stamp, nil
	}
	cached := g.runScores.m[key]
	g.runScores.mu.Unlock()
	if cached != nil {
		sc := *cached
		return &sc, ""
	}
	rep, err := g.validationReport(ctx, req)
	if err != nil {
		return nil, fmt.Sprintf("Not scored: %v.", err)
	}
	// rep.Tolerances is what was scored: the ranges asked, from the speakers' roll-off up.
	sc := &runScore{Pass: rep.Pass, Run: r.ID, Query: q.Encode(), Tolerance: toleranceWords(rep.Tolerances)}
	sc.Target.ID, sc.Target.Name, sc.Target.Set = rep.Target.ID, rep.Target.Name, rep.Target.Set
	within, of := 0, 0
	for _, s := range rep.Sides {
		ss := &sideScore{Of: len(s.Bands)}
		for _, b := range s.Bands {
			if b.Pass {
				ss.Within++
			}
		}
		if ss.Of > 0 {
			ss.Pct = int(math.Round(100 * float64(ss.Within) / float64(ss.Of)))
		}
		within, of = within+ss.Within, of+ss.Of
		switch s.Channel {
		case "L":
			sc.Left = ss
		case "R":
			sc.Right = ss
		default:
			sc.Both = ss
		}
	}
	if of > 0 {
		sc.Pct = int(math.Round(100 * float64(within) / float64(of)))
	}
	g.runScores.mu.Lock()
	if g.runScores.stamp == stamp {
		if g.runScores.m == nil || len(g.runScores.m) >= maxScoreCache {
			g.runScores.m = map[string]*runScore{}
		}
		g.runScores.m[key] = sc
	}
	g.runScores.mu.Unlock()
	cp := *sc
	return &cp, ""
}

// toleranceWords says what a score scored: "±3 dB, 25–500 Hz".
func toleranceWords(ts []validate.Tolerance) string {
	var parts []string
	for _, t := range ts {
		lo, hi := hzWords(t.LowHz), hzWords(t.HighHz)
		if strings.HasSuffix(lo, " Hz") == strings.HasSuffix(hi, " Hz") { // one unit: "25–500 Hz", "1–20 kHz"
			lo = strings.TrimSuffix(strings.TrimSuffix(lo, " Hz"), " kHz")
		}
		parts = append(parts, fmt.Sprintf("±%g dB, %s–%s", t.DB, lo, hi))
	}
	return strings.Join(parts, "; ")
}

func hzWords(hz float64) string {
	if hz >= 1000 {
		return strconv.FormatFloat(hz/1000, 'f', -1, 64) + " kHz"
	}
	return strconv.FormatFloat(hz, 'f', -1, 64) + " Hz"
}

// getRuns lists the runs, newest first: GET /api/runs?kind, tag, profile, eqSet, purpose, since, until (a run is
// listed when any of its sweeps matches) and scores=0 to leave the validation scores out (faster).
func (g *Gateway) getRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := measureFilter{Profile: q.Get("profile"), EQSet: q.Get("eqSet"), Purpose: q.Get("purpose"), Tag: q.Get("tag")}
	if f.Purpose != "" {
		if err := validate.CheckPurpose(f.Purpose); err != nil {
			fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
			return
		}
	}
	for name, dst := range map[string]*time.Time{"since": &f.Since, "until": &f.Until} {
		if s := q.Get(name); s != "" {
			t, err := time.Parse(time.RFC3339, s)
			if err != nil {
				fail(w, fmt.Errorf("%w: %s must be a time like 2026-11-10T21:00:00Z", errBadRequest, name))
				return
			}
			*dst = t
		}
	}
	kind := q.Get("kind")
	if kind != "" && !slices.Contains(RunKinds, kind) {
		fail(w, fmt.Errorf("%w: kind must be one of %s", errBadRequest, strings.Join(RunKinds, ", ")))
		return
	}
	runs, sets := g.runsNow()
	if q.Get("scores") != "0" {
		g.scoreRuns(r.Context(), runs, sets)
	}
	out := []*runView{}
	for _, run := range runs {
		if kind != "" && run.Kind != kind {
			continue
		}
		if f.needsContext() || !f.Since.IsZero() || !f.Until.IsZero() {
			hit := false
			for _, s := range run.Sweeps {
				if m, ok := g.measure.store.get(s.ID); ok && f.match(g.shown(m)) {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		out = append(out, run)
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": out})
}
