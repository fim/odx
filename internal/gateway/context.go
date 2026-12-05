package gateway

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/measure"
	"github.com/fim/odx/internal/roomeq"
	"github.com/fim/odx/internal/unit"
	"github.com/fim/odx/internal/validate"
)

// Every new measurement records the playback context it was taken in: what the unit was playing through (profile,
// bypass, EQ, Master), how the sweep reached the speakers, why it was taken (design or validation) and a free-text
// tag (an A/B compare session's ID, for one). Measurements stored before this simply have none.

// How a measurement's sweep reached the speakers.
const (
	// ChainProfile is the normal playback chain: the active profile's filter and the unit's EQ (a microphone
	// recording of a sweep played through the unit's inputs).
	ChainProfile = "profile"
	// ChainDriver is a setup-mode sweep of one output with the measurement filter wiped.
	ChainDriver = "driver"
	// ChainFlat is a setup-mode sweep through a pass-through measurement filter: no correction in the path.
	ChainFlat = "flat"
	// ChainProfileFIR is a setup-mode sweep with a profile's filter for the side loaded into the measurement
	// filter, as the stock app did with its correction (hInv): the correction is in the path.
	ChainProfileFIR = "profile-fir"
	// ChainImport is an imported impulse that was measured elsewhere: how it was played is not known.
	ChainImport = "import"
)

// Whether the unit's parametric EQ was in the measured path.
const (
	// EQApplied: the normal playback chain, which runs the EQ.
	EQApplied = "applied"
	// EQUnverified: a setup-mode sweep. Whether the unit applies its EQ to the measurement engine's output has not
	// been checked on the unit.
	EQUnverified = "unverified"
)

// EQ set names a context uses besides saved sets' names (which can never be these: see setName).
const (
	EQSetOff    = "off"    // no bands
	EQSetCustom = "custom" // bands that match no saved set
	// EQSetUnknown: the unit was connected, but its bands could not be read where they may have changed (the
	// snapshot's were stale, Snapshot.PEQStale): the context then carries no bands. Not "off": an EQ may well have
	// played. Whatever needs the bands a measurement was taken with treats such a context as carrying none.
	EQSetUnknown = "unknown"
)

// MeasureContext is the playback context a measurement was taken in.
type MeasureContext struct {
	Purpose string `json:"purpose"`       // validate.Design or validate.Validation
	Tag     string `json:"tag,omitempty"` // free text, e.g. a compare session's ID
	// Subject is what was measured (validate.Speaker, Driver or Seat) when the client said; "" when it did not.
	Subject string `json:"subject,omitempty"`
	// Target is the target curve a validation run checks against, when the client said: what a later look at the
	// run reads it against again.
	Target *contextTarget `json:"target,omitempty"`
	// Offline: the unit was not connected, so its profile, EQ and volume are unknown (left empty).
	Offline  bool   `json:"offline,omitempty"`
	Profile  string `json:"profile,omitempty"`
	Bypassed bool   `json:"bypassed,omitempty"`
	// EQSet names the saved set whose bands equal the unit's, or "custom", or "off" (no bands). Bands are the
	// unit's bands either way: a set can be edited or deleted later, the measurement keeps what played. "unknown"
	// (EQSetUnknown), without bands, when the unit's could not be read.
	EQSet    string      `json:"eqSet,omitempty"`
	Bands    []unit.Band `json:"bands,omitempty"`
	VolumeDB *float64    `json:"volumeDb,omitempty"` // Master
	// Source is the input the unit was playing from, for the normal playback chain (a recording comes in on it);
	// a setup-mode sweep comes from no input. Clients show it by the input's current name.
	Source unit.Source `json:"source,omitempty"`
	Chain  string      `json:"chain"` // Chain*
	EQ     string      `json:"eq"`    // EQApplied or EQUnverified
	// FilterProfile is the profile whose filter went into the measurement filter (ChainProfileFIR), and Outputs
	// the outputs the measurement filter went on (ChainFlat, ChainProfileFIR).
	FilterProfile  string `json:"filterProfile,omitempty"`
	FilterBypassed bool   `json:"filterBypassed,omitempty"` // the bypass form of FilterProfile was loaded
	Outputs        []int  `json:"outputs,omitempty"`
	// Compare is the listening comparison in progress when the measurement was taken, and CompareLabel the label
	// that was playing ("" when none was). Tag defaults to Compare, so a review after the reveal finds them.
	Compare      string `json:"compare,omitempty"`
	CompareLabel string `json:"compareLabel,omitempty"`
	// Hidden is set on the copy clients see while that comparison is blind and not yet ended: what played (profile,
	// bypass, EQ, Master, the filter loaded) is left out until the reveal. The stored context keeps it all.
	Hidden bool `json:"hidden,omitempty"`
	// Run is the run the measurement belongs to, when the client that ran it said (runs.go); older ones have their
	// run inferred when read.
	Run *MeasureRun `json:"run,omitempty"`
	// SubjectFrom is set on the copy clients see when Subject was put right when reading ("tag": a seat loop's takes,
	// stored as speaker sweeps); the stored context keeps what was sent.
	SubjectFrom string `json:"subjectFrom,omitempty"`
	// SubjectSet: the subject was put right by hand (PATCH /api/measure/{id}, context.subject) and is stored: it is
	// what the person said, and is never corrected when reading.
	SubjectSet bool `json:"subjectSet,omitempty"`
}

