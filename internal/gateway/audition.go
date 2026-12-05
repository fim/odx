package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/fim/odx/internal/audition"
	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/resample"
	"github.com/fim/odx/internal/secret"
	"github.com/fim/odx/internal/unit"
)

// Filter audition (docs/DESIGN.md, "Filter audition"): the listener hears a candidate correction on the music the
// gateway streams, A/B against the installed profile, without the candidate ever being written to the unit.
//
// For the whole audition the unit plays the active profile's bypass form, which on the outputs the correction goes
// on is a plain pass-through, and the gateway convolves the stream: with the installed profile's own filter for
// those outputs ("installed"), or with the candidate ("candidate"). Both branches run in the gateway, so an A/B switch
// is a crossfade there (click-free, no write to the unit, the same latency on both sides) and both share one
// attenuation: the larger filter's peak gain, so nothing plays above 0 dB net. The room EQ of the installed profile
// goes with both branches: the unit's bypass form keeps its own (usually no) bands, so the gateway runs the
// profile's bands itself, or refuses when the bypass form has bands of its own.
//
// The unit is written twice: bypass on at the start, off at the end. The end comes when the listener stops, when
// nobody has kept the audition open for the lease, when the music stops, when the DEQX leaves the gateway's input,
// when the connection to the unit drops, or when the gateway stops; a record on disk (Config.AuditionPath) lets the
// next connection put the bypass back after a crash.

const (
	// DefaultAuditionLease is how long an audition lasts without a keepalive or a switch from its page.
	DefaultAuditionLease = 2 * time.Minute
	// defaultAuditionGrace is how long the gateway may have nothing playing before the audition ends: a front end
	// may close one session and open the next between tracks.
	defaultAuditionGrace = 5 * time.Second
)

type auditionHub struct {
	mu   sync.Mutex
	cur  *auditionRun
	busy bool // a start is under way
	last *auditionEnd
}

// auditionRun is one audition from its start to its end. Fields not marked are fixed at the start.
type auditionRun struct {
	profile string
	outputs struct{ Left, Right int }
	output  string      // the hub's output when it began
	wanted  unit.Source // the DEQX input that output plays into
	engine  *audition.Engine
	eq      string // where the profile's room EQ runs: "none", "unit" (its bypass has the same bands) or "gateway"
	eqBands int
	sides   []auditionSide
	started time.Time
	stop    chan struct{} // closed when the end begins: the watcher stops
	ended   chan struct{} // closed when the end is complete

	// Under auditionHub.mu:
	lease  time.Time
	ending bool

	noStream time.Time // the watcher's: since when nothing has played
}

// auditionSide is one side's predicted response: the measurement, the measurement through the candidate and through
// the installed filter, and the design's target, all relative to the design's level on its 1/48-octave grid.
type auditionSide struct {
	Side        string          `json:"side"` // "L" or "R"
	Measurement string          `json:"measurement"`
	Output      int             `json:"output"`
	LowHz       float64         `json:"lowHz"`
	LevelDB     float64         `json:"levelDb"`
	Measured    []correct.Point `json:"measured"`
	Target      []correct.Point `json:"target"`
	Candidate   []correct.Point `json:"candidate"`
	Installed   []correct.Point `json:"installed"`
}

// auditionEnd says how the last audition ended.
type auditionEnd struct {
	Reason   string    `json:"reason"`
	At       time.Time `json:"at"`
	Restored bool      `json:"restored"`        // the unit plays the profile again (or someone had chosen another)
	Error    string    `json:"error,omitempty"` // why the bypass could not be put back yet
}

// AuditionBrief is the audition as the snapshot carries it, so every page knows the unit's bypass is the gateway's.
type AuditionBrief struct {
	State   string `json:"state"`             // "starting", "running", "ending"
	Playing string `json:"playing,omitempty"` // "installed" or "candidate" while running
	Profile string `json:"profile"`
}

type auditionOutputs struct {
	Left  int `json:"left"`
	Right int `json:"right"`
}

type auditionPeaks struct {
	InstalledDB float64 `json:"installedDb"`
	CandidateDB float64 `json:"candidateDb"`
}

type auditionReady struct {
	OK  bool   `json:"ok"`
	Why string `json:"why,omitempty"`
}

