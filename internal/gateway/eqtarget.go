package gateway

import (
	"fmt"

	"github.com/fim/odx/internal/roomeq"
)

// setTarget is the target curve an EQ set was designed to (Tune's target matching, the Room EQ designer), so that
// validating the set later checks it against the same curve. Saved with the set by whoever designed it; a set saved
// before sets kept one has its target read from its name (Inferred). It is a preset (ID one of roomeq.Presets, the
// parametric "default" with its room gain, knee and range top) or a custom curve (ID "custom", Points), plus a tilt.
type setTarget struct {
	ID           string              `json:"id"`
	Name         string              `json:"name,omitempty"`
	Points       []roomeq.CurvePoint `json:"points,omitempty"`
	RoomGainDB   *float64            `json:"roomGainDb,omitempty"`
	KneeHz       *float64            `json:"kneeHz,omitempty"`
	HighHz       *float64            `json:"highHz,omitempty"`
	TiltDBPerOct float64             `json:"tiltDbPerOct,omitempty"`
	// Inferred: read from the set's name, not saved with it. Only ever in replies.
	Inferred bool `json:"inferred,omitempty"`
}

// customTarget is the ID of a target given by its points.
const customTarget = "custom"

// clean checks a target a client sends and returns it as stored: a preset under its current id and with its name,
// a custom curve with its points.
func (t setTarget) clean() (*setTarget, error) {
	if t.Inferred {
		return nil, fmt.Errorf("%w: a saved target is not inferred", errBadRequest)
	}
	if t.ID == customTarget {
		if len(t.Points) == 0 {
			return nil, fmt.Errorf("%w: a custom target needs its points", errBadRequest)
		}
		if t.Name == "" {
			t.Name = "Custom curve"
		}
	} else {
		pr, ok := roomeq.PresetByID(t.ID)
		if !ok {
			return nil, fmt.Errorf("%w: no target %q; the presets are %v, or custom with points", errBadRequest, t.ID, roomeq.PresetIDs())
		}
		if t.Points != nil {
			return nil, fmt.Errorf("%w: points make a custom target, not %q", errBadRequest, t.ID)
		}
		t.ID, t.Name = pr.ID, pr.Name
	}
	if _, err := t.params(roomeq.Defaults()); err != nil {
		return nil, err
	}
	return &t, nil
}

// params is p aiming at the target. A curve sets the whole bass, so room gain and knee come only with the
// parametric default, as for /api/roomeq/preview.
func (t setTarget) params(p roomeq.Params) (roomeq.Params, error) {
	var err error
	if t.ID == customTarget {
		p.Curve, err = t.Points, roomeq.ValidateCurve(t.Points)
	} else {
		p, err = roomeq.WithPreset(p, t.ID)
	}
	if err != nil {
		return p, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	if (t.RoomGainDB != nil || t.KneeHz != nil) && t.ID != "default" {
		return p, fmt.Errorf("%w: room gain and knee belong to the default target only", errBadRequest)
	}
	if t.RoomGainDB != nil {
		p.RoomGainDB = *t.RoomGainDB
	}
	if t.KneeHz != nil {
		p.KneeHz = *t.KneeHz
	}
	if t.HighHz != nil {
		p.HighHz = *t.HighHz
	}
	p.TiltDBPerOct = t.TiltDBPerOct
	if err := p.Validate(); err != nil {
		return p, fmt.Errorf("%w: target: %v", errBadRequest, err)
	}
	return p, nil
}

// inferTarget is the target a set's name names (roomeq.InferPreset), marked inferred, or nil.
func inferTarget(name string) *setTarget {
	id, ok := roomeq.InferPreset(name)
	if !ok {
		return nil
	}
	pr, _ := roomeq.PresetByID(id)
	return &setTarget{ID: pr.ID, Name: pr.Name, Inferred: true}
}
