package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/fim/odx/internal/jrpc"
	"github.com/fim/odx/internal/measure"
	"github.com/fim/odx/internal/origin"
	"github.com/fim/odx/internal/rew"
	"github.com/fim/odx/internal/unit"
	"github.com/fim/odx/internal/volumio"
)

// Handler returns the HTTP API, plus the UI at / and MCP at /mcp when configured.
func (g *Gateway) Handler() http.Handler {
	policy := origin.New(g.cfg.AllowedHosts)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, g.public(g.Snapshot())) })
	mux.HandleFunc("GET /api/events", g.events)
	mux.HandleFunc("GET /api/levels", g.levelsEvents)
	mux.HandleFunc("GET /api/diag", g.getDiagList)
	mux.HandleFunc("GET /api/diag/{id}", g.getDiagLog)
	mux.HandleFunc("POST /api/volume", g.postVolume)
	mux.HandleFunc("POST /api/mute", g.postMute)
	mux.HandleFunc("POST /api/source", g.postSource)
	mux.HandleFunc("POST /api/setup", g.notAuditioning(g.postSetup))
	mux.HandleFunc("POST /api/profile", g.notBlind(g.notAuditioning(g.postProfile)))
	mux.HandleFunc("POST /api/profile/bypass", g.notBlind(g.notAuditioning(g.postProfileBypass)))
	mux.HandleFunc("POST /api/profile/rename", g.notBlind(g.notAuditioning(g.postProfileRename)))
	mux.HandleFunc("POST /api/profile/duplicate", g.notBlind(g.notAuditioning(g.postProfileDuplicate)))
	mux.HandleFunc("POST /api/profile/delete", g.notBlind(g.notAuditioning(g.postProfileDelete)))
	mux.HandleFunc("GET /api/profile/export", g.getProfileExport)
	mux.HandleFunc("GET /api/profile/measurements", g.getProfileMeasurements)
	mux.HandleFunc("GET /api/profile/outputs", g.notBlind(g.getProfileOutputs))
	mux.HandleFunc("POST /api/profile/import", g.notBlind(g.notAuditioning(g.postProfileImport)))
	mux.HandleFunc("POST /api/trim", g.notBlind(g.notAuditioning(g.postTrim)))
	mux.HandleFunc("POST /api/delay", g.notBlind(g.notAuditioning(g.postDelay)))
	mux.HandleFunc("PUT /api/peq", g.notBlind(g.notAuditioning(g.putPEQ)))
	mux.HandleFunc("GET /api/peq/limits", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, http.StatusOK, unit.PEQBandLimits) })
	mux.HandleFunc("POST /api/peq/import", g.notBlind(g.notAuditioning(g.importREW)))
	mux.HandleFunc("POST /api/peq/import/preview", g.notBlind(g.previewREW))
	mux.HandleFunc("GET /api/peq/sets", g.getEQSets)
	mux.HandleFunc("PUT /api/peq/sets/{name}", g.notBlind(g.putEQSet))
	mux.HandleFunc("DELETE /api/peq/sets/{name}", g.deleteEQSet)
	mux.HandleFunc("POST /api/peq/sets/{name}/apply", g.notBlind(g.notAuditioning(g.applyEQSet)))
	mux.HandleFunc("POST /api/peq/sets/{name}/rename", g.notBlind(g.renameEQSet))
	mux.HandleFunc("POST /api/peq/off", g.notBlind(g.notAuditioning(g.postEQOff)))
	mux.HandleFunc("POST /api/peq/on", g.notBlind(g.notAuditioning(g.postEQOn)))
	mux.HandleFunc("POST /api/undo", g.notBlind(g.notAuditioning(g.postUndo)))
	mux.HandleFunc("POST /api/undo/drop", g.postUndoDrop)
	mux.HandleFunc("GET /api/measure", g.getMeasure)
	mux.HandleFunc("GET /api/measurements", g.getMeasurements)
	mux.HandleFunc("GET /api/runs", g.getRuns)
	mux.HandleFunc("GET /api/validate", g.getValidate)
	mux.HandleFunc("POST /api/measure/sweep", g.notAuditioning(g.postSweep))
	mux.HandleFunc("POST /api/measure/stop", g.postSweepStop)
	mux.HandleFunc("POST /api/measure/recording", g.postRecording)
	mux.HandleFunc("GET /api/sweep", g.getSweep)
	mux.HandleFunc("GET /api/sweep.wav", g.getSweepWAV)
	mux.HandleFunc("GET /api/mic/cal", g.getCals)
	mux.HandleFunc("POST /api/mic/cal", g.postCal)
	mux.HandleFunc("DELETE /api/mic/cal/{id}", g.deleteCal)
	mux.HandleFunc("GET /api/measure/{id}", g.getMeasurement)
	mux.HandleFunc("GET /api/measure/{id}/wav", g.getMeasurementWAV)
	mux.HandleFunc("GET /api/measure/{id}/waterfall", g.getWaterfall)
	mux.HandleFunc("GET /api/measure/{id}/spectrogram", g.getSpectrogram)
	mux.HandleFunc("GET /api/measure/{id}/detail", g.getDetail)
	mux.HandleFunc("GET /api/measure/{id}/response", g.getResponse)
	mux.HandleFunc("GET /api/measure/{id}/decay", g.getDecay)
	mux.HandleFunc("GET /api/measure/{id}/distortion", g.getDistortion)
	mux.HandleFunc("DELETE /api/measure/{id}", g.deleteMeasurement)
	mux.HandleFunc("PATCH /api/measure/{id}", g.patchMeasurement)
	mux.HandleFunc("GET /api/info", g.getInfo)
	mux.HandleFunc("GET /api/measure-groups", g.getGroups)
	mux.HandleFunc("PUT /api/measure-groups/{name}", g.putGroup)
	mux.HandleFunc("DELETE /api/measure-groups/{name}", g.deleteGroup)
	mux.HandleFunc("POST /api/measure-groups/{name}/rename", g.renameGroup)
	mux.HandleFunc("GET /api/measure-groups/{name}/average", g.getGroupAverage)
	mux.HandleFunc("POST /api/correct/preview", g.postCorrectPreview)
	mux.HandleFunc("POST /api/correct/install", g.notBlind(g.notAuditioning(g.postCorrectInstall)))
	mux.HandleFunc("GET /api/roomeq/targets", g.getRoomEQTargets)
	mux.HandleFunc("POST /api/roomeq/targets/import", g.postRoomEQTargetImport)
	mux.HandleFunc("POST /api/roomeq/preview", g.postRoomEQPreview)
	mux.HandleFunc("POST /api/roomeq/apply", g.notBlind(g.notAuditioning(g.postRoomEQApply)))
	mux.HandleFunc("POST /api/import/fir", g.notBlind(g.notAuditioning(g.postImportFIR)))
	mux.HandleFunc("POST /api/import/measurement", g.postImportMeasurement)
	mux.HandleFunc("GET /api/status", g.getStatus)
	g.restoreRoutes(mux)
	g.compareRoutes(mux)
	g.auditionRoutes(mux)
	g.prefsRoutes(mux)
	g.playRoutes(mux)
	g.autoRoutes(mux)
	g.liveRoutes(mux, policy)
	g.streamerRoutes(mux)
	mux.HandleFunc("GET /api/stream", g.getStream)
	mux.HandleFunc("POST /api/stream/{cmd}", g.postStream)
	if g.cfg.UI != nil {
		mux.Handle("GET /", http.FileServerFS(g.cfg.UI))
	}
	api := sameOriginJSON(policy, g.gateWrites(mux, g.restoreRuns(mux)))
	if g.cfg.MCP == nil {
		return api
	}
	m := g.cfg.MCP(api)
	if m == nil {
		return api
	}
	root := http.NewServeMux()
	root.Handle("/mcp", m)
	root.Handle("/", api)
	return root
}