// auditionView is GET /api/audition.
type auditionView struct {
	State     string           `json:"state"` // "off", "running", "ending"
	Playing   string           `json:"playing,omitempty"`
	Profile   string           `json:"profile,omitempty"`
	Outputs   *auditionOutputs `json:"outputs,omitempty"`
	GainDB    *float64         `json:"gainDb,omitempty"`
	Peaks     *auditionPeaks   `json:"peaks,omitempty"`
	EQ        string           `json:"eq,omitempty"`
	EQBands   int              `json:"eqBands"`
	Sides     []auditionSide   `json:"sides,omitempty"`
	LeaseMs   int64            `json:"leaseMs"`
	StartedAt *time.Time       `json:"startedAt,omitempty"`
	ExpiresAt *time.Time       `json:"expiresAt,omitempty"`
	Last      *auditionEnd     `json:"last,omitempty"`
	// Pending names the profile whose bypass a past audition could not put back yet.
	Pending string        `json:"pending,omitempty"`
	Ready   auditionReady `json:"ready"`
}

func (g *Gateway) auditionRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/audition", g.getAudition)
	mux.HandleFunc("POST /api/audition", g.notBlind(g.postAudition))
	mux.HandleFunc("POST /api/audition/select", g.postAuditionSelect)
	mux.HandleFunc("POST /api/audition/keepalive", g.postAuditionKeepalive)
	mux.HandleFunc("POST /api/audition/stop", g.postAuditionStop)
}

func (g *Gateway) auditionLease() time.Duration {
	if g.cfg.AuditionLease > 0 {
		return g.cfg.AuditionLease
	}
	return DefaultAuditionLease
}

func (g *Gateway) auditionGrace() time.Duration {
	if g.cfg.AuditionStreamGrace > 0 {
		return g.cfg.AuditionStreamGrace
	}
	return defaultAuditionGrace
}

func (g *Gateway) auditionWatch() time.Duration {
	if g.cfg.AuditionWatch > 0 {
		return g.cfg.AuditionWatch
	}
	return 250 * time.Millisecond
}

// errAuditioning refuses a write that would change what the audition stands on.
func errAuditioning() error {
	return fmt.Errorf("%w: a filter audition is running (the unit's bypass is the gateway's until it ends); stop it first", errConflict)
}

// notAuditioning guards a profile or EQ write: during an audition the unit's active variant is the bypass the
// gateway switched to, so a profile switch would pull the ground from under it and an EQ write would land on the
// bypass form, not on the profile the listener means.
func (g *Gateway) notAuditioning(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if g.auditioning() {
			fail(w, errAuditioning())
			return
		}
		h(w, r)
	}
}

func (g *Gateway) auditioning() bool {
	g.aud.mu.Lock()
	defer g.aud.mu.Unlock()
	return g.aud.cur != nil || g.aud.busy
}

// auditionReadiness is whether an audition could start now, and if not why; with the hub's output and the DEQX
// input it plays into.
func (g *Gateway) auditionReadiness() (output string, wanted unit.Source, err error) {
	if g.unitClient() == nil {
		return "", "", errOffline
	}
	snap := g.Snapshot()
	if snap.Blind || snap.Compare != nil {
		return "", "", fmt.Errorf("%w: a comparison is in progress; end it first", errConflict)
	}
	st := g.str.hub.State()
	switch st.Output {
	case "wired":
		wanted = unit.USB
	case "wireless":
		wanted = unit.Streaming
	default:
		return "", "", fmt.Errorf("%w: the gateway plays to no output; choose one on Play first", errConflict)
	}
	if st.Session == nil {
		return "", "", fmt.Errorf("%w: nothing is playing to the gateway; play music to it (Roon, AirPlay, Spotify or a UPnP app) and start again: the audition filters only what the gateway streams", errConflict)
	}
	if snap.Source != wanted {
		labels := g.currentLabels()
		return "", "", fmt.Errorf("%w: the DEQX is on %s, not on %s, where the gateway plays: the audition filters only what the gateway streams", errConflict, labels[snap.Source].Label, labels[wanted].Label)
	}
	if snap.Profile == "" {
		return "", "", fmt.Errorf("%w: the unit has not reported an active profile", errConflict)
	}
	if snap.Bypassed {
		return "", "", fmt.Errorf("%w: the correction is bypassed now; turn it back on first, so that \"installed\" is what the unit plays", errConflict)
	}
	if err := g.requireProfile(snap.Profile, true); err != nil {
		return "", "", fmt.Errorf("%w: the audition plays the unit's bypass while the gateway filters, and %w", errConflict, err)
	}
	if g.cfg.AuditionPath == "" {
		return "", "", fmt.Errorf("%w: this gateway keeps no audition record (serve --audition-record is empty), so a bypass left by a crash could not be put back: no audition", errConflict)
	}
	if g.rp.pending() != nil {
		return "", "", fmt.Errorf("%w: a measurement run's restore point is pending; finish or restore it first", errConflict)
	}
	if snap.Activity != nil {
		return "", "", fmt.Errorf("%w: the gateway is busy with a playback or measurement; wait for it to end", errConflict)
	}
	if rec := g.auditionRecord(); rec != nil {
		return "", "", fmt.Errorf("%w: the last audition left %q in its bypass and could not put it back yet; POST /api/audition/stop tries again", errConflict, rec.Profile)
	}
	return st.Output, wanted, nil
}