// hide returns the context as clients may see it while comparison blindID runs: itself unless it was taken during
// that comparison, else a copy without what played.
func (c *MeasureContext) hide(blindID string) *MeasureContext {
	if c == nil || blindID == "" || c.Compare != blindID {
		return c
	}
	return &MeasureContext{Purpose: c.Purpose, Tag: c.Tag, Subject: c.Subject, Target: c.Target, Offline: c.Offline, Source: c.Source, Chain: c.Chain, EQ: c.EQ, Outputs: c.Outputs,
		Compare: c.Compare, CompareLabel: c.CompareLabel, Hidden: true, Run: c.Run, SubjectFrom: c.SubjectFrom, SubjectSet: c.SubjectSet}
}

// blindCompare is the ID of the blind or ABX comparison in progress, or "".
func (g *Gateway) blindCompare() string {
	if s := g.Snapshot(); s.Blind && s.Compare != nil {
		return s.Compare.ID
	}
	return ""
}

// shown is m as clients may see it now: its context as read (corrected), and hidden if it was taken during the blind
// comparison running.
func (g *Gateway) shown(m *Measurement) *Measurement {
	if c := m.Context.corrected().hide(g.blindCompare()); c != m.Context {
		cp := *m
		cp.Context = c
		return &cp
	}
	return m
}

// hiddenAmong refuses an operation that would disclose what played in a measurement taken during the blind
// comparison running.
func (g *Gateway) hiddenAmong(ms ...*Measurement) error {
	id := g.blindCompare()
	for _, m := range ms {
		if m != nil && id != "" && m.Context != nil && m.Context.Compare == id {
			return fmt.Errorf("%w: measurement %s was taken during the blind comparison in progress; what played stays hidden until it ends", errConflict, m.ID)
		}
	}
	return nil
}

// contextRequest is what a client says about a new measurement.
type contextRequest struct {
	Purpose string         `json:"purpose"`
	Tag     string         `json:"tag"`
	Subject string         `json:"subject"`
	Target  *contextTarget `json:"target"`
	Run     *MeasureRun    `json:"run"`
}

// contextTarget names the target a validation measurement is checked against: a preset's id (its name is filled
// in) or "custom" with a name, and the EQ set it was read from, if any.
type contextTarget struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	Set  string `json:"set,omitempty"`
}

