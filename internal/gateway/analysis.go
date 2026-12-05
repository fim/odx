package gateway

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/dsp"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/resample"
	"github.com/fim/odx/internal/unit"
)

// The analysis endpoints (GET /api/measure/{id}/waterfall|spectrogram|detail|response|decay) read a stored
// measurement and never write anything. Each takes ?eq= to simulate an EQ on the impulse first: "unit" for the bands
// on the unit now, or the name of a saved EQ set; the measured side's bands (and those for both channels) apply.

// eqApplied names the EQ an analysis ran with.
type eqApplied struct {
	Name  string      `json:"name"`
	Bands []unit.Band `json:"bands"` // those that act on this measurement's side
	// Skipped are this side's bands at or above half the measurement's sample rate, which it cannot carry.
	Skipped []unit.Band `json:"skipped,omitempty"`
}

// analysisInput is a measurement and, with ?eq=, the impulse through that EQ.
type analysisInput struct {
	m   *Measurement
	ref int        // the unequalised impulse's peak: time zero for both, so a before/after pair shares one time axis
	h   []float64  // the impulse to analyse: m.H, or m.H through the EQ
	eq  *eqApplied // nil without EQ
}

func (g *Gateway) analysisInput(r *http.Request) (*analysisInput, error) {
	m, ok := g.measure.store.get(r.PathValue("id"))
	if !ok {
		return nil, fmt.Errorf("%w: no measurement %q", errNotFound, r.PathValue("id"))
	}
	in := &analysisInput{m: m, ref: analysis.Peak(m.H), h: m.H}
	name := r.URL.Query().Get("eq")
	var bands []unit.Band
	switch name {
	case "", "off":
		return in, nil
	case "unit":
		snap := g.Snapshot()
		if snap.Blind {
			return nil, errBlind() // the unit's bands would say what is playing
		}
		if !snap.Connected {
			return nil, fmt.Errorf("%w: the unit's EQ is not known while it is offline", errOffline)
		}
		bands = snap.PEQ
	default:
		b, ok := g.eq.get(name)
		if !ok {
			return nil, fmt.Errorf("%w: no EQ set named %q", errNotFound, name)
		}
		bands = b
	}
	side := analysis.BandsFor(bands, m.Channel)
	if m.both() {
		var err error
		if side, err = analysis.BothBands(bands); err != nil {
			return nil, fmt.Errorf("%w: %s measured both speakers together (L+R): %v", errUnprocessable, m.ID, err)
		}
	}
	h, skipped, err := analysis.ApplyEQ(m.H, m.FS, side)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	applied := slices.DeleteFunc(slices.Clone(side), func(b unit.Band) bool { return slices.Contains(skipped, b) })
	in.h, in.eq = h, &eqApplied{Name: name, Bands: applied, Skipped: skipped}
	return in, nil
}

// query reads optional numeric parameters, keeping the first error.
type query struct {
	v   url.Values
	err error
}

func (q *query) float(name string, into *float64) {
	s := q.v.Get(name)
	if s == "" || q.err != nil {
		return
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		q.err = fmt.Errorf("%w: %s must be a number", errBadRequest, name)
		return
	}
	*into = f
}

func (q *query) int(name string, into *int) {
	s := q.v.Get(name)
	if s == "" || q.err != nil {
		return
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		q.err = fmt.Errorf("%w: %s must be a whole number", errBadRequest, name)
		return
	}
	*into = n
}

// preset is "room" (the default) or "speaker".
func preset(q url.Values) (speaker bool, err error) {
	switch q.Get("preset") {
	case "", "room":
		return false, nil
	case "speaker":
		return true, nil
	}
	return false, fmt.Errorf("%w: preset must be room or speaker", errBadRequest)
}

// gateOf is the measurement's own window, as GET /api/measure/{id} uses it.
func gateOf(m *Measurement) float64 {
	if m.Analysis.GateMs > 0 {
		return m.Analysis.GateMs
	}
	return defaultGateMs
}

// gate reads ?gate: milliseconds, or "max" for the whole record after time zero.
func (q *query) gate(in *analysisInput, into *float64) {
	if q.v.Get("gate") == "max" {
		*into = math.Floor(float64(len(in.m.H)-in.ref)*10000/float64(in.m.FS)) / 10
		return
	}
	q.float("gate", into)
}

func bad(err error) error { return fmt.Errorf("%w: %v", errBadRequest, err) }