// sameOriginJSON guards every write against cross-site requests: the gateway has no login, so a page on another
// origin must not be able to change the unit. Writes must be JSON (which forces a CORS preflight for cross-origin
// fetches) and pass the origin policy (internal/origin), which also refuses a DNS-rebinding page.
func sameOriginJSON(policy *origin.Policy, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
			writeJSON(w, http.StatusUnsupportedMediaType, apiError{Error: "writes must be sent as application/json"})
			return
		}
		if !policy.Allowed(r) {
			writeJSON(w, http.StatusForbidden, apiError{Error: "cross-origin writes are not allowed (a page served under another name can be allowed with serve --allowed-host)"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

type apiError struct {
	Error string `json:"error"`
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// fail maps an error to an HTTP status: bad input 400, safety limits and stored data an analysis cannot use 422, unit
// offline 503, unit-side failure 502.
func fail(w http.ResponseWriter, err error) {
	code := http.StatusBadGateway
	switch {
	case errors.Is(err, errBadRequest), errors.Is(err, unit.ErrInvalid), errors.Is(err, measure.ErrRefused):
		code = http.StatusBadRequest
	case errors.Is(err, errNotFound):
		code = http.StatusNotFound
	case errors.Is(err, errForbidden):
		code = http.StatusForbidden
	case errors.Is(err, errConflict), errors.Is(err, measure.ErrBusy):
		code = http.StatusConflict
	case errors.Is(err, unit.ErrAboveCeiling), errors.Is(err, measure.ErrUnusable), errors.Is(err, errUnprocessable):
		code = http.StatusUnprocessableEntity
	case errors.Is(err, errOffline), errors.Is(err, jrpc.ErrClosed), errors.Is(err, errUnavailable):
		code = http.StatusServiceUnavailable
	case errors.Is(err, context.DeadlineExceeded):
		code = http.StatusGatewayTimeout
	case errors.Is(err, errStorage):
		code = http.StatusInternalServerError
	}
	writeJSON(w, code, apiError{Error: err.Error()})
}

var (
	errBadRequest = errors.New("bad request")
	errNotFound   = errors.New("not found")
	// errForbidden is a request without the right to what it asks (a wrong token): 403.
	errForbidden = errors.New("forbidden")
	errConflict  = errors.New("conflict")
	// errUnavailable is something a request needs that is not there now (no streamer, no music folder, a microphone that delivers nothing).
	errUnavailable = errors.New("unavailable")
	// errStorage is the gateway's own file that cannot be used (unreadable, so never overwritten): 500.
	errStorage = errors.New("storage")
)

func decode(r *http.Request, into any) error { return decodeLimit(r, into, 1<<20) }

func decodeLimit(r *http.Request, into any, limit int64) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		if tooBig := (*http.MaxBytesError)(nil); errors.As(err, &tooBig) {
			return fmt.Errorf("%w: the request is larger than %d MB", errBadRequest, limit>>20)
		}
		return fmt.Errorf("%w: %v", errBadRequest, err)
	}
	return nil
}

// write runs op against the live unit with the configured timeout.
func (g *Gateway) write(r *http.Request, op func(ctx context.Context, c *unit.Client) error) error {
	c := g.unitClient()
	if c == nil {
		return errOffline
	}
	ctx, cancel := context.WithTimeout(r.Context(), g.cfg.CallTimeout)
	defer cancel()
	err := op(ctx, c)
	// Who asked, for every write: a change on the unit nobody can account for (setup mode turning on by itself, seen
	// 2026-11-14) is then a line in the log, not a mystery.
	attrs := []any{"op", r.Method + " " + r.URL.Path, "from", r.RemoteAddr, "agent", r.UserAgent()}
	if run := r.Header.Get("X-Odx-Run"); run != "" {
		attrs = append(attrs, "run", run)
	}
	if err != nil {
		attrs = append(attrs, "err", err)
	}
	g.log.Info("unit write", attrs...)
	return err
}

func (g *Gateway) postVolume(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DB    *float64 `json:"db"`
		Delta *float64 `json:"delta"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if (req.DB == nil) == (req.Delta == nil) {
		fail(w, fmt.Errorf("%w: give exactly one of db or delta", errBadRequest))
		return
	}
	// During a blind comparison clients see the listener's base volume, never Master (it carries the offset that
	// would identify the contender): an absolute level is a base, set with the offset in effect kept under it.
	applied, blind := g.blindVolume()
	vreq := relative(0)
	if req.DB != nil {
		vreq = absolute(*req.DB)
		if blind {
			vreq = absolute(*req.DB + applied)
		}
	} else {
		vreq = relative(*req.Delta)
	}
	var got float64
	err := g.write(r, func(ctx context.Context, c *unit.Client) error {
		var err error
		got, err = g.vol.set(ctx, vreq, func() float64 { return g.Snapshot().VolumeDB }, c.SetVolume)
		return err
	})
	if err != nil {
		fail(w, err)
		return
	}
	if blind {
		got -= applied
	}
	writeJSON(w, http.StatusOK, map[string]float64{"volumeDb": got})
}

func (g *Gateway) postMute(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Muted  *bool `json:"muted"`
		Toggle bool  `json:"toggle"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if (req.Muted == nil) == !req.Toggle {
		fail(w, fmt.Errorf("%w: give exactly one of muted or toggle", errBadRequest))
		return
	}
	// The firmware clears mute while a source switch settles (API-MAP §3.4), so a mute sent inside that window would
	// be undone. Any mute request is held until the switch has settled; the wait does not count against the call
	// timeout.
	if req.Muted == nil || *req.Muted || req.Toggle {
		if wait := g.sourceSettleRemaining(); wait > 0 {
			select {
			case <-time.After(wait):
			case <-r.Context().Done():
				fail(w, r.Context().Err())
				return
			}
		}
	}
	var muted bool
	err := g.write(r, func(ctx context.Context, c *unit.Client) error {
		g.muteMu.Lock() // serialise mute writes so a toggle builds on the previous command
		defer g.muteMu.Unlock()
		muted = !g.Snapshot().Muted
		if time.Since(g.muteAt) < commandedWindow {
			muted = !g.muteLast
		}
		if req.Muted != nil {
			muted = *req.Muted
		}
		if err := c.SetMute(ctx, muted, g.Snapshot().Muted); err != nil {
			return err
		}
		g.confirmMute(muted)
		g.muteLast, g.muteAt = muted, time.Now()
		return nil
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"muted": muted})
}

func (g *Gateway) postSource(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Source string `json:"source"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	// By canonical name, alias or shown name (local, the unit's own or default), case-insensitively; a name that fits
	// two inputs is refused.
	labels := g.currentLabels()
	src, err := unit.MatchSource(req.Source, labels)
	if err != nil {
		fail(w, err)
		return
	}
	err = g.write(r, func(ctx context.Context, c *unit.Client) error { return g.switchSource(ctx, c, src) })
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"source": src, "label": labels[src].Label})
}

// switchSource writes the input (Control 0–8 only, through unit.SetSource) and records it as ours.
func (g *Gateway) switchSource(ctx context.Context, c *unit.Client, src unit.Source) error {
	g.mu.Lock()
	g.lastSourceAt = time.Now()
	g.mu.Unlock()
	if err := c.SetSource(ctx, src); err != nil {
		return err
	}
	if idx, ok := unit.ControlIndex(src); ok { // SetSource used the same table, so this always holds
		g.update(func(s *Snapshot) bool { return g.confirmControl(s, idx) })
	}
	return nil
}

// postSetup enters or leaves the unit's setup (speaker calibration) mode: {"on": true|false}.
func (g *Gateway) postSetup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		On *bool `json:"on"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.On == nil {
		fail(w, fmt.Errorf("%w: give on: true or false", errBadRequest))
		return
	}
	err := g.write(r, func(ctx context.Context, c *unit.Client) error {
		if err := c.SetSetupMode(ctx, *req.On); err != nil {
			return err
		}
		idx := unit.ControlSetupOff
		if *req.On {
			idx = unit.ControlSetupOn
		}
		g.update(func(s *Snapshot) bool { return g.confirmControl(s, idx) })
		// The firmware changes several controls on a mode switch without pushing them; the session re-reads the
		// mixer SetupResync later, on whatever connection is current then.
		select {
		case g.resyncSoon <- struct{}{}:
		default:
		}
		return nil
	})
	if err != nil {
		fail(w, err)
		return
	}
	if !*req.On {
		g.measure.close() // the unit closes :9000 with setup mode; drop our end and any sweep on it
	}
	// With setup mode on, where DEQX's setup app is on this unit (the CLI says it; the pages have it in the state).
	out := map[string]any{"setup": *req.On}
	if *req.On && g.cfg.SetupURL != "" {
		out["setupUrl"] = g.cfg.SetupURL
	}
	writeJSON(w, http.StatusOK, out)
}

func (g *Gateway) postProfile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   string `json:"name"`
		Bypass bool   `json:"bypass"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if err := g.requireProfile(req.Name, req.Bypass); err != nil {
		fail(w, err)
		return
	}
	what := "Selected " + req.Name
	if req.Bypass {
		what += " (bypassed)"
	}
	g.profileOp(w, r, g.undoableProfile(what, func(ctx context.Context, c *unit.Client) error { return c.SelectProfile(ctx, req.Name, req.Bypass) }))
}

// postProfileBypass switches the active profile to its bypass version or back: {"on": true|false}. The active
// profile is read inside the profile operation, under the gateway's profile lock, so the client need not name it
// and no other profile operation can change it between the read and the write.
func (g *Gateway) postProfileBypass(w http.ResponseWriter, r *http.Request) {
	var req struct {
		On *bool `json:"on"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.On == nil {
		fail(w, fmt.Errorf("%w: give on: true or false", errBadRequest))
		return
	}
	// Checked before the operation too, so a refusal does not need the lock or a reload.
	if name := g.Snapshot().Profile; name == "" {
		fail(w, fmt.Errorf("%w: the unit has not reported an active profile", errConflict))
		return
	} else if err := g.requireProfile(name, *req.On); err != nil {
		fail(w, err)
		return
	}
	what := "Correction bypassed"
	if !*req.On {
		what = "Correction back on"
	}
	g.profileOp(w, r, g.undoableProfile(what, func(ctx context.Context, c *unit.Client) error {
		name := g.Snapshot().Profile
		if name == "" {
			return fmt.Errorf("%w: the unit has not reported an active profile", errConflict)
		}
		if err := g.requireProfile(name, *req.On); err != nil {
			return err
		}
		return c.SelectProfile(ctx, name, *req.On)
	}))
}

func (g *Gateway) postProfileRename(w http.ResponseWriter, r *http.Request) {
	var req struct{ From, To string }
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if err := g.requireProfile(req.From, false); err != nil {
		fail(w, err)
		return
	}
	g.profileOpWithin(w, r, g.cfg.CallTimeout, func(ctx context.Context, c *unit.Client) error {
		return c.RenameProfile(ctx, req.From, req.To)
	}, profileRename{req.From, req.To})
}

func (g *Gateway) postProfileDuplicate(w http.ResponseWriter, r *http.Request) {
	var req struct{ Name string }
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if err := g.requireProfile(req.Name, false); err != nil {
		fail(w, err)
		return
	}
	g.profileOp(w, r, func(ctx context.Context, c *unit.Client) error { return c.DuplicateProfile(ctx, req.Name) })
}

func (g *Gateway) postProfileDelete(w http.ResponseWriter, r *http.Request) {
	var req struct{ Name string }
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if err := g.requireProfile(req.Name, false); err != nil {
		fail(w, err)
		return
	}
	g.profileOp(w, r, func(ctx context.Context, c *unit.Client) error { return c.DeleteProfile(ctx, req.Name) })
}

// requireProfile checks the name against the unit's current profile list (and its bypass file, if asked for), so
// nothing reaches the unit's file operations for a profile that does not exist.
func (g *Gateway) requireProfile(name string, bypass bool) error {
	for _, p := range g.Snapshot().Profiles {
		if p.Name == name {
			if bypass && !p.HasBypass {
				return fmt.Errorf("%w: profile %q has no bypass version", errNotFound, name)
			}
			return nil
		}
	}
	return fmt.Errorf("%w: no profile named %q", errNotFound, name)
}

// profileOp runs a profile operation, then re-reads profile data so the response and the snapshot agree with the
// unit whatever the operation reported.
func (g *Gateway) profileOp(w http.ResponseWriter, r *http.Request, op func(ctx context.Context, c *unit.Client) error) {
	g.profileOpWithin(w, r, g.cfg.CallTimeout, op, profileRename{})
}

// profileRename names the profile a rename operation renames, so its EQ off state can follow it.
type profileRename struct{ from, to string }

// profileImport creates profile name through op (an import), first dropping any off state still filed under that
// name: it belonged to an earlier profile and must not turn the new one's EQ "off".
func (g *Gateway) profileImport(w http.ResponseWriter, r *http.Request, name string, op func(ctx context.Context, c *unit.Client) error) {
	g.profileOpWithin(w, r, g.cfg.TransferTimeout, func(ctx context.Context, c *unit.Client) error {
		if err := g.forgetProfile(name); err != nil {
			return err
		}
		g.dropUndoFor(name) // a profile imported under the snapshot's name is not the one it was taken on
		return op(ctx, c)
	}, profileRename{})
}

func profileNames(ps []unit.Profile) map[string]bool {
	out := make(map[string]bool, len(ps))
	for _, p := range ps {
		out[p.Name] = true
	}
	return out
}

// changedNames are the names in one list and not the other.
func changedNames(had, has map[string]bool) []string {
	var out []string
	for n := range had {
		if !has[n] {
			out = append(out, n)
		}
	}
	for n := range has {
		if !had[n] {
			out = append(out, n)
		}
	}
	return out
}

// operationGrace is how long a profile operation may keep running after its HTTP request has timed out. The unit
// finishes slow operations anyway (an import that timed out at 5 s still landed), so the gateway keeps waiting for
// the real answer and reloads the profile list when it arrives.
const operationGrace = 5 * time.Minute

// The EQ off stashes are filed by profile name, so after the reload they are reconciled with the new list
// (reconcileStashes): a rename carries them along, a deleted profile loses them, a new name starts with none. The
// favourites and notes are reconciled the same way (reconcilePrefs), a gone profile's notes kept as an orphan.
func (g *Gateway) profileOpWithin(w http.ResponseWriter, r *http.Request, timeout time.Duration, op func(ctx context.Context, c *unit.Client) error, rename profileRename) {
	c := g.unitClient()
	if c == nil {
		fail(w, errOffline)
		return
	}
	if !g.profileBusy.TryLock() {
		fail(w, fmt.Errorf("%w: another profile operation is still running on the unit; try again when it finishes", errConflict))
		return
	}
	done := make(chan error, 1)
	var abandoned atomic.Bool // set when the HTTP request stopped waiting
	go func() {
		defer g.profileBusy.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), operationGrace)
		defer cancel()
		had := profileNames(g.Snapshot().Profiles)
		err := op(ctx, c)
		// Reload even after an error: the unit's rename renames the files and still answers error -2
		// (API-MAP §4), so the list must come from the unit, not from what the answer implied.
		g.loadProfileData(context.Background(), c)
		has := profileNames(g.Snapshot().Profiles)
		g.cmp.forgetProfiles(changedNames(had, has)...) // a comparison's cached filters of a gone or new name are stale
		g.dropUndoFor(changedNames(had, has)...)
		if serr := g.reconcileStashes(had, has, rename.from, rename.to); serr != nil {
			g.log.Error("profile operation: the EQ off states could not be updated", "path", r.URL.Path, "err", serr)
			err = errors.Join(err, fmt.Errorf("the EQ off states could not be updated: %w", serr))
		}
		if perr := g.reconcilePrefs(had, has, rename.from, rename.to); perr != nil {
			g.log.Error("profile operation: the favourites and notes could not be updated", "path", r.URL.Path, "err", perr)
			err = errors.Join(err, fmt.Errorf("the favourites and notes could not be updated: %w", perr))
		}
		if abandoned.Load() {
			// Nobody is waiting for this answer any more; the log is the only place it can go.
			if err != nil {
				g.log.Error("profile operation failed after its request timed out", "path", r.URL.Path, "err", err)
			} else {
				g.log.Info("profile operation finished after its request timed out", "path", r.URL.Path)
			}
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, http.StatusOK, g.public(g.Snapshot()))
	case <-time.After(timeout):
		abandoned.Store(true)
		writeJSON(w, http.StatusGatewayTimeout, apiError{Error: fmt.Sprintf("the unit has not answered after %s; it is probably still working, and the profile list will update when it finishes", timeout)})
	case <-r.Context().Done():
		abandoned.Store(true)
	}
}

