package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"github.com/fim/odx/internal/writes"
)

// Classes a write needs, for the table below.
var (
	needLevel   = []writes.Class{writes.Level}
	needStream  = []writes.Class{writes.Stream}
	needTone    = []writes.Class{writes.Tone}
	needProfile = []writes.Class{writes.Profile}
	needMeasure = []writes.Class{writes.Measure}
)

// writeRoutes gives every route that is not a read the classes of write it needs (docs/DESIGN.md, "Write classes"):
// all of them must be allowed. A route that reaches the unit or its streamer, or starts what will, needs at least
// one; one that touches only the gateway's own files (measurements, groups, sets, prefs, calibrations, comparisons'
// records) or computes a preview needs none (nil). Every write route must be listed (writes_test.go reads the
// source to make sure), so a new one is classed when it is added, not when somebody notices. writeBody adds what a
// request's body asks for.
//
// Playback is classed the same whatever the route: a test signal (sweep, noise, tone) is measure; playing anything
// through a streamer (the DEQX's, or the gateway's own network player) is stream, and that includes putting the DEQX
// on its streaming input for the playback and back; setting Master for it is level.
var writeRoutes = map[string][]writes.Class{
	// level: what is heard, how loud.
	"POST /api/volume": needLevel,
	"POST /api/mute":   needLevel,
	"POST /api/source": needLevel,

	// stream: playback through the streamer and the gateway's network player. The DEQX's streamer sets the unit's
	// volume as it starts (docs/STREAMER.md, Safety). POST /api/play needs more by its body (writeBody).
	"POST /api/stream/{cmd}":         needStream,
	"POST /api/streamer/output":      needStream,
	"POST /api/streamer/control":     needStream,
	"POST /api/streamer/volume-mode": needStream,
	"POST /api/streamer/frontend":    needStream,
	"POST /api/play":                 needStream,
	"POST /api/play/stop":            needStream,

	// tone: the sound of the profile that plays. The import's preview is a route of its own, with no class.
	"PUT /api/peq":                    needTone,
	"POST /api/peq/import":            needTone,
	"POST /api/peq/sets/{name}/apply": needTone,
	"POST /api/peq/off":               needTone,
	"POST /api/peq/on":                needTone,
	"POST /api/trim":                  needTone,
	"POST /api/delay":                 needTone,
	"POST /api/roomeq/apply":          needTone,
	"POST /api/undo":                  needTone,

	// profile: which profile plays, and the profiles on the unit's disk (filters in front of the tweeters; delete
	// cannot be undone).
	"POST /api/profile":           needProfile,
	"POST /api/profile/bypass":    needProfile,
	"POST /api/profile/rename":    needProfile,
	"POST /api/profile/duplicate": needProfile,
	"POST /api/profile/delete":    needProfile,
	"POST /api/profile/import":    needProfile,
	"POST /api/correct/install":   needProfile,
	"POST /api/import/fir":        needProfile,
	// The audition puts the profile in bypass for its run and takes it out again; its switches and keepalives are
	// in the class that starts it.
	"POST /api/audition":           needProfile,
	"POST /api/audition/select":    needProfile,
	"POST /api/audition/keepalive": needProfile,
	"POST /api/audition/stop":      needProfile,

	// measure: setup mode, sweeps, test signals, live measurement, comparisons that switch what plays, and the
	// restore point a run takes and puts back. Taking a point touches only a file, but the watchdog puts a point
	// back by itself, so a point can only be taken where it may be put back. Stopping is in the class that starts.
	"POST /api/setup":                 needMeasure,
	"POST /api/measure/sweep":         {writes.Measure, writes.Level},                // the unit's engine, at the sweep's Master
	"POST /api/measure/auto":          {writes.Measure, writes.Stream, writes.Level}, // a sweep through the DEQX's streamer at its Master
	"POST /api/measure/stop":          needMeasure,
	"POST /api/validate/now":          {writes.Measure, writes.Stream, writes.Level},
	"POST /api/live":                  needMeasure, // and by its body (writeBody)
	"POST /api/live/stop":             needMeasure,
	"POST /api/streamer/test":         {writes.Measure, writes.Stream}, // a test signal through the network player, at a fixed level
	"POST /api/restore-point":         needMeasure,
	"POST /api/restore-point/restore": needMeasure,
	"POST /api/compare":               needMeasure,
	"POST /api/compare/{id}/select":   needMeasure,
	"POST /api/compare/{id}/trim":     needMeasure,

	// The gateway's own files, previews and bookkeeping: no class.
	"POST /api/peq/import/preview":           nil,
	"POST /api/undo/drop":                    nil,
	"PUT /api/peq/sets/{name}":               nil, // reads the unit's bands when none are given; stores a set
	"DELETE /api/peq/sets/{name}":            nil,
	"POST /api/peq/sets/{name}/rename":       nil,
	"POST /api/measure/recording":            nil,
	"POST /api/mic/cal":                      nil,
	"DELETE /api/mic/cal/{id}":               nil,
	"DELETE /api/measure/{id}":               nil,
	"PATCH /api/measure/{id}":                nil,
	"PUT /api/measure-groups/{name}":         nil,
	"DELETE /api/measure-groups/{name}":      nil,
	"POST /api/measure-groups/{name}/rename": nil,
	"POST /api/correct/preview":              nil,
	"POST /api/roomeq/targets/import":        nil,
	"POST /api/roomeq/preview":               nil,
	"POST /api/import/measurement":           nil,
	"POST /api/restore-point/release":        nil,
	"POST /api/restore-point/touch":          nil,
	"POST /api/compare/preview":              nil,
	"DELETE /api/compare/{id}":               nil,
	"POST /api/compare/{id}/rate":            nil,
	"POST /api/compare/{id}/prefer":          nil,
	"POST /api/compare/{id}/abx":             nil,
	"POST /api/compare/{id}/answer":          nil,
	"POST /api/compare/{id}/end":             nil,
	"PUT /api/prefs/favourite":               nil,
	"POST /api/prefs/notes":                  nil,
	"PUT /api/prefs/notes/{id}":              nil,
	"DELETE /api/prefs/notes/{id}":           nil,
	"DELETE /api/prefs/orphans":              nil,
	"DELETE /api/prefs/orphans/{id}":         nil,
	"POST /api/prefs/orphans/{id}/restore":   nil,
	"PUT /api/prefs/source-label":            nil,
	"POST /api/capture/test":                 nil, // records the microphone on this machine
	"POST /api/live/mic/resume":              nil,
}