// getWaterfall: ?preset=room|speaker, lo, hi (Hz), end, step, rise (ms), slices, points, smooth (octaves), eq.
func (g *Gateway) getWaterfall(w http.ResponseWriter, r *http.Request) {
	in, err := g.analysisInput(r)
	if err != nil {
		fail(w, err)
		return
	}
	speaker, err := preset(r.URL.Query())
	if err != nil {
		fail(w, err)
		return
	}
	p := analysis.RoomWaterfall()
	if speaker {
		p = analysis.SpeakerWaterfall(gateOf(in.m))
	} else {
		p.EndMs = math.Min(p.EndMs, math.Floor(float64(len(in.m.H)-in.ref)*1000/float64(in.m.FS)))
	}
	q := &query{v: r.URL.Query()}
	q.float("lo", &p.LowHz)
	q.float("hi", &p.HighHz)
	q.float("end", &p.EndMs)
	q.float("step", &p.StepMs)
	q.float("rise", &p.RiseMs)
	q.float("smooth", &p.SmoothOctaves)
	q.int("slices", &p.Slices)
	q.int("points", &p.Points)
	if q.err != nil {
		fail(w, q.err)
		return
	}
	if full := analysis.RoomWaterfall(); !speaker && q.v.Get("step") == "" && p.EndMs < full.EndMs {
		// A window shorter than the preset's (a short record, or ?end): the slices keep their share of it, so they
		// still start inside it.
		p.StepMs = full.StepMs * p.EndMs / full.EndMs
	}
	p.Ref = in.ref
	if in.eq != nil { // read against the unequalised measurement's t0 peak, so a cut shows as a cut
		base := p
		base.Slices = 1
		g0, err := analysis.Waterfall(in.m.H, in.m.FS, base)
		if err != nil {
			fail(w, bad(err))
			return
		}
		p.RefDB = &g0.RefDB
	}
	grid, err := analysis.Waterfall(in.h, in.m.FS, p)
	if err != nil {
		fail(w, bad(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": in.m.ID, "eq": in.eq, "freqs": grid.Freqs, "times": grid.Times, "db": grid.DB, "refDb": grid.RefDB,
		"endMs": p.EndMs, "riseMs": p.RiseMs, "smoothOct": p.SmoothOctaves,
	})
}

// getSpectrogram: ?preset=room|speaker, lo, hi, window, start, end (ms), frames, points, eq.
func (g *Gateway) getSpectrogram(w http.ResponseWriter, r *http.Request) {
	in, err := g.analysisInput(r)
	if err != nil {
		fail(w, err)
		return
	}
	speaker, err := preset(r.URL.Query())
	if err != nil {
		fail(w, err)
		return
	}
	p := analysis.RoomSpectrogram()
	if speaker {
		p = analysis.SpeakerSpectrogram()
	}
	q := &query{v: r.URL.Query()}
	q.float("lo", &p.LowHz)
	q.float("hi", &p.HighHz)
	q.float("window", &p.WindowMs)
	q.float("start", &p.StartMs)
	q.float("end", &p.EndMs)
	q.int("frames", &p.Frames)
	q.int("points", &p.Points)
	if q.err != nil {
		fail(w, q.err)
		return
	}
	p.Ref = in.ref
	if in.eq != nil {
		g0, err := analysis.Spectrogram(in.m.H, in.m.FS, p)
		if err != nil {
			fail(w, bad(err))
			return
		}
		p.RefDB = &g0.RefDB
	}
	grid, err := analysis.Spectrogram(in.h, in.m.FS, p)
	if err != nil {
		fail(w, bad(err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": in.m.ID, "eq": in.eq, "freqs": grid.Freqs, "times": grid.Times, "db": grid.DB, "refDb": grid.RefDB,
		"windowMs": p.WindowMs,
	})
}

// getDetail: ?gate (ms or "max"), step (ms), lo, hi, points, smooth, delay (fit|peak), phase (measured|excess),
// polarity (auto|asis), eq, profile and bypass → magnitude, phase, group delay, step response.
func (g *Gateway) getDetail(w http.ResponseWriter, r *http.Request) {
	in, err := g.analysisInput(r)
	if err != nil {
		fail(w, err)
		return
	}
	p := analysis.DetailParams{GateMs: gateOf(in.m), LowHz: 20, HighHz: 20000, Points: 200, ReflectionMs: in.m.Analysis.ReflectionMs}
	q := &query{v: r.URL.Query()}
	q.gate(in, &p.GateMs)
	q.float("step", &p.StepMs)
	q.float("lo", &p.LowHz)
	q.float("hi", &p.HighHz)
	q.float("smooth", &p.SmoothOctaves)
	q.int("points", &p.Points)
	if q.err != nil {
		fail(w, q.err)
		return
	}
	p.Delay = analysis.DelayMethod(q.v.Get("delay"))
	p.Phase = analysis.PhaseKind(q.v.Get("phase"))
	p.Polarity = analysis.Polarity(q.v.Get("polarity"))
	p.Ref = in.ref
	h := in.h
	corr, err := g.correctionInput(r, in)
	if err != nil {
		fail(w, err)
		return
	}
	if corr != nil {
		h, p.Ref = corr.h, corr.ref
	}
	d, err := analysis.Detail(h, in.m.FS, p)
	if err != nil {
		fail(w, bad(err))
		return
	}
	var applied *correctionApplied
	if corr != nil {
		applied = &corr.correctionApplied
	}
	writeJSON(w, http.StatusOK, struct {
		ID         string             `json:"id"`
		EQ         *eqApplied         `json:"eq"`
		Correction *correctionApplied `json:"correction"`
		*analysis.DetailResult
	}{in.m.ID, in.eq, applied, d})
}

// correctionApplied names the profile filter a detail view ran the measurement through.
type correctionApplied struct {
	Name     string   `json:"name"`
	Bypassed bool     `json:"bypassed"`
	Outputs  []int    `json:"outputs"` // the outputs whose (one) filter was applied
	Taps     int      `json:"taps"`
	Notes    []string `json:"notes,omitempty"`
}

// correction is the analysed impulse through a profile's filter.
type correction struct {
	correctionApplied
	h   []float64
	ref int // the corrected impulse's own peak: a correction moves energy (aligned drivers, pre-ringing), so its window and polarity follow it
}

// correctionInput reads ?profile and ?bypass: the profile's filter for the measured output (or, for a whole-side
// sweep, the one filter the side's outputs carry), convolved with the impulse being analysed. Nil without ?profile.
func (g *Gateway) correctionInput(r *http.Request, in *analysisInput) (*correction, error) {
	q := r.URL.Query()
	name := q.Get("profile")
	var bypassed bool
	switch q.Get("bypass") {
	case "", "0", "false":
	case "1", "true":
		bypassed = true
	default:
		return nil, fmt.Errorf("%w: bypass is 1 or 0", errBadRequest)
	}
	if name == "" {
		if bypassed {
			return nil, fmt.Errorf("%w: bypass needs a profile", errBadRequest)
		}
		return nil, nil
	}
	if err := g.requireProfile(name, bypassed); err != nil {
		return nil, err
	}
	f, err := g.cachedProfileFIR(r.Context(), name, bypassed)
	if err != nil {
		return nil, err
	}
	m := in.m
	c := &correction{correctionApplied: correctionApplied{Name: name, Bypassed: bypassed}}
	var taps []float64
	if m.both() {
		// Each side's filter shapes its own speaker; the two heard together cannot be put through either.
		return nil, fmt.Errorf("%w: %s measured both speakers together (L+R); a profile's filter is per side: pick a left or right measurement", errUnprocessable, m.ID)
	}
	if m.Channel >= 0 {
		if m.Channel >= len(f.Channels) || silentTaps(f.Channels[m.Channel]) {
			return nil, fmt.Errorf("%w: profile %q has no filter on output %d, where %s was measured", errUnprocessable, name, m.Channel, m.ID)
		}
		taps, c.Outputs = float64s(f.Channels[m.Channel]), []int{m.Channel}
	} else {
		side := "L"
		if m.Channel == -2 {
			side = "R"
		}
		var listed []int
		if m.Context != nil {
			listed = m.Context.Outputs
		}
		st := sideTaps(f, side, listed)
		switch {
		case st.multiWay:
			return nil, fmt.Errorf("%w: profile %q has different filters on the %s outputs %v (a multi-way speaker): their acoustic sum after correction needs per-driver measurements, so a whole-side sweep cannot show it; pick a measurement of one output", errUnprocessable, name, side, st.outs)
		case st.taps == nil:
			return nil, fmt.Errorf("%w: profile %q is silent on the %s outputs %v", errUnprocessable, name, side, st.outs)
		case st.tweeter:
			c.Notes = append(c.Notes, fmt.Sprintf("The profile also drives the %s tweeter output; this view leaves it out.", sideWord(side)))
		}
		taps, c.Outputs = st.taps, st.used
	}
	if m.FS != unitRate {
		if taps, err = resample.FIR(taps, unitRate, m.FS); err != nil {
			return nil, fmt.Errorf("%w: profile %q's filter cannot be taken to %d Hz: %v", errUnprocessable, name, m.FS, err)
		}
		c.Notes = append(c.Notes, fmt.Sprintf("The profile's filter was resampled from %d to %d Hz, the measurement's rate.", unitRate, m.FS))
	}
	if prev, ok := includesProfile(m); ok {
		c.Notes = append(c.Notes, fmt.Sprintf("This measurement was taken through profile %q already; the view applies %q's filter on top of it.", prev, name))
	}
	c.Taps = len(taps)
	c.h = dsp.Convolve(in.h, taps)
	c.ref = analysis.Peak(c.h)
	return c, nil
}

// cachedProfileFIR is profileFIR kept per profile (and bypass form) until a profile operation changes that name, as
// the comparisons keep theirs: an analysis view is redrawn often and an export takes seconds.
// Misses are read one at a time (overlapping redraws share one export instead of each sending the unit their own), and
// an export that a profile operation overtook is used for its request but not kept.
func (g *Gateway) cachedProfileFIR(ctx context.Context, name string, bypassed bool) (*fir.FIR, error) {
	k := profileKey{name, bypassed}
	cached := func() (*fir.FIR, uint64, bool) {
		g.cmp.profMu.Lock()
		defer g.cmp.profMu.Unlock()
		f, ok := g.cmp.firs[k]
		return f, g.cmp.firGen, ok
	}
	if f, _, ok := cached(); ok {
		return f, nil
	}
	g.cmp.firMu.Lock()
	defer g.cmp.firMu.Unlock()
	f, gen, ok := cached()
	if ok {
		return f, nil
	}
	f, err := g.profileFIR(ctx, name, bypassed)
	if err != nil {
		return nil, err
	}
	g.cmp.profMu.Lock()
	if g.cmp.firGen == gen {
		g.cmp.firs[k] = f
	}
	g.cmp.profMu.Unlock()
	return f, nil
}

// getResponse: ?gate (ms or "max"), lo, hi, points, smooth, eq → smoothed magnitude in absolute dB, for overlays.
func (g *Gateway) getResponse(w http.ResponseWriter, r *http.Request) {
	in, err := g.analysisInput(r)
	if err != nil {
		fail(w, err)
		return
	}
	p := analysis.ResponseParams{GateMs: gateOf(in.m), LowHz: 20, HighHz: 20000, Points: 200, SmoothOctaves: 1.0 / 12}
	q := &query{v: r.URL.Query()}
	q.gate(in, &p.GateMs)
	q.float("lo", &p.LowHz)
	q.float("hi", &p.HighHz)
	q.float("smooth", &p.SmoothOctaves)
	q.int("points", &p.Points)
	if q.err != nil {
		fail(w, q.err)
		return
	}
	p.Ref = in.ref
	res, err := analysis.Response(in.h, in.m.FS, p)
	if err != nil {
		fail(w, bad(err))
		return
	}
	writeJSON(w, http.StatusOK, struct {
		ID string     `json:"id"`
		EQ *eqApplied `json:"eq"`
		*analysis.ResponseResult
	}{in.m.ID, in.eq, res})
}

// getDecay: ?fraction=1|3, lo, hi (band centres), eq → "decay" for the measurement and, with eq, "after".
func (g *Gateway) getDecay(w http.ResponseWriter, r *http.Request) {
	in, err := g.analysisInput(r)
	if err != nil {
		fail(w, err)
		return
	}
	p := analysis.DecayParams{Fraction: 1, LowHz: 31.5, HighHz: 8000}
	q := &query{v: r.URL.Query()}
	q.int("fraction", &p.Fraction)
	q.float("lo", &p.LowHz)
	q.float("hi", &p.HighHz)
	if q.err != nil {
		fail(w, q.err)
		return
	}
	p.Ref = in.ref
	before, err := analysis.Decay(in.m.H, in.m.FS, p)
	if err != nil {
		fail(w, bad(err))
		return
	}
	out := map[string]any{"id": in.m.ID, "eq": in.eq, "decay": before}
	if in.eq != nil {
		after, err := analysis.Decay(in.h, in.m.FS, p)
		if err != nil {
			fail(w, bad(err))
			return
		}
		out["after"] = after
	}
	writeJSON(w, http.StatusOK, out)
}