// check validates and normalises the request: a missing purpose is design, the tag is trimmed, the subject, the
// target and the run are optional.
func (c *contextRequest) check() error {
	if c.Run != nil {
		if err := c.Run.check(); err != nil {
			return err
		}
	}
	if err := validate.CheckSubject(c.Subject); err != nil {
		return fmt.Errorf("%w: %v", errBadRequest, err)
	}
	if t := c.Target; t != nil {
		if pr, ok := roomeq.PresetByID(t.ID); ok {
			t.ID, t.Name = pr.ID, pr.Name
		} else if t.ID != customTarget || t.Name == "" || utf8.RuneCountInString(t.Name) > 128 {
			return fmt.Errorf("%w: target: a preset's id (%s), or custom with its name", errBadRequest, strings.Join(roomeq.PresetIDs(), ", "))
		}
		if t.Set != "" {
			s, err := setName(t.Set)
			if err != nil {
				return err
			}
			t.Set = s
		}
	}
	if c.Purpose == "" {
		c.Purpose = validate.Design
	}
	if err := validate.CheckPurpose(c.Purpose); err != nil {
		return fmt.Errorf("%w: %v", errBadRequest, err)
	}
	tag, err := validate.CleanTag(c.Tag)
	if err != nil {
		return fmt.Errorf("%w: %v", errBadRequest, err)
	}
	c.Tag = tag
	return nil
}

// captureContext reads the unit's playback state now.
func (g *Gateway) captureContext(req contextRequest, chain string) *MeasureContext {
	c := &MeasureContext{Purpose: req.Purpose, Tag: req.Tag, Subject: req.Subject, Target: req.Target, Run: req.Run, Chain: chain, EQ: EQUnverified}
	if chain == ChainProfile {
		c.EQ = EQApplied
	}
	snap := g.Snapshot()
	if snap.Compare != nil { // what plays is the comparison's: say which, so the review after the reveal can tell
		c.Compare, c.CompareLabel = snap.Compare.ID, snap.Compare.Current
		if c.Tag == "" {
			c.Tag = snap.Compare.ID
		}
	}
	if !snap.Connected {
		c.Offline = true
		return c
	}
	c.Profile, c.Bypassed = snap.Profile, snap.Bypassed
	if snap.PEQStale {
		// The snapshot's bands are from before a read that failed: another profile's, or from before a write.
		// Recorded as this measurement's EQ they would be believed later; what played is not known.
		c.EQSet = EQSetUnknown
	} else {
		c.Bands = slices.Clone(snap.PEQ)
		c.EQSet = g.matchSet(c.Bands)
	}
	v := snap.VolumeDB
	c.VolumeDB = &v
	if chain == ChainProfile && snap.Source != unit.Setup {
		c.Source = snap.Source
	}
	return c
}

// eqKnown reports whether the context says which bands the unit had: not offline, not EQSetUnknown.
func (c *MeasureContext) eqKnown() bool {
	return c != nil && !c.Offline && c.EQSet != EQSetUnknown
}

// errPEQStale is the refusal of anything that would be computed from, or play, the unit's own bands while the
// snapshot's are stale.
func errPEQStale() error {
	return fmt.Errorf("%w: the unit's EQ could not be read after the last profile switch; switch profile again or reconnect", errConflict)
}

// unitBands is the unit's own bands for something that is computed from them or plays them: refused while they are
// stale (Snapshot.PEQStale), when they may be another profile's.
func unitBands(snap Snapshot) ([]unit.Band, error) {
	if snap.PEQStale {
		return nil, errPEQStale()
	}
	return snap.PEQ, nil
}

// matchSet names the saved set holding exactly bands (in any order), "off" for none, "custom" if no set matches.
// Several matching sets: the first by name.
func (g *Gateway) matchSet(bands []unit.Band) string {
	if len(bands) == 0 {
		return EQSetOff
	}
	for _, s := range g.eq.list() { // sorted by name
		if sameBands(s.Bands, bands) {
			return s.Name
		}
	}
	return EQSetCustom
}

