package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/measure"
	"github.com/fim/odx/internal/prefs"
	"github.com/fim/odx/internal/unit"
	"github.com/fim/odx/internal/validate"
)

// measureHub owns the gateway's connection to the unit's measurement server (wss :9000) and the one sweep that may
// run on it. The port exists only in setup mode, so the connection is dialled when the first sweep needs it and
// dropped when setup mode ends.
type measureHub struct {
	mu      sync.Mutex
	chirper *measure.Chirper   // nil until a sweep needed it
	gen     uint64             // bumped by close(); a dial that finishes after it must not keep its connection
	cancel  context.CancelFunc // non-nil from a sweep's request to its end; cancelling it stops the chirp on the unit
	stage   measure.Stage      // stageLevel from the claim, then the unit's stages; "" when idle
	store   *measureStore
}

// stageLevel is the sweep's first stage, before the unit is involved: Master is being set and :9000 dialled.
const stageLevel measure.Stage = "level"

// Measurement is one stored sweep: what was played, how loud, and what the microphone heard.
type Measurement struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Channel is the output 0–5, -1 (left side) / -2 (right side), or -3 (analysis.Both: both speakers together, only
	// from a live measurement of music with both playing; neither side, so whatever needs one refuses it).
	Channel int     `json:"channel"`
	LevelDB float64 `json:"levelDb"` // Master during the sweep
	// Filter is what the unit's measurement filter held: "" wiped (a plain driver sweep), "flat" a unit impulse on
	// the outputs the request listed.
	Filter      string           `json:"filter,omitempty"`
	Origin      string           `json:"origin,omitempty"` // "import" (an impulse file), "recording" (our sweep, any mic); empty for a unit sweep
	At          time.Time        `json:"at"`
	FS          int              `json:"fs"`
	MicPeakDBFS float64          `json:"micPeakDbfs"`
	Method      string           `json:"method,omitempty"` // measure.MethodUnit or MethodOwn, MethodFarina for a recording; empty for imports and older sweeps
	Analysis    measure.Analysis `json:"analysis"`
	H           []float64        `json:"h,omitempty"` // the impulse response; left out of listings
	// Recording and Distortion belong to a measurement made from a microphone recording (Origin "recording").
	// Distortion is computed when the recording is analysed (the recording itself is not kept) and stored here; the
	// API serves it only at /api/measure/{id}/distortion, as it serves a unit sweep's, in the same shape.
	Recording  *RecordingInfo      `json:"recording,omitempty"`
	Distortion *measure.Distortion `json:"distortion,omitempty"`
	// Context is the playback context the measurement was taken in; nil for measurements stored before contexts
	// were kept, and for imports.
	Context *MeasureContext `json:"context,omitempty"`
	// Archived hides the measurement from the pages' lists and pickers by default (Library › Measurements shows it
	// on request); it is still a measurement in every other respect. Name and Archived are the only fields that
	// change after a measurement is stored (PATCH /api/measure/{id}); its ID never does.
	Archived bool `json:"archived,omitempty"`
	// Live belongs to a measurement made from music (Origin "live"): one state's averaged transfer function from a
	// live session, as an impulse.
	Live *LiveInfo `json:"live,omitempty"`
}

// measurementView is a Measurement with its gated frequency response, as the API returns it.
type measurementView struct {
	Measurement
	GateMs   float64         `json:"gateMs"`
	Response []measure.Point `json:"response"`
}

const (
	// defaultGateMs is the window when the analysis found no reflection to stop at.
	defaultGateMs = 5
	responseLowHz = 20
	responseHiHz  = 20000
	// measureFilterTaps is the length of the unit's measurement filter, as the stock app writes it (1×4096 blobs).
	measureFilterTaps = 4096
	// measureDialTries is how often a sweep retries the :9000 dial, a second apart: the unit opens the port about
	// 2 s after setup mode engages.
	measureDialTries = 5
)

