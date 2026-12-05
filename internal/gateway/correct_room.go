package gateway

import (
	"context"
	"fmt"
	"math"

	"github.com/fim/odx/internal/average"
	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/dsp"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/resample"
	"github.com/fim/odx/internal/validate"
)

// roomOptions are the room engine's settings (engine "room"): correct.DefaultRoom where left out.
type roomOptions struct {
	LowHz   *float64       `json:"lowHz,omitempty"`
	HighHz  *float64       `json:"highHz,omitempty"`
	BoostDB *float64       `json:"boostDb,omitempty"`
	CutDB   *float64       `json:"cutDb,omitempty"`
	Window  *dsp.FDWParams `json:"window,omitempty"`
	// Target, RoomGainDB, KneeHz and TiltDBPerOct are room EQ's (roomEQRequest), checked the same way.
	Target       *roomEQTarget `json:"target,omitempty"`
	RoomGainDB   *float64      `json:"roomGainDb,omitempty"`
	KneeHz       *float64      `json:"kneeHz,omitempty"`
	TiltDBPerOct *float64      `json:"tiltDbPerOct,omitempty"`
	// Positions are more seat sweeps per side, averaged in magnitude with the side's own (the main seat), which
	// weighs CentreWeight against 1 for each of them (1 when left out).
	Positions struct {
		Left  []string `json:"left,omitempty"`
		Right []string `json:"right,omitempty"`
	} `json:"positions"`
	CentreWeight *float64 `json:"centreWeight,omitempty"`
	Phase        *struct {
		On      bool                    `json:"on"`
		LowHz   *float64                `json:"lowHz,omitempty"`
		HighHz  *float64                `json:"highHz,omitempty"`
		Window  *dsp.FDWParams          `json:"window,omitempty"`
		PreRing *validate.PreRingParams `json:"preRing,omitempty"`
	} `json:"phase,omitempty"`
	// Base is what the sweeps were taken through: "" reads it from their context (a profile's filter, which the
	// installed filter is then stacked on, or nothing), "none" says they are of the uncorrected speaker, for sweeps
	// whose context does not say (imports).
	Base string `json:"base,omitempty"`
}

// roomSide is the room engine's part of a side's preview.
type roomSide struct {
	// Base names the profile whose filter the design is stacked on ("" for none: the room filter replaces any
	// speaker correction).
	Base        string               `json:"base"`
	Positions   []string             `json:"positions"`
	HighHz      float64              `json:"highHz"`
	ExtensionHz float64              `json:"extensionHz"`
	NotFilled   []correct.RoomPoint  `json:"notFilled,omitempty"`
	Phase       *correct.PhaseResult `json:"phase,omitempty"`
}

