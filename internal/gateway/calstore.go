package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// calStore keeps microphone calibration files, one JSON file each in dir (empty: memory only). The directory is its
// own, never the measurements directory, whose loader takes every .json file for a measurement.
type calStore struct {
	dir string

	mu    sync.Mutex
	items map[string]*calEntry
}

func newCalStore(dir string) *calStore { return &calStore{dir: dir, items: map[string]*calEntry{}} }

// load reads every stored calibration. A missing directory is an empty store; a file that does not parse is
// reported, and the rest still load.
func (s *calStore) load() error {
	if s.dir == "" {
		return nil
	}
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.dir, e.Name()))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var c calEntry
		if err := json.Unmarshal(b, &c); err != nil || len(c.Cal.Points) < 2 {
			errs = append(errs, fmt.Errorf("%s: not a calibration (%v)", e.Name(), err))
			continue
		}
		c.ID = strings.TrimSuffix(e.Name(), ".json") // the file name is the identity, as for measurements
		s.items[c.ID] = &c
	}
	return errors.Join(errs...)
}

// put stores c under its ID, replacing any calibration with that ID.
func (s *calStore) put(c *calEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dir != "" {
		if err := os.MkdirAll(s.dir, 0o755); err != nil {
			return err
		}
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		path := filepath.Join(s.dir, c.ID+".json")
		if err := os.WriteFile(path+".tmp", b, 0o644); err != nil {
			return err
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			os.Remove(path + ".tmp")
			return err
		}
	}
	s.items[c.ID] = c
	return nil
}

func (s *calStore) get(id string) (*calEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.items[id]
	return c, ok
}

// remove deletes a calibration and its file; errNotFound if there is none.
func (s *calStore) remove(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[id]; !ok {
		return fmt.Errorf("%w: no calibration %q", errNotFound, id)
	}
	if s.dir != "" {
		if err := os.Remove(filepath.Join(s.dir, id+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	delete(s.items, id)
	return nil
}

// list returns every calibration by ID.
func (s *calStore) list() []*calEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*calEntry, 0, len(s.items))
	for _, c := range s.items {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