func (g *Gateway) postTrim(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Channel  *int     `json:"channel"`
		DB       *float64 `json:"db"`
		Muted    *bool    `json:"muted"`
		Inverted *bool    `json:"inverted"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.Channel == nil || (req.DB == nil && req.Muted == nil && req.Inverted == nil) {
		fail(w, fmt.Errorf("%w: give channel and at least one of db, muted, inverted", errBadRequest))
		return
	}
	err := g.write(r, func(ctx context.Context, c *unit.Client) error {
		if req.DB != nil {
			if _, err := c.SetTrim(ctx, *req.Channel, *req.DB); err != nil {
				return err
			}
		}
		if req.Muted != nil {
			if err := c.SetTrimMute(ctx, *req.Channel, *req.Muted); err != nil {
				return err
			}
		}
		if req.Inverted != nil {
			return c.SetTrimInvert(ctx, *req.Channel, *req.Inverted)
		}
		return nil
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (g *Gateway) postDelay(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Channel *int `json:"channel"`
		Samples *int `json:"samples"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.Channel == nil || req.Samples == nil {
		fail(w, fmt.Errorf("%w: give channel and samples", errBadRequest))
		return
	}
	err := g.write(r, func(ctx context.Context, c *unit.Client) error {
		if err := c.SetDelay(ctx, *req.Channel, *req.Samples); err != nil {
			return err
		}
		d, err := c.Delays(ctx) // delays are not pushed; re-read them
		if err != nil {
			return err
		}
		g.update(func(s *Snapshot) bool { changed := s.Delays != d; s.Delays = d; return changed })
		return nil
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][8]int{"delays": g.Snapshot().Delays})
}