// params are the design settings o asks for.
func (o *roomOptions) params(positions int) (correct.RoomParams, error) {
	p := correct.DefaultRoom()
	if o == nil {
		return p, nil
	}
	tp, err := (&roomEQRequest{Target: o.Target, RoomGainDB: o.RoomGainDB, KneeHz: o.KneeHz, TiltDBPerOct: o.TiltDBPerOct}).params()
	if err != nil {
		return p, err
	}
	p.Target = tp
	for _, s := range []struct {
		dst *float64
		src *float64
	}{{&p.LowHz, o.LowHz}, {&p.HighHz, o.HighHz}, {&p.BoostDB, o.BoostDB}, {&p.CutDB, o.CutDB}} {
		if s.src != nil {
			*s.dst = *s.src
		}
	}
	if o.Window != nil {
		p.Window = *o.Window
	}
	if o.CentreWeight != nil {
		if err := average.ValidCentreWeight(*o.CentreWeight); err != nil {
			return p, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		p.Weights = make([]float64, positions)
		for i := range p.Weights {
			p.Weights[i] = 1
		}
		p.Weights[0] = *o.CentreWeight
	}
	if ph := o.Phase; ph != nil {
		p.Phase.On = ph.On
		for _, s := range []struct {
			dst *float64
			src *float64
		}{{&p.Phase.LowHz, ph.LowHz}, {&p.Phase.HighHz, ph.HighHz}} {
			if s.src != nil {
				*s.dst = *s.src
			}
		}
		if ph.Window != nil {
			p.Phase.Window = *ph.Window
		}
		if ph.PreRing != nil {
			p.Phase.PreRing = *ph.PreRing
		}
	}
	return p, nil
}

// playedThrough is what a measurement's context says was in the path: a profile's filter (or its bypass form),
// nothing, or not known.
type playedThrough struct {
	known    bool
	profile  string // "" for nothing
	bypassed bool
}

func throughOf(m *Measurement) playedThrough {
	c := m.Context
	switch {
	case c == nil || c.Chain == ChainImport:
		return playedThrough{}
	case c.Chain == ChainFlat || c.Chain == ChainDriver:
		return playedThrough{known: true}
	case c.Chain == ChainProfileFIR && c.FilterProfile != "":
		return playedThrough{known: true, profile: c.FilterProfile, bypassed: c.FilterBypassed}
	case c.Chain == ChainProfile && c.Profile != "" && !c.Offline:
		return playedThrough{known: true, profile: c.Profile, bypassed: c.Bypassed}
	}
	return playedThrough{}
}

// designRoomSides runs the room engine for each side named in req.
func (g *Gateway) designRoomSides(ctx context.Context, req *correctRequest) ([]correctSide, map[int][]float32, int, error) {
	if req.Params != (correct.Params{}) {
		return nil, nil, 0, fmt.Errorf("%w: params are the speaker correction's settings; the room engine takes room", errBadRequest)
	}
	o := req.Room
	if o == nil {
		o = &roomOptions{}
	}
	switch o.Base {
	case "", "none":
	default:
		return nil, nil, 0, fmt.Errorf("%w: room.base is \"\" (from the sweeps' context) or \"none\" (the uncorrected speaker)", errBadRequest)
	}
	if req.Left == "" && len(o.Positions.Left) > 0 || req.Right == "" && len(o.Positions.Right) > 0 {
		return nil, nil, 0, fmt.Errorf("%w: more positions for the left or right side need that side's own measurement", errBadRequest)
	}
	var sides []correctSide
	filters := map[int][]float32{}
	fs := 0
	for _, s := range []struct {
		id    string
		more  []string
		out   int
		label string
	}{{req.Left, o.Positions.Left, req.Outputs.Left, "left"}, {req.Right, o.Positions.Right, req.Outputs.Right, "right"}} {
		if s.id == "" {
			continue
		}
		var ms []*Measurement
		var hs [][]float64
		var ids []string
		seen := map[string]bool{}
		for _, id := range append([]string{s.id}, s.more...) {
			// A position counted twice would weigh double in the average without saying so.
			if seen[id] {
				return nil, nil, 0, fmt.Errorf("%w: %s is named twice for the %s side; each seat position counts once (centreWeight weighs the main one)", errBadRequest, id, s.label)
			}
			seen[id] = true
			m, ok := g.measure.store.get(id)
			if !ok {
				return nil, nil, 0, fmt.Errorf("%w: no measurement %q", errNotFound, id)
			}
			if m.both() {
				return nil, nil, 0, errNeedsOneSide(m.ID, "the room correction is designed per side, so it")
			}
			if fs != 0 && m.FS != fs {
				return nil, nil, 0, fmt.Errorf("%w: the measurements have different sample rates (%d and %d Hz)", errBadRequest, fs, m.FS)
			}
			if c := m.Context; c != nil && c.EQ == EQApplied && (len(c.Bands) > 0 || c.EQSet == EQSetUnknown) {
				return nil, nil, 0, fmt.Errorf("%w: %s was measured with the room EQ on; a new profile starts without EQ and the room correction takes its place, so measure the seat with the EQ off", errBadRequest, m.ID)
			}
			fs = m.FS
			ms, hs, ids = append(ms, m), append(hs, m.H), append(ids, m.ID)
		}
		base, name, note, err := g.roomBase(ctx, ms, s.out, [2]int{req.Outputs.Left, req.Outputs.Right}, o.Base)
		if err != nil {
			return nil, nil, 0, err
		}
		p, err := o.params(len(hs))
		if err != nil {
			return nil, nil, 0, err
		}
		f, err := correct.DesignRoom(hs, fs, base, p)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("%w: %s: %v", errBadRequest, s.label, err)
		}
		loss := f.AheadLossDB
		cs := correctSide{Measurement: s.id, Output: s.out, Engine: "room", LowHz: p.LowHz, LevelDB: f.LevelDB, AheadLossDB: &loss,
			Notes: []string{note}, Room: &roomSide{Base: name, Positions: ids, HighHz: p.HighHz, ExtensionHz: f.ExtensionHz, NotFilled: f.NotFilled, Phase: f.Phase}, base: base, baseFS: fs}
		for i := range f.Measured {
			hz := f.Measured[i].Hz
			cs.Measured = append(cs.Measured, correct.Point{Hz: hz, DB: f.Measured[i].DB})
			cs.Gain = append(cs.Gain, correct.Point{Hz: hz, DB: f.Gain[i].DB})
			cs.Corrected = append(cs.Corrected, correct.Point{Hz: hz, DB: f.Corrected[i].DB})
			cs.Target = append(cs.Target, correct.Point{Hz: hz, DB: f.Measured[i].Target})
		}
		sides = append(sides, cs)
		filters[s.out] = f.Taps
	}
	return sides, filters, fs, nil
}

