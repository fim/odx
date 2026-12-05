package gateway

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/average"
	"github.com/fim/odx/internal/live"
	"github.com/fim/odx/internal/roomeq"
	"github.com/fim/odx/internal/unit"
	"github.com/fim/odx/internal/validate"
)

// The live measurement's verdict (docs/DESIGN.md, "Live verdict"): for each state, how far the measurement can be
// trusted (the coherence's usable range, how much music, the lock's steadiness) and how far the response is from
// the target (Validate's rule: third octaves 25–500 Hz within ±3 dB of the EQ set's target, levels lined up at the
// target's reference band); between states, what the change measured against what the EQ bands were designed to do.

const (
	// cohTrusted and cohUsable split a reading by its coherence: from cohTrusted it is trusted, from cohUsable
	// indicative (the page draws it solid from there: plots/live.js TRUST), below it unusable (drawn dashed) and
	// left out of every verdict.
	cohTrusted = 0.7
	cohUsable  = 0.5
	// rangeBridgeOct: holes in the coherence narrower than this are inside the usable range (named as gaps when
	// they reach rangeGapOct); a wider one splits it, and the widest part is the range.
	rangeBridgeOct = 0.5
	rangeGapOct    = 1.0 / 6
	// targetCover is the share of the scored bands that must read (cohUsable over at least half their points) for
	// a pass: below it the check says what it read and does not pass.
	targetCover = 0.75
	// effectOkDB and effectPartDB: a band's measured change within max(effectOkDB, a quarter of its design) of the
	// design did what it was designed to; within max(effectPartDB, half) partly; further off it did not.
	effectOkDB   = 1.5
	effectPartDB = 3
	// effectMinDB: bands designed to change less than this are not judged (a change that small does not read).
	effectMinDB = 1
	// effectFlatDB: where the designed change is under this, a measured change is the level (Master) moving.
	effectFlatDB = 0.25
	// maxEffects bounds the state pairs compared.
	maxEffects = 6
	eqRate     = 48000 // the unit's EQ runs at 48 kHz
)

// liveRange is where one curve reads: FromHz–ToHz (0–0: nowhere), the share of it at cohTrusted, and the holes
// inside it.
type liveRange struct {
	FromHz     float64      `json:"fromHz"`
	ToHz       float64      `json:"toHz"`
	TrustedPct int          `json:"trustedPct"`
	Gaps       [][2]float64 `json:"gaps,omitempty"`
}

// liveLock is how steady the alignment was: Grade steady | fair | unsteady | searching.
type liveLock struct {
	Grade          string  `json:"grade"`
	Summary        string  `json:"summary"`
	DriftPPM       float64 `json:"driftPpm"`
	ScatterSamples float64 `json:"scatterSamples"`
	Checks         int     `json:"checks"`
	Rejected       int     `json:"rejected"`
	Losses         int     `json:"losses"`
}

// liveQuality is one state's measurement quality: Grade good | fair | poor | wait (not enough music yet).
type liveQuality struct {
	Grade   string               `json:"grade"`
	Summary string               `json:"summary"`
	Seconds float64              `json:"seconds"`
	Enough  bool                 `json:"enough"` // as much music as a stored measurement needs
	Ranges  map[string]liveRange `json:"ranges"` // by curve: H, or L, R and sum
	Notes   []string             `json:"notes,omitempty"`
}

// liveTargetRef is the target a state is checked against, on the session's grid (DB, 0 dB at the reference band).
type liveTargetRef struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Set       string    `json:"set,omitempty"` // the EQ set whose target it is
	Inferred  bool      `json:"inferred,omitempty"`
	Why       string    `json:"why"`
	RefLowHz  float64   `json:"refLowHz"`
	RefHighHz float64   `json:"refHighHz"`
	DB        []float64 `json:"db"`
}

// liveCheck is one curve against the target: the bands read (Validate's BandResult), the scored bands that did not
// read, and the verdict. Pass is nil when too little read to pass (a failed band still fails).
type liveCheck struct {
	Curve      string                `json:"curve"`
	LevelDB    *float64              `json:"levelDb"` // the curve's level over the reference band: the target's 0 dB
	Tolerances []validate.Tolerance  `json:"tolerances"`
	RollOffHz  *float64              `json:"rollOffHz,omitempty"`
	Bands      []validate.BandResult `json:"bands"`
	Unread     []float64             `json:"unread,omitempty"`
	Scored     int                   `json:"scored"`
	Read       int                   `json:"read"`
	WorstDB    float64               `json:"worstDb"`
	WorstHz    float64               `json:"worstHz"`
	RMSDB      float64               `json:"rmsDb"`
	Pass       *bool                 `json:"pass"`
	NeedsSweep bool                  `json:"needsSweep,omitempty"`
	Summary    string                `json:"summary"`
}