// sameBands compares two band lists as sets, to a millionth of a unit.
func sameBands(a, b []unit.Band) bool {
	if len(a) != len(b) {
		return false
	}
	key := func(x unit.Band) string { return fmt.Sprintf("%s|%.6f|%.6f|%.6f", x.Channel, x.Fc, x.DB, x.Q) }
	ka, kb := make([]string, len(a)), make([]string, len(b))
	for i := range a {
		ka[i], kb[i] = key(a[i]), key(b[i])
	}
	sort.Strings(ka)
	sort.Strings(kb)
	return slices.Equal(ka, kb)
}

// profileFIR exports profile name from the unit and decodes its filter (the bypass filter when bypassed).
func (g *Gateway) profileFIR(ctx context.Context, name string, bypassed bool) (*fir.FIR, error) {
	if err := g.requireProfile(name, false); err != nil {
		return nil, err
	}
	c := g.unitClient()
	if c == nil {
		return nil, errOffline
	}
	ectx, cancel := context.WithTimeout(ctx, g.cfg.TransferTimeout)
	defer cancel()
	doc, err := c.ExportProfile(ectx, name)
	if err != nil {
		return nil, err
	}
	key := "fir"
	if bypassed {
		key = "firBypass"
	}
	sub, _ := doc[key].(map[string]any)
	wav, _ := sub["wav"].(string)
	if wav == "" {
		return nil, fmt.Errorf("%w: profile %q has no %s filter in its export", errBadRequest, name, key)
	}
	b, err := base64.StdEncoding.DecodeString(wav)
	if err != nil {
		return nil, fmt.Errorf("profile %q: %s is not base64: %w", name, key, err)
	}
	scale := 1.0
	if mc, ok := sub["maxCoeff"].(float64); ok && mc > 0 {
		scale = mc
	}
	f, err := fir.ParseScaled(b, scale)
	if err != nil {
		return nil, fmt.Errorf("profile %q: %w", name, err)
	}
	if f.Rate != unitRate || len(f.Channels) != 8 {
		return nil, fmt.Errorf("%w: profile %q's filter is %d channels at %d Hz, not the unit's 8 at %d", errBadRequest, name, len(f.Channels), f.Rate, unitRate)
	}
	return f, nil
}

// silentTaps reports a filter with no tap at all.
func silentTaps(taps []float32) bool {
	for _, v := range taps {
		if v != 0 {
			return false
		}
	}
	return true
}

// profileMeasureFilter (returning the profile and whether its bypass filter was used) is the measurement filter that puts a profile's correction into a setup-mode sweep: the
// profile's filter for the given outputs, which must all carry the same one (the measurement filter is one filter
// for every output it goes on). name "" is the active profile (and its bypass form, when bypassed).
func (g *Gateway) profileMeasureFilter(ctx context.Context, name string, outputs []int) (taps []float32, profile string, bypassed bool, err error) {
	if name == "" {
		snap := g.Snapshot()
		if snap.Profile == "" {
			return nil, "", false, fmt.Errorf("%w: the unit has not said which profile is active; name one with filterProfile", errConflict)
		}
		name, bypassed = snap.Profile, snap.Bypassed
	}
	f, err := g.profileFIR(ctx, name, bypassed)
	if err != nil {
		return nil, "", false, err
	}
	for _, ch := range outputs {
		if ch < 0 || ch >= len(f.Channels) {
			return nil, "", false, fmt.Errorf("%w: profile %q has no output %d", errBadRequest, name, ch)
		}
		c := f.Channels[ch]
		if silentTaps(c) {
			return nil, "", false, fmt.Errorf("%w: profile %q has no filter on output %d (it is silent there)", errBadRequest, name, ch)
		}
		if taps == nil {
			taps = c
			continue
		}
		if !slices.Equal(taps, c) {
			return nil, "", false, fmt.Errorf("%w: profile %q has different filters on outputs %d and %d; the measurement filter is one filter for every output it goes on, so sweep them one at a time", errBadRequest, name, outputs[0], ch)
		}
	}
	if taps == nil {
		return nil, "", false, fmt.Errorf("%w: a profile sweep needs the outputs its filter goes on", errBadRequest)
	}
	// The upload rules, on the filter alone at its first output (never a tweeter output: measure.Check).
	one := &fir.FIR{Rate: f.Rate, Channels: make([][]float32, 8)}
	for ch := range one.Channels {
		one.Channels[ch] = make([]float32, len(taps))
	}
	copy(one.Channels[outputs[0]], taps)
	if problems := fir.Check(one, fir.DefaultRules()); len(problems) > 0 {
		return nil, "", false, fmt.Errorf("%w: profile %q's filter refused as a measurement filter: %v", errBadRequest, name, problems)
	}
	return slices.Clone(taps), name, bypassed, nil
}

