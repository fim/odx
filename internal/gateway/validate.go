package gateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/average"
	"github.com/fim/odx/internal/dsp"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/roomeq"
	"github.com/fim/odx/internal/unit"
	"github.com/fim/odx/internal/validate"
)

// The validation report (GET /api/validate) checks a room after its fix is installed: validation measurements
// (microphone positions around the seat, taken through the fix) against the design measurements the fix was made
// from, run through the installed profile's filter and the EQ (the prediction), against the room-EQ target per
// third octave, left against right, decay before and after, and the corrected speaker's pre-ringing. It reads
// measurements and the profile's filter; it never writes to the unit.

// validateRequest is the report's query, parsed.
type validateRequest struct {
	Group, DesignGroup      string
	Left, Right             []string
	DesignLeft, DesignRight []string
	// Both are validation positions of both speakers together (analysis.Both, a live measurement's sum), checked as
	// a part of their own beside the sides: no group holds them, and there is no design measurement to predict them.
	Both []string
	// Profile is the installed profile whose filter the prediction applies: "" picks it from the validation
	// measurements' context (else the active profile), "none" applies no filter.
	Profile  string
	Bypassed *bool
	// EQ is the EQ the prediction applies (and a simulation puts on the measurements): "context" (default, the
	// bands recorded with the validation measurements), "unit", "off" or a saved set's name.
	EQ         string
	SimulateEQ bool
	Speaker    [2]string // left, right: speaker measurements for the pre-ringing check
	// Tolerances are the scored ranges (the verdict), FullTolerances the full range shown beside them.
	Tolerances, FullTolerances []validate.Tolerance
	// Target is what the bands are read against: TargetRef (a preset, from ?target=; nil: the parametric default)
	// or the target EQ set TargetSet records, with the query's room gain, knee and tilt on top.
	Target    roomeq.Params
	TargetRef *setTarget
	TargetSet string
	targetMod struct{ gain, knee, tilt *float64 }
	Smooth    float64
	PreRing   validate.PreRingParams
	// RollOff is where the scored range starts: "auto" (the speakers' roll-off, found), "off" (as the ranges say) or
	// "given" with RollOffHz.
	RollOff   string
	RollOffHz float64
}

// target is the target t with the query's room gain, knee and tilt on top (t nil: the parametric default), checked
// as /api/roomeq/preview checks it: room gain and knee only with the default.
func (req *validateRequest) target(t *setTarget) (roomeq.Params, error) {
	base := setTarget{ID: "default"}
	if t != nil {
		base = *t
	}
	if m := req.targetMod; m.gain != nil || m.knee != nil || m.tilt != nil {
		if m.gain != nil {
			base.RoomGainDB = m.gain
		}
		if m.knee != nil {
			base.KneeHz = m.knee
		}
		if m.tilt != nil {
			base.TiltDBPerOct = *m.tilt
		}
	}
	return base.params(roomeq.Defaults())
}

// Report settings' limits (the MCP schema publishes them).
const (
	ValidateMinSmooth = roomeq.MinSmoothOctaves
	ValidateMaxSmooth = roomeq.MaxSmoothOctaves
	validatePerOct    = 24 // points per octave of the report's curves
)

var validateKeys = []string{"group", "left", "right", "both", "designGroup", "designLeft", "designRight", "profile", "bypassed", "eq",
	"simulateEq", "speakerLeft", "speakerRight", "tol", "fullTol", "target", "targetSet", "roomGainDb", "kneeHz", "tiltDbPerOct", "smooth", "preRingLimitDb", "preRingGuardMs", "rollOff"}