// view builds the API representation of m windowed at gateMs (0 picks the analysis' gate, or defaultGateMs). withH
// keeps the raw impulse, which only the single-measurement endpoint returns.
func (m *Measurement) view(gateMs float64, withH bool) measurementView {
	if gateMs <= 0 {
		gateMs = m.Analysis.GateMs
	}
	if gateMs <= 0 {
		gateMs = defaultGateMs
	}
	v := measurementView{Measurement: *m, GateMs: gateMs, Response: measure.GatedResponse(m.H, m.FS, gateMs, responseLowHz, responseHiHz)}
	v.Distortion = nil // one way to it: /api/measure/{id}/distortion
	if !withH {
		v.H = nil
	}
	return v
}

// both reports whether m measured both speakers together (analysis.Both): neither side.
func (m *Measurement) both() bool { return m.Channel == analysis.Both }

// errNeedsOneSide refuses measurement id, of both speakers together, where what needs one side.
func errNeedsOneSide(id, what string) error {
	return fmt.Errorf("%w: %s measured both speakers together (L+R); %s needs one side: pick a left or right measurement", errBadRequest, id, what)
}

// summary is m without its impulse, for listings.
func (m *Measurement) summary() Measurement {
	s := *m
	s.H, s.Distortion = nil, nil
	return s
}

// chirper returns the live measurement connection, dialling it if there is none. It retries for a few seconds
// because the unit's :9000 opens a moment after setup mode engages.
func (g *Gateway) chirper(ctx context.Context) (*measure.Chirper, error) {
	if g.cfg.MeasureURL == "" {
		return nil, errors.New("measurement server not configured")
	}
	h := &g.measure
	h.mu.Lock()
	c, gen := h.chirper, h.gen
	h.mu.Unlock()
	if c != nil {
		select {
		case <-c.Done(): // the unit dropped it (setup mode ended under us); dial afresh
			g.dropChirper(c)
		default:
			return c, nil
		}
	}
	opts := measure.Options{InsecureTLS: true, PollInterval: g.cfg.MeasurePoll} // :9000 presents a self-signed certificate
	for attempt := 1; ; attempt++ {
		dctx, cancel := context.WithTimeout(ctx, g.cfg.CallTimeout)
		c, err := measure.Open(dctx, g.cfg.MeasureURL, opts)
		cancel()
		if err == nil {
			h.mu.Lock()
			if h.gen != gen || ctx.Err() != nil { // setup mode ended while we were dialling
				h.mu.Unlock()
				c.Close()
				return nil, fmt.Errorf("measurement server: %w", context.Canceled)
			}
			h.chirper = c
			h.mu.Unlock()
			return c, nil
		}
		if attempt == measureDialTries || ctx.Err() != nil {
			return nil, fmt.Errorf("measurement server: %w", err)
		}
		g.log.Info("measurement server not reachable yet", "attempt", attempt, "err", err)
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("measurement server: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// dropChirper forgets c if it is still the current connection, and closes it.
func (g *Gateway) dropChirper(c *measure.Chirper) {
	h := &g.measure
	h.mu.Lock()
	if h.chirper == c {
		h.chirper = nil
	}
	h.mu.Unlock()
	c.Close()
}

// close stops any running sweep and ends the measurement connection.
func (h *measureHub) close() {
	h.mu.Lock()
	cancel, c := h.cancel, h.chirper
	h.chirper = nil
	h.gen++
	h.mu.Unlock()
	if cancel != nil {
		cancel() // the sweep goroutine clears its own state
	}
	if c != nil {
		c.Close()
	}
}

// begin claims the hub for one sweep and returns its context, or false if another sweep holds it.
func (h *measureHub) begin() (context.Context, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cancel != nil {
		return nil, false
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.stage = stageLevel
	return ctx, true
}

// end releases the hub after a sweep.
func (h *measureHub) end() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cancel != nil {
		h.cancel()
	}
	h.cancel, h.stage = nil, ""
}

func (h *measureHub) setStage(s measure.Stage) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stage = s
}

// stop cancels the running sweep, if any.
func (h *measureHub) stop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cancel != nil {
		h.cancel()
	}
}

func (g *Gateway) getMeasure(w http.ResponseWriter, r *http.Request) {
	h := &g.measure
	h.mu.Lock()
	connected := h.chirper != nil
	running := h.cancel != nil // claimed: a second sweep gets 409 and a stop cancels it, whatever stage it is in
	stage := h.stage
	h.mu.Unlock()
	list := h.store.list()
	out := make([]Measurement, len(list))
	for i, m := range list {
		out[i] = g.shown(m).summary()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"setup":        g.Snapshot().Source == unit.Setup,
		"connected":    connected,
		"running":      running,
		"stage":        string(stage),
		"maxSweepDb":   g.cfg.MaxSweepDB,
		"measurements": out,
	})
}