// liveVerdict is one state's verdict.
type liveVerdict struct {
	Quality liveQuality           `json:"quality"`
	Target  *liveTargetRef        `json:"target,omitempty"`
	Checks  map[string]*liveCheck `json:"checks,omitempty"`
}

// liveEffect is the change from one state to another on one curve: measured, and designed where only the EQ
// changed. Grade ok | partly | off | unread (the bands did not read) | measured (no prediction).
type liveEffect struct {
	From       string           `json:"from"`
	To         string           `json:"to"`
	FromLabel  string           `json:"fromLabel"`
	ToLabel    string           `json:"toLabel"`
	Curve      string           `json:"curve"`
	LevelDB    float64          `json:"levelDb"` // the level change taken out (Master moved, or the EQ's own)
	Predicted  bool             `json:"predicted"`
	Bands      []liveEffectBand `json:"bands,omitempty"`
	RMSErrorDB *float64         `json:"rmsErrorDb,omitempty"`
	Grade      string           `json:"grade"`
	Summary    string           `json:"summary"`
}

// liveEffectBand is one EQ band's place: the change designed there and the change measured.
type liveEffectBand struct {
	Hz         float64  `json:"hz"`
	DesignedDB float64  `json:"designedDb"`
	MeasuredDB *float64 `json:"measuredDb"`
	Verdict    string   `json:"verdict"` // ok | partly | off | unread
}

// ---- quality -------------------------------------------------------------------------------------------------------

func usable(s live.Side, i int) bool { return s.DB[i] > floorReading && s.Coh[i] >= cohUsable }

// floorReading: a band with no signal reads −120 dB (live.floorDB).
const floorReading = -119

