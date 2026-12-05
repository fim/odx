package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/compare"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/prefs"
	"github.com/fim/odx/internal/unit"
)

// Level-matched, optionally blind, listening comparisons (docs/DESIGN.md, "Comparisons"). A comparison names 2–4
// contenders (profile, bypass, EQ); the gateway predicts each one's loudness at the seat from the seat sweeps and
// the profile's filter (internal/compare), and on every switch sets Master to the listener's base volume plus that
// contender's offset (≤ 0: only ever trimmed down). The blind secret lives here and nowhere else until the end.

// keepCompare is how many comparisons are kept, the active one included (in Config.CompareStorePath, so they survive
// a restart; in memory only without one).
const keepCompare = 10

// DefaultCompareIdle is how long a comparison may go without an action before it ends by itself. Long enough to
// listen to an album side on one contender; short enough that one forgotten in the afternoon is gone by the evening.
const DefaultCompareIdle = time.Hour

// switchConfirm bounds the wait for the unit to report the profile a comparison switched to.
const switchConfirm = 5 * time.Second

type compareHub struct {
	// mu serialises every comparison operation: a switch takes seconds and must not interleave with another.
	mu     sync.Mutex
	list   []*cmpSession // oldest first
	active *cmpSession
	idle   *time.Timer // ends active once it has gone Config.CompareIdle without an action
	rnd    func(n int) int
	store  compareStore

	profMu   sync.Mutex
	profiles map[string]*profileLevel // what a profile's export says, per name
	firs     map[profileKey]*fir.FIR  // a profile's whole filter (or its bypass form), for the analysis views
	firGen   uint64                   // bumped by forgetProfiles, so an export that started before it is not kept
	firMu    sync.Mutex               // the analysis views' misses read one export at a time
}

// profileKey names a profile's filter or its bypass form.
type profileKey struct {
	name     string
	bypassed bool
}

// profileLevel is what the prediction needs from a profile: each side's filter and its stored EQ.
type profileLevel struct {
	sides [2][]float64
	peq   []unit.Band
}

type cmpSession struct {
	*compare.Session
	// applied is Master − the listener's base volume, as it stands: the offset in effect including the unit's
	// 0.5 dB steps. The base is always the current Master less it, so the listener's own volume changes carry over
	// and the steps never accumulate.
	applied float64
	// stored is each profile variant's bands as the comparison first found them, for contenders "as stored": a set
	// written for one contender overwrites the variant's stored bands on the unit.
	stored map[peqVariant][]unit.Band
}

func (h *compareHub) init() {
	h.profiles = map[string]*profileLevel{}
	h.firs = map[profileKey]*fir.FIR{}
	h.rnd = mrand.IntN // seeded by the runtime from the system's randomness, so the blind order is not predictable
}

func (h *compareHub) find(id string) (*cmpSession, error) {
	for _, s := range h.list {
		if s.ID == id {
			return s, nil
		}
	}
	return nil, fmt.Errorf("%w: no comparison %q", errNotFound, id)
}

// forgetProfiles drops what is known about the named profiles (gone, renamed or new after a profile operation).
func (h *compareHub) forgetProfiles(names ...string) {
	h.profMu.Lock()
	defer h.profMu.Unlock()
	for _, n := range names {
		delete(h.profiles, n)
		delete(h.firs, profileKey{n, false})
		delete(h.firs, profileKey{n, true})
	}
	if len(names) > 0 {
		h.firGen++ // an export in flight now may read what is gone: it is not kept
	}
}

// profileLevel reads a profile's filters and stored EQ through its export, once per profile.
func (g *Gateway) profileLevel(ctx context.Context, c *unit.Client, name string) (*profileLevel, error) {
	g.cmp.profMu.Lock()
	p, ok := g.cmp.profiles[name]
	g.cmp.profMu.Unlock()
	if ok {
		return p, nil
	}
	ctx, cancel := context.WithTimeout(ctx, g.cfg.TransferTimeout)
	defer cancel()
	doc, err := c.ExportProfile(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("profile %q could not be read: %w", name, err)
	}
	sides, err := compare.SideFilters(doc)
	if err != nil {
		return nil, fmt.Errorf("%w: profile %q: %v", errUnprocessable, name, err)
	}
	peq, err := unit.ProfilePEQ(doc)
	if err != nil {
		return nil, fmt.Errorf("%w: profile %q: %v", errUnprocessable, name, err)
	}
	p = &profileLevel{sides: sides, peq: peq}
	g.cmp.profMu.Lock()
	g.cmp.profiles[name] = p
	g.cmp.profMu.Unlock()
	return p, nil
}

