package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/fim/odx/internal/analysis"
	"github.com/fim/odx/internal/average"
)

// Measurement groups name the in-room sweeps taken at several mic positions around the seat, per side, so the room
// EQ can be designed from their average (internal/average) instead of from one point.
//
// Groups live in their own JSON file (--groups, beside the measurements directory and the EQ sets, never inside the
// measurements directory, whose loader takes every .json file for a measurement). Not a field on the measurements:
// a measurement file holds the impulse (hundreds of KB) and is written once; a group is a relation with its own
// name and lifecycle, edited as a whole, and one sweep may belong to several groups (a 9-position average and the
// 5-position one inside it). Members are measurement IDs; a member deleted later is reported as missing and the
// group's average refuses to run until the group is redefined, rather than quietly averaging fewer positions.

// measureGroup is one stored group.
type measureGroup struct {
	Name  string    `json:"name"`
	Left  []string  `json:"left"`
	Right []string  `json:"right"`
	At    time.Time `json:"at"`
}

type groupsFile struct {
	Groups map[string]measureGroup `json:"groups"`
}

// maxGroupMembers bounds one side of a group; REW-style averaging uses 6–9 positions.
const maxGroupMembers = 32

// groupStore holds the groups, persisted as one JSON file (path empty: memory only). A file that exists but cannot
// be read is never overwritten.
type groupStore struct {
	path    string
	mu      sync.Mutex
	groups  map[string]measureGroup
	loadErr error
}

func newGroupStore(path string) *groupStore {
	return &groupStore{path: path, groups: map[string]measureGroup{}}
}

func (s *groupStore) load() error {
	if s.path == "" {
		return nil
	}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil {
		var f groupsFile
		if err = json.Unmarshal(b, &f); err == nil {
			if f.Groups != nil {
				s.groups = f.Groups
			}
			return nil
		}
	}
	s.loadErr = fmt.Errorf("%w: measurement groups file %s could not be read (%v); fix or remove it", errStorage, s.path, err)
	return s.loadErr
}

// mutate applies fn to a copy of the groups and keeps it once it is on disk.
func (s *groupStore) mutate(fn func(m map[string]measureGroup) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return s.loadErr
	}
	next := maps.Clone(s.groups)
	if err := fn(next); err != nil {
		return err
	}
	if err := s.save(next); err != nil {
		return fmt.Errorf("%w: measurement groups not saved: %v", errStorage, err)
	}
	s.groups = next
	return nil
}

func (s *groupStore) save(groups map[string]measureGroup) error {
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(groupsFile{Groups: groups}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(s.path+".tmp", b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(s.path+".tmp", s.path); err != nil {
		os.Remove(s.path + ".tmp")
		return err
	}
	return nil
}

func (s *groupStore) get(name string) (measureGroup, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return measureGroup{}, false, s.loadErr
	}
	g, ok := s.groups[name]
	return g, ok, nil
}

func (s *groupStore) list() ([]measureGroup, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	out := []measureGroup{}
	for _, name := range slices.Sorted(maps.Keys(s.groups)) {
		out = append(out, s.groups[name])
	}
	return out, nil
}

// groupName validates a group name from the URL: trimmed, 1–64 characters, no "/" or control characters.
func groupName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	switch {
	case name == "":
		return "", fmt.Errorf("%w: give the group a name", errBadRequest)
	case name == "." || name == "..":
		return "", fmt.Errorf("%w: a group cannot be called %q", errBadRequest, name)
	case !utf8.ValidString(name):
		return "", fmt.Errorf("%w: group name is not valid UTF-8", errBadRequest)
	case utf8.RuneCountInString(name) > 64:
		return "", fmt.Errorf("%w: group name is longer than 64 characters", errBadRequest)
	case strings.Contains(name, "/"):
		return "", fmt.Errorf("%w: group name must not contain \"/\"", errBadRequest)
	case strings.IndexFunc(name, unicode.IsControl) >= 0:
		return "", fmt.Errorf("%w: group name must not contain control characters", errBadRequest)
	}
	return name, nil
}