// postSweep runs one sweep: {"channel": 0–5 | -1 | -2, "levelDb": Master for the sweep, "name": label,
// "filter": "" | "flat" | "profile", "filterChannels": outputs the filter goes on, "filterProfile": the profile whose
// filter "profile" loads (default the active one), "purpose": "design" (default) | "validation", "tag": free text}. The unit must be in setup mode and the level
// at or below MaxSweepDB; the output rules are measure.Check's. The sweep itself runs detached from the request, so
// a client that gives up does not leave the unit mid-chirp with nobody to store the result.
func (g *Gateway) postSweep(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Channel        *int     `json:"channel"`
		LevelDB        *float64 `json:"levelDb"`
		Name           string   `json:"name"`
		Filter         string   `json:"filter"`
		FilterChannels []int    `json:"filterChannels"`
		FilterProfile  string   `json:"filterProfile"`
		contextRequest
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.Channel == nil || req.LevelDB == nil {
		fail(w, fmt.Errorf("%w: give channel and levelDb", errBadRequest))
		return
	}
	if err := req.contextRequest.check(); err != nil {
		fail(w, err)
		return
	}
	mreq := measure.Request{Channel: *req.Channel, FilterChannels: req.FilterChannels}
	switch req.Filter {
	case "":
	case "flat":
		mreq.Filter = measure.UnitImpulse(measureFilterTaps)
	case "profile":
	default:
		fail(w, fmt.Errorf("%w: filter must be \"\" (none), \"flat\" or \"profile\"", errBadRequest))
		return
	}
	if req.FilterProfile != "" && req.Filter != "profile" {
		fail(w, fmt.Errorf("%w: filterProfile goes with filter \"profile\"", errBadRequest))
		return
	}
	if g.Snapshot().Source != unit.Setup {
		fail(w, fmt.Errorf("%w: unit is not in setup mode", errConflict))
		return
	}
	level := *req.LevelDB
	if math.IsNaN(level) || math.IsInf(level, 0) || level > g.cfg.MaxSweepDB {
		fail(w, fmt.Errorf("%w: a sweep runs at %g dB at most, not %g", errBadRequest, g.cfg.MaxSweepDB, level))
		return
	}
	filterProfile, filterBypassed := "", false
	if req.Filter == "profile" {
		if err := checkMeasureFilterChannels(mreq); err != nil {
			fail(w, err) // refused before the profile is exported
			return
		}
		taps, name, byp, err := g.profileMeasureFilter(r.Context(), req.FilterProfile, req.FilterChannels)
		if err != nil {
			fail(w, err)
			return
		}
		mreq.Filter, filterProfile, filterBypassed = taps, name, byp
	}
	if err := measure.Check(mreq); err != nil {
		fail(w, err) // refused before the volume changes or anything reaches the unit
		return
	}
	sctx, ok := g.measure.begin()
	if !ok {
		fail(w, fmt.Errorf("%w: a sweep is already running", errConflict))
		return
	}
	// From here the hub is ours; the goroutine releases it (before it answers, so a reply never races a stale
	// "running"), which a dropped request could not do.
	done := make(chan sweepOutcome, 1)
	go func() {
		mctx := g.captureContext(req.contextRequest, chainFor(req.Filter))
		mctx.FilterProfile, mctx.FilterBypassed = filterProfile, filterBypassed
		if mreq.Filter != nil {
			mctx.Outputs = slices.Clone(req.FilterChannels)
		}
		out := g.runSweep(sctx, mreq, level, req.Name, req.Filter, mctx)
		g.measure.end()
		done <- out
	}()
	select {
	case out := <-done:
		switch {
		case errors.Is(out.err, context.Canceled):
			fail(w, fmt.Errorf("%w: sweep stopped", errConflict))
		case out.err != nil:
			fail(w, out.err)
		default:
			writeJSON(w, http.StatusOK, g.shown(out.m).view(0, false))
		}
	case <-r.Context().Done():
		// The sweep carries on and its result is stored; the log is the only place its outcome can go.
		go func() {
			if out := <-done; out.err != nil {
				g.log.Warn("sweep failed after its request was abandoned", "err", out.err)
			} else {
				g.log.Info("sweep finished after its request was abandoned", "id", out.m.ID)
			}
		}()
	}
}

