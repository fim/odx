package gateway

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/roomeq"
	"github.com/fim/odx/internal/unit"
)

// roomEQRequest names the in-room sweeps (taken at the listening position) for each side, or a measurement group
// whose positions are averaged, with the few settings worth changing. Either side may be left out.
type roomEQRequest struct {
	Left  string `json:"left,omitempty"`
	Right string `json:"right,omitempty"`
	// Group names a measurement group instead of Left and Right; Average chooses how its positions combine.
	Group   string          `json:"group,omitempty"`
	Average *averageOptions `json:"average,omitempty"`
	// RoomGainDB, KneeHz, TiltDBPerOct, MaxBands, MaxCutDB and ToleranceDB override roomeq.Defaults when set
	// (pointers: 0 is a value).
	RoomGainDB   *float64 `json:"roomGainDb,omitempty"`
	KneeHz       *float64 `json:"kneeHz,omitempty"`
	TiltDBPerOct *float64 `json:"tiltDbPerOct,omitempty"`
	MaxBands     *int     `json:"maxBands,omitempty"`
	MaxCutDB     *float64 `json:"maxCutDb,omitempty"`
	ToleranceDB  *float64 `json:"toleranceDb,omitempty"`
	// Target is what the proposal aims at (roomeq.Defaults' parametric target when left out); MaxBoostDB lets it
	// fill dips (0 cuts only); HighHz is the top of the range designed (300 Hz by default, up to 1 kHz).
	Target     *roomEQTarget `json:"target,omitempty"`
	MaxBoostDB *float64      `json:"maxBoostDb,omitempty"`
	HighHz     *float64      `json:"highHz,omitempty"`
	// Bands (preview only) is an EQ the proposal is fitted on top of: each side's own and the both-channel bands are
	// applied to its sweep (or to each of a group's positions) first, with analysis.ApplyEQ, so the proposal adds to
	// them rather than repeating them.
	Bands *[]unit.Band `json:"bands,omitempty"`
}

// roomEQSide is one side's proposal.
type roomEQSide struct {
	Channel     string           `json:"channel"`               // "L" or "R"
	Measurement string           `json:"measurement,omitempty"` // the sweep, or
	Group       string           `json:"group,omitempty"`       // the group
	Members     []string         `json:"members,omitempty"`     // and its positions on this side
	LevelDB     float64          `json:"levelDb"`
	Bands       []unit.Band      `json:"bands"`
	Before      []roomeq.Point   `json:"before"`
	After       []roomeq.Point   `json:"after"`
	Skipped     []roomeq.Skipped `json:"skipped,omitempty"`     // peaks and dips left alone, and why
	ExtensionHz float64          `json:"extensionHz,omitempty"` // the bass extension the boosts kept above
}

// getRoomEQTargets lists the targets offered by name.
func (g *Gateway) getRoomEQTargets(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"presets": roomeq.Presets()})
}

// postRoomEQTargetImport reads a house curve file's text into points, so a page can draw the target it will send.
func (g *Gateway) postRoomEQTargetImport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	pts, err := roomeq.ParseCurve(req.Text)
	if err != nil {
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"points": pts})
}

// roomEQTarget names exactly one of a preset (roomeq.Presets), a curve's points, or a house curve's text as REW
// writes it (roomeq.ParseCurve).
type roomEQTarget struct {
	ID     string              `json:"id,omitempty"`
	Points []roomeq.CurvePoint `json:"points,omitempty"`
	Text   string              `json:"text,omitempty"`
}

