package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"

	"github.com/fim/odx/internal/measure"
)

// getDistortion: ?order (highest harmonic, 2–9, default 5 or what the sweep keeps apart), window (ms cap on every
// window), smooth (octaves, default 1/3), points (per octave, default 12) → harmonic distortion from the sweep's raw
// companion (measure.HarmonicDistortion). 404 when the measurement or its raw companion is missing, 422 when the
// companion cannot carry the analysis, 500 when it cannot be read, 400 for options out of range. It writes nothing.
func (g *Gateway) getDistortion(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	m, ok := g.measure.store.get(id)
	if !ok {
		fail(w, fmt.Errorf("%w: no measurement %q", errNotFound, id))
		return
	}
	if m.Origin == OriginRecording {
		// A recording's distortion was computed from the recording when it was stored, by sweep.Analyse, in this
		// same shape; the recording itself is not kept, so it cannot be recomputed with other options.
		if len(r.URL.Query()) > 0 {
			fail(w, fmt.Errorf("%w: a microphone recording's distortion was computed when it was stored; order, window, smooth and points do not apply", errBadRequest))
			return
		}
		if m.Distortion == nil {
			fail(w, fmt.Errorf("%w: recording %q has no distortion data (its sweep spans under two octaves)", errNotFound, id))
			return
		}
		writeJSON(w, http.StatusOK, struct {
			ID string `json:"id"`
			*measure.Distortion
		}{id, m.Distortion})
		return
	}
	var opt measure.DistortionOptions
	q := &query{v: r.URL.Query()}
	q.int("order", &opt.MaxOrder)
	q.float("window", &opt.MaxWindowMs)
	q.float("smooth", &opt.SmoothOctaves)
	q.int("points", &opt.PointsPerOctave)
	if q.err != nil {
		fail(w, q.err)
		return
	}
	in, err := g.measure.store.distortionInput(id, m.FS)
	if err != nil {
		fail(w, err) // 404, 422 (measure.ErrUnusable) or 500 (errStorage)
		return
	}
	d, err := in.Distortion(opt)
	if errors.Is(err, measure.ErrUnusable) {
		fail(w, err)
		return
	}
	if err != nil {
		fail(w, bad(err))
		return
	}
	writeJSON(w, http.StatusOK, struct {
		ID string `json:"id"`
		*measure.Distortion
	}{id, d})
}

// distCacheSize is how many prepared analyses are kept: each holds a few one-period spectra (about 2 MB) plus the
// harmonic impulses asked for, and a page compares a handful of measurements at a time.
const distCacheSize = 4

// distCache keeps the most recently used prepared distortion analyses. The zero value is ready.
type distCache struct {
	mu    sync.Mutex
	ids   []string // least recently used first
	items map[string]*measure.DistortionInput
}

func (c *distCache) get(id string) *measure.DistortionInput {
	c.mu.Lock()
	defer c.mu.Unlock()
	in, ok := c.items[id]
	if ok {
		c.touch(id)
	}
	return in
}

func (c *distCache) put(id string, in *measure.DistortionInput) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = map[string]*measure.DistortionInput{}
	}
	c.items[id] = in
	c.touch(id)
	for len(c.ids) > distCacheSize {
		delete(c.items, c.ids[0])
		c.ids = c.ids[1:]
	}
}

func (c *distCache) drop(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.items, id)
	c.ids = slices.DeleteFunc(c.ids, func(s string) bool { return s == id })
}

// touch moves id to the most recently used end; the caller holds mu.
func (c *distCache) touch(id string) {
	c.ids = append(slices.DeleteFunc(c.ids, func(s string) bool { return s == id }), id)
}
