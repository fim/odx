package gateway

import (
	"context"
	"fmt"
	"net/http"

	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/unit"
)

// correctRequest names the measurements to correct and the design settings. Either side may be left out.
type correctRequest struct {
	Left   string         `json:"left,omitempty"`
	Right  string         `json:"right,omitempty"`
	Params correct.Params `json:"params"`
	// Outputs are where each side's filter goes; left out, the stock app's placement for a passive speaker is
	// used: bass/main, 2 left and 3 right.
	Outputs *struct{ Left, Right int } `json:"outputs"`
	Name    string                     `json:"name,omitempty"` // install only
	// Engine is "" or "ours" (internal/correct), or "room": an in-room correction from seat sweeps.
	Engine string `json:"engine,omitempty"`
	// Room is the room engine's settings (engine "room": an in-room correction from seat sweeps, correct.DesignRoom).
	Room *roomOptions `json:"room,omitempty"`
}

// correctSide is one side's design, for the preview.
type correctSide struct {
	Measurement string  `json:"measurement"`
	Output      int     `json:"output"`
	LowHz       float64 `json:"lowHz"`
	LevelDB     float64 `json:"levelDb"`
	// AheadLossDB is the filter's energy it cannot anticipate its lobe with, dB.
	AheadLossDB *float64        `json:"aheadLossDb,omitempty"`
	Measured    []correct.Point `json:"measured"`
	Corrected   []correct.Point `json:"corrected"`
	Gain        []correct.Point `json:"gain"`
	Engine      string          `json:"engine"`
	// Target, Notes and Room belong to the room engine: the target on the same frequencies, what the design was
	// stacked on, and its own figures.
	Target []correct.Point `json:"target,omitempty"`
	Notes  []string        `json:"notes,omitempty"`
	Room   *roomSide       `json:"room,omitempty"`
	// base is the filter a room side was measured through (nil: none), for the audition's prediction.
	base   []float32
	baseFS int // the base's rate: the sweep's
}

// designSides runs the design for each side named in req and returns the previews, the filters by output and the
// measurements' sample rate.
func (g *Gateway) designSides(ctx context.Context, req *correctRequest) ([]correctSide, map[int][]float32, int, error) {
	switch req.Engine {
	case "", "ours":
		req.Engine = "ours"
	case "room":
	default:
		return nil, nil, 0, fmt.Errorf("%w: engine must be \"ours\" or \"room\"", errBadRequest)
	}
	if req.Engine != "room" && req.Room != nil {
		return nil, nil, 0, fmt.Errorf("%w: room settings need engine \"room\"", errBadRequest)
	}
	if req.Outputs == nil {
		req.Outputs = &struct{ Left, Right int }{2, 3}
	}
	if req.Left == "" && req.Right == "" {
		return nil, nil, 0, fmt.Errorf("%w: name a left or right measurement", errBadRequest)
	}
	if req.Left != "" && req.Right != "" && req.Outputs.Left == req.Outputs.Right {
		return nil, nil, 0, fmt.Errorf("%w: left and right cannot share output %d", errBadRequest, req.Outputs.Left)
	}
	if req.Engine == "room" {
		return g.designRoomSides(ctx, req)
	}
	var sides []correctSide
	filters := map[int][]float32{}
	fs := 0
	for _, s := range []struct {
		id  string
		out int
	}{{req.Left, req.Outputs.Left}, {req.Right, req.Outputs.Right}} {
		if s.id == "" {
			continue
		}
		m, ok := g.measure.store.get(s.id)
		if !ok {
			return nil, nil, 0, fmt.Errorf("%w: no measurement %q", errNotFound, s.id)
		}
		if fs != 0 && m.FS != fs {
			return nil, nil, 0, fmt.Errorf("%w: the measurements have different sample rates (%d and %d Hz)", errBadRequest, fs, m.FS)
		}
		fs = m.FS
		p := req.Params
		if p.GateMs == 0 { // the window the measurement is shown with: its analysis' gate, or the default
			p.GateMs = m.view(0, false).GateMs
		}
		cs := correctSide{Measurement: m.ID, Output: s.out, Engine: req.Engine}
		f, err := correct.Design(m.H, m.FS, p)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		loss := f.AheadLossDB
		cs.AheadLossDB = &loss
		// Gain and Corrected are the realised 4096-tap filter's, what the unit will play, not the design's.
		cs.LowHz, cs.LevelDB, cs.Measured, cs.Corrected, cs.Gain = f.LowHz, f.LevelDB, f.Measured, f.Corrected, f.Gain
		sides = append(sides, cs)
		filters[s.out] = f.Taps
	}
	return sides, filters, fs, nil
}

// postCorrectPreview designs the correction and returns what it would do, without touching the unit.
func (g *Gateway) postCorrectPreview(w http.ResponseWriter, r *http.Request) {
	var req correctRequest
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	sides, _, _, err := g.designSides(r.Context(), &req)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sides": sides})
}

// postCorrectInstall designs the correction, builds a profile from it and imports it on the unit under req.Name,
// through the same checks as any imported profile.
func (g *Gateway) postCorrectInstall(w http.ResponseWriter, r *http.Request) {
	var req correctRequest
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if err := unit.ValidProfileName(req.Name); err != nil {
		fail(w, err)
		return
	}
	if g.requireProfile(req.Name, false) == nil {
		fail(w, fmt.Errorf("%w: a profile named %q already exists; choose another name", errConflict, req.Name))
		return
	}
	_, filters, fs, err := g.designSides(r.Context(), &req)
	if err != nil {
		fail(w, err)
		return
	}
	doc, err := correct.Profile(filters, fs)
	if err != nil {
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	}
	rules := fir.DefaultRules()
	if _, err := unit.ValidateImport(doc, req.Name, rules); err != nil {
		fail(w, err)
		return
	}
	g.profileImport(w, r, req.Name, func(ctx context.Context, c *unit.Client) error {
		return c.ImportProfile(ctx, doc, req.Name, rules)
	})
}
