package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/fim/odx/internal/compare"
	"github.com/fim/odx/internal/secret"
	"github.com/fim/odx/internal/unit"
)

// The comparisons are kept in one file (Config.CompareStorePath), written on every change, so a gateway restart
// during a test (an install) resumes it. The file holds the blind secret, so it is sealed with AES-256-GCM under a
// key in the keychain (Config.CompareKey); plain JSON, mode 0600, only where there is no keychain. A file that
// cannot be read is reported and never overwritten: comparisons cannot start until it is fixed or removed. One
// record in it that cannot be restored is left out by itself (restoreCompares).

// compareMagic heads the sealed file and is authenticated with it.
const compareMagic = "odx-comparisons-v1\n"

// compareFileVersion is the format written. A newer one is refused, never overwritten.
const compareFileVersion = 1

// compareFile is the store's content.
type compareFile struct {
	Version     int            `json:"version"`
	Comparisons []savedCompare `json:"comparisons"` // oldest first
	Active      string         `json:"active,omitempty"`
}

// savedCompare is a comparison with what the gateway keeps beside it.
type savedCompare struct {
	compare.Saved
	// Applied is the offset in effect (Master − the listener's base), so the base is right after a restart: the unit
	// kept playing at Master throughout.
	Applied float64 `json:"applied"`
	// Stored is each profile variant's bands as the comparison first found them, for contenders "as stored".
	Stored []peqStash `json:"stored,omitempty"`
}

type compareStore struct {
	path    string
	key     secret.Key // nil: plain JSON
	loadErr error      // the file exists but could not be read; it is never overwritten
	raw     []byte     // the file as load read it
	// warning says which records were dropped when the file was restored (and where the file as found was kept).
	warning string
}

// load reads the file; none is an empty store.
func (s *compareStore) load() (compareFile, error) {
	var f compareFile
	if s.path == "" {
		return f, nil
	}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err == nil {
		s.raw = b
		f, err = s.decode(b)
	}
	if err != nil {
		s.loadErr = fmt.Errorf("%w: the comparisons file %s could not be read (%v); fix or remove it (removing it forgets the comparisons in it)", errStorage, s.path, err)
		return compareFile{}, s.loadErr
	}
	return f, nil
}

func (s *compareStore) decode(b []byte) (compareFile, error) {
	var f compareFile
	sealed := bytes.HasPrefix(b, []byte(compareMagic))
	switch {
	case s.key == nil && sealed:
		return f, errors.New("it is encrypted, and this gateway was started without its key")
	case s.key != nil && !sealed:
		return f, errors.New("it is not an encrypted comparisons file")
	case s.key != nil:
		key, err := s.key.Get(false)
		if err != nil {
			return f, err
		}
		if key == nil {
			return f, fmt.Errorf("its key is not in the %s", s.key.Name())
		}
		if b, err = secret.Open(key, compareMagic, b); err != nil {
			return f, fmt.Errorf("%v (%s)", err, s.key.Name())
		}
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return f, err
	}
	if f.Version != compareFileVersion {
		return f, fmt.Errorf("format version %d, and this gateway reads %d", f.Version, compareFileVersion)
	}
	return f, nil
}

// save writes f, sealed unless the store is plain, through a 0600 temporary file and a rename.
func (s *compareStore) save(f compareFile) error {
	if s.path == "" {
		return nil
	}
	if s.loadErr != nil {
		return s.loadErr
	}
	f.Version = compareFileVersion
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if s.key != nil {
		key, err := s.key.Get(true)
		if err != nil {
			return err
		}
		if b, err = secret.Seal(key, compareMagic, b); err != nil {
			return err
		}
	}
	return secret.WriteFileAtomic(s.path, b)
}

// saveCompares writes every comparison kept. Call with g.cmp.mu held.
func (g *Gateway) saveCompares() error {
	h := &g.cmp
	if h.store.path == "" {
		return nil
	}
	f := compareFile{Comparisons: []savedCompare{}}
	for _, s := range h.list {
		sc := savedCompare{Saved: s.Save(), Applied: s.applied}
		for v, bands := range s.stored {
			sc.Stored = append(sc.Stored, peqStash{peqVariant: v, Bands: bands})
		}
		f.Comparisons = append(f.Comparisons, sc)
	}
	if h.active != nil {
		f.Active = h.active.ID
	}
	if err := h.store.save(f); err != nil {
		return fmt.Errorf("%w: the comparisons could not be saved to %s, so a gateway restart now would lose them: %v", errStorage, h.store.path, err)
	}
	return nil
}

// droppedCompare is a record of the comparisons file that could not be restored.
type droppedCompare struct {
	id  string
	err error
}