// chainFor names how a unit sweep's request reaches the speakers.
func chainFor(filter string) string {
	switch filter {
	case "flat":
		return ChainFlat
	case "profile":
		return ChainProfileFIR
	}
	return ChainDriver
}

// ---- finding measurements by context ----------------------------------------------------------------------------

// measureFilter selects measurements by context; zero fields match anything. A measurement without a context
// matches only a filter that asks nothing of the context.
type measureFilter struct {
	Profile, EQSet, Purpose, Tag string
	Since, Until                 time.Time
}

func (f measureFilter) needsContext() bool {
	return f.Profile != "" || f.EQSet != "" || f.Purpose != "" || f.Tag != ""
}

func (f measureFilter) match(m *Measurement) bool {
	if !f.Since.IsZero() && m.At.Before(f.Since) || !f.Until.IsZero() && m.At.After(f.Until) {
		return false
	}
	if !f.needsContext() {
		return true
	}
	c := m.Context
	if c == nil {
		return false
	}
	return (f.Profile == "" || c.Profile == f.Profile) && (f.EQSet == "" || c.EQSet == f.EQSet) &&
		(f.Purpose == "" || c.Purpose == f.Purpose) && (f.Tag == "" || c.Tag == f.Tag)
}

// DefaultSessionGap is how long a pause starts a new session; MaxSessionGap bounds it (a week).
const (
	DefaultSessionGap = 30 * time.Minute
	MaxSessionGapMin  = validate.MaxSessionGapMin
)

// session is a run of measurements taken in one context without a long pause.
type session struct {
	ID        string    `json:"id"` // "s-" + its first measurement's ID
	From      time.Time `json:"from"`
	To        time.Time `json:"to"`
	Profile   string    `json:"profile,omitempty"`
	Bypassed  bool      `json:"bypassed,omitempty"`
	EQSet     string    `json:"eqSet,omitempty"`
	Tag       string    `json:"tag,omitempty"`
	Known     bool      `json:"known"`    // the measurements carry a context (older ones do not)
	Purposes  []string  `json:"purposes"` // the purposes present
	Count     int       `json:"count"`
	IDs       []string  `json:"ids"`       // oldest first
	Left      []string  `json:"left"`      // whole-side and even-output measurements, oldest first
	Right     []string  `json:"right"`     // whole-side and odd-output measurements
	Both      []string  `json:"both"`      // of both speakers together (analysis.Both)
	Validated bool      `json:"validated"` // some are validation measurements
	// ValidationLeft, ValidationRight and ValidationBoth are its whole-side validation measurements: what a report
	// checks (both together as its own part, "both").
	ValidationLeft  []string `json:"validationLeft"`
	ValidationRight []string `json:"validationRight"`
	ValidationBoth  []string `json:"validationBoth"`
}