// roomBase is the filter the sweeps ms were taken through on output out, which the room filter is stacked on (nil
// for none), the profile it comes from and a note for the preview saying which. Every sweep must have been taken
// through the same thing.
func (g *Gateway) roomBase(ctx context.Context, ms []*Measurement, out int, outs [2]int, base string) ([]float32, string, string, error) {
	t := throughOf(ms[0])
	for _, m := range ms[1:] {
		if throughOf(m) != t {
			return nil, "", "", fmt.Errorf("%w: %s and %s were measured through different things (a profile, its bypass, nothing); a room correction is designed for one", errBadRequest, ms[0].ID, m.ID)
		}
	}
	none := "Measured with no correction in the path: the room filter corrects speaker and room together and replaces any speaker correction."
	switch {
	case base == "none" && t.profile != "":
		return nil, "", "", fmt.Errorf("%w: %s was measured through profile %q, so its filter is part of what was measured; leave room.base out to stack on it", errBadRequest, ms[0].ID, t.profile)
	case base == "none":
		return nil, "", none, nil
	case !t.known:
		return nil, "", "", fmt.Errorf("%w: how %s was played is not known; set room.base \"none\" if it measured the uncorrected speaker", errBadRequest, ms[0].ID)
	case t.profile == "":
		return nil, "", none, nil
	}
	f, err := g.cachedProfileFIR(ctx, t.profile, t.bypassed)
	if err != nil {
		return nil, "", "", err
	}
	taps, err := roomBaseTaps(f, t.profile, out, outs, ms[0].FS)
	if err != nil {
		return nil, "", "", fmt.Errorf("%w: %v", errBadRequest, err)
	}
	if taps == nil {
		return nil, "", fmt.Sprintf("Measured through profile %q's bypass, a pass-through: the room filter corrects speaker and room together and replaces any speaker correction.", t.profile), nil
	}
	form := "filter"
	if t.bypassed {
		form = "bypass filter"
	}
	return taps, t.profile, fmt.Sprintf("Stacked on profile %q's %s on output %d, which the seat was measured through: the filter installed does both.", t.profile, form, out), nil
}

// roomBaseTaps is the filter to stack the room correction for output out on: profile f's filter there, resampled
// from the unit's rate to the sweeps' (fs), or nil for a pass-through. The room correction's profile carries outputs
// outs alone, full range, with a pass-through bypass (correct.Profile), so a profile that drives any other output (an
// active speaker's drivers, a subwoofer) or whose filter on out is band-limited (a crossover branch) is refused:
// stacking on it would drop those outputs and give a driver behind a crossover the full band in the bypass.
func roomBaseTaps(f *fir.FIR, profile string, out int, outs [2]int, fs int) ([]float32, error) {
	if out < 0 || out >= len(f.Channels) || silentTaps(f.Channels[out]) {
		return nil, fmt.Errorf("profile %q has no filter on output %d to stack the room correction on", profile, out)
	}
	for ch, taps := range f.Channels {
		if ch != outs[0] && ch != outs[1] && !silentTaps(taps) {
			return nil, fmt.Errorf("profile %q drives output %d as well as %d and %d (an active speaker or a subwoofer): the room correction's profile carries only those two, so it is not stacked on %q; measure the seat through a speaker correction on %d and %d alone", profile, ch, outs[0], outs[1], profile, outs[0], outs[1])
		}
	}
	taps := f.Channels[out]
	if unitImpulse(taps) {
		return nil, nil
	}
	if !correct.FullRange(taps, f.Rate) {
		return nil, fmt.Errorf("profile %q's filter on output %d is not full range (a crossover branch): the room correction is full range with a pass-through bypass, so it is not stacked on it", profile, out)
	}
	if fs == f.Rate {
		return taps, nil
	}
	rs, err := resample.FIR(f64(taps), f.Rate, fs)
	if err != nil {
		return nil, fmt.Errorf("profile %q's filter cannot be brought to the sweep's %d Hz: %v", profile, fs, err)
	}
	out32 := make([]float32, len(rs))
	for i, v := range rs {
		out32[i] = float32(v)
	}
	return out32, nil
}

// unitImpulse reports taps that are a single 1 and zeros (as near as the file's 32-bit samples get): a
// pass-through.
func unitImpulse(taps []float32) bool {
	ones := 0
	for _, v := range taps {
		switch {
		case math.Abs(float64(v)) < 1e-7:
		case math.Abs(float64(v)-1) < 1e-6:
			ones++
		default:
			return false
		}
	}
	return ones == 1
}