// writeBody is what a request's body adds to its route's classes. A body that cannot be read as JSON adds nothing:
// the handler refuses it anyway.
var writeBody = map[string]func(body []byte) writes.Set{
	// A test signal is measure; a Master for it (levelDb, or a track's volumeDb) is level.
	"POST /api/play": func(b []byte) writes.Set {
		var req struct {
			Kind     string   `json:"kind"`
			LevelDB  *float64 `json:"levelDb"`
			VolumeDB *float64 `json:"volumeDb"`
		}
		var s writes.Set
		if json.Unmarshal(b, &req) != nil {
			return s
		}
		switch req.Kind {
		case playKindSweep, playKindNoise, playKindTone:
			s |= writes.Only(writes.Measure)
		}
		if req.LevelDB != nil || req.VolumeDB != nil {
			s |= writes.Only(writes.Level)
		}
		return s
	},
	// A track the gateway plays is stream (listening to the network player plays nothing); its volumeDb is level.
	"POST /api/live": func(b []byte) writes.Set {
		var req struct {
			Source   string   `json:"source"`
			VolumeDB *float64 `json:"volumeDb"`
		}
		var s writes.Set
		if json.Unmarshal(b, &req) != nil {
			return s
		}
		if req.Source != "streamer" {
			s |= writes.Only(writes.Stream)
		}
		if req.VolumeDB != nil {
			s |= writes.Only(writes.Level)
		}
		return s
	},
}

// writeRefused is the answer to a write that needs classes the gateway does not allow: Class is the first of them,
// Classes all of them, in the classes' order.
type writeRefused struct {
	Error   string         `json:"error"`
	Class   writes.Class   `json:"class"`
	Classes []writes.Class `json:"classes"`
}

// gateWrites refuses a write whose classes are not all allowed, before anything else sees it: the handler, the
// restore point's bookkeeping of a run's writes (restoreRuns, which reads the unit), and every side effect they
// have. A route whose body counts is read here (at most 1 MB, as decode allows) and handed on whole.
func (g *Gateway) gateWrites(mux *http.ServeMux, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			_, pattern := mux.Handler(r)
			need := writes.Only(writeRoutes[pattern]...)
			if extra := writeBody[pattern]; extra != nil {
				b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20+1))
				if err != nil {
					fail(w, err)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(b))
				need |= extra(b)
			}
			if missing := need.Missing(g.cfg.Writes); missing != 0 {
				l := missing.List()
				writeJSON(w, http.StatusForbidden, writeRefused{Error: missing.Refusal(), Class: l[0], Classes: l})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// allowedList is the allowed classes as the API shows them: a list, empty for none.
func allowedList(s writes.Set) []writes.Class {
	l := s.List()
	if l == nil {
		l = []writes.Class{}
	}
	return l
}