type sweepOutcome struct {
	m   *Measurement
	err error
}

// runSweep sets Master, plays the sweep and stores the result. sctx is the sweep's own context: a stop cancels it,
// and nothing here is bound to the request, which may be gone.
// mctx is the playback context, captured as the sweep starts; its Master is the level the sweep is set to here.
func (g *Gateway) runSweep(sctx context.Context, mreq measure.Request, level float64, name, filter string, mctx *MeasureContext) sweepOutcome {
	c := g.unitClient()
	if c == nil {
		return sweepOutcome{err: errOffline}
	}
	vctx, cancel := context.WithTimeout(sctx, g.cfg.CallTimeout)
	applied, err := g.vol.set(vctx, absolute(level), func() float64 { return g.Snapshot().VolumeDB }, c.SetVolume)
	cancel()
	if err != nil {
		return sweepOutcome{err: fmt.Errorf("set sweep level: %w", err)}
	}
	ch, err := g.chirper(sctx)
	if err != nil {
		return sweepOutcome{err: err}
	}
	at := time.Now()
	im, err := ch.Sweep(sctx, mreq, g.measure.setStage)
	if err != nil {
		select {
		case <-ch.Done():
			g.dropChirper(ch) // the connection went with the error; the next sweep dials again
		default:
		}
		return sweepOutcome{err: err}
	}
	m := &Measurement{
		Name: name, Channel: im.Channel, LevelDB: applied, Filter: filter, At: at, FS: im.FS,
		MicPeakDBFS: im.MicPeakDBFS, Method: im.Method, Analysis: measure.Analyse(im.H, im.FS), H: im.H, Context: mctx,
	}
	if mctx != nil && !mctx.Offline {
		mctx.VolumeDB = &applied
	}
	if err := g.measure.store.put(m); err != nil {
		return sweepOutcome{err: fmt.Errorf("store measurement: %w", err)}
	}
	if err := g.measure.store.putRaw(m.ID, im.Mic, im.Chirp); err != nil {
		g.log.Warn("raw sweep not kept", "id", m.ID, "err", err) // the measurement itself is stored
	}
	return sweepOutcome{m: m}
}

func (g *Gateway) postSweepStop(w http.ResponseWriter, r *http.Request) {
	g.measure.stop()
	writeJSON(w, http.StatusOK, map[string]bool{"stopped": true})
}

// getMeasurement returns one measurement with its impulse; ?gate=<ms> overrides the window, and ?h=0 leaves the
// impulse out (a client re-windowing a measurement it already holds needs only the response).
func (g *Gateway) getMeasurement(w http.ResponseWriter, r *http.Request) {
	m, ok := g.measure.store.get(r.PathValue("id"))
	if !ok {
		fail(w, fmt.Errorf("%w: no measurement %q", errNotFound, r.PathValue("id")))
		return
	}
	var gate float64
	if q := r.URL.Query().Get("gate"); q != "" {
		v, err := strconv.ParseFloat(q, 64)
		if err != nil || v <= 0 || math.IsInf(v, 0) {
			fail(w, fmt.Errorf("%w: gate must be a positive number of milliseconds", errBadRequest))
			return
		}
		gate = v
	}
	writeJSON(w, http.StatusOK, g.shown(m).view(gate, r.URL.Query().Get("h") != "0"))
}