// apply is p aiming at the target. A curve is the whole bass, so room gain and knee cannot come with one; nor with
// flat, which is the parametric target with no room gain.
func (t *roomEQTarget) apply(p roomeq.Params, req *roomEQRequest) (roomeq.Params, error) {
	n := 0
	for _, set := range []bool{t.ID != "", t.Points != nil, t.Text != ""} {
		if set {
			n++
		}
	}
	if n != 1 {
		return p, fmt.Errorf("%w: a target is one of id (%s), points or text", errBadRequest, strings.Join(roomeq.PresetIDs(), ", "))
	}
	var err error
	switch {
	case t.ID != "":
		p, err = roomeq.WithPreset(p, t.ID)
	case t.Points != nil:
		p.Curve, err = t.Points, roomeq.ValidateCurve(t.Points)
	default:
		p.Curve, err = roomeq.ParseCurve(t.Text)
	}
	if err != nil {
		return p, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	if req.RoomGainDB != nil || req.KneeHz != nil {
		switch {
		case p.Curve != nil:
			return p, fmt.Errorf("%w: a curve target sets the bass itself; leave out roomGainDb and kneeHz", errBadRequest)
		case t.ID == "flat":
			return p, fmt.Errorf("%w: the flat target has no room gain; use default for roomGainDb and kneeHz", errBadRequest)
		}
	}
	return p, nil
}

// params are the settings the request asks for, checked.
func (req *roomEQRequest) params() (roomeq.Params, error) {
	p := roomeq.Defaults()
	if req.Target != nil {
		var err error
		if p, err = req.Target.apply(p, req); err != nil {
			return p, err
		}
	}
	if req.MaxBoostDB != nil {
		p.MaxBoostDB = *req.MaxBoostDB
	}
	if req.HighHz != nil {
		p.HighHz = *req.HighHz
	}
	if req.RoomGainDB != nil {
		p.RoomGainDB = *req.RoomGainDB
	}
	if req.KneeHz != nil {
		p.KneeHz = *req.KneeHz
	}
	if req.TiltDBPerOct != nil {
		p.TiltDBPerOct = *req.TiltDBPerOct
	}
	if req.MaxBands != nil {
		p.MaxBands = *req.MaxBands
	}
	if req.MaxCutDB != nil {
		p.MaxCutDB = *req.MaxCutDB
	}
	if req.ToleranceDB != nil {
		p.ToleranceDB = *req.ToleranceDB
	}
	if err := p.Validate(); err != nil {
		return p, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	return p, nil
}

// proposeRoomEQ runs the proposal for each side named.
func (g *Gateway) proposeRoomEQ(req *roomEQRequest) ([]roomEQSide, error) {
	if req.Bands != nil {
		if err := unit.ValidateBands(*req.Bands); err != nil {
			return nil, err
		}
	}
	p, err := req.params()
	if err != nil {
		return nil, err
	}
	if req.Group != "" {
		return g.proposeRoomEQGroup(req, p)
	}
	if req.Average != nil {
		return nil, fmt.Errorf("%w: averaging settings need a group", errBadRequest)
	}
	if req.Left == "" && req.Right == "" {
		return nil, fmt.Errorf("%w: name a left or right room measurement", errBadRequest)
	}
	var sides []roomEQSide
	for _, s := range []struct{ id, ch string }{{req.Left, "L"}, {req.Right, "R"}} {
		if s.id == "" {
			continue
		}
		m, ok := g.measure.store.get(s.id)
		if !ok {
			return nil, fmt.Errorf("%w: no measurement %q", errNotFound, s.id)
		}
		if m.both() {
			return nil, errNeedsOneSide(m.ID, "room EQ is designed per side, so it")
		}
		h, err := req.withBands(m.H, m.FS, s.ch)
		if err != nil {
			return nil, err
		}
		prop, err := roomeq.Propose(h, m.FS, p)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		for i := range prop.Bands {
			prop.Bands[i].Channel = s.ch
		}
		sides = append(sides, roomEQSide{Channel: s.ch, Measurement: m.ID, LevelDB: prop.LevelDB, Bands: prop.Bands, Before: prop.Before, After: prop.After,
			Skipped: prop.Skipped, ExtensionHz: prop.ExtensionHz})
	}
	return sides, nil
}

// withBands is the impulse h of a sweep on side ("L" or "R") through that side's and the both-channel bands of
// req.Bands; h itself without them. The bands have been validated.
func (req *roomEQRequest) withBands(h []float64, fs int, side string) ([]float64, error) {
	if req.Bands == nil {
		return h, nil
	}
	ch := -1 // the whole-side channel number analysis.BandsFor reads the side from
	if side == "R" {
		ch = -2
	}
	out, _, err := analysis.ApplyEQ(h, fs, analysis.BandsFor(*req.Bands, ch))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	return out, nil
}

// proposeRoomEQGroup averages each side of the group over the range the proposal reads (each position smoothed as
// the proposal would smooth one sweep) and proposes cuts from the average, judging peaks by the positions' spread.
func (g *Gateway) proposeRoomEQGroup(req *roomEQRequest, p roomeq.Params) ([]roomEQSide, error) {
	if req.Left != "" || req.Right != "" {
		return nil, fmt.Errorf("%w: name a group or left/right measurements, not both", errBadRequest)
	}
	name, err := groupName(req.Group)
	if err != nil {
		return nil, err
	}
	var o averageOptions
	if req.Average != nil {
		o = *req.Average
	}
	if o.RefLowHz == nil && o.RefHighHz == nil { // match the positions where the proposal reads its 0 dB
		o.RefLowHz, o.RefHighHz = &p.RefLowHz, &p.RefHighHz
	}
	// The grid and front end a single sweep's proposal uses, so one position proposes what `left` would.
	hz, err := roomeq.Grid(p)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	// The bands go on each position's impulse before it is smoothed and averaged, not on the average. For a
	// magnitude-only average the two would agree if the EQ were applied to the levels before the smoothing (the
	// same gain at every position of a side adds to a dB mean, factors out of a power mean, moves the reference
	// band of every position alike and leaves the spread alone), but each position is smoothed (1/6 octave) before
	// averaging, and smoothing does not commute with a narrow band: a Q 8 cut smoothed is shallower than the cut.
	// Filtering each impulse is what the single-sweep path does (withBands), so a group of one position proposes
	// exactly what that sweep does, with or without bands.
	pre := func(h []float64, fs int, side string) ([]float64, error) { return req.withBands(h, fs, side) }
	groupSides, err := g.averageGroupWith(name, o, hz, p.SmoothOctaves, pre)
	if err != nil {
		return nil, err
	}
	var sides []roomEQSide
	for _, s := range groupSides {
		prop, err := roomeq.ProposeResponse(roomeq.Response{Hz: s.Avg.Hz, DB: s.Avg.DB, SpreadDB: s.Avg.Std}, p)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		for i := range prop.Bands {
			prop.Bands[i].Channel = s.Channel
		}
		members := make([]string, len(s.Members))
		for i, m := range s.Members {
			members[i] = m.ID
		}
		sides = append(sides, roomEQSide{Channel: s.Channel, Group: name, Members: members, LevelDB: prop.LevelDB, Bands: prop.Bands,
			Before: prop.Before, After: prop.After, Skipped: prop.Skipped, ExtensionHz: prop.ExtensionHz})
	}
	return sides, nil
}

// postRoomEQPreview proposes the cuts and shows their effect, without touching the unit.
func (g *Gateway) postRoomEQPreview(w http.ResponseWriter, r *http.Request) {
	var req roomEQRequest
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	sides, err := g.proposeRoomEQ(&req)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sides": sides})
}

// postRoomEQApply writes the proposed cuts to the unit's parametric EQ. A side that received cuts has its bands
// replaced by them; a side with nothing to cut, a side not named, and bands on both channels stay as they are.
func (g *Gateway) postRoomEQApply(w http.ResponseWriter, r *http.Request) {
	var req roomEQRequest
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.Bands != nil {
		fail(w, fmt.Errorf("%w: bands are for the preview; apply writes the proposal alone", errBadRequest))
		return
	}
	sides, err := g.proposeRoomEQ(&req)
	if err != nil {
		fail(w, err)
		return
	}
	replaced := map[string]bool{}
	var proposed []unit.Band
	for _, s := range sides {
		if len(s.Bands) == 0 {
			continue // nothing to put in their place: leave that side's bands alone
		}
		replaced[s.Channel] = true
		proposed = append(proposed, s.Bands...)
	}
	err = g.write(r, func(ctx context.Context, c *unit.Client) error {
		g.peqMu.Lock()
		defer g.peqMu.Unlock()
		return g.undoableLocked(ctx, c, "Room EQ applied", func() error {
			return g.modifyPEQLocked(ctx, c, func(current []unit.Band) []unit.Band {
				var next []unit.Band
				for _, b := range current {
					if !replaced[b.Channel] {
						next = append(next, b)
					}
				}
				return append(next, proposed...)
			})
		})
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sides": sides, "bands": g.Snapshot().PEQ})
}