func (g *Gateway) putPEQ(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Bands []unit.Band `json:"bands"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	err := g.write(r, func(ctx context.Context, c *unit.Client) error {
		g.peqMu.Lock()
		defer g.peqMu.Unlock()
		return g.undoableLocked(ctx, c, "EQ edited", func() error { return g.writePEQLocked(ctx, c, req.Bands) })
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]unit.Band{"bands": g.Snapshot().PEQ})
}

// getProfileExport downloads a profile as an importable .deqx-profile.json document.
func (g *Gateway) getProfileExport(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if err := g.requireProfile(name, false); err != nil {
		fail(w, err)
		return
	}
	c := g.unitClient()
	if c == nil {
		fail(w, errOffline)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), g.cfg.TransferTimeout) // the export carries the filter and measurements
	defer cancel()
	p, err := c.ExportProfile(ctx, name)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, name+".deqx-profile.json"))
	writeJSON(w, http.StatusOK, p)
}

// getProfileMeasurements returns a profile's stored measured and verification data, raw ({"measured": …,
// "verification": …}, null when absent). Read-only.
func (g *Gateway) getProfileMeasurements(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if err := g.requireProfile(name, false); err != nil {
		fail(w, err)
		return
	}
	c := g.unitClient()
	if c == nil {
		fail(w, errOffline)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), g.cfg.TransferTimeout)
	defer cancel()
	m, err := c.Measurements(ctx, name)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// postProfileImport uploads a profile document. Its FIR must pass fir.DefaultRules (tweeter high-pass, gain, length,
// format), on the filter and on the bypass filter if the document carries one; the tweeterRequest fields set the
// tweeter rule's edge or state that the high outputs drive full-range speakers (import.go).
func (g *Gateway) postProfileImport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Profile map[string]any `json:"profile"`
		Name    string         `json:"name"`
		tweeterRequest
	}
	if err := decodeLimit(r, &req, 32<<20); err != nil {
		fail(w, err)
		return
	}
	rules, err := req.rules()
	if err != nil {
		fail(w, err)
		return
	}
	if req.Profile == nil {
		fail(w, fmt.Errorf("%w: give the profile document in \"profile\"", errBadRequest))
		return
	}
	if req.Name == "" {
		req.Name, _ = req.Profile["profileName"].(string)
	}
	if g.requireProfile(req.Name, false) == nil {
		fail(w, fmt.Errorf("%w: a profile named %q already exists; choose another name", errConflict, req.Name))
		return
	}
	if _, err := unit.ValidateImport(req.Profile, req.Name, rules); err != nil {
		fail(w, err) // refused before the unit is involved at all
		return
	}
	g.noteLiftedTweeterRule(rules, r.URL.Path, req.Name)
	g.profileImport(w, r, req.Name, func(ctx context.Context, c *unit.Client) error {
		return c.ImportProfile(ctx, req.Profile, req.Name, rules)
	})
}

// importREW loads a REW "Export filter settings as text" file into the PEQ. channel "" applies the bands to both
// channels, "L" or "R" to one. Unless append is set, the bands already on that channel are replaced and the other
// channel's bands are kept, so left and right exports can be loaded one after the other.
func (g *Gateway) importREW(w http.ResponseWriter, r *http.Request) { g.rewImport(w, r, false) }

// previewREW is importREW's dry run as a route of its own: it writes nothing, so it needs no write class.
func (g *Gateway) previewREW(w http.ResponseWriter, r *http.Request) { g.rewImport(w, r, true) }

func (g *Gateway) rewImport(w http.ResponseWriter, r *http.Request, preview bool) {
	var req struct {
		Text    string `json:"text"`
		Channel string `json:"channel"`
		Append  bool   `json:"append"`
		// DryRun answers the bands the import would leave on the unit, from the bands it has now, and sends nothing:
		// the page shows them for review, then writes them with PUT /api/peq.
		DryRun bool `json:"dryRun"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.Channel != "" && req.Channel != "L" && req.Channel != "R" {
		fail(w, fmt.Errorf("%w: channel must be L, R or empty (both)", errBadRequest))
		return
	}
	file, err := rew.ParseAll(req.Text)
	if err != nil {
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	}
	parsed := file.Bands
	// Which channels the import speaks for: ours if given, else the file's own scoping (a band for both means all).
	touched := map[string]bool{}
	for _, b := range parsed {
		ch := req.Channel
		if ch == "" {
			ch = b.Channel
		}
		if ch == "" {
			touched["L"], touched["R"], touched[""] = true, true, true
		}
		touched[ch] = true
	}
	merge := func(current []unit.Band) []unit.Band {
		bands := []unit.Band{}
		for _, b := range current {
			if req.Append || !touched[b.Channel] {
				bands = append(bands, b) // keep what the import does not speak for
			}
		}
		for _, b := range parsed {
			ch := req.Channel
			if ch == "" {
				ch = b.Channel // an Equalizer APO file scopes its own channels
			}
			bands = append(bands, unit.Band{Fc: b.Fc, DB: b.DB, Q: b.Q, Channel: ch})
		}
		return bands
	}
	if req.DryRun || preview {
		snap := g.Snapshot()
		current := snap.PEQ
		if snap.PEQOff {
			current = nil // writing the bands turns the EQ on with them alone, as any EQ write does
		}
		writeJSON(w, http.StatusOK, map[string]any{"imported": len(parsed), "bands": merge(current), "preampDb": file.PreampDB, "dryRun": true})
		return
	}
	err = g.write(r, func(ctx context.Context, c *unit.Client) error {
		g.peqMu.Lock()
		defer g.peqMu.Unlock()
		return g.undoableLocked(ctx, c, "EQ filters imported", func() error {
			return g.modifyPEQLocked(ctx, c, merge)
		})
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"imported": len(parsed), "bands": g.Snapshot().PEQ, "preampDb": file.PreampDB})
}

func (g *Gateway) getStatus(w http.ResponseWriter, r *http.Request) {
	s, err := g.Status(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s)
}

func (g *Gateway) getStream(w http.ResponseWriter, r *http.Request) {
	if g.volumio == nil {
		fail(w, errors.New("streamer not configured"))
		return
	}
	np, err := g.volumio.NowPlaying(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, np)
}

func (g *Gateway) postStream(w http.ResponseWriter, r *http.Request) {
	if g.volumio == nil {
		fail(w, errors.New("streamer not configured"))
		return
	}
	cmd := r.PathValue("cmd")
	if !volumio.Commands[cmd] {
		fail(w, fmt.Errorf("%w: unknown stream command %q", errBadRequest, cmd))
		return
	}
	if err := g.volumio.Command(r.Context(), cmd); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"sent": cmd})
}

// events streams the snapshot as Server-Sent Events: one "state" event on connect and on every change.
func (g *Gateway) events(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		fail(w, errors.New("streaming unsupported"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	ch, unsubscribe := g.Subscribe()
	defer unsubscribe()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case s := <-ch:
			b, err := json.Marshal(g.public(s))
			if err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "event: state\ndata: %s\n\n", b); err != nil {
				return
			}
			flusher.Flush()
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}