func ids(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parseValidate(v url.Values) (*validateRequest, error) {
	for k := range v {
		if !slices.Contains(validateKeys, k) {
			return nil, fmt.Errorf("%w: unknown parameter %q", errBadRequest, k)
		}
	}
	req := &validateRequest{
		Group: v.Get("group"), Left: ids(v.Get("left")), Right: ids(v.Get("right")), Both: ids(v.Get("both")),
		DesignGroup: v.Get("designGroup"), DesignLeft: ids(v.Get("designLeft")), DesignRight: ids(v.Get("designRight")),
		Profile: v.Get("profile"), EQ: v.Get("eq"), Speaker: [2]string{v.Get("speakerLeft"), v.Get("speakerRight")},
		Tolerances: validate.DefaultTolerances(), FullTolerances: validate.DefaultFullTolerances(), Smooth: 1.0 / 6, PreRing: validate.DefaultPreRing(),
		TargetSet: v.Get("targetSet"),
	}
	switch {
	case req.Group != "" && (len(req.Left) > 0 || len(req.Right) > 0):
		return nil, fmt.Errorf("%w: give a group or left/right measurements, not both", errBadRequest)
	case req.Group == "" && len(req.Left) == 0 && len(req.Right) == 0 && len(req.Both) == 0:
		return nil, fmt.Errorf("%w: name the validation measurements: group, or left, right and/or both IDs", errBadRequest)
	case req.DesignGroup != "" && (len(req.DesignLeft) > 0 || len(req.DesignRight) > 0):
		return nil, fmt.Errorf("%w: give a design group or design left/right measurements, not both", errBadRequest)
	case len(req.Left) > maxGroupMembers || len(req.Right) > maxGroupMembers || len(req.Both) > maxGroupMembers || len(req.DesignLeft) > maxGroupMembers || len(req.DesignRight) > maxGroupMembers:
		return nil, fmt.Errorf("%w: at most %d measurements per side", errBadRequest, maxGroupMembers)
	}
	if req.EQ == "" {
		req.EQ = "context"
	}
	for _, k := range []string{"simulateEq", "bypassed"} {
		if s := v.Get(k); s != "" {
			b, err := strconv.ParseBool(s)
			if err != nil {
				return nil, fmt.Errorf("%w: %s must be true or false", errBadRequest, k)
			}
			if k == "simulateEq" {
				req.SimulateEQ = b
			} else {
				req.Bypassed = &b
			}
		}
	}
	for k, into := range map[string]*[]validate.Tolerance{"tol": &req.Tolerances, "fullTol": &req.FullTolerances} {
		if s := v.Get(k); s != "" {
			t, err := validate.ParseTolerances(s)
			if err != nil {
				return nil, fmt.Errorf("%w: %s: %v", errBadRequest, k, err)
			}
			*into = t
		}
	}
	q := &query{v: v}
	for k, into := range map[string]**float64{"roomGainDb": &req.targetMod.gain, "kneeHz": &req.targetMod.knee, "tiltDbPerOct": &req.targetMod.tilt} {
		if v.Get(k) != "" {
			f := 0.0
			q.float(k, &f)
			*into = &f
		}
	}
	if id := v.Get("target"); id != "" {
		if req.TargetSet != "" {
			return nil, fmt.Errorf("%w: give a target or a targetSet, not both", errBadRequest)
		}
		req.TargetRef = &setTarget{ID: id}
	}
	switch ro := v.Get("rollOff"); ro {
	case "", "auto":
		req.RollOff = "auto"
	case "off":
		req.RollOff = "off"
	default:
		hz, err := strconv.ParseFloat(ro, 64)
		if err != nil || !(hz >= validate.MinHz && hz <= validate.MaxHz) {
			return nil, fmt.Errorf("%w: rollOff must be auto, off or a frequency %d–%d Hz", errBadRequest, validate.MinHz, validate.MaxHz)
		}
		req.RollOff, req.RollOffHz = "given", hz
	}
	q.float("smooth", &req.Smooth)
	q.float("preRingLimitDb", &req.PreRing.LimitDB)
	q.float("preRingGuardMs", &req.PreRing.GuardMs)
	if q.err != nil {
		return nil, q.err
	}
	// The target, checked now; an EQ set's is read with the report and checked the same way there.
	var err error
	if req.Target, err = req.target(req.TargetRef); err != nil {
		return nil, err
	}
	if !(req.Smooth >= ValidateMinSmooth && req.Smooth <= ValidateMaxSmooth) {
		return nil, fmt.Errorf("%w: smooth must be 1/48 to 1 octave", errBadRequest)
	}
	if err := validate.CheckPreRing(req.PreRing); err != nil {
		return nil, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	return req, nil
}

// reportMember is one measurement the report used.
type reportMember struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Chain     string `json:"chain,omitempty"` // empty: no context (an older measurement or an import)
	EQ        string `json:"eq,omitempty"`
	Purpose   string `json:"purpose,omitempty"`
	Simulated bool   `json:"simulated,omitempty"` // the EQ was applied to it by simulation
}

type reportPosition struct {
	ID string    `json:"id"`
	DB []float64 `json:"db"` // level-matched, relative to the side's level
}

type reportPreRing struct {
	*validate.PreRing
	ID     string `json:"id"`
	Source string `json:"source"` // "measured" (through the profile) or "predicted" (measurement ⊛ profile filter)
}

type reportSide struct {
	Channel string         `json:"channel"`
	Members []reportMember `json:"members"`
	Design  []reportMember `json:"design"`
	LevelDB float64        `json:"levelDb"` // the measured average's level over the reference band, absolute
	Hz      []float64      `json:"hz"`
	// Measured, Min, Max (the positions' extremes), Std and Target are relative to LevelDB; Predicted and Before
	// (the design measurements as they were) to their own levels.
	Measured         []float64             `json:"measured"`
	Min              []float64             `json:"min"`
	Max              []float64             `json:"max"`
	Std              []float64             `json:"std"`
	Target           []float64             `json:"target"`
	Positions        []reportPosition      `json:"positions"`
	Predicted        []float64             `json:"predicted,omitempty"`
	PredictedLevelDB *float64              `json:"predictedLevelDb,omitempty"`
	Before           []float64             `json:"before,omitempty"`
	BeforeLevelDB    *float64              `json:"beforeLevelDb,omitempty"`
	Simulated        bool                  `json:"simulated"`
	Bands            []validate.BandResult `json:"bands"` // the scored range
	Pass             bool                  `json:"pass"`
	FullBands        []validate.BandResult `json:"fullBands"`  // the full range, not scored
	BelowBands       []validate.BandResult `json:"belowBands"` // under the speakers' roll-off: shown, not scored
	FullPass         bool                  `json:"fullPass"`
	Decay            decayPair             `json:"decay"`
	PreRing          *reportPreRing        `json:"preRing,omitempty"`
	abs              []float64             // the measured average, absolute, for left against right
}

// reportRollOff is where the speakers stop playing bass, which bounds what the report scores.
type reportRollOff struct {
	// Hz is the roll-off the scored range starts from: the higher side's −6 dB point, or the frequency given; nil when
	// none was found (the speakers reach below 20 Hz), or with rollOff=off.
	Hz *float64 `json:"hz"`
	// FromHz is the third-octave band the scored range starts at (Hz rounded to the nearest band); nil when the ranges
	// are scored as asked (no roll-off, off, or one at or under their start).
	FromHz *float64 `json:"fromHz"`
	// Source says where Hz comes from: "speaker" (the newest 1 m speaker sweeps), "seat" (the validation positions with
	// their EQ taken back out), "given" (rollOff=Hz), "off", or "none" (no roll-off was found, or there was nothing to
	// find it from: Hz is nil and the ranges are scored as asked; Sides says what was read).
	Source string                 `json:"source"`
	Sides  map[string]rollOffSide `json:"sides,omitempty"`
}

type rollOffSide struct {
	// Hz is nil when the side has no −6 dB point between 20 Hz and validate.RollOffMaxHz under which it stays down.
	Hz *float64 `json:"hz"`
	// AboveMaxHz is where the response goes under the −6 dB line for good when that is above validate.RollOffMaxHz:
	// read, and not believed as the speakers' roll-off (Hz is nil).
	AboveMaxHz *float64 `json:"aboveMaxHz,omitempty"`
	Source     string   `json:"source"` // what was read: "speaker" or "seat"
	IDs        []string `json:"ids"`
}

// rollOffSmooth is the smoothing the roll-off is read at: a third of an octave, wide enough that one room mode in an
// ungated 1 m sweep does not decide it.
const rollOffSmooth = 1.0 / 3

// noisyDB: a measurement whose noise floor is within this of its peak is mostly noise (web/static/measlib.js NOISY_DB).
const noisyDB = -20

// isSpeakerSweep reports whether c, a context as read (corrected), is that of a 1 m sweep of the speaker itself: taken
// to design from (not to validate), with no correction in the path (a setup-mode sweep through the pass-through
// measurement filter; the normal chain and a profile's filter in the measurement filter both correct, and how an
// import was played is not known), and of the speaker (its subject says so, or it says nothing and its run is a
// speaker run). A seat loop's takes were stored as subject speaker and are read as the seat (corrected).
func isSpeakerSweep(c *MeasureContext) bool {
	if c == nil || c.Purpose != validate.Design || c.Chain != ChainFlat {
		return false
	}
	return c.Subject == validate.Speaker || c.Subject == "" && c.Run != nil && c.Run.Kind == RunSpeaker
}

// speakerSweep is the newest 1 m speaker sweep of a whole side (isSpeakerSweep), not archived and not mostly noise;
// nil if there is none. One taken during the blind comparison in progress is passed over.
func (g *Gateway) speakerSweep(ch int) *Measurement {
	blind := g.blindCompare()
	for _, m := range g.measure.store.list() {
		c := m.Context.corrected()
		if m.Channel != ch || m.Archived || !isSpeakerSweep(c) || len(m.H) == 0 || m.Analysis.NoiseDB > noisyDB {
			continue
		}
		if blind != "" && c.Compare == blind {
			continue
		}
		return m
	}
	return nil
}

// rollOff finds each side's low-frequency roll-off (validate.RollOff, −6 dB against the reference band) from its
// newest 1 m speaker sweep, else from the validation positions val with the EQ they played through taken out by its
// model (the seat's EQ-off response). The report scores from the higher of the two sides, so left against right is
// scored over one range and neither side is scored where its speaker barely plays.
//
// both (measurements of both speakers together) stand in for a side without validation positions of its own: that
// side's speaker sweep is read all the same, else both with their EQ taken out (which only bands on both sides can be).
func (g *Gateway) rollOff(req *validateRequest, val [2][]*Measurement, both []*Measurement, hz []float64, refLo, refHi float64, note func(string, ...any)) (reportRollOff, error) {
	out := reportRollOff{Source: req.RollOff}
	switch req.RollOff {
	case "off":
		return out, nil
	case "given":
		v := req.RollOffHz
		out.Hz = &v
		return out, nil
	}
	out.Sides = map[string]rollOffSide{}
	sources := map[string]bool{}
	noted := map[string]bool{} // a measurement of both left out is said once, not per side
	for i, side := range []string{"L", "R"} {
		members := val[i]
		if len(members) == 0 {
			members = both
		}
		if len(members) == 0 {
			continue
		}
		ch := -1 - i
		var hs [][]float64
		var fss []int
		rs := rollOffSide{IDs: []string{}}
		if m := g.speakerSweep(ch); m != nil {
			hs, fss, rs.Source, rs.IDs = [][]float64{m.H}, []int{m.FS}, "speaker", []string{m.ID}
		} else {
			rs.Source = "seat"
			for _, m := range members {
				h := m.H
				if c := m.Context; c != nil && c.EQ == EQApplied {
					if c.EQSet == EQSetUnknown { // its EQ cannot be taken out: it is not what the speaker does alone
						note("%s: %s was measured while the unit's EQ could not be read; it is left out of the roll-off.", side, m.ID)
						continue
					}
					was := analysis.BandsFor(c.Bands, ch)
					if m.both() {
						var err error
						if was, err = analysis.BothBands(c.Bands); err != nil {
							if !noted[m.ID] {
								note("%s measured both speakers together through EQ on one side only, which cannot be taken out; it is left out of the roll-off.", m.ID)
								noted[m.ID] = true
							}
							continue
						}
					}
					var err error
					if h, err = applyBands(h, m.FS, negate(was)); err != nil {
						return out, err
					}
				}
				hs, fss, rs.IDs = append(hs, h), append(fss, m.FS), append(rs.IDs, m.ID)
			}
			if len(hs) == 0 {
				continue
			}
		}
		avg, err := averageOf(hs, fss, hz, rollOffSmooth, refLo, refHi)
		if err != nil {
			return out, err
		}
		f, ok := validate.RollOff(validate.Curve{Hz: hz, DB: avg.res.DB}, refLo, refHi, validate.RollOffDropDB)
		f = math.Round(f*10) / 10
		switch {
		case ok:
			rs.Hz = &f
			if out.Hz == nil || f > *out.Hz {
				out.Hz = &f
			}
		case f > 0:
			rs.AboveMaxHz = &f
			note("%s: the response stays more than %d dB down from %g Hz, above the %d Hz a roll-off is believed up to: not taken as where the speaker rolls off (a room dip, or a speaker too small to score from).",
				sideWords[side], validate.RollOffDropDB, f, validate.RollOffMaxHz)
		}
		sources[rs.Source] = true
		out.Sides[side] = rs
	}
	var read string
	switch {
	case len(sources) == 0:
		out.Source = "none"
		return out, nil
	case len(sources) == 2:
		out.Source, read = "speaker", "a 1 m speaker sweep on one side and the validation measurements with their EQ taken out on the other"
		note("The speakers' roll-off is read from a 1 m speaker sweep on one side and from the seat on the other.")
	case sources["speaker"]:
		out.Source, read = "speaker", "the newest 1 m speaker sweeps"
	default:
		out.Source, read = "seat", "the validation measurements with their EQ taken out"
		note("No 1 m speaker sweep: the speakers' roll-off is read from the validation measurements with their EQ taken out.")
	}
	if out.Hz == nil {
		// Nothing was found: the report must not name a source for a roll-off it does not have.
		out.Source = "none"
		note("No low-frequency roll-off was found between 20 and %d Hz in %s: the ranges are scored as asked.", validate.RollOffMaxHz, read)
	}
	return out, nil
}

var sideWords = map[string]string{"L": "Left", "R": "Right"}

// decayPair is a side's decay per octave before the fix (the first design position) and after it (the first
// validation position).
type decayPair struct {
	Before *analysis.DecayResult `json:"before"`
	After  *analysis.DecayResult `json:"after"`
}

type validateReport struct {
	Validation struct {
		Group string   `json:"group,omitempty"`
		Left  []string `json:"left"`
		Right []string `json:"right"`
		Both  []string `json:"both"` // both speakers together: the side "LR"
	} `json:"validation"`
	Design *struct {
		Group string   `json:"group,omitempty"`
		Left  []string `json:"left"`
		Right []string `json:"right"`
	} `json:"design"`
	Profile struct {
		Name     string           `json:"name,omitempty"`
		Bypassed bool             `json:"bypassed"`
		Applied  bool             `json:"applied"` // its filter is in the prediction
		Outputs  map[string][]int `json:"outputs,omitempty"`
	} `json:"profile"`
	EQ struct {
		Source string      `json:"source"` // context, unit, off or a set's name
		Bands  []unit.Band `json:"bands"`
	} `json:"eq"`
	SimulateEQ     bool                 `json:"simulateEq"`
	Tolerances     []validate.Tolerance `json:"tolerances"`     // scored: the verdict
	FullTolerances []validate.Tolerance `json:"fullTolerances"` // the full range, shown beside it
	// BelowTolerances is the part of the asked scored ranges under the speakers' roll-off (RollOff.FromHz): shown per
	// side as belowBands, never scored. Tolerances then start at FromHz.
	BelowTolerances []validate.Tolerance `json:"belowTolerances"`
	RollOff         reportRollOff        `json:"rollOff"`
	Target          struct {
		ID           string  `json:"id"`                 // a preset's id, or "custom"
		Name         string  `json:"name"`               // as the pickers show it
		Set          string  `json:"set,omitempty"`      // the EQ set whose target it is (targetSet)
		Inferred     bool    `json:"inferred,omitempty"` // read from that set's name
		RoomGainDB   float64 `json:"roomGainDb"`
		KneeHz       float64 `json:"kneeHz"`
		TiltDBPerOct float64 `json:"tiltDbPerOct"`
		RefLowHz     float64 `json:"refLowHz"`
		RefHighHz    float64 `json:"refHighHz"`
	} `json:"target"`
	SmoothOct float64                `json:"smoothOct"`
	PreRing   validate.PreRingParams `json:"preRingParams"`
	Sides     []*reportSide          `json:"sides"`
	LR        []validate.LRBand      `json:"lr,omitempty"`
	LRLevelDB *float64               `json:"lrLevelDb,omitempty"` // left − right, over the reference band
	Summary   []string               `json:"summary"`
	Pass      bool                   `json:"pass"`
	Notes     []string               `json:"notes"`
}

func (g *Gateway) getValidate(w http.ResponseWriter, r *http.Request) {
	req, err := parseValidate(r.URL.Query())
	if err != nil {
		fail(w, err)
		return
	}
	rep, err := g.validationReport(r.Context(), req)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

// members resolves a group or ID lists to measurements, per side.
func (g *Gateway) members(group string, left, right []string) ([2][]*Measurement, error) {
	var out [2][]*Measurement
	if group != "" {
		name, err := groupName(group)
		if err != nil {
			return out, err
		}
		mg, ok, err := g.groups.get(name)
		if err != nil {
			return out, err
		}
		if !ok {
			return out, fmt.Errorf("%w: no measurement group %q", errNotFound, name)
		}
		left, right = mg.Left, mg.Right
	}
	for i, list := range [][]string{left, right} {
		for _, id := range list {
			m, ok := g.measure.store.get(id)
			if !ok {
				return out, fmt.Errorf("%w: no measurement %q", errNotFound, id)
			}
			if m.both() {
				return out, fmt.Errorf("%w: %s measured both speakers together (L+R): the report checks it as both, not as a left or right position", errBadRequest, id)
			}
			out[i] = append(out[i], m)
		}
	}
	return out, nil
}

// bothMembers resolves the IDs of measurements of both speakers together; a measurement of one side is refused.
func (g *Gateway) bothMembers(ids []string) ([]*Measurement, error) {
	var out []*Measurement
	for _, id := range ids {
		m, ok := g.measure.store.get(id)
		if !ok {
			return nil, fmt.Errorf("%w: no measurement %q", errNotFound, id)
		}
		if !m.both() {
			side := analysis.Side(m.Channel)
			return nil, fmt.Errorf("%w: %s measured the %s side, not both speakers together: give it as %s", errBadRequest, id, sideWord(side), sideWord(side))
		}
		out = append(out, m)
	}
	return out, nil
}

// eqOn is the bands of bs that act on what channel ch measured: a side's, and for both speakers together all of them.
func eqOn(bs []unit.Band, ch int) []unit.Band {
	if ch == analysis.Both {
		return bs
	}
	return analysis.BandsFor(bs, ch)
}

// includesProfile names the profile in a measurement's path, if any.
func includesProfile(m *Measurement) (string, bool) {
	c := m.Context
	switch {
	case c == nil:
		return "", false
	case c.Chain == ChainProfile:
		return c.Profile, true
	case c.Chain == ChainProfileFIR:
		return c.FilterProfile, true
	}
	return "", false
}

// sideFilter is the profile's filter for one side, for the validation's prediction: sideTaps, with the reason it is
// left out (or a note on the tweeter output it leaves out) in the report's words.
func sideFilter(f *fir.FIR, side string, listed []int) ([]float64, []int, string) {
	st := sideTaps(f, side, listed)
	switch {
	case st.multiWay:
		return nil, nil, fmt.Sprintf("the profile has different filters on the %s outputs %v (a multi-way speaker): predicting their acoustic sum needs per-driver measurements, so its filter is left out of the prediction", side, st.outs)
	case st.taps == nil:
		return nil, nil, fmt.Sprintf("the profile is silent on the %s outputs %v: its filter is left out of the prediction", side, st.outs)
	case st.tweeter:
		return st.taps, st.used, fmt.Sprintf("the profile also drives the %s tweeter output; the prediction leaves it out", sideWord(side))
	}
	return st.taps, st.used, ""
}

func sideWord(side string) string {
	if side == "R" {
		return "right"
	}
	return "left"
}

// sideFilterTaps is what a profile's filter is for one side.
type sideFilterTaps struct {
	taps     []float64 // nil when the outputs are silent or disagree
	outs     []int     // the outputs looked at
	used     []int     // those that carry taps
	multiWay bool      // the outputs carry different filters
	tweeter  bool      // the side's tweeter output (left out) is driven too
}

// sideTaps is the one filter a side's outputs (those listed, or else the side's non-tweeter outputs that are not
// silent) carry.
func sideTaps(f *fir.FIR, side string, listed []int) sideFilterTaps {
	outs := listed
	if len(outs) == 0 {
		start := 0
		if side == "R" {
			start = 1
		}
		for ch := start; ch < 6; ch += 2 {
			if !silentTaps(f.Channels[ch]) {
				outs = append(outs, ch)
			}
		}
	}
	var taps []float32
	var used []int
	for _, ch := range outs {
		if ch < 0 || ch >= len(f.Channels) || silentTaps(f.Channels[ch]) {
			continue
		}
		if taps != nil && !slices.Equal(taps, f.Channels[ch]) {
			return sideFilterTaps{outs: outs, multiWay: true}
		}
		taps = f.Channels[ch]
		used = append(used, ch)
	}
	if taps == nil {
		return sideFilterTaps{outs: outs}
	}
	hi := 6
	if side == "R" {
		hi = 7
	}
	return sideFilterTaps{taps: float64s(taps), outs: outs, used: used, tweeter: !silentTaps(f.Channels[hi])}
}

func float64s(v []float32) []float64 {
	out := make([]float64, len(v))
	for i, x := range v {
		out[i] = float64(x)
	}
	return out
}

func negate(bands []unit.Band) []unit.Band {
	out := make([]unit.Band, len(bands))
	for i, b := range bands {
		b.DB = -b.DB // an RBJ peaking section with the gain negated is the exact inverse
		out[i] = b
	}
	return out
}

func roundCurve(v []float64) []float64 {
	out := make([]float64, len(v))
	for i, x := range v {
		out[i] = round2(x)
	}
	return out
}

// sideAverage is the power average of impulses on hz, level-matched over the reference band, and its level there.
type sideAverage struct {
	res     *average.Result
	spectra [][]float64
	level   float64
}

func averageOf(hs [][]float64, fs []int, hz []float64, smooth, refLo, refHi float64) (*sideAverage, error) {
	var spectra [][]float64
	for i, h := range hs {
		db, err := average.Spectrum(h, fs[i], hz, smooth)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		spectra = append(spectra, db)
	}
	res, err := average.Average(hz, spectra, average.Params{Method: average.Power, RefLowHz: refLo, RefHighHz: refHi})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	var ref []float64
	for i, f := range hz {
		if f >= refLo && f <= refHi {
			ref = append(ref, res.DB[i])
		}
	}
	sort.Float64s(ref)
	level := 0.0
	if len(ref) > 0 {
		level = ref[len(ref)/2]
	}
	return &sideAverage{res: res, spectra: spectra, level: level}, nil
}

func relTo(v []float64, level float64) []float64 {
	out := make([]float64, len(v))
	for i, x := range v {
		out[i] = round2(x - level)
	}
	return out
}

func (g *Gateway) validationReport(ctx context.Context, req *validateRequest) (*validateReport, error) {
	rep := &validateReport{SimulateEQ: req.SimulateEQ, Tolerances: req.Tolerances, FullTolerances: req.FullTolerances, SmoothOct: req.Smooth, PreRing: req.PreRing, Notes: []string{}}
	note := func(format string, a ...any) { rep.Notes = append(rep.Notes, fmt.Sprintf(format, a...)) }
	// The target: the one named, or the one an EQ set was designed to.
	tref := req.TargetRef
	p := req.Target
	if req.TargetSet != "" {
		t, ok := g.eq.target(req.TargetSet)
		if !ok {
			return nil, fmt.Errorf("%w: no EQ set named %q", errNotFound, req.TargetSet)
		}
		var err error
		if p, err = req.target(t); err != nil {
			return nil, err
		}
		rep.Target.Set = req.TargetSet
		switch {
		case t == nil:
			note("The EQ set %q does not record the target it was designed to: checked against the default target.", req.TargetSet)
		case t.Inferred:
			rep.Target.Inferred = true
			note("The EQ set %q does not record its target; %s is read from its name.", req.TargetSet, t.Name)
		}
		tref = t
	}
	rep.Target.ID, rep.Target.Name = "default", "Default room gain"
	if tref != nil {
		rep.Target.ID = tref.ID
		if pr, ok := roomeq.PresetByID(tref.ID); ok {
			rep.Target.ID, rep.Target.Name = pr.ID, pr.Name
		} else {
			rep.Target.Name = tref.Name
		}
	}
	val, err := g.members(req.Group, req.Left, req.Right)
	if err != nil {
		return nil, err
	}
	both, err := g.bothMembers(req.Both)
	if err != nil {
		return nil, err
	}
	if len(val[0]) == 0 && len(val[1]) == 0 && len(both) == 0 {
		return nil, fmt.Errorf("%w: the group has no measurements", errBadRequest)
	}
	rep.Validation.Group = req.Group
	rep.Validation.Left, rep.Validation.Right, rep.Validation.Both = idsOf(val[0]), idsOf(val[1]), idsOf(both)
	var design [2][]*Measurement
	if req.DesignGroup != "" || len(req.DesignLeft) > 0 || len(req.DesignRight) > 0 {
		if design, err = g.members(req.DesignGroup, req.DesignLeft, req.DesignRight); err != nil {
			return nil, err
		}
		rep.Design = &struct {
			Group string   `json:"group,omitempty"`
			Left  []string `json:"left"`
			Right []string `json:"right"`
		}{req.DesignGroup, idsOf(design[0]), idsOf(design[1])}
	} else {
		note("No design measurements given (designGroup, or designLeft/designRight): there is no prediction and no before/after comparison.")
	}
	speakers := [2]*Measurement{}
	for i, id := range req.Speaker {
		if id == "" {
			continue
		}
		m, ok := g.measure.store.get(id)
		if !ok {
			return nil, fmt.Errorf("%w: no measurement %q", errNotFound, id)
		}
		speakers[i] = m
	}
	all := slices.Concat(val[0], val[1], both)
	// During a blind comparison a report must not say what played in it.
	if err := g.hiddenAmong(slices.Concat(all, design[0], design[1], speakers[:])...); err != nil {
		return nil, err
	}

	// The EQ the prediction applies.
	bands, err := g.reportEQ(req.EQ, all, note)
	if err != nil {
		return nil, err
	}
	rep.EQ.Source, rep.EQ.Bands = req.EQ, nonNil(bands)

	// The installed profile.
	var prof *fir.FIR
	name, bypassed := g.reportProfile(req, all, note)
	rep.Profile.Name, rep.Profile.Bypassed = name, bypassed
	if name != "" {
		if prof, err = g.profileFIR(ctx, name, bypassed); err != nil {
			// A profile asked for by name must be usable, except while the unit is offline; one picked from the
			// measurements' context is a best effort.
			if req.Profile != "" && !errors.Is(err, errOffline) && !errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			note("The profile %q's filter could not be read (%v): it is left out of the prediction and the pre-ringing check.", name, err)
			prof = nil
		}
	}

	// p is the target resolved above.
	rep.Target.RoomGainDB, rep.Target.KneeHz, rep.Target.TiltDBPerOct, rep.Target.RefLowHz, rep.Target.RefHighHz = p.RoomGainDB, p.KneeHz, p.TiltDBPerOct, p.RefLowHz, p.RefHighHz
	hz, err := average.Grid(20, 20000, validatePerOct)
	if err != nil {
		return nil, err
	}
	target := func(f float64) float64 { return roomeq.Target(p, f) }
	// What is scored: the asked ranges from the speakers' roll-off up; the bands under it are shown apart.
	if rep.RollOff, err = g.rollOff(req, val, both, hz, p.RefLowHz, p.RefHighHz, note); err != nil {
		return nil, err
	}
	scored, below := req.Tolerances, []validate.Tolerance(nil)
	if rep.RollOff.Hz != nil {
		from := validate.NearestBand(*rep.RollOff.Hz)
		if scored, below = validate.SplitBelow(req.Tolerances, from); below != nil {
			rep.RollOff.FromHz = &from
		} else if from >= req.Tolerances[len(req.Tolerances)-1].HighHz {
			note("The speakers roll off at %g Hz, above the scored range: it is scored as asked.", *rep.RollOff.Hz)
		}
	}
	rep.Tolerances, rep.BelowTolerances = scored, nonNilTol(below)
	var vs []validate.Side
	// The parts checked: each side, and both speakers together (named "Both" in the notes), which has no design
	// measurement to predict it, no speaker sweep to check for pre-ringing and no filter of its own.
	parts := []struct {
		channel, label string
		ch             int
		val, design    []*Measurement
		speaker        *Measurement
	}{{"L", "L", -1, val[0], design[0], speakers[0]}, {"R", "R", -2, val[1], design[1], speakers[1]}, {"LR", "Both", analysis.Both, both, nil, nil}}
	for _, pt := range parts {
		if len(pt.val) == 0 {
			continue
		}
		side, ch := pt.label, pt.ch
		sideBands := analysis.BandsFor(bands, ch)
		var bothEQ error // the EQ cannot be put on both speakers together (bands on one side only)
		if ch == analysis.Both {
			sideBands, bothEQ = analysis.BothBands(bands)
			if len(design[0]) > 0 || len(design[1]) > 0 {
				note("Both: the design measurements are per side, so there is no prediction for both speakers together.")
			}
		}
		s := &reportSide{Channel: pt.channel, Members: []reportMember{}, Design: []reportMember{}, Hz: roundCurve(hz)}
		// The profile's filter for this side, on the outputs the design measurements played through.
		var filter []float64
		if prof != nil && ch != analysis.Both {
			var listed []int
			for _, m := range pt.design {
				if m.Context != nil {
					for _, o := range m.Context.Outputs {
						if !slices.Contains(listed, o) {
							listed = append(listed, o)
						}
					}
				}
			}
			var used []int
			var why string
			filter, used, why = sideFilter(prof, side, listed)
			if why != "" {
				note("%s: %s.", side, why)
			}
			if filter != nil {
				rep.Profile.Applied = true
				if rep.Profile.Outputs == nil {
					rep.Profile.Outputs = map[string][]int{}
				}
				rep.Profile.Outputs[side] = used
			}
		}
		// Measured: the validation positions, with the EQ simulated where asked and the unit's path is unverified.
		var hs [][]float64
		var fss []int
		for _, m := range pt.val {
			mem := memberOf(m)
			h := m.H
			c := m.Context
			if c != nil && c.Purpose == validate.Design {
				note("%s: %s was taken for design, not validation.", side, m.ID)
			}
			if li := m.Live; li != nil && li.UsableFromHz > scored[0].LowHz {
				// With both speakers playing, a side's bass is mono in the music and does not read on its own.
				lower := ""
				if ch != analysis.Both && li.Inputs == 2 {
					lower = " Both speakers together (its session's L+R measurement) read lower."
				}
				note("%s: %s, measured from music, read only from %g Hz: below that it holds little but noise.%s", side, m.ID, li.UsableFromHz, lower)
			}
			if c != nil && (c.Chain == ChainFlat || c.Chain == ChainDriver) {
				note("%s: %s played through a flat measurement filter, so the profile's correction is not in it.", side, m.ID)
			}
			switch {
			case c != nil && c.Chain == ChainProfile && c.EQSet == EQSetUnknown:
				note("%s: %s was measured while the unit's EQ could not be read; whether it played the EQ checked is not known.", side, m.ID)
			case c != nil && c.Chain == ChainProfile && rep.EQ.Source != "context" && !sameBands(eqOn(c.Bands, ch), eqOn(bands, ch)):
				note("%s: %s was measured with other EQ bands than the ones checked.", side, m.ID)
			}
			if c == nil || c.EQ == EQUnverified {
				if bothEQ != nil {
					note("%s: whether the unit's EQ is in %s is unverified, and it cannot be simulated: %v.", side, m.ID, bothEQ)
				} else if req.SimulateEQ {
					if h, err = applyBands(h, m.FS, sideBands); err != nil {
						return nil, err
					}
					mem.Simulated, s.Simulated = true, true
				} else if len(sideBands) > 0 {
					note("%s: whether the unit's EQ is in %s (a setup-mode sweep or one without a context) is unverified; ask simulateEq to apply it to the measurement.", side, m.ID)
				}
			}
			s.Members = append(s.Members, mem)
			hs, fss = append(hs, h), append(fss, m.FS)
		}
		avg, err := averageOf(hs, fss, hz, req.Smooth, p.RefLowHz, p.RefHighHz)
		if err != nil {
			return nil, err
		}
		s.LevelDB = round2(avg.level)
		s.Measured, s.Min, s.Max = relTo(avg.res.DB, avg.level), relTo(avg.res.Min, avg.level), relTo(avg.res.Max, avg.level)
		s.Std, s.abs = roundCurve(avg.res.Std), avg.res.DB
		for k, m := range pt.val {
			pos := make([]float64, len(hz))
			for j := range pos {
				pos[j] = avg.spectra[k][j] + avg.res.OffsetsDB[k]
			}
			s.Positions = append(s.Positions, reportPosition{ID: m.ID, DB: relTo(pos, avg.level)})
		}
		s.Target = make([]float64, len(hz))
		for j, f := range hz {
			s.Target[j] = round2(target(f))
		}
		// Predicted and before, from the design positions.
		var predicted *validate.Curve
		if len(pt.design) > 0 {
			var raw, pred [][]float64
			var dfs []int
			for _, m := range pt.design {
				s.Design = append(s.Design, memberOf(m))
				h, err := g.predict(m, side, ch, filter, name, sideBands, note)
				if err != nil {
					return nil, err
				}
				raw, pred, dfs = append(raw, m.H), append(pred, h), append(dfs, m.FS)
			}
			before, err := averageOf(raw, dfs, hz, req.Smooth, p.RefLowHz, p.RefHighHz)
			if err != nil {
				return nil, err
			}
			pr, err := averageOf(pred, dfs, hz, req.Smooth, p.RefLowHz, p.RefHighHz)
			if err != nil {
				return nil, err
			}
			bl, pl := round2(before.level), round2(pr.level)
			s.Before, s.BeforeLevelDB = relTo(before.res.DB, before.level), &bl
			s.Predicted, s.PredictedLevelDB = relTo(pr.res.DB, pr.level), &pl
			predicted = &validate.Curve{Hz: hz, DB: s.Predicted}
			s.Decay.Before = decayOf(pt.design[0].H, pt.design[0].FS, side, "before", note)
		}
		s.Decay.After = decayOf(hs[0], fss[0], side, "after", note)
		s.Bands = validate.Compare(validate.Curve{Hz: hz, DB: s.Measured}, target, scored, predicted)
		s.BelowBands = []validate.BandResult{}
		if below != nil {
			s.BelowBands = validate.Compare(validate.Curve{Hz: hz, DB: s.Measured}, target, below, predicted)
		}
		s.FullBands = validate.Compare(validate.Curve{Hz: hz, DB: s.Measured}, target, req.FullTolerances, predicted)
		s.Pass, s.FullPass = true, true
		for _, b := range s.Bands {
			s.Pass = s.Pass && b.Pass
		}
		for _, b := range s.FullBands {
			s.FullPass = s.FullPass && b.Pass
		}
		// Pre-ringing of the corrected speaker.
		if m := pt.speaker; m != nil {
			h, source := m.H, "measured"
			if _, in := includesProfile(m); !in {
				if filter == nil || m.FS != unitRate {
					note("%s: %s did not play through the profile and its filter is not available, so there is no pre-ringing check.", side, m.ID)
					h = nil
				} else {
					h, source = dsp.Convolve(m.H, filter), "predicted"
				}
			} else {
				note("%s: %s was measured through the profile; its record starts only a few ms before the peak, so pre-ringing earlier than that is not seen.", side, m.ID)
			}
			if h != nil {
				pr, err := validate.PreRinging(h, m.FS, req.PreRing)
				if err != nil {
					note("%s: no pre-ringing check for %s: %v.", side, m.ID, err)
				} else {
					s.PreRing = &reportPreRing{PreRing: pr, ID: m.ID, Source: source}
				}
			}
		}
		rep.Sides = append(rep.Sides, s)
		vs = append(vs, validate.Side{Channel: pt.channel, Bands: s.Bands, FullBands: s.FullBands, Below: s.BelowBands, Simulated: s.Simulated, PreRing: preRingOf(s.PreRing), DecayBefore: s.Decay.Before, DecayAfter: s.Decay.After})
	}
	var l, r *reportSide
	for _, s := range rep.Sides {
		switch s.Channel {
		case "L":
			l = s
		case "R":
			r = s
		}
	}
	if l != nil && r != nil {
		rep.LR = validate.LeftRight(validate.Curve{Hz: hz, DB: l.abs}, validate.Curve{Hz: hz, DB: r.abs}, scored)
		d := round2(l.LevelDB - r.LevelDB)
		rep.LRLevelDB = &d
	}
	sc := validate.Scope{Tolerances: scored, Full: req.FullTolerances, Below: below}
	if rep.RollOff.Hz != nil {
		sc.RollOffHz = *rep.RollOff.Hz
	}
	rep.Summary, rep.Pass = validate.Summarise(vs, rep.LR, sc)
	return rep, nil
}

func nonNilTol(ts []validate.Tolerance) []validate.Tolerance {
	if ts == nil {
		return []validate.Tolerance{}
	}
	return ts
}

func preRingOf(p *reportPreRing) *validate.PreRing {
	if p == nil {
		return nil
	}
	return p.PreRing
}

func idsOf(ms []*Measurement) []string {
	out := []string{}
	for _, m := range ms {
		out = append(out, m.ID)
	}
	return out
}

func memberOf(m *Measurement) reportMember {
	mem := reportMember{ID: m.ID, Name: m.Name}
	if c := m.Context; c != nil {
		mem.Chain, mem.EQ, mem.Purpose = c.Chain, c.EQ, c.Purpose
	}
	return mem
}

func applyBands(h []float64, fs int, bands []unit.Band) ([]float64, error) {
	if len(bands) == 0 {
		return h, nil
	}
	out, _, err := analysis.ApplyEQ(h, fs, bands)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	return out, nil
}

// predict is design measurement m as it would measure through the installed fix: the profile's side filter
// convolved in unless the measurement already played through a profile, and the EQ applied, with any EQ the
// measurement already carried taken out first.
func (g *Gateway) predict(m *Measurement, side string, ch int, filter []float64, profile string, bands []unit.Band, note func(string, ...any)) ([]float64, error) {
	h := m.H
	if had, in := includesProfile(m); in {
		if had != profile {
			note("%s: design measurement %s already played through profile %q, not %q; the prediction keeps it as measured, so it is approximate.", side, m.ID, had, profile)
		}
	} else if filter != nil && m.FS == unitRate {
		h = dsp.Convolve(h, filter)
	} else if filter != nil {
		note("%s: design measurement %s is at %d Hz, not the filter's %d; the filter is left out of its prediction.", side, m.ID, m.FS, unitRate)
	}
	c := m.Context
	if c != nil && c.EQ == EQApplied {
		if c.EQSet == EQSetUnknown { // the EQ it played through cannot be taken out, so nothing can be put in its place
			return nil, fmt.Errorf("%w: design measurement %s was taken while the unit's EQ could not be read, so what the EQ did to it is not known; leave it out or measure again", errConflict, m.ID)
		}
		was := analysis.BandsFor(c.Bands, ch)
		if sameBands(was, bands) {
			return h, nil
		}
		var err error
		if h, err = applyBands(h, m.FS, negate(was)); err != nil {
			return nil, err
		}
	} else if c != nil && c.EQ == EQUnverified && len(bands) > 0 {
		note("%s: design measurement %s is a setup-mode sweep; the prediction assumes the unit's EQ was not in it (unverified on the unit).", side, m.ID)
	}
	return applyBands(h, m.FS, bands)
}

func decayOf(h []float64, fs int, side, when string, note func(string, ...any)) *analysis.DecayResult {
	d, err := analysis.Decay(h, fs, analysis.DecayParams{Fraction: 1, LowHz: 31.5, HighHz: 8000, Ref: -1})
	if err != nil {
		note("%s: no decay %s: %v.", side, when, err)
		return nil
	}
	return d
}

// reportEQ resolves the report's EQ.
func (g *Gateway) reportEQ(source string, ms []*Measurement, note func(string, ...any)) ([]unit.Band, error) {
	switch source {
	case "off":
		return nil, nil
	case "unit":
		snap := g.Snapshot()
		if snap.Blind {
			return nil, errBlind() // the unit's bands would say what is playing
		}
		if !snap.Connected {
			return nil, fmt.Errorf("%w: the unit's EQ is not known while it is offline", errOffline)
		}
		return unitBands(snap)
	case "context":
		var found []unit.Band
		from := ""
		for _, m := range ms {
			c := m.Context
			if !c.eqKnown() {
				continue
			}
			if from != "" && !sameBands(found, c.Bands) {
				note("The validation measurements were taken with different EQ bands; the report uses those of %s.", from)
				break
			}
			if from == "" {
				found, from = c.Bands, m.ID
			}
		}
		known := from != ""
		if known {
			return found, nil
		}
		snap := g.Snapshot()
		if snap.Blind {
			note("The validation measurements carry no EQ and the unit's is hidden during the blind comparison: no EQ is applied.")
			return nil, nil
		}
		if snap.Connected {
			bands, err := unitBands(snap)
			if err != nil {
				return nil, err
			}
			note("The validation measurements carry no EQ in their context; the report uses the unit's EQ now.")
			return bands, nil
		}
		note("The validation measurements carry no EQ and the unit is offline: no EQ is applied.")
		return nil, nil
	}
	b, ok := g.eq.get(source)
	if !ok {
		return nil, fmt.Errorf("%w: no EQ set named %q", errNotFound, source)
	}
	return b, nil
}

// reportProfile picks the installed profile: the one asked for, else the one the validation measurements were taken
// with (the most common), else the active one.
func (g *Gateway) reportProfile(req *validateRequest, ms []*Measurement, note func(string, ...any)) (string, bool) {
	if req.Profile == "none" {
		return "", false
	}
	bypassed := func(def bool) bool {
		if req.Bypassed != nil {
			return *req.Bypassed
		}
		return def
	}
	if req.Profile != "" {
		return req.Profile, bypassed(false)
	}
	count := map[string]int{}
	byp := map[string]bool{}
	for _, m := range ms {
		if c := m.Context; c != nil && !c.Offline && c.Profile != "" {
			name, b := c.Profile, c.Bypassed
			if c.Chain == ChainProfileFIR && c.FilterProfile != "" {
				name, b = c.FilterProfile, c.FilterBypassed
			}
			if count[name] == 0 {
				byp[name] = b // the first measurement's, in the order given
			}
			count[name]++
		}
	}
	best := ""
	for name, n := range count {
		if best == "" || n > count[best] || n == count[best] && name < best {
			best = name
		}
	}
	if len(count) > 1 {
		note("The validation measurements were taken with different profiles; the report uses %q.", best)
	}
	if best != "" {
		return best, bypassed(byp[best])
	}
	snap := g.Snapshot()
	if snap.Blind {
		note("The validation measurements do not say which profile played, and the active one is hidden during the blind comparison: no profile filter is applied.")
		return "", false
	}
	if snap.Profile != "" {
		note("The validation measurements do not say which profile played; the report uses the active one, %q.", snap.Profile)
		return snap.Profile, bypassed(snap.Bypassed)
	}
	return "", false
}