// restoreCompares loads the comparisons kept, and resumes the active one exactly as it was: labels, what is playing,
// the offset in effect, trims, ratings, ABX progress, the blind mask. Nothing is sent to the unit, which kept playing
// what it was; the next switch works as usual.
//
// A record that is not one a session could have reached is dropped by itself: the rest are restored, the file as it
// was found is first copied beside the store (<file>.unreadable-<UTC time>, sealed as the store is), each dropped
// record is logged and the list reports it (storeWarning). If the copy cannot be made the file is refused instead,
// since the next save would overwrite the only copy of the record. A file that cannot be read at all, or whose
// records do not make a consistent set (one twice, an active one that has ended), is refused whole.
func (g *Gateway) restoreCompares() error {
	h := &g.cmp
	refuse := func(err error) error {
		h.store.loadErr = fmt.Errorf("%w: the comparisons file %s could not be read (%v); fix or remove it (removing it forgets the comparisons in it)", errStorage, h.store.path, err)
		return h.store.loadErr
	}
	f, err := h.store.load()
	if err != nil {
		return err
	}
	list, active, dropped, err := g.compareSessions(f)
	if err != nil {
		return refuse(err)
	}
	if len(dropped) > 0 {
		kept := h.store.path + ".unreadable-" + time.Now().UTC().Format("20060102-150405")
		if err := secret.WriteFileAtomic(kept, h.store.raw); err != nil {
			return refuse(fmt.Errorf("%v; and the file could not be copied to %s before leaving that record out: %v", dropped[0].err, kept, err))
		}
		var words []string
		for _, d := range dropped {
			was := ""
			if d.id != "" && d.id == f.Active {
				was = ", which was in progress: it is not resumed, and the unit keeps playing what it last switched to"
			}
			g.log.Warn("comparisons: a record could not be restored and was left out", "id", d.id, "err", d.err, "wasActive", was != "", "fileKeptAs", kept)
			words = append(words, fmt.Sprintf("%v%s", d.err, was))
		}
		h.store.warning = fmt.Sprintf("%d of the %d comparisons kept could not be restored and %s left out (%s). The file as it was found is kept as %s.",
			len(dropped), len(f.Comparisons), map[bool]string{true: "was", false: "were"}[len(dropped) == 1], strings.Join(words, "; "), kept)
	}
	h.store.raw = nil
	h.list, h.active = list, active
	if len(dropped) > 0 {
		// Written now, so the file is readable by the next gateway whatever happens, and one incident leaves one copy.
		h.mu.Lock()
		err := g.saveCompares()
		h.mu.Unlock()
		if err != nil {
			g.log.Error("comparisons: the file could not be written without the records left out", "err", err)
		}
	}
	if active != nil {
		g.publishCompare()
		g.log.Info("comparison resumed", "id", active.ID, "mode", string(active.Mode), "playing", active.Current())
		g.cmp.mu.Lock()
		g.watchIdle() // one left idle past the limit while the gateway was down ends now
		g.cmp.mu.Unlock()
	}
	return nil
}

// compareSessions rebuilds the sessions of f. Records that cannot be restored are returned as dropped; an error
// refuses the file whole.
func (g *Gateway) compareSessions(f compareFile) ([]*cmpSession, *cmpSession, []droppedCompare, error) {
	var list []*cmpSession
	var active *cmpSession
	var dropped []droppedCompare
	activeDropped := false
	seen := map[string]bool{}
	for _, sc := range f.Comparisons {
		s, err := compare.Restore(sc.Saved, g.cmp.rnd)
		if err != nil {
			dropped = append(dropped, droppedCompare{id: sc.ID, err: err})
			activeDropped = activeDropped || sc.ID != "" && sc.ID == f.Active
			continue
		}
		if seen[s.ID] {
			return nil, nil, nil, fmt.Errorf("comparison %q twice", s.ID)
		}
		seen[s.ID] = true
		cs := &cmpSession{Session: s, applied: sc.Applied, stored: map[peqVariant][]unit.Band{}}
		for _, st := range sc.Stored {
			cs.stored[st.peqVariant] = nonNil(st.Bands)
		}
		switch {
		case s.ID == f.Active && !s.Active():
			return nil, nil, nil, fmt.Errorf("comparison %q is the active one but has ended", s.ID)
		case s.ID != f.Active && s.Active():
			return nil, nil, nil, fmt.Errorf("comparison %q has not ended but is not the active one", s.ID)
		case s.ID == f.Active:
			active = cs
		}
		list = append(list, cs)
	}
	if f.Active != "" && active == nil && !activeDropped {
		return nil, nil, nil, fmt.Errorf("the active comparison %q is not in the file", f.Active)
	}
	if len(list) > keepCompare {
		list = list[len(list)-keepCompare:]
		if active != nil && !slices.Contains(list, active) {
			return nil, nil, nil, fmt.Errorf("the active comparison %q is older than the last %d", active.ID, keepCompare)
		}
	}
	return list, active, dropped, nil
}