// groupView is a group as the API lists it: with the members that no longer exist.
type groupView struct {
	measureGroup
	Missing []string `json:"missing"`
}

func (g *Gateway) viewGroup(mg measureGroup) groupView {
	v := groupView{measureGroup: mg, Missing: []string{}}
	for _, id := range slices.Concat(mg.Left, mg.Right) {
		if _, ok := g.measure.store.get(id); !ok {
			v.Missing = append(v.Missing, id)
		}
	}
	return v
}

func (g *Gateway) getGroups(w http.ResponseWriter, r *http.Request) {
	list, err := g.groups.list()
	if err != nil {
		fail(w, err)
		return
	}
	out := make([]groupView, len(list))
	for i, mg := range list {
		out[i] = g.viewGroup(mg)
	}
	writeJSON(w, http.StatusOK, map[string]any{"groups": out})
}

// putGroup creates or replaces a group: {"left": [ids], "right": [ids]}. Every member must exist and belong to its
// side (L: outputs 0, 2, 4 and whole-side -1; R: 1, 3, 5 and -2), once; a measurement of both speakers together
// (analysis.Both) belongs to neither.
func (g *Gateway) putGroup(w http.ResponseWriter, r *http.Request) {
	name, err := groupName(r.PathValue("name"))
	if err != nil {
		fail(w, err)
		return
	}
	var req struct {
		Left  []string `json:"left"`
		Right []string `json:"right"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if len(req.Left) == 0 && len(req.Right) == 0 {
		fail(w, fmt.Errorf("%w: name the left and/or right measurements of the group", errBadRequest))
		return
	}
	for _, s := range []struct {
		ids  []string
		side string
	}{{req.Left, "L"}, {req.Right, "R"}} {
		if len(s.ids) > maxGroupMembers {
			fail(w, fmt.Errorf("%w: at most %d measurements per side", errBadRequest, maxGroupMembers))
			return
		}
		seen := map[string]bool{}
		for _, id := range s.ids {
			m, ok := g.measure.store.get(id)
			switch {
			case !ok:
				fail(w, fmt.Errorf("%w: no measurement %q", errNotFound, id))
				return
			case seen[id]:
				fail(w, fmt.Errorf("%w: %q is in the group twice", errBadRequest, id))
				return
			case m.both():
				fail(w, errNeedsOneSide(id, "a group's positions are per side, so it"))
				return
			case analysis.Side(m.Channel) != s.side:
				fail(w, fmt.Errorf("%w: %q measured the %s side; it cannot be one of the %s positions", errBadRequest, id, analysis.Side(m.Channel), s.side))
				return
			}
			seen[id] = true
		}
	}
	mg := measureGroup{Name: name, Left: nonNilStrings(req.Left), Right: nonNilStrings(req.Right), At: time.Now().UTC()}
	if err := g.groups.mutate(func(m map[string]measureGroup) error { m[name] = mg; return nil }); err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, g.viewGroup(mg))
}

func (g *Gateway) deleteGroup(w http.ResponseWriter, r *http.Request) {
	name, err := groupName(r.PathValue("name"))
	if err != nil {
		fail(w, err)
		return
	}
	err = g.groups.mutate(func(m map[string]measureGroup) error {
		if _, ok := m[name]; !ok {
			return fmt.Errorf("%w: no measurement group %q", errNotFound, name)
		}
		delete(m, name)
		return nil
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": name})
}

// renameGroup gives a group another name: {"to"} → the group. Its members and creation time stay; 404 without the
// group, 409 when the new name is another group's. Renaming to its own name changes nothing.
func (g *Gateway) renameGroup(w http.ResponseWriter, r *http.Request) {
	from, err := groupName(r.PathValue("name"))
	if err != nil {
		fail(w, err)
		return
	}
	var req struct {
		To string `json:"to"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	to, err := groupName(req.To)
	if err != nil {
		fail(w, err)
		return
	}
	var out measureGroup
	err = g.groups.mutate(func(m map[string]measureGroup) error {
		mg, ok := m[from]
		if !ok {
			return fmt.Errorf("%w: no measurement group %q", errNotFound, from)
		}
		if _, taken := m[to]; taken && to != from {
			return fmt.Errorf("%w: there is already a measurement group %q", errConflict, to)
		}
		delete(m, from)
		mg.Name = to
		m[to] = mg
		out = mg
		return nil
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, g.viewGroup(out))
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// averageOptions choose how a group's positions are combined. Zero values are the defaults: power average, matched
// at the reference band, every position weighed the same.
type averageOptions struct {
	Method    string `json:"method,omitempty"`    // "power" (default) or "db"
	Normalize string `json:"normalize,omitempty"` // "band" (default) or "none"
	// RefLowHz..RefHighHz is the band the positions are matched at; default 300–600 Hz (roomeq's reference band).
	RefLowHz  *float64 `json:"refLowHz,omitempty"`
	RefHighHz *float64 `json:"refHighHz,omitempty"`
	// CentreWeight weighs each side's first position (the centre of the seat in the guided session) against the
	// others' 1; default 1.
	CentreWeight *float64 `json:"centreWeight,omitempty"`
}

// resolved returns the averaging parameters for n positions, and the method and normalisation names in full.
func (o averageOptions) resolved(n int) (average.Params, string, string, error) {
	p := average.Params{}
	method, norm := o.Method, o.Normalize
	switch method {
	case "", string(average.Power):
		method, p.Method = string(average.Power), average.Power
	case string(average.DB):
		p.Method = average.DB
	default:
		return p, "", "", fmt.Errorf("%w: method must be \"power\" or \"db\"", errBadRequest)
	}
	switch norm {
	case "", "band":
		norm = "band"
		p.RefLowHz, p.RefHighHz = 300, 600
		if o.RefLowHz != nil {
			p.RefLowHz = *o.RefLowHz
		}
		if o.RefHighHz != nil {
			p.RefHighHz = *o.RefHighHz
		}
		if !(p.RefLowHz > 0 && p.RefHighHz > p.RefLowHz) {
			return p, "", "", fmt.Errorf("%w: the reference band must run upwards from above 0 Hz", errBadRequest)
		}
	case "none":
	default:
		return p, "", "", fmt.Errorf("%w: normalize must be \"band\" or \"none\"", errBadRequest)
	}
	if o.CentreWeight != nil {
		cw := *o.CentreWeight
		if err := average.ValidCentreWeight(cw); err != nil {
			return p, "", "", fmt.Errorf("%w: %v", errBadRequest, err)
		}
		p.Weights = make([]float64, n)
		for i := range p.Weights {
			p.Weights[i] = 1
		}
		if n > 0 {
			p.Weights[0] = cw
		}
	}
	return p, method, norm, nil
}

// groupMember is one position of an averaged side.
type groupMember struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	OffsetDB float64 `json:"offsetDb"` // what the normalisation added to it
}

// groupSide is one side's average.
type groupSide struct {
	Channel string         `json:"channel"`
	Members []groupMember  `json:"members"`
	Avg     average.Result `json:"-"`
}

// averageGroup averages each side of group name on the grid hz, each position smoothed over smooth octaves first.
func (g *Gateway) averageGroup(name string, o averageOptions, hz []float64, smooth float64) ([]groupSide, error) {
	return g.averageGroupWith(name, o, hz, smooth, nil)
}

// averageGroupWith is averageGroup with each position's impulse first passed through pre (nil: as stored), given
// its sample rate and the side ("L" or "R") it belongs to.
func (g *Gateway) averageGroupWith(name string, o averageOptions, hz []float64, smooth float64, pre func(h []float64, fs int, side string) ([]float64, error)) ([]groupSide, error) {
	mg, ok, err := g.groups.get(name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: no measurement group %q", errNotFound, name)
	}
	var sides []groupSide
	for _, s := range []struct {
		ids []string
		ch  string
	}{{mg.Left, "L"}, {mg.Right, "R"}} {
		if len(s.ids) == 0 {
			continue
		}
		p, _, _, err := o.resolved(len(s.ids))
		if err != nil {
			return nil, err
		}
		side := groupSide{Channel: s.ch}
		var spectra [][]float64
		for _, id := range s.ids {
			m, ok := g.measure.store.get(id)
			if !ok {
				return nil, fmt.Errorf("%w: measurement %q of group %q no longer exists; redefine the group", errConflict, id, name)
			}
			h := m.H
			if pre != nil {
				if h, err = pre(m.H, m.FS, s.ch); err != nil {
					return nil, err
				}
			}
			db, err := average.Spectrum(h, m.FS, hz, smooth)
			if err != nil {
				return nil, fmt.Errorf("%w: %s: %v", errBadRequest, id, err)
			}
			spectra = append(spectra, db)
			side.Members = append(side.Members, groupMember{ID: id, Name: m.Name})
		}
		avg, err := average.Average(hz, spectra, p)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errBadRequest, err)
		}
		for i := range side.Members {
			side.Members[i].OffsetDB = round2(avg.OffsetsDB[i])
		}
		side.Avg = *avg
		sides = append(sides, side)
	}
	return sides, nil
}