// ---- the pending restore, on disk ----

// auditionFile is what Config.AuditionPath holds while the unit plays a bypass the gateway switched to.
type auditionFile struct {
	Profile   string    `json:"profile"`
	StartedAt time.Time `json:"startedAt"`
}

func (g *Gateway) auditionRecord() *auditionFile {
	if g.cfg.AuditionPath == "" {
		return nil // and no audition starts (auditionReadiness)
	}
	b, err := os.ReadFile(g.cfg.AuditionPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			g.log.Error("audition: the pending restore cannot be read", "path", g.cfg.AuditionPath, "err", err)
		}
		return nil
	}
	var rec auditionFile
	if err := json.Unmarshal(b, &rec); err != nil || rec.Profile == "" {
		g.log.Error("audition: the pending restore is not readable; it is left where it is", "path", g.cfg.AuditionPath, "err", err)
		return nil
	}
	return &rec
}

func (g *Gateway) saveAuditionRecord(rec *auditionFile) error {
	if g.cfg.AuditionPath == "" {
		if rec != nil {
			return errors.New("no audition record file is configured")
		}
		return nil
	}
	if rec == nil {
		if err := os.Remove(g.cfg.AuditionPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	b, _ := json.Marshal(rec)
	return secret.WriteFileAtomic(g.cfg.AuditionPath, b)
}

// ---- HTTP ----

func (g *Gateway) getAudition(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, g.auditionView())
}

func (g *Gateway) auditionView() auditionView {
	v := auditionView{State: "off", LeaseMs: g.auditionLease().Milliseconds()}
	g.aud.mu.Lock()
	run, busy, last := g.aud.cur, g.aud.busy, g.aud.last
	var lease time.Time
	ending := false
	if run != nil {
		lease, ending = run.lease, run.ending
	}
	g.aud.mu.Unlock()
	v.Last = last
	if rec := g.auditionRecord(); rec != nil && run == nil && !busy {
		v.Pending = rec.Profile
	}
	if run == nil {
		if busy {
			v.Ready = auditionReady{Why: "an audition is starting"}
		} else if _, _, err := g.auditionReadiness(); err != nil {
			v.Ready = auditionReady{Why: reason(err)}
		} else {
			v.Ready = auditionReady{OK: true}
		}
		return v
	}
	v.State = "running"
	if ending {
		v.State = "ending"
	} else {
		v.Playing = run.engine.Selected().String()
	}
	v.Ready = auditionReady{Why: "an audition is running"}
	v.Profile = run.profile
	v.Outputs = &auditionOutputs{Left: run.outputs.Left, Right: run.outputs.Right}
	gain := run.engine.GainDB()
	v.GainDB = &gain
	pi, pc := run.engine.PeaksDB()
	v.Peaks = &auditionPeaks{InstalledDB: pi, CandidateDB: pc}
	v.EQ, v.EQBands = run.eq, run.eqBands
	v.Sides = run.sides
	started := run.started
	v.StartedAt, v.ExpiresAt = &started, &lease
	return v
}

// reason is an error's text without the kind it was wrapped in ("conflict: …").
func reason(err error) string {
	s := err.Error()
	for _, k := range []error{errConflict, errBadRequest, errNotFound, errUnprocessable} {
		if p := k.Error() + ": "; len(s) > len(p) && s[:len(p)] == p {
			return s[len(p):]
		}
	}
	return s
}

func (g *Gateway) postAudition(w http.ResponseWriter, r *http.Request) {
	var req correctRequest
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	g.aud.mu.Lock()
	if g.aud.cur != nil || g.aud.busy {
		g.aud.mu.Unlock()
		fail(w, fmt.Errorf("%w: an audition is already running", errConflict))
		return
	}
	g.aud.busy = true
	g.aud.mu.Unlock()
	g.publishAudition()
	defer func() { // whatever happens in the start, even a panic, it is no longer under way
		g.aud.mu.Lock()
		g.aud.busy = false
		g.aud.mu.Unlock()
		g.publishAudition()
	}()
	err := g.startAudition(r, &req)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, g.auditionView())
}