// usableRange finds where s reads on hz.
func usableRange(s live.Side, hz []float64) liveRange {
	n := len(hz)
	if n < 2 {
		return liveRange{}
	}
	step := math.Log2(hz[1] / hz[0])
	ok := make([]bool, n)
	for i := range ok {
		ok[i] = usable(s, i)
	}
	// Runs of usable points, joined across holes narrower than rangeBridgeOct.
	type run struct{ lo, hi int }
	var runs []run
	for i := 0; i < n; i++ {
		if !ok[i] {
			continue
		}
		j := i
		for j+1 < n && ok[j+1] {
			j++
		}
		if k := len(runs) - 1; k >= 0 && float64(i-runs[k].hi)*step <= rangeBridgeOct {
			runs[k].hi = j
		} else {
			runs = append(runs, run{i, j})
		}
		i = j
	}
	if len(runs) == 0 {
		return liveRange{}
	}
	best := runs[0]
	for _, r := range runs[1:] {
		if r.hi-r.lo > best.hi-best.lo {
			best = r
		}
	}
	out := liveRange{FromHz: round1(hz[best.lo]), ToHz: round1(hz[best.hi])}
	trusted := 0
	for i := best.lo; i <= best.hi; i++ {
		if ok[i] && s.Coh[i] >= cohTrusted {
			trusted++
		}
		if !ok[i] {
			j := i
			for j+1 <= best.hi && !ok[j+1] {
				j++
			}
			if float64(j-i+1)*step >= rangeGapOct-1e-9 {
				out.Gaps = append(out.Gaps, [2]float64{round1(hz[i]), round1(hz[j])})
			}
			i = j
		}
	}
	out.TrustedPct = int(math.Round(100 * float64(trusted) / float64(best.hi-best.lo+1)))
	return out
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

// freqWords writes a frequency for a sentence, to two significant figures (a grid point at 7979 Hz reads "8 kHz",
// one at 151 Hz "150 Hz"): "40 Hz", "8 kHz", "2.5 kHz".
func freqWords(hz float64) string {
	if hz > 0 {
		mag := math.Pow(10, math.Floor(math.Log10(hz))-1)
		hz = math.Round(hz/mag) * mag
	}
	if hz >= 1000 {
		return fmt.Sprintf("%s kHz", trimFloat(hz/1000, 1))
	}
	return fmt.Sprintf("%s Hz", trimFloat(hz, 0))
}

func trimFloat(v float64, prec int) string {
	s := fmt.Sprintf("%.*f", prec, v)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// signedDB writes a level with its sign and a real minus: "+2.1", "−6.0".
func signedDB(v float64) string {
	return strings.Replace(fmt.Sprintf("%+.1f", v), "-", "−", 1)
}

// silentBeyond: every point of s on the far side of index i (below: lower) had no signal at all.
func silentBeyond(s live.Side, i int, below bool) bool {
	lo, hi := i+1, len(s.DB)
	if below {
		lo, hi = 0, i
	}
	if lo >= hi {
		return false
	}
	for k := lo; k < hi; k++ {
		if s.DB[k] > floorReading {
			return false
		}
	}
	return true
}

func indexOf(hz []float64, f float64) int {
	best := 0
	for i, x := range hz {
		if math.Abs(math.Log(x/f)) < math.Abs(math.Log(hz[best]/f)) {
			best = i
		}
	}
	return best
}

// rangeSentence says where a curve reads and why it stops: "Readable from 40 Hz to 8 kHz; below 40 Hz the music had
// too little energy against the room's noise; above 8 kHz the music had too little energy to read; not readable
// 95–115 Hz (…)". It never names what played: a blind comparison's states are judged too.
func rangeSentence(r liveRange, s live.Side, hz []float64) string {
	if r.ToHz == 0 {
		return "Nothing reads yet: the music has not outweighed the room's noise anywhere"
	}
	parts := []string{fmt.Sprintf("Readable from %s to %s", freqWords(r.FromHz), freqWords(r.ToHz))}
	if lo := indexOf(hz, r.FromHz); lo > 0 {
		if silentBeyond(s, lo, true) {
			parts = append(parts, fmt.Sprintf("the music has nothing below %s", freqWords(r.FromHz)))
		} else {
			parts = append(parts, fmt.Sprintf("below %s the music had too little energy against the room's noise", freqWords(r.FromHz)))
		}
	}
	if hi := indexOf(hz, r.ToHz); hi < len(hz)-1 {
		if silentBeyond(s, hi, false) {
			parts = append(parts, fmt.Sprintf("the music has nothing above %s", freqWords(r.ToHz)))
		} else {
			parts = append(parts, fmt.Sprintf("above %s the music had too little energy to read", freqWords(r.ToHz)))
		}
	}
	for _, g := range r.Gaps {
		parts = append(parts, fmt.Sprintf("not readable %s–%s (a room null, or a gap in the music)", trimFloat(g[0], 0), freqWords(g[1])))
	}
	if r.TrustedPct < 70 {
		parts = append(parts, fmt.Sprintf("only %d%% of it is trusted (coherence %.1f or more), the rest indicative", r.TrustedPct, cohTrusted))
	}
	return strings.Join(parts, "; ")
}

// mainCurve is the curve a verdict is about: both speakers together (sum) with two inputs, else the one.
func mainCurve(c live.Curves) (live.Side, bool) {
	for _, s := range c.Sides {
		if s.Name == "sum" {
			return s, true
		}
	}
	if len(c.Sides) > 0 {
		return c.Sides[0], true
	}
	return live.Side{}, false
}

// qualityOf judges one state's curves.
func qualityOf(c live.Curves, lock liveLock, minSecs float64) liveQuality {
	q := liveQuality{Seconds: round1(c.Seconds), Enough: c.Seconds >= minSecs, Ranges: map[string]liveRange{}}
	for _, s := range c.Sides {
		q.Ranges[s.Name] = usableRange(s, c.Hz)
	}
	m, ok := mainCurve(c)
	if !ok {
		q.Grade, q.Summary = "wait", "No music measured yet."
		return q
	}
	r := q.Ranges[m.Name]
	q.Summary = rangeSentence(r, m, c.Hz) + "."
	if m.Name == "sum" {
		for _, side := range []string{"L", "R"} {
			sr, ok := q.Ranges[side]
			if ok && r.FromHz > 0 && (sr.FromHz == 0 || sr.FromHz > 1.5*r.FromHz) {
				word := map[string]string{"L": "Left", "R": "Right"}[side]
				if sr.FromHz == 0 {
					q.Notes = append(q.Notes, fmt.Sprintf("%s alone does not read: the channels are too alike for the sides to be told apart.", word))
				} else {
					q.Notes = append(q.Notes, fmt.Sprintf("%s alone reads only from %s: below it the music's bass is the same in both channels, so only Both reads it.", word, freqWords(sr.FromHz)))
				}
			}
		}
	}
	octaves := 0.0
	if r.FromHz > 0 {
		octaves = math.Log2(r.ToHz / r.FromHz)
	}
	switch {
	case !q.Enough:
		q.Grade = "wait"
	case r.ToHz == 0 || octaves < 3 || lock.Grade == "unsteady":
		q.Grade = "poor"
	case r.FromHz <= 63 && r.ToHz >= 5000 && r.TrustedPct >= 70 && lock.Grade == "steady":
		q.Grade = "good"
	default:
		q.Grade = "fair"
	}
	return q
}

// lockOf judges the alignment's steadiness from the engine's status.
func lockOf(st live.Status) liveLock {
	l := liveLock{DriftPPM: math.Round(st.DriftPPM*100) / 100, ScatterSamples: math.Round(st.ScatterSamples*100) / 100,
		Checks: st.Checks, Rejected: st.Rejected, Losses: st.Losses}
	if !st.Locked && st.Checks == 0 {
		l.Grade, l.Summary = "searching", "Not locked to the music yet."
		return l
	}
	share := 0.0
	if st.Checks > 0 {
		share = float64(st.Rejected) / float64(st.Checks)
	}
	switch {
	case st.ScatterSamples > 3 || share > 0.3 || st.Losses >= 3:
		l.Grade = "unsteady"
	case st.ScatterSamples <= 1 && share <= 0.1 && st.Losses == 0:
		l.Grade = "steady"
	default:
		l.Grade = "fair"
	}
	word := map[string]string{"steady": "Steady lock", "fair": "Lock held, with some wobble", "unsteady": "Unsteady lock"}[l.Grade]
	parts := []string{fmt.Sprintf("clock drift %s ppm", signedDB(st.DriftPPM)), fmt.Sprintf("alignment scatter %.1f samples", st.ScatterSamples),
		fmt.Sprintf("%d of %d checks refused", st.Rejected, st.Checks)}
	switch {
	case st.Losses == 1:
		parts = append(parts, "lost once")
	case st.Losses > 1:
		parts = append(parts, fmt.Sprintf("lost %d times", st.Losses))
	}
	l.Summary = word + ": " + strings.Join(parts, ", ") + "."
	if l.Grade == "unsteady" {
		l.Summary += " An unsteady lock reads the treble low and less coherent than it is."
	}
	return l
}

// ---- target --------------------------------------------------------------------------------------------------------

func sideOf(c live.Curves, name string) (live.Side, bool) {
	for _, s := range c.Sides {
		if s.Name == name {
			return s, true
		}
	}
	return live.Side{}, false
}

// checkTarget checks curve name of c against target p over ts (from the roll-off up, when one is known) as Validate
// does: the curve's median over the reference band is the target's 0 dB, then third-octave means; only the points
// at cohUsable count, and a band reads when at least half its points do.
func checkTarget(c live.Curves, name string, p roomeq.Params, ts []validate.Tolerance, rollOff *float64) *liveCheck {
	s, ok := sideOf(c, name)
	if !ok {
		return nil
	}
	chk := &liveCheck{Curve: name, Tolerances: ts, Bands: []validate.BandResult{}}
	if rollOff != nil {
		if scored, below := validate.SplitBelow(ts, validate.NearestBand(*rollOff)); below != nil {
			chk.Tolerances, chk.RollOffHz = scored, rollOff
		}
	}
	var ref []float64
	var mhz, mdb []float64
	for i, f := range c.Hz {
		if !usable(s, i) {
			continue
		}
		mhz, mdb = append(mhz, f), append(mdb, s.DB[i])
		if f >= p.RefLowHz && f <= p.RefHighHz {
			ref = append(ref, s.DB[i])
		}
	}
	bands := validate.Bands(chk.Tolerances)
	chk.Scored = len(bands)
	if len(ref) == 0 {
		for _, b := range bands {
			chk.Unread = append(chk.Unread, b.Hz)
		}
		chk.Summary = fmt.Sprintf("The %g–%g Hz reference band did not read, so the levels cannot be lined up with the target yet.", p.RefLowHz, p.RefHighHz)
		return chk
	}
	sort.Float64s(ref)
	level := ref[len(ref)/2]
	lv := round2(level)
	chk.LevelDB = &lv
	for i := range mdb {
		mdb[i] -= level
	}
	target := func(f float64) float64 { return roomeq.Target(p, f) }
	all := validate.Compare(validate.Curve{Hz: mhz, DB: mdb}, target, chk.Tolerances, nil)
	reads := func(b validate.Band) bool {
		in, good := 0, 0
		for i, f := range c.Hz {
			if f >= b.LowHz && f <= b.HighHz {
				in++
				if usable(s, i) {
					good++
				}
			}
		}
		return in > 0 && 2*good >= in
	}
	var ss float64
	pass := true
	worst := math.Inf(-1) // how far past (or short of) its limit the worst band is
	for _, b := range all {
		if !reads(b.Band) {
			chk.Unread = append(chk.Unread, b.Hz)
			continue
		}
		chk.Bands = append(chk.Bands, b)
		ss += b.DeviationDB * b.DeviationDB
		pass = pass && b.Pass
		if over := math.Abs(b.DeviationDB) - b.ToleranceDB; over > worst {
			worst, chk.WorstDB, chk.WorstHz = over, b.DeviationDB, b.Hz
		}
	}
	chk.Read = len(chk.Bands)
	if chk.Read > 0 {
		chk.RMSDB = round2(math.Sqrt(ss / float64(chk.Read)))
	}
	covered := chk.Read >= 3 && float64(chk.Read) >= targetCover*float64(chk.Scored)
	switch {
	case !pass:
		f := false
		chk.Pass = &f
	case covered:
		t := true
		chk.Pass = &t
	}
	span := validate.SpanText(chk.Tolerances)
	switch {
	case covered || !pass:
		line := validate.ScoreLine(chk.Bands, chk.Tolerances)
		if !covered {
			line += fmt.Sprintf(" (only %d of %d bands read)", chk.Read, chk.Scored)
		}
		chk.Summary = strings.ToUpper(line[:1]) + line[1:] + fmt.Sprintf("; RMS deviation %.1f dB.", chk.RMSDB)
		if !covered && name != "sum" && name != "H" {
			chk.NeedsSweep = true
			chk.Summary += " Per-side bass needs a sweep."
		}
	case name == "sum" || name == "H":
		chk.Summary = fmt.Sprintf("Too little of %s read to judge (%d of %d bands): let more music play, or validate with a sweep.", span, chk.Read, chk.Scored)
	default:
		chk.NeedsSweep = true
		from := ""
		if r := usableRange(s, c.Hz); r.FromHz > 0 {
			from = fmt.Sprintf(" %s reads apart only from %s (the music's bass is the same in both channels).", map[string]string{"L": "Left", "R": "Right"}[name], freqWords(r.FromHz))
		}
		chk.Summary = fmt.Sprintf("Per-side bass needs a sweep:%s Validate measures each side on its own.", from)
	}
	return chk
}

// ---- effect --------------------------------------------------------------------------------------------------------

// eqResponse is the EQ bands' response on hz as the unit plays them (analysis.Peaking at 48 kHz) for side "L" or
// "R", or for both speakers together ("sum", "H" of a session that played both: the mean of the two sides).
func eqResponse(bands []unit.Band, side string, hz []float64) []float64 {
	one := func(ch int) []float64 {
		out := make([]float64, len(hz))
		for _, b := range analysis.BandsFor(bands, ch) {
			if b.Fc >= eqRate/2 {
				continue
			}
			bq := analysis.Peaking(eqRate, b.Fc, b.DB, b.Q)
			for i, f := range hz {
				out[i] += bq.MagnitudeDB(f, eqRate)
			}
		}
		return out
	}
	switch side {
	case "L":
		return one(-1)
	case "R":
		return one(-2)
	}
	l, r := one(-1), one(-2)
	for i := range l {
		l[i] = (l[i] + r[i]) / 2
	}
	return l
}

// effectState is what effectOf needs of a state.
type effectState struct {
	key, label string
	ctx        *MeasureContext
	curves     live.Curves
	side       string // what the session played: L, R or LR (the side "H" stands for)
}

// eqKnown: the context says which bands played, and may be shown.
func eqKnown(c *MeasureContext) bool {
	return c != nil && !c.Hidden && c.EQSet != "" && c.EQSet != EQSetUnknown
}

func median(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	return s[len(s)/2]
}

// effectOf compares two states on curve name: the measured change from one to the other (an EQ-off state is
// always the "from"), the level change taken out, against the bands' designed change where only the EQ changed.
func effectOf(a, b effectState, name string) liveEffect {
	if b.ctx != nil && b.ctx.EQSet == EQSetOff && (a.ctx == nil || a.ctx.EQSet != EQSetOff) {
		a, b = b, a
	}
	e := liveEffect{From: a.key, To: b.key, FromLabel: a.label, ToLabel: b.label, Curve: name}
	sa, oka := sideOf(a.curves, name)
	sb, okb := sideOf(b.curves, name)
	if !oka || !okb || len(a.curves.Hz) != len(b.curves.Hz) {
		e.Grade, e.Summary = "unread", "The two have no curve in common to compare."
		return e
	}
	hz := a.curves.Hz
	both := func(i int) bool { return usable(sa, i) && usable(sb, i) }
	diff := make([]float64, len(hz))
	for i := range hz {
		diff[i] = sb.DB[i] - sa.DB[i]
	}
	why := ""
	switch {
	case !eqKnown(a.ctx) || !eqKnown(b.ctx):
		why = "what played in one of them is not known (or is hidden by a blind comparison)"
	case a.ctx.Profile != b.ctx.Profile || a.ctx.Bypassed != b.ctx.Bypassed:
		why = "the profile changed too, and its effect is not predicted here (Validate does that)"
	}
	pred := make([]float64, len(hz))
	if why == "" {
		e.Predicted = true
		side := name
		if name == "H" {
			side = b.side
		}
		pa, pb := eqResponse(a.ctx.Bands, side, hz), eqResponse(b.ctx.Bands, side, hz)
		for i := range pred {
			pred[i] = pb[i] - pa[i]
		}
	}
	// The level: the measured change where nothing was designed to change (Master moved between them).
	var flatDiff []float64
	for i, f := range hz {
		if f >= 100 && f <= 5000 && both(i) && math.Abs(pred[i]) < effectFlatDB {
			flatDiff = append(flatDiff, diff[i]-pred[i])
		}
	}
	level := median(flatDiff)
	e.LevelDB = round2(level)
	if !e.Predicted {
		e.Grade = "measured"
		e.Summary = measuredSummary(hz, diff, level, both) + " No prediction: " + why + "."
		return e
	}
	// The designed bands' places, near ones taken as one.
	var places []float64
	for _, bs := range [][]unit.Band{a.ctx.Bands, b.ctx.Bands} {
		for _, bd := range bs {
			if bd.Fc < 20 || bd.Fc > 20000 {
				continue
			}
			near := false
			for _, p := range places {
				near = near || math.Abs(math.Log2(bd.Fc/p)) < 1.0/6
			}
			if !near {
				places = append(places, bd.Fc)
			}
		}
	}
	sort.Float64s(places)
	side := name
	if name == "H" {
		side = b.side
	}
	pa, pb := eqResponse(a.ctx.Bands, side, places), eqResponse(b.ctx.Bands, side, places)
	counts := map[string]int{}
	worst, biggest := -1, -1 // indices into e.Bands
	var ss float64
	var n int
	for k, f := range places {
		d := pb[k] - pa[k]
		if math.Abs(d) < effectMinDB {
			continue
		}
		band := liveEffectBand{Hz: round1(f), DesignedDB: round2(d), Verdict: "unread"}
		// The reading at the band's centre: the grid point nearest it (the curve is already a 1/12-octave average,
		// which reads a narrow band's peak a little short).
		if i := indexOf(hz, f); math.Abs(math.Log2(hz[i]/f)) <= 1.0/24 && both(i) {
			m := round2(diff[i] - level)
			band.MeasuredDB = &m
			miss := math.Abs(m - d)
			switch {
			case miss <= math.Max(effectOkDB, math.Abs(d)/4):
				band.Verdict = "ok"
			case miss <= math.Max(effectPartDB, math.Abs(d)/2):
				band.Verdict = "partly"
			default:
				band.Verdict = "off"
			}
		}
		counts[band.Verdict]++
		e.Bands = append(e.Bands, band)
		if band.MeasuredDB != nil {
			k := len(e.Bands) - 1
			miss := func(j int) float64 { return math.Abs(*e.Bands[j].MeasuredDB - e.Bands[j].DesignedDB) }
			if worst < 0 || miss(k) > miss(worst) {
				worst = k
			}
			if biggest < 0 || math.Abs(band.DesignedDB) > math.Abs(e.Bands[biggest].DesignedDB) {
				biggest = k
			}
		}
	}
	at := func(j int) *liveEffectBand {
		if j < 0 {
			return nil
		}
		return &e.Bands[j]
	}
	for i, f := range hz {
		if f >= 20 && f <= 500 && both(i) {
			d := diff[i] - level - pred[i]
			ss += d * d
			n++
		}
	}
	if n > 0 {
		r := round2(math.Sqrt(ss / float64(n)))
		e.RMSErrorDB = &r
	}
	read := counts["ok"] + counts["partly"] + counts["off"]
	switch {
	case len(e.Bands) == 0:
		e.Grade = "unread"
		e.Summary = "The EQ change is too small to read (no band changes by 1 dB or more)."
		return e
	case read == 0:
		e.Grade = "unread"
		e.Summary = "The EQ's bands sit where the music did not read well enough to tell what they did."
		return e
	case counts["ok"] == read:
		e.Grade = "ok"
		e.Summary = fmt.Sprintf("The EQ did what it was designed to: %s within %.1f dB of the design (%s).", ofBands(counts["ok"], read), effectOkDB, bandWords(at(biggest)))
	case counts["off"]*2 >= read:
		e.Grade = "off"
		e.Summary = fmt.Sprintf("The EQ did not do what it was designed to: %s within %.1f dB of the design; %s.", ofBands(counts["ok"], read), effectOkDB, bandWords(at(worst)))
	default:
		e.Grade = "partly"
		e.Summary = fmt.Sprintf("The EQ partly did what it was designed to: %s within %.1f dB of the design; %s.", ofBands(counts["ok"], read), effectOkDB, bandWords(at(worst)))
	}
	if u := counts["unread"]; u > 0 {
		e.Summary += fmt.Sprintf(" %d band%s did not read.", u, plural(u))
	}
	if math.Abs(level) >= 0.5 {
		e.Summary += fmt.Sprintf(" The level differed by %s dB where the EQ changes nothing; that is taken out.", signedDB(level))
	}
	return e
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func ofBands(ok, n int) string {
	if ok == n {
		if n == 1 {
			return "its band"
		}
		return fmt.Sprintf("all %d bands", n)
	}
	return fmt.Sprintf("%d of %d bands", ok, n)
}

// bandWords: "the 91 Hz cut measured −5.2 dB, designed −6.0 dB".
func bandWords(b *liveEffectBand) string {
	if b == nil || b.MeasuredDB == nil {
		return ""
	}
	kind := "cut"
	if b.DesignedDB > 0 {
		kind = "boost"
	}
	return fmt.Sprintf("the %s %s measured %s dB, designed %s dB", freqWords(b.Hz), kind, signedDB(*b.MeasuredDB), signedDB(b.DesignedDB))
}

// measuredSummary: the largest third-octave change measured, level taken out.
func measuredSummary(hz, diff []float64, level float64, ok func(int) bool) string {
	var bestHz, best float64
	found := false
	for _, b := range validate.Bands([]validate.Tolerance{{LowHz: 20, HighHz: 20000, DB: 1}}) {
		var vs []float64
		for i, f := range hz {
			if f >= b.LowHz && f <= b.HighHz && ok(i) {
				vs = append(vs, diff[i]-level)
			}
		}
		if len(vs) == 0 {
			continue
		}
		m := 0.0
		for _, v := range vs {
			m += v
		}
		m /= float64(len(vs))
		if !found || math.Abs(m) > math.Abs(best) {
			best, bestHz, found = m, b.Hz, true
		}
	}
	if !found {
		return "The two did not read anywhere in common."
	}
	return fmt.Sprintf("Measured change: largest %s dB at %s (level lined up).", signedDB(best), freqWords(bestHz))
}

// ---- the session's verdicts ----------------------------------------------------------------------------------------

// liveTargetFor is the target state st is checked against: its EQ set's (saved, or read from its name), else the
// target of the first set played in the session (so EQ off and on read against one curve), else the default.
func (g *Gateway) liveTargetFor(st *liveState, order []*liveState) (roomeq.Params, liveTargetRef) {
	ref := liveTargetRef{ID: "default", Name: "Default room gain"}
	setName, why := "", "no EQ set says otherwise: the default target"
	named := func(c *MeasureContext) string {
		if !eqKnown(c) || c.EQSet == EQSetOff || c.EQSet == EQSetCustom {
			return ""
		}
		return c.EQSet
	}
	switch {
	case st.ctx != nil && st.ctx.Hidden:
		why = "a blind comparison hides which EQ plays: the default target"
	case named(st.ctx) != "":
		setName = named(st.ctx)
	default:
		for _, o := range order {
			if n := named(o.ctx); n != "" && (o.ctx == nil || !o.ctx.Hidden) {
				setName = n
				break
			}
		}
	}
	var t *setTarget
	if setName != "" {
		var ok bool
		if t, ok = g.eq.target(setName); !ok {
			why = fmt.Sprintf("the EQ set “%s” is gone: the default target", setName)
			setName = ""
		}
	}
	p, err := (setTarget{ID: "default"}).params(roomeq.Defaults())
	if t != nil {
		if tp, terr := t.params(roomeq.Defaults()); terr == nil {
			p, err = tp, nil
			ref.ID, ref.Name, ref.Inferred = t.ID, t.Name, t.Inferred
			if pr, ok := roomeq.PresetByID(t.ID); ok {
				ref.ID, ref.Name = pr.ID, pr.Name
			}
		}
	}
	if err != nil {
		p = roomeq.Defaults()
	}
	if setName != "" {
		ref.Set = setName
		mine := named(st.ctx) == setName
		switch {
		case t == nil:
			why = fmt.Sprintf("“%s” does not say which target it was designed to: the default target", setName)
		case t.Inferred:
			why = fmt.Sprintf("read from the name of “%s”", setName)
		default:
			why = fmt.Sprintf("the target the EQ set “%s” was designed to", setName)
		}
		if !mine {
			why = fmt.Sprintf("this state played no EQ set: checked against %s, the set played in this session, so every state reads against one curve", why)
			if t == nil {
				why = fmt.Sprintf("this state played no EQ set, and “%s”, the set played in this session, does not say which target it was designed to: the default target", setName)
			}
		}
	}
	ref.Why, ref.RefLowHz, ref.RefHighHz = why, p.RefLowHz, p.RefHighHz
	return p, ref
}

// speakerRollOff is the speakers' low-frequency roll-off from the newest 1 m speaker sweeps, as Validate reads it
// first (the higher side's); nil without sweeps or a roll-off in them.
func (g *Gateway) speakerRollOff() *float64 {
	p := roomeq.Defaults()
	hz, err := average.Grid(20, 20000, validatePerOct)
	if err != nil {
		return nil
	}
	var out *float64
	for _, ch := range []int{-1, -2} {
		m := g.speakerSweep(ch)
		if m == nil {
			continue
		}
		avg, err := averageOf([][]float64{m.H}, []int{m.FS}, hz, rollOffSmooth, p.RefLowHz, p.RefHighHz)
		if err != nil {
			continue
		}
		if f, ok := validate.RollOff(validate.Curve{Hz: hz, DB: avg.res.DB}, p.RefLowHz, p.RefHighHz, validate.RollOffDropDB); ok {
			f = math.Round(f*10) / 10
			if out == nil || f > *out {
				out = &f
			}
		}
	}
	return out
}

// seatRollOff is the roll-off read from the state's own curve with its EQ taken out (Validate's fallback without
// sweeps): the usable points smoothed to a third of an octave.
func seatRollOff(s live.Side, hz []float64, bands []unit.Band, side string, p roomeq.Params) *float64 {
	eq := eqResponse(bands, side, hz)
	var xs, ys []float64
	for i, f := range hz {
		if usable(s, i) {
			xs, ys = append(xs, f), append(ys, s.DB[i]-eq[i])
		}
	}
	if len(xs) < 2 {
		return nil
	}
	sm := make([]float64, len(xs))
	for i, f := range xs {
		var sum float64
		var n int
		for j, g := range xs {
			if math.Abs(math.Log2(g/f)) <= rollOffSmooth/2 {
				sum += ys[j]
				n++
			}
		}
		sm[i] = sum / float64(n)
	}
	if f, ok := validate.RollOff(validate.Curve{Hz: xs, DB: sm}, p.RefLowHz, p.RefHighHz, validate.RollOffDropDB); ok {
		f = math.Round(f*10) / 10
		return &f
	}
	return nil
}

// stateVerdict judges one state: its quality, and each curve against the target.
func (g *Gateway) stateVerdict(ls *liveSession, st *liveState, order []*liveState, c live.Curves, lock liveLock) *liveVerdict {
	v := &liveVerdict{Quality: qualityOf(c, lock, g.cfg.LiveMinStoreSeconds), Checks: map[string]*liveCheck{}}
	p, ref := g.liveTargetFor(st, order)
	ref.DB = make([]float64, len(c.Hz))
	for i, f := range c.Hz {
		ref.DB[i] = round2(roomeq.Target(p, f))
	}
	v.Target = &ref
	rollOff := ls.speakerRoll
	if rollOff == nil {
		if m, ok := mainCurve(c); ok {
			var bands []unit.Band
			if eqKnown(st.ctx) {
				bands = st.ctx.Bands
			}
			side := "sum"
			if m.Name == "H" {
				side = ls.side
			}
			rollOff = seatRollOff(m, c.Hz, bands, side, p)
		}
	}
	for _, s := range c.Sides {
		if chk := checkTarget(c, s.Name, p, validate.DefaultTolerances(), rollOff); chk != nil {
			v.Checks[s.Name] = chk
		}
	}
	return v
}

// liveEffects compares the states (contexts as clients may see them) with enough music, pairs that differ only in EQ first, at most maxEffects.
func (g *Gateway) liveEffects(ls *liveSession, order []*liveState, curves map[string]live.Curves, labels map[string]string, secs map[string]float64) []liveEffect {
	var es []effectState
	for _, st := range order {
		c, ok := curves[st.key]
		if !ok || secs[st.key] < g.cfg.LiveMinStoreSeconds {
			continue
		}
		es = append(es, effectState{key: st.key, label: labels[st.key], ctx: st.ctx, curves: c, side: ls.side})
	}
	var predicted, measured []liveEffect
	for i := 0; i < len(es); i++ {
		for j := i + 1; j < len(es); j++ {
			name := "sum"
			if m, ok := mainCurve(es[i].curves); ok {
				name = m.Name
			}
			e := effectOf(es[i], es[j], name)
			if e.Predicted {
				predicted = append(predicted, e)
			} else {
				measured = append(measured, e)
			}
		}
	}
	out := append(predicted, measured...)
	if len(out) > maxEffects {
		out = out[:maxEffects]
	}
	return out
}
