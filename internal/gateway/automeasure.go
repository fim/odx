package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/fim/odx/internal/capture"
	"github.com/fim/odx/internal/sweep"
	"github.com/fim/odx/internal/validate"
)

// Automatic measurement: the closed loop without a browser. The gateway plays its sweep through the DEQX's streamer
// (so through the active profile and EQ, the normal playback chain) while it records the UMIK-1 itself, finds the
// sweep in the recording wherever the streamer's latency put it, and stores the result exactly as a browser
// recording is stored (origin "recording", method "farina", with the playback context), plus how it was made
// (recording.via "streamer", the device).

// autoTailGrace is how long recording goes on after the streamer reports the sweep file ended: its output buffer
// still holds the end of the file, and the room's decay follows.
const autoTailGrace = 1500 * time.Millisecond

func (g *Gateway) autoRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/measure/auto", g.notAuditioning(g.postAutoMeasure))
	mux.HandleFunc("POST /api/validate/now", g.notAuditioning(g.postValidateNow))
}

// autoRequest is POST /api/measure/auto's body.
type autoRequest struct {
	Side    string        `json:"side"`    // L | R | both
	LevelDB *float64      `json:"levelDb"` // Master during the sweep; default the sweep cap less 10 dB
	Name    string        `json:"name"`
	Cal     string        `json:"cal"`
	Device  string        `json:"device"` // a piece of the input's name; default the gateway's (--capture-device)
	Sweep   *sweep.Params `json:"sweep"`
	Compare string        `json:"compare"`
	contextRequest
}

// autoResult is what one run made.
type autoResult struct {
	ms  []*Measurement
	err error
}

func (g *Gateway) postAutoMeasure(w http.ResponseWriter, r *http.Request) {
	var req autoRequest
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	res := g.autoMeasure(r, &req)
	g.answerAuto(w, res, nil)
}

func (g *Gateway) answerAuto(w http.ResponseWriter, res autoResult, extra map[string]any) {
	views := make([]measurementView, len(res.ms))
	for i, m := range res.ms {
		views[i] = g.shown(m).view(0, false)
	}
	if res.err != nil {
		if len(res.ms) > 0 {
			ids := make([]string, len(res.ms))
			for i, m := range res.ms {
				ids[i] = m.ID
			}
			res.err = fmt.Errorf("%w (kept: %s)", res.err, strings.Join(ids, ", "))
		}
		fail(w, res.err)
		return
	}
	out := map[string]any{"measurements": views}
	for k, v := range extra {
		out[k] = v
	}
	writeJSON(w, http.StatusOK, out)
}

// autoMeasure checks the request, then runs it detached from the HTTP request (a client that gives up must not
// leave the DEQX on the streamer at the sweep level), and waits for it.
func (g *Gateway) autoMeasure(r *http.Request, req *autoRequest) autoResult {
	sides, err := autoSides(req.Side)
	if err != nil {
		return autoResult{err: err}
	}
	if err := req.contextRequest.check(); err != nil {
		return autoResult{err: err}
	}
	if req.LevelDB == nil {
		v := g.cfg.MaxSweepDB - 10
		req.LevelDB = &v
	}
	// During a comparison the level is the listener's base volume; claimPlayback adds the option's offset and checks
	// the Master that makes against the cap.
	if req.Compare == "" {
		if err := g.checkSignalLevel(playKindSweep, req.LevelDB); err != nil {
			return autoResult{err: err}
		}
	} else if v := *req.LevelDB; math.IsNaN(v) || math.IsInf(v, 0) {
		return autoResult{err: fmt.Errorf("%w: levelDb %v is not a number", errBadRequest, v)}
	}
	p := sweep.Defaults()
	if req.Sweep != nil {
		p = *req.Sweep
	}
	if err := p.Validate(); err != nil {
		return autoResult{err: fmt.Errorf("%w: %v", errBadRequest, err)}
	}
	// The recorder keeps the newest maxRecordingSeconds, so however long the streamer takes to start, the sweep is in
	// it: the file, the end of it still in the streamer's buffer, the room's decay and the polls must fit.
	if file := float64(len(p.Stimulus())) / float64(p.FS); file+autoTailGrace.Seconds()+5 > maxRecordingSeconds {
		return autoResult{err: fmt.Errorf("%w: a sweep file of %.0f s does not fit a %d s recording with its tail", errBadRequest, file, maxRecordingSeconds)}
	}
	var cal *calEntry
	if req.Cal != "" {
		c, ok := g.cals.get(req.Cal)
		if !ok {
			return autoResult{err: fmt.Errorf("%w: no calibration %q", errNotFound, req.Cal)}
		}
		cal = c
	}
	if g.cfg.Capture == nil {
		return autoResult{err: fmt.Errorf("%w: capture is not configured: %s", errUnavailable, g.cfg.CaptureProblem)}
	}
	spec := g.captureSpec(req.Device)
	if err := spec.Check(); err != nil {
		return autoResult{err: fmt.Errorf("%w: %v", errBadRequest, err)}
	}
	// The microphone must be there before anything changes on the unit.
	ds, err := g.cfg.Capture.Devices(r.Context())
	if err != nil {
		return autoResult{err: captureErr(err)}
	}
	dev, err := capture.Pick(ds, spec.Device)
	if err != nil {
		return autoResult{err: captureErr(err)}
	}
	spec.Known = &dev
	title := "automatic measurement " + strings.Join(sides, "+")
	code, _ := sideCode(req.Side) // checked by autoSides
	s, err := g.beginPlayback(r.Context(), playOpts{owner: "auto", kind: playKindSweep, title: title, side: code, volume: req.LevelDB, compare: req.Compare})
	if err != nil {
		return autoResult{err: err}
	}
	done := make(chan autoResult, 1)
	go func() {
		defer g.endPlayback(s)
		var out autoResult
		for _, side := range sides {
			m, err := g.autoSide(s, req, p, side, spec, dev, cal)
			if err != nil {
				out.err = fmt.Errorf("%s side: %w", sideWordOf(side), err)
				break
			}
			out.ms = append(out.ms, m)
		}
		if out.err != nil {
			s.fail(out.err)
		}
		done <- out
	}()
	select {
	case out := <-done:
		<-s.done // answer once the input and volume are back
		if errors.Is(out.err, context.Canceled) {
			out.err = fmt.Errorf("%w: stopped", errConflict)
		}
		return out
	case <-r.Context().Done():
		go func() {
			out := <-done
			g.log.Info("automatic measurement finished after its request was abandoned", "measurements", len(out.ms), "err", out.err)
		}()
		return autoResult{err: r.Context().Err()}
	}
}