// getMeasurementWAV downloads the impulse as a float WAV, which REW imports as an impulse response.
func (g *Gateway) getMeasurementWAV(w http.ResponseWriter, r *http.Request) {
	m, ok := g.measure.store.get(r.PathValue("id"))
	if !ok {
		fail(w, fmt.Errorf("%w: no measurement %q", errNotFound, r.PathValue("id")))
		return
	}
	name := fileName(m.Name)
	if name == "" {
		name = m.ID
	}
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, name+".wav"))
	_, _ = w.Write(measure.WAV(m.H, m.FS))
}

func (g *Gateway) deleteMeasurement(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := g.measure.store.remove(id); err != nil {
		fail(w, err)
		return
	}
	// IDs are times and can come back (a sweep in the same second after a delete): the notes must not pass to it.
	if err := g.prefsHook(func(p *prefs.Store) error { return p.Remove(prefs.Measurement, id, "measurement deleted") }); err != nil {
		fail(w, fmt.Errorf("the measurement was deleted, but its notes could not be set aside: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
}

// maxMeasurementName bounds a measurement's name, in characters.
const maxMeasurementName = 128

// patchMeasurement changes what may change about a stored measurement: {"name"?, "archived"?, "context"?: {"subject"}}
// → its summary. The subject puts right what a measurement measured when the page that took it said wrong (or
// nothing), and is recorded as set by hand (context.subjectSet), so it stands against any correction made when
// reading; a measurement without a context has nothing to put it in (409). The ID stays, so the groups, notes,
// comparisons and contexts that name it are untouched.
func (g *Gateway) patchMeasurement(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name     *string `json:"name"`
		Archived *bool   `json:"archived"`
		Context  *struct {
			Subject *string `json:"subject"`
		} `json:"context"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.Name == nil && req.Archived == nil && req.Context == nil {
		fail(w, fmt.Errorf("%w: give a name, archived and/or context.subject", errBadRequest))
		return
	}
	if req.Context != nil {
		if req.Context.Subject == nil {
			fail(w, fmt.Errorf("%w: context: only its subject can change; give it", errBadRequest))
			return
		}
		if err := validate.CheckSubject(*req.Context.Subject); err != nil {
			fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
			return
		}
		if m, ok := g.measure.store.get(r.PathValue("id")); ok && m.Context == nil {
			fail(w, fmt.Errorf("%w: measurement %q has no context to keep a subject in (it is older than contexts, or an import)", errConflict, m.ID))
			return
		}
	}
	var name string
	if req.Name != nil {
		name = strings.TrimSpace(*req.Name)
		switch {
		case name == "":
			fail(w, fmt.Errorf("%w: give the measurement a name", errBadRequest))
			return
		case !utf8.ValidString(name):
			fail(w, fmt.Errorf("%w: the name is not valid UTF-8", errBadRequest))
			return
		case utf8.RuneCountInString(name) > maxMeasurementName:
			fail(w, fmt.Errorf("%w: the name is longer than %d characters", errBadRequest, maxMeasurementName))
			return
		case strings.IndexFunc(name, unicode.IsControl) >= 0:
			fail(w, fmt.Errorf("%w: the name must not contain control characters", errBadRequest))
			return
		}
	}
	m, err := g.measure.store.update(r.PathValue("id"), func(m *Measurement) {
		if req.Name != nil {
			m.Name = name
		}
		if req.Archived != nil {
			m.Archived = *req.Archived
		}
		if req.Context != nil && m.Context != nil {
			c := *m.Context // never written through: readers may hold the old one
			// Set by hand: recorded, so reading never corrects it again (a seat loop's take is otherwise read as
			// the seat whatever is stored).
			c.Subject, c.SubjectSet = *req.Context.Subject, true
			m.Context = &c
		}
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, g.shown(m).summary())
}

// fileName keeps the characters of s that are safe in a download name and on every file system.
func fileName(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		case r == ' ':
			return '_'
		}
		return -1
	}, strings.TrimSpace(s))
}

// measureStore keeps measurements in memory and, when dir is set, one JSON file each on disk. The file is written
// before the entry exists, so a measurement the store reports is one that will survive a restart.
type measureStore struct {
	dir string

	mu    sync.Mutex
	items map[string]*Measurement
	dist  distCache // prepared distortion analyses, by ID
	gen   uint64    // generation
}

func newMeasureStore(dir string) *measureStore {
	return &measureStore{dir: dir, items: map[string]*Measurement{}}
}

// load reads every stored file. A missing directory is an empty store; a file that does not parse is an error, but
// the rest still load.
func (s *measureStore) load() error {
	if s.dir == "" {
		return nil
	}
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.dir, e.Name()))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var m Measurement
		if err := json.Unmarshal(b, &m); err != nil || len(m.H) == 0 {
			errs = append(errs, fmt.Errorf("%s: not a measurement (%v)", e.Name(), err))
			continue
		}
		// The file name is the identity: it is what remove() deletes and what put() checks against, so a renamed
		// or duplicated file must not hide behind the ID it carries inside.
		m.ID = strings.TrimSuffix(e.Name(), ".json")
		s.items[m.ID] = &m
	}
	return errors.Join(errs...)
}

// put assigns m an ID and stores it. The ID is the UTC time of the sweep and its output, with a counter when a
// second sweep lands in the same second.
func (s *measureStore) put(m *Measurement) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	base := m.At.UTC().Format("20060102-150405") + "-ch" + channelLabel(m.Channel)
	id := base
	for n := 2; ; n++ {
		if _, taken := s.items[id]; !taken && !s.fileExists(id) {
			break
		}
		id = fmt.Sprintf("%s-%d", base, n)
	}
	m.ID = id
	if err := s.write(m); err != nil {
		return err
	}
	s.items[id] = m
	s.gen++
	return nil
}

// generation counts the changes made to the stored measurements (one stored, changed or removed): what was computed
// from them at one generation holds while it stands.
func (s *measureStore) generation() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

// write puts m's file in place (a temporary file, then a rename, so a crash never leaves half a measurement).
// Nothing is written without a directory. The caller holds s.mu.
func (s *measureStore) write(m *Measurement) error {
	if s.dir == "" {
		return nil
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	path := filepath.Join(s.dir, m.ID+".json")
	if err := os.WriteFile(path+".tmp", b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		os.Remove(path + ".tmp")
		return err
	}
	return nil
}

// update applies fn to a copy of measurement id and keeps the copy once it is on disk; errNotFound if there is none.
// Readers holding the earlier value keep a consistent one: the stored pointer is replaced, never written through.
func (s *measureStore) update(id string, fn func(m *Measurement)) (*Measurement, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.items[id]
	if !ok {
		return nil, fmt.Errorf("%w: no measurement %q", errNotFound, id)
	}
	next := *cur
	fn(&next)
	if err := s.write(&next); err != nil {
		return nil, fmt.Errorf("%w: measurement %q not saved: %v", errStorage, id, err)
	}
	s.items[id] = &next
	s.gen++
	return &next, nil
}

// rawExt names the companion file holding a sweep's raw mic period and chirp. It is not ".json", so load() does
// not take it for a measurement.
const rawExt = ".raw"

// putRaw keeps a sweep's raw mic period and chirp next to its measurement, for re-deriving or diagnosing it later.
// Nothing is written when there is no directory or no raw data.
func (s *measureStore) putRaw(id string, mic, chirp []float64) error {
	if s.dir == "" || len(mic) == 0 {
		return nil
	}
	b, err := json.Marshal(map[string][]float64{"mic": mic, "chirp": chirp})
	if err != nil {
		return err
	}
	path := filepath.Join(s.dir, id+rawExt)
	if err := os.WriteFile(path+".tmp", b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		os.Remove(path + ".tmp")
		return err
	}
	return nil
}

// getRaw reads the raw companion putRaw kept for id. The error wraps os.ErrNotExist when there is none: an imported
// measurement, a sweep from before companions were kept, or a store without a directory. A file that cannot be read
// is errStorage; content that is not a companion is measure.ErrUnusable.
func (s *measureStore) getRaw(id string) (mic, chirp []float64, err error) {
	if s.dir == "" {
		return nil, nil, os.ErrNotExist
	}
	b, err := os.ReadFile(filepath.Join(s.dir, id+rawExt))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %s%s cannot be read: %v", errStorage, id, rawExt, err)
	}
	var raw struct{ Mic, Chirp []float64 }
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, nil, fmt.Errorf("%w: %s%s is not a raw sweep: %v", measure.ErrUnusable, id, rawExt, err)
	}
	return raw.Mic, raw.Chirp, nil
}

// distortionInput is the prepared distortion analysis of measurement id (sample rate fs), from the cache or from its
// raw companion. errNotFound when the measurement or its companion is gone.
func (s *measureStore) distortionInput(id string, fs int) (*measure.DistortionInput, error) {
	if in := s.dist.get(id); in != nil {
		return in, nil
	}
	mic, chirp, err := s.getRaw(id)
	if errors.Is(err, os.ErrNotExist) {
		if _, ok := s.get(id); !ok { // deleted since the caller looked it up
			return nil, fmt.Errorf("%w: no measurement %q", errNotFound, id)
		}
		return nil, fmt.Errorf("%w: measurement %q has no raw sweep data (only sweeps since raw companions were kept do; imports never)", errNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	in, err := measure.PrepareDistortion(mic, chirp, fs)
	if err != nil {
		return nil, err
	}
	s.mu.Lock() // remove() drops the entry under this lock, so a measurement deleted meanwhile is not cached
	defer s.mu.Unlock()
	if _, ok := s.items[id]; !ok {
		return nil, fmt.Errorf("%w: no measurement %q", errNotFound, id)
	}
	s.dist.put(id, in)
	return in, nil
}

// fileExists reports a file for id on disk, which may be one that failed to load; it is never overwritten.
func (s *measureStore) fileExists(id string) bool {
	if s.dir == "" {
		return false
	}
	for _, ext := range []string{".json", rawExt} { // a leftover raw companion also claims the ID
		if _, err := os.Stat(filepath.Join(s.dir, id+ext)); err == nil {
			return true
		}
	}
	return false
}

func (s *measureStore) get(id string) (*Measurement, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.items[id]
	return m, ok
}

// remove deletes a measurement and its file; errNotFound if there is none.
func (s *measureStore) remove(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[id]; !ok {
		return fmt.Errorf("%w: no measurement %q", errNotFound, id)
	}
	if s.dir != "" {
		if err := os.Remove(filepath.Join(s.dir, id+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Remove(filepath.Join(s.dir, id+rawExt)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err // the companion is optional, but one that cannot be removed would pair with a later sweep
		}
	}
	delete(s.items, id)
	s.dist.drop(id)
	s.gen++
	return nil
}

// count is how many measurements are stored.
func (s *measureStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.items)
}

// list returns every measurement, newest first.
func (s *measureStore) list() []*Measurement {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Measurement, 0, len(s.items))
	for _, m := range s.items {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.After(out[j].At)
		}
		return out[i].ID > out[j].ID
	})
	return out
}

// channelLabel names an output in an ID: its number, L/R for a whole side, LR for both sides together.
func channelLabel(ch int) string {
	switch ch {
	case analysis.Both:
		return "LR"
	case -1:
		return "L"
	case -2:
		return "R"
	}
	return strconv.Itoa(ch)
}