// errUnprocessable is stored data a request cannot use (a profile file the prediction cannot read): 422.
var errUnprocessable = errors.New("unprocessable")

func newCompareID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return hex.EncodeToString(b)
}

// publishCompare puts the active comparison (or none) into the snapshot.
func (g *Gateway) publishCompare() {
	s := g.cmp.active
	g.update(func(snap *Snapshot) bool {
		if s == nil {
			changed := snap.Compare != nil || snap.Blind
			snap.Compare, snap.Blind, snap.cmpApplied = nil, false, 0
			return changed
		}
		snap.Compare = &CompareState{ID: s.ID, Mode: string(s.Mode), Current: s.Current()}
		snap.Blind, snap.cmpApplied = s.Mode.IsBlind(), s.applied
		return true
	})
}

// maskedFields are what a blind comparison hides from every client.
var maskedFields = []string{"profile", "bypassed", "peq", "peqOff", "delays", "trims", "volumeDb"}

// public is the snapshot as clients may see it: during a blind comparison, without what would identify the
// contender playing (the profile, its EQ, delays and trims, and Master, which carries the offset; volumeDb is the
// listener's base volume instead).
func (g *Gateway) public(s Snapshot) Snapshot {
	if s.Compare != nil {
		c := *s.Compare
		c.BaseDB = s.VolumeDB - s.cmpApplied
		s.Compare = &c
	}
	if !s.Blind {
		s.RestorePoint = g.restoreBrief(s)
		return s
	}
	s.Profile, s.Bypassed, s.PEQ, s.PEQOff, s.PEQStale, s.Undo = "", false, []unit.Band{}, false, false, nil
	s.Delays, s.Trims = [8]int{}, [8]unit.Trim{}
	s.VolumeDB -= s.cmpApplied
	s.Masked = maskedFields
	return s
}

// errBlind refuses what would spoil or give away a blind comparison.
func errBlind() error {
	return fmt.Errorf("%w: a blind comparison is in progress; end or abandon it first", errConflict)
}

// notBlind guards a write that would change or reveal what a blind comparison plays.
func (g *Gateway) notBlind(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if g.Snapshot().Blind {
			fail(w, errBlind())
			return
		}
		h(w, r)
	}
}

func (g *Gateway) compareRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/compare", g.getCompares)
	mux.HandleFunc("POST /api/compare", g.notAuditioning(g.postCompare))
	mux.HandleFunc("POST /api/compare/preview", g.postComparePreview)
	mux.HandleFunc("GET /api/compare/{id}", g.getCompare)
	mux.HandleFunc("GET /api/compare/{id}/curves", g.getCompareCurves)
	mux.HandleFunc("DELETE /api/compare/{id}", g.deleteCompare)
	mux.HandleFunc("POST /api/compare/{id}/select", g.notAuditioning(g.postCompareSelect))
	mux.HandleFunc("POST /api/compare/{id}/trim", g.postCompareTrim)
	mux.HandleFunc("POST /api/compare/{id}/rate", g.postCompareRate)
	mux.HandleFunc("POST /api/compare/{id}/prefer", g.postComparePrefer)
	mux.HandleFunc("POST /api/compare/{id}/abx", g.postCompareABX)
	mux.HandleFunc("POST /api/compare/{id}/answer", g.postCompareAnswer)
	mux.HandleFunc("POST /api/compare/{id}/end", g.postCompareEnd)
}