// getGroupAverage: ?method=power|db, normalize=band|none, refLo, refHi (Hz), smooth (octaves, default 1/6), lo, hi
// (Hz, default 20–20000), centreWeight → per side the average, min, max and standard deviation on a 1/48-octave grid.
func (g *Gateway) getGroupAverage(w http.ResponseWriter, r *http.Request) {
	name, err := groupName(r.PathValue("name"))
	if err != nil {
		fail(w, err)
		return
	}
	v := r.URL.Query()
	o := averageOptions{Method: v.Get("method"), Normalize: v.Get("normalize")}
	lo, hi, smooth := 20.0, 20000.0, 1.0/6
	q := &query{v: v}
	var refLo, refHi, cw float64
	q.float("lo", &lo)
	q.float("hi", &hi)
	q.float("smooth", &smooth)
	if v.Has("refLo") {
		q.float("refLo", &refLo)
		o.RefLowHz = &refLo
	}
	if v.Has("refHi") {
		q.float("refHi", &refHi)
		o.RefHighHz = &refHi
	}
	if v.Has("centreWeight") {
		q.float("centreWeight", &cw)
		o.CentreWeight = &cw
	}
	if q.err != nil {
		fail(w, q.err)
		return
	}
	params, method, norm, err := o.resolved(0)
	if err != nil {
		fail(w, err)
		return
	}
	hz, err := average.Grid(lo, hi, 48) // refuses absurd ranges; each sweep's own Nyquist is checked per member
	if err != nil {
		fail(w, fmt.Errorf("%w: %v", errBadRequest, err))
		return
	}
	sides, err := g.averageGroup(name, o, hz, smooth)
	if err != nil {
		fail(w, err)
		return
	}
	type sideJSON struct {
		groupSide
		Hz  []float64 `json:"hz"`
		DB  []float64 `json:"db"`
		Min []float64 `json:"min"`
		Max []float64 `json:"max"`
		Std []float64 `json:"std"`
	}
	out := make([]sideJSON, len(sides))
	for i, s := range sides {
		out[i] = sideJSON{groupSide: s, Hz: roundAll2(s.Avg.Hz), DB: roundAll2(s.Avg.DB), Min: roundAll2(s.Avg.Min), Max: roundAll2(s.Avg.Max), Std: roundAll2(s.Avg.Std)}
	}
	res := map[string]any{"name": name, "method": method, "normalize": norm, "smoothOct": smooth, "sides": out}
	if norm == "band" {
		res["refLowHz"], res["refHighHz"] = params.RefLowHz, params.RefHighHz
	}
	writeJSON(w, http.StatusOK, res)
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func roundAll2(v []float64) []float64 {
	out := make([]float64, len(v))
	for i, x := range v {
		out[i] = round2(x)
	}
	return out
}