func (g *Gateway) postAuditionSelect(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Play string `json:"play"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	var b audition.Branch
	switch req.Play {
	case "installed":
		b = audition.Installed
	case "candidate":
		b = audition.Candidate
	default:
		fail(w, fmt.Errorf("%w: play is \"installed\" or \"candidate\"", errBadRequest))
		return
	}
	if err := g.touchAudition(func(run *auditionRun) { run.engine.Select(b) }); err != nil {
		fail(w, err)
		return
	}
	g.publishAudition()
	writeJSON(w, http.StatusOK, g.auditionView())
}

func (g *Gateway) postAuditionKeepalive(w http.ResponseWriter, r *http.Request) {
	if err := decode(r, &struct{}{}); err != nil {
		fail(w, err)
		return
	}
	if err := g.touchAudition(nil); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, g.auditionView())
}

// touchAudition renews the running audition's lease and runs fn on it.
func (g *Gateway) touchAudition(fn func(*auditionRun)) error {
	g.aud.mu.Lock()
	defer g.aud.mu.Unlock()
	run := g.aud.cur
	if run == nil || run.ending {
		return fmt.Errorf("%w: no audition is running", errConflict)
	}
	run.lease = time.Now().Add(g.auditionLease())
	if fn != nil {
		fn(run)
	}
	return nil
}

// postAuditionStop ends the audition and puts the unit back; with none running it tries again to put back a bypass
// a past audition left.
func (g *Gateway) postAuditionStop(w http.ResponseWriter, r *http.Request) {
	if err := decode(r, &struct{}{}); err != nil {
		fail(w, err)
		return
	}
	if !g.endAudition("stopped by the listener", false) {
		if rec := g.auditionRecord(); rec != nil && !g.auditioning() {
			if err := g.restoreAuditionUnit(rec.Profile); err != nil {
				fail(w, err)
				return
			}
		}
	}
	writeJSON(w, http.StatusOK, g.auditionView())
}

// ---- start ----

func (g *Gateway) startAudition(r *http.Request, req *correctRequest) error {
	ctx := r.Context()
	output, wanted, err := g.auditionReadiness()
	if err != nil {
		return err
	}
	if req.Left == "" || req.Right == "" {
		return fmt.Errorf("%w: the audition needs a design for both sides (a profile from one side leaves the other output silent); use \"one design for both\" to put one speaker's on both", errBadRequest)
	}
	if o := req.Outputs; o != nil {
		for _, n := range []int{o.Left, o.Right} {
			if n < 0 || n >= correct.Outputs {
				return fmt.Errorf("%w: output %d does not exist (the unit has 0 to %d)", errBadRequest, n, correct.Outputs-1)
			}
		}
	}
	sides, filters, fs, err := g.designSides(ctx, req)
	if err != nil {
		return err
	}
	outs := *req.Outputs
	profile := g.Snapshot().Profile

	// What the unit plays now and what its bypass would play: read fresh, since the check below is what keeps the
	// bypass from dropping a correction the gateway would not put back.
	main, err := g.profileFIR(ctx, profile, false)
	if err != nil {
		return err
	}
	byp, err := g.profileFIR(ctx, profile, true)
	if err != nil {
		return err
	}
	for _, f := range []*fir.FIR{main, byp} {
		if max(outs.Left, outs.Right) >= len(f.Channels) {
			return fmt.Errorf("%w: the profile's export has %d outputs, not output %d", errBadRequest, len(f.Channels), max(outs.Left, outs.Right))
		}
	}
	if err := standIn(main, byp, outs.Left, outs.Right); err != nil {
		return fmt.Errorf("%w: %v", errConflict, err)
	}
	installed := audition.Filter{Rate: main.Rate, L: f64(main.Channels[outs.Left]), R: f64(main.Channels[outs.Right])}
	cand, err := candidateFilter(filters, fs, outs.Left, outs.Right)
	if err != nil {
		return fmt.Errorf("%w: %v", errBadRequest, err)
	}
	c := g.unitClient()
	if c == nil {
		return errOffline
	}
	uctx, cancel := context.WithTimeout(context.Background(), 2*g.cfg.CallTimeout+switchConfirm)
	defer cancel()
	g.peqMu.Lock()
	bands, err := c.PEQ(uctx)
	g.peqMu.Unlock()
	if err != nil {
		return fmt.Errorf("the profile's room EQ could not be read: %w", err)
	}
	engine, err := audition.New(audition.Config{Installed: installed, Candidate: cand, EQ: bands})
	if err != nil {
		if errors.Is(err, audition.ErrBoost) {
			return fmt.Errorf("%w: %v; design it with less boost", errUnprocessable, err)
		}
		return fmt.Errorf("%w: %v", errBadRequest, err)
	}
	predicted, err := g.predictSides(sides, req.Params, main)
	if err != nil {
		return err
	}

	// From here the unit changes: the record goes first, so a crash from now on is put right by the next gateway.
	if err := g.saveAuditionRecord(&auditionFile{Profile: profile, StartedAt: time.Now().UTC()}); err != nil {
		return fmt.Errorf("the audition cannot keep its restore record, so it does not start: %w", err)
	}
	undo := func(why error) error {
		if err := g.restoreAuditionUnit(profile); err != nil {
			g.log.Error("audition: the bypass could not be put back after a failed start", "profile", profile, "err", err)
			return errors.Join(why, fmt.Errorf("and the unit could not be put back: %w", err))
		}
		return why
	}
	if !g.profileBusy.TryLock() {
		_ = g.saveAuditionRecord(nil)
		return fmt.Errorf("%w: another profile operation is still running on the unit; try again when it finishes", errConflict)
	}
	err = g.switchVariant(uctx, c, peqVariant{Profile: profile, Bypassed: true})
	g.profileBusy.Unlock()
	g.logAuditionWrite("bypass on", profile, r, err)
	if err != nil {
		return undo(err)
	}
	// The unit keeps EQ per variant: the bypass form's own decides who runs the profile's.
	g.peqMu.Lock()
	bypassBands, err := c.PEQ(uctx)
	g.peqMu.Unlock()
	if err != nil {
		return undo(fmt.Errorf("the bypass form's EQ could not be read: %w", err))
	}
	where := "none"
	switch {
	case len(bands) == 0 && len(bypassBands) == 0:
	case slices.Equal(bands, bypassBands):
		where = "unit"
		if engine, err = audition.New(audition.Config{Installed: installed, Candidate: cand}); err != nil {
			return undo(err)
		}
	case len(bypassBands) == 0:
		where = "gateway"
	default:
		return undo(fmt.Errorf("%w: the bypass form of %q has its own EQ (%d bands), not the profile's (%d): with it, neither branch would be what the profile plays", errConflict, profile, len(bypassBands), len(bands)))
	}
	now := time.Now()
	run := &auditionRun{profile: profile, outputs: outs, output: output, wanted: wanted, engine: engine, eq: where, sides: predicted,
		started: now, lease: now.Add(g.auditionLease()), stop: make(chan struct{}), ended: make(chan struct{})}
	if where != "none" {
		run.eqBands = len(bands)
	}
	// The unit plays the bypass; the gateway takes over the filtering, fading in from the plain music.
	g.str.hub.SetProcessor(engine)
	engine.Select(audition.Installed)
	g.aud.mu.Lock()
	g.aud.cur = run
	g.aud.mu.Unlock()
	go g.watchAudition(run)
	g.log.Info("audition started", "profile", profile, "gain_db", engine.GainDB(), "eq", where)
	return nil
}

// logAuditionWrite logs one of the audition's writes to the unit, as every write is (http.go write).
func (g *Gateway) logAuditionWrite(what, profile string, r *http.Request, err error) {
	attrs := []any{"op", "audition: " + what, "profile", profile}
	if r != nil {
		attrs = append(attrs, "from", r.RemoteAddr, "agent", r.UserAgent())
	}
	if err != nil {
		attrs = append(attrs, "err", err)
	}
	g.log.Info("unit write", attrs...)
}

// standIn checks that the bypass of a profile changes only outputs left and right, and those to a plain
// pass-through: then the gateway, filtering the stream with the profile's own filters for them, plays exactly what
// the profile plays. A band-limited output keeps its filter in its bypass, and a correction on another output would
// be lost; either is refused.
func standIn(main, byp *fir.FIR, left, right int) error {
	if len(main.Channels) != len(byp.Channels) {
		return fmt.Errorf("the profile and its bypass have different outputs")
	}
	for o := range main.Channels {
		m, b := main.Channels[o], byp.Channels[o]
		if o == left || o == right {
			if !passThrough(b) {
				return fmt.Errorf("output %d's bypass is not a pass-through (a band-limited output keeps its filter in bypass), so the gateway cannot stand in for it", o)
			}
			continue
		}
		if !sameTaps(m, b) {
			return fmt.Errorf("output %d carries a filter its bypass changes, and the audition replaces only outputs %d and %d: in bypass that output would play uncorrected", o, left, right)
		}
	}
	return nil
}

// passThrough is a unit impulse at tap 0 and nothing else, to the 32-bit packing's resolution.
func passThrough(h []float32) bool {
	if len(h) == 0 || math.Abs(float64(h[0])-1) > 1e-6 {
		return false
	}
	for _, v := range h[1:] {
		if math.Abs(float64(v)) > 1e-6 {
			return false
		}
	}
	return true
}

func sameTaps(a, b []float32) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if math.Abs(float64(a[i]-b[i])) > 1e-6 {
			return false
		}
	}
	return true
}

func f64(h []float32) []float64 {
	out := make([]float64, len(h))
	for i, v := range h {
		out[i] = float64(v)
	}
	return out
}

// candidateFilter is what installing the design would put on outputs left and right: the profile correct.Profile
// builds from it (its lobe alignment and its 32-bit packing included), read back.
func candidateFilter(filters map[int][]float32, fs, left, right int) (audition.Filter, error) {
	doc, err := correct.Profile(filters, fs)
	if err != nil {
		return audition.Filter{}, err
	}
	sub := doc["fir"].(map[string]any)
	b, err := base64.StdEncoding.DecodeString(sub["wav"].(string))
	if err != nil {
		return audition.Filter{}, err
	}
	f, err := fir.ParseScaled(b, sub["maxCoeff"].(float64))
	if err != nil {
		return audition.Filter{}, err
	}
	return audition.Filter{Rate: f.Rate, L: f64(f.Channels[left]), R: f64(f.Channels[right])}, nil
}

// predictSides adds to each designed side its measurement through the installed filter and the design's target.
func (g *Gateway) predictSides(sides []correctSide, params correct.Params, main *fir.FIR) ([]auditionSide, error) {
	var out []auditionSide
	for i, cs := range sides {
		side := "L"
		if i == 1 {
			side = "R"
		}
		if cs.Room != nil {
			out = append(out, roomPrediction(cs, side, main))
			continue
		}
		m, ok := g.measure.store.get(cs.Measurement)
		if !ok {
			return nil, fmt.Errorf("%w: no measurement %q", errNotFound, cs.Measurement)
		}
		p := params
		if p.GateMs == 0 {
			p.GateMs = m.view(0, false).GateMs
		}
		taps := main.Channels[cs.Output]
		if main.Rate != m.FS {
			rs, err := resample.FIR(f64(taps), main.Rate, m.FS)
			if err != nil {
				return nil, err
			}
			taps = make([]float32, len(rs))
			for j, v := range rs {
				taps[j] = float32(v)
			}
		}
		inst, err := correct.Evaluate(m.H, m.FS, p, taps)
		if err != nil {
			return nil, fmt.Errorf("%w: the installed filter cannot be shown on %s: %v", errBadRequest, m.ID, err)
		}
		maxHz := p.MaxHz
		target := []correct.Point{}
		for _, pt := range cs.Measured {
			if pt.Hz >= cs.LowHz && pt.Hz <= maxHz*(1+1e-9) {
				target = append(target, correct.Point{Hz: pt.Hz, DB: 0})
			}
		}
		out = append(out, auditionSide{Side: side, Measurement: cs.Measurement, Output: cs.Output, LowHz: cs.LowHz, LevelDB: cs.LevelDB,
			Measured: cs.Measured, Target: target, Candidate: cs.Corrected, Installed: inst.Corrected})
	}
	return out, nil
}

// roomPrediction is a room design's side of the prediction: the seat as measured, the design's target and result,
// and the seat with the filter that plays now, which is the measurement moved from the filter it was taken through
// (cs.base; none, a pass-through) to the installed one, frequency by frequency.
func roomPrediction(cs correctSide, side string, main *fir.FIR) auditionSide {
	now := &fir.FIR{Rate: main.Rate, Channels: [][]float32{main.Channels[cs.Output]}}
	var was *fir.FIR
	if cs.base != nil {
		was = &fir.FIR{Rate: cs.baseFS, Channels: [][]float32{cs.base}} // resampled to the sweep's rate (roomBaseTaps)
	}
	inst := make([]correct.Point, len(cs.Measured))
	for i, pt := range cs.Measured {
		d := now.MagnitudeDB(0, pt.Hz)
		if was != nil {
			d -= was.MagnitudeDB(0, pt.Hz)
		}
		inst[i] = correct.Point{Hz: pt.Hz, DB: pt.DB + d}
	}
	return auditionSide{Side: side, Measurement: cs.Measurement, Output: cs.Output, LowHz: cs.LowHz, LevelDB: cs.LevelDB,
		Measured: cs.Measured, Target: cs.Target, Candidate: cs.Corrected, Installed: inst}
}

// ---- the end ----

// watchAudition ends run when what it stands on goes: the lease, the unit's connection, the DEQX's input, the
// profile, the gateway's output or the music.
func (g *Gateway) watchAudition(run *auditionRun) {
	t := time.NewTicker(g.auditionWatch())
	defer t.Stop()
	for {
		select {
		case <-run.stop:
			return
		case <-t.C:
		}
		if why := g.auditionGone(run); why != "" {
			g.log.Info("audition ending", "why", why)
			g.endAudition(why, false)
			return
		}
	}
}

// auditionGone is why run must end ("" while it may go on). The end always reads the unit before switching it
// back (restoreAuditionUnit), so a snapshot that is stale here cannot leave the unit in its bypass.
func (g *Gateway) auditionGone(run *auditionRun) string {
	now := time.Now()
	g.aud.mu.Lock()
	lease := run.lease
	g.aud.mu.Unlock()
	if now.After(lease) {
		return "nobody kept the audition open (its page was closed or went to sleep)"
	}
	snap := g.Snapshot()
	switch {
	case !snap.Connected:
		return "the connection to the unit dropped"
	case snap.Source != run.wanted:
		return fmt.Sprintf("the DEQX switched to %s", g.currentLabels()[snap.Source].Label)
	case snap.Profile != run.profile || !snap.Bypassed:
		return "the unit's profile was changed elsewhere"
	}
	st := g.str.hub.State()
	if st.Output != run.output {
		return "the gateway's output changed"
	}
	if st.Session != nil {
		run.noStream = time.Time{}
	} else if run.noStream.IsZero() {
		run.noStream = now
	} else if now.Sub(run.noStream) >= g.auditionGrace() {
		return "the music stopped"
	}
	return ""
}

// endAudition ends the running audition, if any: the gateway fades back to the plain music and stops filtering,
// waits until what the output holds has played, and then switches the unit back from its bypass if it still plays
// it (someone may have chosen another profile meanwhile). quick (the gateway is stopping) switches the filter off at
// once and does not wait for the output. It returns whether there was one to end; a second caller waits for the
// first to finish. A restore that fails is tried again in the background (retryAuditionRestore).
func (g *Gateway) endAudition(why string, quick bool) bool {
	g.aud.mu.Lock()
	run := g.aud.cur
	if run == nil {
		g.aud.mu.Unlock()
		return false
	}
	if run.ending {
		g.aud.mu.Unlock()
		<-run.ended
		return true
	}
	run.ending = true
	close(run.stop)
	g.aud.mu.Unlock()
	g.publishAudition()

	// The software side first: never the unit's filter and the gateway's at once. If the filter ever ran, the
	// output may still hold filtered audio, however long ago the last chunk went through (a pause): fade, and let
	// the output play out before the unit changes.
	e := run.engine
	ran := !e.LastProcessed().IsZero()
	done := e.Select(audition.Pass)
	if ran && !quick {
		select {
		case <-done:
		case <-time.After(audition.DefaultFade + time.Second): // paused: nothing fades, nothing is heard
		}
	}
	e.Force(audition.Pass)
	g.str.hub.SetProcessor(nil)
	if ran && !quick {
		time.Sleep(min(g.str.hub.State().Delay+50*time.Millisecond, 5*time.Second))
	}
	end := &auditionEnd{Reason: why, At: time.Now()}
	err := g.restoreAuditionUnit(run.profile)
	if err != nil {
		end.Error = fmt.Sprintf("the unit could not be put back from its bypass (%v); the gateway keeps trying", err)
		g.log.Error("audition: the bypass could not be put back", "profile", run.profile, "err", err)
	} else {
		end.Restored = true
	}
	g.aud.mu.Lock()
	g.aud.cur, g.aud.last = nil, end
	g.aud.mu.Unlock()
	close(run.ended)
	g.publishAudition()
	g.log.Info("audition ended", "why", why, "restored", end.Restored)
	if err != nil && !quick {
		go g.retryAuditionRestore()
	}
	return true
}

// auditionRetry is how often a bypass that could not be put back is tried again while the unit is reachable.
const auditionRetry = time.Second

// retryAuditionRestore tries the pending restore again until it takes, the record is gone (someone else put it
// right, or a new connection did), or an audition starts. Out of reach, the next connection tries too.
func (g *Gateway) retryAuditionRestore() {
	for g.auditionRecord() != nil {
		time.Sleep(auditionRetry)
		if g.auditioning() || g.auditionRecord() == nil {
			return
		}
		if g.unitClient() != nil && g.restorePendingAudition() == nil {
			return
		}
	}
}

// restoreAuditionUnit switches the unit from profile's bypass back to profile, if it still plays that bypass (if it
// plays anything else, someone chose it), and then drops the pending record.
func (g *Gateway) restoreAuditionUnit(profile string) error {
	c := g.unitClient()
	if c == nil {
		return errOffline
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*g.cfg.CallTimeout+switchConfirm)
	defer cancel()
	for !g.profileBusy.TryLock() { // a profile operation from before the audition may still be finishing
		select {
		case <-ctx.Done():
			return fmt.Errorf("another profile operation held the unit: %w", ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	defer g.profileBusy.Unlock()
	cur, err := g.activeVariant(ctx, c)
	if err != nil {
		return err
	}
	if cur == (peqVariant{Profile: profile, Bypassed: true}) {
		err = g.switchVariant(ctx, c, peqVariant{Profile: profile})
		g.logAuditionWrite("bypass off", profile, nil, err)
		if err != nil {
			return err
		}
	}
	return g.saveAuditionRecord(nil)
}

// restorePendingAudition puts back a bypass an earlier gateway (or this one, out of reach of the unit then) left:
// called when the connection to the unit is made, and by the retry. An audition that is ending is waited for (its
// own restore may fail and leave the record); one running or starting owns the record.
func (g *Gateway) restorePendingAudition() error {
	g.aud.mu.Lock()
	run, busy := g.aud.cur, g.aud.busy
	g.aud.mu.Unlock()
	switch {
	case busy:
		return nil
	case run != nil && !run.ending:
		return nil
	case run != nil:
		<-run.ended
	}
	rec := g.auditionRecord()
	if rec == nil || g.auditioning() {
		return nil
	}
	err := g.restoreAuditionUnit(rec.Profile)
	g.aud.mu.Lock()
	if last := g.aud.last; last != nil && !last.Restored && err == nil {
		// A new value, not a change to the published one: a view (auditionView) may be encoding it outside the lock.
		end := *last
		end.Restored, end.Error = true, ""
		g.aud.last = &end
	}
	g.aud.mu.Unlock()
	if err != nil {
		g.log.Error("audition: a pending bypass could not be put back", "profile", rec.Profile, "err", err)
		return err
	}
	g.log.Info("audition: a pending bypass was put back", "profile", rec.Profile)
	g.publishAudition()
	return nil
}

// auditionShutdown ends an audition as the gateway stops, while the unit's connection is still open: the filter
// goes at once (the music is stopping anyway) and the budget covers the restore's own timeout.
func (g *Gateway) auditionShutdown() {
	done := make(chan struct{})
	go func() { g.endAudition("the gateway is stopping", true); close(done) }()
	select {
	case <-done:
	case <-time.After(2*g.cfg.CallTimeout + switchConfirm + 2*time.Second):
		g.log.Error("audition: the gateway stopped before the bypass was put back; the next start puts it back")
	}
}

// publishAudition puts the audition's brief into the snapshot.
func (g *Gateway) publishAudition() {
	var b *AuditionBrief
	g.aud.mu.Lock()
	switch run := g.aud.cur; {
	case run != nil && run.ending:
		b = &AuditionBrief{State: "ending", Profile: run.profile}
	case run != nil:
		b = &AuditionBrief{State: "running", Playing: run.engine.Selected().String(), Profile: run.profile}
	case g.aud.busy:
		b = &AuditionBrief{State: "starting"}
	}
	g.aud.mu.Unlock()
	g.update(func(s *Snapshot) bool {
		if (b == nil) == (s.Audition == nil) && (b == nil || *b == *s.Audition) {
			return false
		}
		s.Audition = b
		return true
	})
}