func (g *Gateway) getCompares(w http.ResponseWriter, r *http.Request) {
	g.cmp.mu.Lock()
	defer g.cmp.mu.Unlock()
	out := struct {
		Active      *compare.View  `json:"active"`
		Comparisons []compare.View `json:"comparisons"`
		// StoreError is why comparisons cannot be kept (the file could not be read), so none can start.
		StoreError string `json:"storeError,omitempty"`
		// StoreWarning says which comparisons this gateway could not restore when it started and left out (and where
		// the file as it was found is kept).
		StoreWarning string `json:"storeWarning,omitempty"`
	}{Comparisons: []compare.View{}, StoreWarning: g.cmp.store.warning}
	if err := g.cmp.store.loadErr; err != nil {
		out.StoreError = err.Error()
	}
	for i := len(g.cmp.list) - 1; i >= 0; i-- {
		v := g.cmp.list[i].View()
		out.Comparisons = append(out.Comparisons, v)
		if g.cmp.list[i] == g.cmp.active {
			out.Active = &v
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (g *Gateway) getCompare(w http.ResponseWriter, r *http.Request) {
	g.cmp.mu.Lock()
	defer g.cmp.mu.Unlock()
	s, err := g.cmp.find(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.View())
}

// postCompare creates a comparison: {"mode"?: "ab"|"blind"|"abx", "contenders": [{"profile","bypass"?,"eq"?}],
// "seat"?: {"left","right"}, "trials"?}. Nothing is switched yet.
func (g *Gateway) postCompare(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Mode       compare.Mode        `json:"mode"`
		Contenders []compare.Contender `json:"contenders"`
		Seat       *compare.Seat       `json:"seat"`
		Trials     int                 `json:"trials"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.Mode == "" {
		req.Mode = compare.Labelled
	}
	g.cmp.mu.Lock()
	defer g.cmp.mu.Unlock()
	// A labelled comparison in progress gives way to the new one (it holds no secret, and is kept as ended). A blind
	// or ABX test does not: ending it reveals it, so that is the listener's to do.
	replaced := g.cmp.active
	if replaced != nil && replaced.Mode != compare.Labelled {
		fail(w, fmt.Errorf("%w: the %s test %s is still in progress; end or abandon it first", errConflict, replaced.Mode, replaced.ID))
		return
	}
	if err := g.cmp.store.loadErr; err != nil { // a comparison that a restart would lose is what the store prevents
		fail(w, err)
		return
	}
	s, err := compare.New(newCompareID(), req.Mode, req.Contenders, req.Trials, time.Now(), g.cmp.rnd)
	if err != nil {
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	}
	pred, seat, err := g.predictLoudness(r.Context(), s.Contenders, req.Seat)
	if err != nil {
		fail(w, err)
		return
	}
	s.SetPrediction(pred)
	s.Seat = seat
	cs := &cmpSession{Session: s, stored: map[peqVariant][]unit.Band{}}
	if replaced != nil {
		replaced.End(time.Now())
	}
	list := g.cmp.list
	g.cmp.list = append(slices.Clone(list), cs)
	if len(g.cmp.list) > keepCompare {
		g.cmp.list = g.cmp.list[len(g.cmp.list)-keepCompare:]
	}
	g.cmp.active = cs
	if err := g.saveCompares(); err != nil {
		g.cmp.list, g.cmp.active = list, nil // the one it replaced stays ended: its switches may not be redone
		g.publishCompare()
		fail(w, fmt.Errorf("the comparison was not started: %w", err))
		return
	}
	g.watchIdle()
	g.dropUndo() // the comparison's switches are not undoable writes; an older snapshot would undo past them
	g.publishCompare()
	writeJSON(w, http.StatusOK, s.View())
}

// postComparePreview predicts the level offsets for contenders without starting anything: {contenders, seat?} →
// {loudnessDb, offsetDb, seat, curves} (curves: compare.CurvesOf at those offsets, labelled A, B…). Refused while a blind or ABX test runs (it could hint at what it plays).
func (g *Gateway) postComparePreview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Contenders []compare.Contender `json:"contenders"`
		Seat       *compare.Seat       `json:"seat"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	// Checked under the lock, predicted without it: a profile export can take seconds, and nothing else on the
	// comparisons should wait for a preview. A comparison started meanwhile changes nothing the preview reads.
	g.cmp.mu.Lock()
	active := g.cmp.active
	g.cmp.mu.Unlock()
	if active != nil && active.Mode != compare.Labelled {
		fail(w, fmt.Errorf("%w: the %s test %s is in progress; end or abandon it first", errConflict, active.Mode, active.ID))
		return
	}
	s, err := compare.New("preview", compare.Labelled, req.Contenders, 0, time.Now(), func(int) int { return 0 })
	if err != nil {
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	}
	plays, seat, err := g.playbacks(r.Context(), s.Contenders, req.Seat, nil)
	if err != nil {
		fail(w, err)
		return
	}
	pred, err := compare.Predict(plays, compare.WeightK)
	if err != nil {
		fail(w, fmt.Errorf("%w: %v", errUnprocessable, err))
		return
	}
	curves, err := compare.CurvesOf(plays, pred.OffsetDB)
	if err != nil {
		fail(w, fmt.Errorf("%w: %v", errUnprocessable, err))
		return
	}
	labels := s.Labels()
	for i := range curves.Contenders {
		curves.Contenders[i].Label, curves.Contenders[i].Name = labels[i], s.Contenders[i].String()
	}
	writeJSON(w, http.StatusOK, struct {
		*compare.Prediction
		Seat   compare.Seat    `json:"seat"`
		Curves *compare.Curves `json:"curves"`
	}{pred, seat, curves})
}

// seatMeasurement is the stored measurement id for one side, or the newest whole-side one.
func (g *Gateway) seatMeasurement(id string, ch int) (*Measurement, error) {
	side := map[int]string{-1: "L", -2: "R"}[ch]
	if id == "" {
		for _, m := range g.measure.store.list() {
			if m.Channel == ch {
				id = m.ID
				break
			}
		}
		if id == "" {
			return nil, fmt.Errorf("%w: there is no whole-side seat measurement for %s; measure the seat first or name one", errConflict, side)
		}
	}
	m, ok := g.measure.store.get(id)
	if !ok {
		return nil, fmt.Errorf("%w: no measurement %q", errNotFound, id)
	}
	if m.both() {
		return nil, errNeedsOneSide(id, "a comparison's loudness is predicted per side, so it")
	}
	if analysis.Side(m.Channel) != side {
		return nil, fmt.Errorf("%w: measurement %q is of the %s side, not %s", errBadRequest, id, analysis.Side(m.Channel), side)
	}
	return m, nil
}

// predictLoudness checks every contender against the unit and the EQ sets and predicts their loudness at the seat.
func (g *Gateway) predictLoudness(ctx context.Context, cs []compare.Contender, seatReq *compare.Seat) (*compare.Prediction, compare.Seat, error) {
	plays, seat, err := g.playbacks(ctx, cs, seatReq, nil)
	if err != nil {
		return nil, seat, err
	}
	pred, err := compare.Predict(plays, compare.WeightK)
	if err != nil {
		return nil, seat, fmt.Errorf("%w: %v", errUnprocessable, err)
	}
	return pred, seat, nil
}

// playbacks is what each contender plays at the seat: the seat measurements (seatReq's, or the newest whole-side
// ones), the profile's filter per side and the contender's EQ. A contender "as stored" (EQ "") plays played[its
// variant] when the comparison has recorded it (the bands it switched to); otherwise the active variant's bands when
// it is the one active, else the profile's stored bands from its export.
func (g *Gateway) playbacks(ctx context.Context, cs []compare.Contender, seatReq *compare.Seat, played map[peqVariant][]unit.Band) ([]compare.Playback, compare.Seat, error) {
	var seat compare.Seat
	if seatReq != nil {
		seat = *seatReq
	}
	left, err := g.seatMeasurement(seat.Left, -1)
	if err != nil {
		return nil, seat, err
	}
	right, err := g.seatMeasurement(seat.Right, -2)
	if err != nil {
		return nil, seat, err
	}
	seat = compare.Seat{Left: left.ID, Right: right.ID}
	c := g.unitClient()
	if c == nil {
		return nil, seat, errOffline
	}
	snap := g.Snapshot()
	plays := make([]compare.Playback, len(cs))
	for i, ct := range cs {
		if err := g.requireProfile(ct.Profile, ct.Bypass); err != nil {
			return nil, seat, err
		}
		var bands []unit.Band
		stored, wasPlayed := played[peqVariant{Profile: ct.Profile, Bypassed: ct.Bypass}]
		switch ct.EQ {
		case compare.EQOff:
			bands = []unit.Band{}
		case "":
			switch {
			case wasPlayed:
				bands = slices.Clone(nonNil(stored))
			case snap.Profile == ct.Profile && snap.Bypassed == ct.Bypass:
				own, err := unitBands(snap) // the variant is active: its bands are the unit's own
				if err != nil {
					return nil, seat, fmt.Errorf("%s: %w", ct, err)
				}
				bands = append([]unit.Band{}, own...)
			case ct.Bypass:
				return nil, seat, fmt.Errorf("%w: %s: the bypass form's stored EQ cannot be read without selecting it; give this contender an EQ set or %q",
					errConflict, ct, compare.EQOff)
			}
		default:
			b, ok := g.eq.get(ct.EQ)
			if !ok {
				return nil, seat, fmt.Errorf("%w: no EQ set named %q", errNotFound, ct.EQ)
			}
			bands = b
		}
		var level *profileLevel
		if !ct.Bypass || bands == nil {
			if level, err = g.profileLevel(ctx, c, ct.Profile); err != nil {
				return nil, seat, err
			}
			if bands == nil {
				bands = level.peq
			}
		}
		for s, m := range []*Measurement{left, right} {
			side := compare.Side{H: m.H, FS: m.FS, Bands: analysis.BandsFor(bands, m.Channel)}
			if !ct.Bypass {
				side.FIR = level.sides[s]
			}
			plays[i].Sides[s] = side
		}
	}
	return plays, seat, nil
}

// getCompareCurves draws a stored comparison: each label's predicted response at the seat and its filter's own, at
// the offsets the comparison plays them at (predicted and trimmed). A labelled comparison's any time; a blind or ABX
// test's only once it has ended, since the curves tell the contenders apart; and none at all (409) while a blind or
// ABX test is in progress.
//
// They are computed now from what the comparison names: its seat measurements, its contenders' profiles (their
// filters as the unit holds them now), the EQ sets as they now stand, and for a contender "as stored" the bands the
// comparison switched to for it (or, if it never played that variant, what the unit holds now). Whatever has since
// been deleted is named in a 404.
func (g *Gateway) getCompareCurves(w http.ResponseWriter, r *http.Request) {
	g.cmp.mu.Lock()
	// While a blind or ABX test runs, no comparison's curves are given, not an earlier one's either: they are
	// computed now from what the unit holds now (a contender "as stored" that an earlier comparison never played is
	// drawn with the bands of the variant playing), so they could show what the test plays. Nothing in the refusal
	// depends on which comparison was asked for.
	if a := g.cmp.active; a != nil && a.Mode.IsBlind() {
		g.cmp.mu.Unlock()
		fail(w, fmt.Errorf("%w: a %s test is in progress, and curves could tell which of its contenders is which; they are shown once it ends", errConflict, a.Mode))
		return
	}
	s, err := g.cmp.find(r.PathValue("id"))
	var (
		slots   []compare.Slot
		cs      []compare.Contender
		seat    compare.Seat
		offsets []float64
		played  = map[peqVariant][]unit.Band{}
	)
	if err == nil {
		if slots, err = s.Slots(); errors.Is(err, compare.ErrSecret) {
			err = fmt.Errorf("%w: the %s test %s is in progress, and its curves would tell which is which; they are shown once it ends",
				errConflict, s.Mode, s.ID)
		}
	}
	if err == nil {
		cs, seat = slices.Clone(s.Contenders), s.Seat
		for i := range cs {
			offsets = append(offsets, s.OffsetDB(i))
		}
		for v, b := range s.stored {
			played[v] = slices.Clone(b)
		}
	}
	g.cmp.mu.Unlock()
	if err != nil {
		fail(w, err)
		return
	}
	if seat.Left == "" || seat.Right == "" {
		fail(w, fmt.Errorf("%w: comparison %s names no seat measurements", errUnprocessable, s.ID))
		return
	}
	plays, _, err := g.playbacks(r.Context(), cs, &seat, played)
	if err != nil {
		fail(w, fmt.Errorf("comparison %s: %w", s.ID, err))
		return
	}
	curves, err := compare.CurvesOf(plays, offsets)
	if err != nil {
		fail(w, fmt.Errorf("%w: %v", errUnprocessable, err))
		return
	}
	out := *curves
	out.Contenders = nil
	for _, sl := range slots {
		cc := curves.Contenders[sl.Contender]
		cc.Label, cc.Name = sl.Label, cs[sl.Contender].String()
		out.Contenders = append(out.Contenders, cc)
	}
	writeJSON(w, http.StatusOK, out)
}

// withActive runs fn on comparison id under the hub's lock, refusing one that has ended.
func (g *Gateway) withActive(w http.ResponseWriter, r *http.Request, fn func(s *cmpSession) (any, error)) {
	g.withCompare(w, r, false, fn)
}

// withCompare runs fn on comparison id under the hub's lock and saves the comparisons after it; one that has ended
// is refused unless ended says it may be changed still.
func (g *Gateway) withCompare(w http.ResponseWriter, r *http.Request, ended bool, fn func(s *cmpSession) (any, error)) {
	g.cmp.mu.Lock()
	defer g.cmp.mu.Unlock()
	s, err := g.cmp.find(r.PathValue("id"))
	if err == nil && !s.Active() && !ended {
		err = fmt.Errorf("%w: comparison %s has ended", errConflict, s.ID)
	}
	if err != nil {
		fail(w, err)
		return
	}
	s.Touch(time.Now())
	out, err := fn(s)
	g.watchIdle()
	// Saved whether fn succeeded or not: a switch that fails half-way has still changed what is playing.
	if serr := g.saveCompares(); serr != nil {
		g.log.Error("comparisons", "err", serr)
		if err == nil {
			err = serr
		}
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (g *Gateway) postCompareSelect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Label string `json:"label"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	g.withActive(w, r, func(s *cmpSession) (any, error) { return g.compareSelect(r.Context(), s, req.Label) })
}

// compareSelect plays label: the profile variant, then the EQ, then Master = base + offset, checked by reading it
// back. The ceiling is checked before anything changes: a match it would clip is refused, not played louder or
// softer than matched.
func (g *Gateway) compareSelect(ctx context.Context, s *cmpSession, label string) (any, error) {
	c := g.unitClient()
	if c == nil {
		return nil, errOffline
	}
	i, err := s.Resolve(label)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	ct := s.Contenders[i]
	if err := g.requireProfile(ct.Profile, ct.Bypass); err != nil {
		return nil, err
	}
	var set []unit.Band
	if ct.EQ != "" && ct.EQ != compare.EQOff {
		b, ok := g.eq.get(ct.EQ)
		if !ok {
			return nil, fmt.Errorf("%w: no EQ set named %q", errNotFound, ct.EQ)
		}
		set = b
	}
	now := g.Snapshot().VolumeDB
	base := now - s.applied
	offset := s.OffsetDB(i)
	target := unit.QuantizeVolume(base + offset)
	if limit := g.cfg.Limits.MaxVolumeDB; !(target <= limit) {
		return nil, fmt.Errorf("%w: this match needs Master at %.1f dB, above the ceiling of %.1f dB; turn the volume down by %.1f dB and switch again",
			unit.ErrAboveCeiling, target, limit, target-limit)
	}
	// From here on the sound changes; until it is all done, nothing known is playing. Each step is saved, so a
	// restart part-way through knows that and keeps the base right.
	s.Deselect()
	g.publishCompare()
	g.saveCompareStep()
	setVol := func(db float64) error {
		got, err := g.vol.set(ctx, absolute(db), func() float64 { return g.Snapshot().VolumeDB }, c.SetVolume)
		if err == nil {
			s.applied = got - base
			g.saveCompareStep()
		}
		return err
	}
	if target < now { // turn down before a louder filter comes in, never after
		if err := setVol(target); err != nil {
			return nil, err
		}
	}
	want := peqVariant{Profile: ct.Profile, Bypassed: ct.Bypass}
	if err := g.compareSwitch(ctx, c, want); err != nil {
		return nil, err
	}
	if err := g.compareEQ(ctx, c, s, want, ct.EQ, set); err != nil {
		return nil, err
	}
	if got, err := g.ensureVolume(ctx, c, target, setVol); err != nil {
		if got != nil {
			s.applied = *got - base // what is really in effect, so the base stays right
		}
		g.publishCompare()
		return nil, err
	}
	s.applied = target - base
	s.Select(label)
	g.publishCompare()
	out := map[string]any{"comparison": s.View(), "baseDb": base}
	if !s.Mode.IsBlind() {
		out["masterDb"], out["offsetDb"] = target, offset
	}
	return out, nil
}

// compareSwitch makes want the active profile variant, unless it is, and waits until the unit reports it.
func (g *Gateway) compareSwitch(ctx context.Context, c *unit.Client, want peqVariant) error {
	if cur, err := g.activeVariant(ctx, c); err == nil && cur == want {
		return nil
	}
	if !g.profileBusy.TryLock() {
		return fmt.Errorf("%w: another profile operation is still running on the unit; try again when it finishes", errConflict)
	}
	defer g.profileBusy.Unlock()
	return g.switchVariant(ctx, c, want)
}

// compareEQ puts the contender's EQ on the active variant: a set's bands, none ("off"), or the variant's bands as the
// comparison first found them (""). Bands already there are not written again.
func (g *Gateway) compareEQ(ctx context.Context, c *unit.Client, s *cmpSession, v peqVariant, eq string, set []unit.Band) error {
	g.peqMu.Lock()
	defer g.peqMu.Unlock()
	current, err := c.PEQ(ctx)
	if err != nil {
		return err
	}
	if _, ok := s.stored[v]; !ok {
		s.stored[v] = slices.Clone(current)
	}
	want := s.stored[v]
	switch eq {
	case "":
	case compare.EQOff:
		want = []unit.Band{}
	default:
		want = set
	}
	if slices.Equal(current, want) {
		return nil
	}
	return g.writeVariantLocked(ctx, c, v, true, want)
}

// ensureVolume reads Master back and writes target until it is there, at most twice: a write sent just after a
// profile switch can be acknowledged and dropped (seen live).
// It returns what Master read last, nil when it could not be read.
func (g *Gateway) ensureVolume(ctx context.Context, c *unit.Client, target float64, set func(float64) error) (*float64, error) {
	got, err := c.Volume(ctx)
	for tries := 0; err == nil && got != target && tries < 2; tries++ {
		if err = set(target); err == nil {
			got, err = c.Volume(ctx)
		}
	}
	if err != nil {
		return nil, err
	}
	g.confirmVolume(got)
	if got != target {
		return &got, fmt.Errorf("the unit did not take the volume: Master reads %.1f dB after two writes of %.1f dB, so this is not level-matched; switch again", got, target)
	}
	return &got, nil
}

func (g *Gateway) postCompareTrim(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Label string   `json:"label"`
		DB    *float64 `json:"db"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.DB == nil {
		fail(w, fmt.Errorf("%w: give label and db", errBadRequest))
		return
	}
	g.withActive(w, r, func(s *cmpSession) (any, error) {
		if err := s.SetTrim(req.Label, *req.DB); err != nil {
			return nil, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		return s.View(), nil
	})
}

func (g *Gateway) postCompareRate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Label  string `json:"label"`
		Rating int    `json:"rating"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	g.withActive(w, r, func(s *cmpSession) (any, error) {
		if err := s.Rate(req.Label, req.Rating); err != nil {
			return nil, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		return s.View(), nil
	})
}

// postComparePrefer records the option the listener prefers: {"label": "B" | "none" | ""} ("" takes it back). A
// labelled comparison takes it after its end too; a blind one only before the reveal (409 after).
func (g *Gateway) postComparePrefer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Label string `json:"label"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	g.withCompare(w, r, true, func(s *cmpSession) (any, error) {
		if !s.Active() && s.Mode != compare.Labelled {
			return nil, fmt.Errorf("%w: comparison %s has ended: a %s test's preference is given before the reveal", errConflict, s.ID, s.Mode)
		}
		if err := s.Prefer(req.Label); err != nil {
			return nil, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		return s.View(), nil
	})
}

func (g *Gateway) postCompareABX(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Trials int `json:"trials"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	g.withActive(w, r, func(s *cmpSession) (any, error) {
		if err := s.StartABX(req.Trials); err != nil {
			return nil, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		g.publishCompare()
		return s.View(), nil
	})
}

func (g *Gateway) postCompareAnswer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Answer string `json:"answer"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	g.withActive(w, r, func(s *cmpSession) (any, error) {
		done, err := s.Answer(req.Answer)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		if done {
			g.endCompare(s)
		} else {
			g.publishCompare()
		}
		return s.View(), nil
	})
}

// compareIdle is the limit in force, or 0 for none.
func (g *Gateway) compareIdle() time.Duration {
	switch d := g.cfg.CompareIdle; {
	case d == 0:
		return DefaultCompareIdle
	case d < 0:
		return 0
	default:
		return d
	}
}

// watchIdle (re)arms the timer that ends the active comparison when it has gone untouched for the limit. Call with
// g.cmp.mu held, after anything that starts, touches or ends a comparison.
func (g *Gateway) watchIdle() {
	if g.cmp.idle != nil {
		g.cmp.idle.Stop()
		g.cmp.idle = nil
	}
	s, limit := g.cmp.active, g.compareIdle()
	if s == nil || limit == 0 {
		return
	}
	g.cmp.idle = time.AfterFunc(max(time.Until(s.Touched().Add(limit)), 0), g.endIdleCompare)
}

// endIdleCompare ends the active comparison if it is still untouched past the limit. Nothing is sent to the unit: it
// goes on playing what it played, as after any end.
func (g *Gateway) endIdleCompare() {
	g.cmp.mu.Lock()
	defer g.cmp.mu.Unlock()
	s, limit := g.cmp.active, g.compareIdle()
	if s == nil || limit == 0 {
		return
	}
	if time.Since(s.Touched()) < limit { // touched while this waited for the lock
		g.watchIdle()
		return
	}
	s.EndIdle(time.Now())
	g.cmp.active = nil
	g.publishCompare()
	g.log.Info("comparison ended: idle", "id", s.ID, "untouched_since", s.Touched())
	if err := g.saveCompares(); err != nil {
		g.log.Error("comparisons", "err", err)
	}
}

// endCompare ends s and, if it is the active comparison, lifts the blind mask. Call with g.cmp.mu held.
func (g *Gateway) endCompare(s *cmpSession) {
	s.End(time.Now())
	if g.cmp.active == s {
		g.cmp.active = nil
	}
	g.publishCompare()
}

// saveCompareStep saves part-way through a switch. A failure is logged; the switch's reply reports it, since
// withActive saves again at the end.
func (g *Gateway) saveCompareStep() {
	if err := g.saveCompares(); err != nil {
		g.log.Error("comparisons", "err", err)
	}
}

func (g *Gateway) postCompareEnd(w http.ResponseWriter, r *http.Request) {
	g.withActive(w, r, func(s *cmpSession) (any, error) {
		g.endCompare(s)
		return s.View(), nil
	})
}

// deleteCompare abandons a comparison (or forgets an ended one): it is dropped without a reveal.
func (g *Gateway) deleteCompare(w http.ResponseWriter, r *http.Request) {
	g.cmp.mu.Lock()
	defer g.cmp.mu.Unlock()
	s, err := g.cmp.find(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	g.cmp.list = slices.DeleteFunc(g.cmp.list, func(x *cmpSession) bool { return x == s })
	if g.cmp.active == s {
		g.cmp.active = nil
		g.publishCompare()
	}
	saveErr := g.saveCompares()
	if err := g.prefsHook(func(p *prefs.Store) error { return p.Remove(prefs.Compare, s.ID, "comparison abandoned") }); err != nil {
		fail(w, fmt.Errorf("the comparison was dropped, but its notes could not be set aside: %w", errors.Join(err, saveErr)))
		return
	}
	if saveErr != nil {
		fail(w, fmt.Errorf("the comparison was dropped, but %w", saveErr))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"abandoned": s.ID})
}

// blindVolume converts between the listener's base volume and Master during a blind comparison, where clients only
// ever see the base. ok is false otherwise.
func (g *Gateway) blindVolume() (applied float64, ok bool) {
	s := g.Snapshot()
	return s.cmpApplied, s.Blind
}