// sessionsOf groups measurements (newest first, as list returns them) into sessions, newest first: a new session
// starts when the profile, bypass, EQ set or tag changes, or after a pause longer than gap.
func sessionsOf(ms []*Measurement, gap time.Duration) []session {
	key := func(m *Measurement) string {
		if m.Context == nil {
			return "\x00"
		}
		c := m.Context
		return fmt.Sprintf("%s\x00%v\x00%s\x00%s", c.Profile, c.Bypassed, c.EQSet, c.Tag)
	}
	var out []session
	var cur *session
	var curKey string
	for i := len(ms) - 1; i >= 0; i-- { // oldest first
		m := ms[i]
		k := key(m)
		if cur == nil || k != curKey || m.At.Sub(cur.To) > gap {
			out = append(out, session{ID: "s-" + m.ID, From: m.At, Purposes: []string{}, Left: []string{}, Right: []string{}, Both: []string{}, ValidationLeft: []string{}, ValidationRight: []string{}, ValidationBoth: []string{}})
			cur, curKey = &out[len(out)-1], k
			if c := m.Context; c != nil {
				cur.Known, cur.Profile, cur.Bypassed, cur.EQSet, cur.Tag = true, c.Profile, c.Bypassed, c.EQSet, c.Tag
			}
		}
		cur.To = m.At
		cur.Count++
		cur.IDs = append(cur.IDs, m.ID)
		side := analysis.Side(m.Channel)
		switch side {
		case "L":
			cur.Left = append(cur.Left, m.ID)
		case "R":
			cur.Right = append(cur.Right, m.ID)
		default:
			cur.Both = append(cur.Both, m.ID)
		}
		if c := m.Context; c != nil && c.Purpose == validate.Validation && m.Channel < 0 {
			switch side {
			case "L":
				cur.ValidationLeft = append(cur.ValidationLeft, m.ID)
			case "R":
				cur.ValidationRight = append(cur.ValidationRight, m.ID)
			default:
				cur.ValidationBoth = append(cur.ValidationBoth, m.ID)
			}
		}
		if c := m.Context; c != nil && !slices.Contains(cur.Purposes, c.Purpose) {
			cur.Purposes = append(cur.Purposes, c.Purpose)
			cur.Validated = cur.Validated || c.Purpose == validate.Validation
		}
	}
	slices.Reverse(out)
	return out
}

// getMeasurements lists the measurements matching ?profile, eqSet, purpose, tag, since, until (RFC 3339), newest
// first and without impulses, with the sessions they form (?gap: minutes of pause that start a new session).
func (g *Gateway) getMeasurements(w http.ResponseWriter, r *http.Request) {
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
	gap := DefaultSessionGap
	if s := q.Get("gap"); s != "" {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil || !(v > 0 && v <= MaxSessionGapMin) || math.IsNaN(v) {
			fail(w, fmt.Errorf("%w: gap must be minutes, above 0 and at most %d", errBadRequest, MaxSessionGapMin))
			return
		}
		gap = time.Duration(v * float64(time.Minute))
	}
	var hits []*Measurement
	for _, m := range g.measure.store.list() {
		if m = g.shown(m); f.match(m) { // filters and sessions see only what clients may: a profile filter must not find a hidden one
			hits = append(hits, m)
		}
	}
	out := make([]Measurement, len(hits))
	for i, m := range hits {
		out[i] = m.summary()
	}
	writeJSON(w, http.StatusOK, map[string]any{"measurements": out, "sessions": nonNilSessions(sessionsOf(hits, gap)), "gapMin": gap.Minutes()})
}

func nonNilSessions(s []session) []session {
	if s == nil {
		return []session{}
	}
	return s
}

// checkMeasureFilterChannels runs measure.Check on a request whose filter is still to be loaded, so a bad request is
// refused before the profile is exported.
func checkMeasureFilterChannels(mreq measure.Request) error {
	probe := mreq
	probe.Filter = measure.UnitImpulse(1)
	return measure.Check(probe)
}