func autoSides(side string) ([]string, error) {
	code, err := sideCode(side)
	if err != nil {
		return nil, err
	}
	if code == "LR" {
		if strings.TrimSpace(side) == "" {
			return nil, fmt.Errorf("%w: give side: L, R or both", errBadRequest)
		}
		return []string{"L", "R"}, nil
	}
	return []string{code}, nil
}

func sideWordOf(s string) string {
	if s == "L" {
		return "left"
	}
	return "right"
}

// autoSide plays the sweep on one side while recording, and stores what it finds.
func (g *Gateway) autoSide(s *playSession, req *autoRequest, p sweep.Params, side string, spec capture.Spec, dev capture.Device, cal *calEntry) (*Measurement, error) {
	g.stageTo(s, "recording "+side)
	st, err := g.cfg.Capture.Open(s.ctx, spec)
	if err != nil {
		return nil, captureErr(err)
	}
	rec := &recorder{limit: maxRecordingSeconds * st.Rate(), first: make(chan struct{})}
	readDone := make(chan error, 1)
	go func() { readDone <- rec.run(st) }()
	closeOnce := sync.OnceFunc(func() { st.Close() })
	defer closeOnce()
	// The microphone is running before the sweep is asked for, so its start is never missed.
	select {
	case <-rec.first:
	case err := <-readDone:
		return nil, captureErr(err)
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	case <-time.After(10 * time.Second):
		return nil, fmt.Errorf("%w: the microphone delivered nothing for 10 s", errUnavailable)
	}
	chans, _, err := p.Stereo(side)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	f := g.signalFile("odx sweep "+side, p.FS, chans[0], chans[1])
	g.stageTo(s, "playing "+side)
	if _, err := g.streamOn(s, f); err != nil {
		return nil, err
	}
	// What plays now is what the microphone hears: the context is read during the sweep.
	mctx := g.captureContext(req.contextRequest, ChainProfile)
	why := g.waitStreamEnd(s, time.Duration((f.seconds+10)*float64(time.Second)))
	if why == "stopped" {
		return nil, context.Canceled
	}
	if why == "replaced" {
		return nil, fmt.Errorf("%w: something else took over the streamer during the sweep", errConflict)
	}
	if why == "restarted" {
		return nil, fmt.Errorf("%w: the streamer restarted the sweep part-way; measure again", errConflict)
	}
	select {
	case <-time.After(autoTailGrace):
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
	closeOnce()
	if err := <-readDone; err != nil {
		return nil, captureErr(err)
	}
	samples := rec.samples()
	if err := capture.CheckSilence(samples); err != nil {
		return nil, captureErr(err)
	}
	g.stageTo(s, "analysing "+side)
	opts := sweep.Options{OutFS: unitRate}
	if cal != nil {
		opts.Cal = &cal.Cal
	}
	res, err := sweep.Analyse(samples, st.Rate(), p, opts)
	switch {
	case errors.Is(err, sweep.ErrNoSweep):
		return nil, fmt.Errorf("%w: no sweep found in the recording: is the microphone near the speakers, and did the DEQX play the streamer at %.1f dB?", errUnprocessable, *req.LevelDB)
	case err != nil:
		return nil, fmt.Errorf("%w: %v", errUnprocessable, err)
	case res.Clipped:
		return nil, fmt.Errorf("%w: the recording clipped (peak %.1f dBFS); measure again at a lower levelDb", errUnprocessable, res.PeakDBFS)
	}
	// A name given for one side is the measurement's; with both sides (or none given) the side tells them apart.
	name := req.Name
	if name == "" {
		name = "auto " + side
	} else if code, _ := sideCode(req.Side); code == "LR" {
		name += " " + side
	}
	ch := -1
	if side == "R" {
		ch = -2
	}
	info := &RecordingInfo{Sweep: p, SampleRate: st.Rate(), Bits: spec.Bits, Float: spec.Bits == 32, Via: "streamer", Device: dev.Name}
	m := recordingMeasurement(name, ch, res, info, cal, mctx)
	if !mctx.Offline {
		lv := *req.LevelDB
		if set, _, _, _ := s.restore(); set != nil {
			lv = *set
		}
		mctx.VolumeDB = &lv
	}
	if err := g.measure.store.put(m); err != nil {
		return nil, fmt.Errorf("store measurement: %w", err)
	}
	return m, nil
}

// recorder collects a capture stream until it is closed, keeping the newest limit samples.
type recorder struct {
	mu    sync.Mutex
	buf   []float64
	limit int
	first chan struct{}
	once  sync.Once
}

func (rc *recorder) run(st capture.Stream) error {
	p := make([]float64, 4096)
	for {
		n, err := st.Read(p)
		if n > 0 {
			rc.once.Do(func() { close(rc.first) })
			rc.mu.Lock()
			rc.buf = append(rc.buf, p[:n]...)
			if over := len(rc.buf) - rc.limit; over > rc.limit/4 { // trim in steps, not on every read
				rc.buf = append(rc.buf[:0:0], rc.buf[over:]...)
			}
			rc.mu.Unlock()
		}
		if err != nil {
			if errors.Is(err, io.EOF) { // closed: the normal end
				return nil
			}
			return err
		}
	}
}

func (rc *recorder) samples() []float64 {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if over := len(rc.buf) - rc.limit; over > 0 {
		return rc.buf[over:]
	}
	return rc.buf
}

// postValidateNow is "validate now": one automatic measurement of both sides at the seat, stored for validation,
// and where to read the report. {"levelDb"?, "cal"? (default: the only 90° calibration, if there is exactly one),
// "tag"? (default validate-YYYYMMDD-HHMM), "name"?, "device"?}.
func (g *Gateway) postValidateNow(w http.ResponseWriter, r *http.Request) {
	var req struct {
		LevelDB *float64      `json:"levelDb"`
		Cal     *string       `json:"cal"`
		Tag     string        `json:"tag"`
		Name    string        `json:"name"`
		Device  string        `json:"device"`
		Sweep   *sweep.Params `json:"sweep"`
		Compare string        `json:"compare"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	// One Validate run: both sides at the one position.
	run := &MeasureRun{ID: runID(RunValidate, time.Now(), time.Local), Kind: RunValidate, Pos: 1, Take: 1}
	ar := autoRequest{Side: "both", LevelDB: req.LevelDB, Name: req.Name, Device: req.Device, Sweep: req.Sweep, Compare: req.Compare,
		contextRequest: contextRequest{Purpose: validate.Validation, Tag: req.Tag, Subject: validate.Seat, Run: run}}
	if ar.Tag == "" && req.Compare == "" {
		ar.Tag = "validate-" + time.Now().Format("20060102-1504")
	}
	if ar.Name == "" {
		ar.Name = "validate"
	}
	if req.Cal != nil {
		ar.Cal = *req.Cal
	} else {
		var nineties []string
		for _, c := range g.cals.list() {
			if c.Angle == 90 {
				nineties = append(nineties, c.ID)
			}
		}
		if len(nineties) == 1 {
			ar.Cal = nineties[0]
		}
	}
	res := g.autoMeasure(r, &ar)
	extra := map[string]any{"tag": ar.Tag, "cal": ar.Cal}
	if res.err == nil && len(res.ms) == 2 {
		q := url.Values{"left": {res.ms[0].ID}, "right": {res.ms[1].ID}}
		extra["report"] = "/api/validate?" + q.Encode()
		extra["page"] = "/validate.html?" + q.Encode()
	}
	g.answerAuto(w, res, extra)
}
