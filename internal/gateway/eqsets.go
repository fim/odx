package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/fim/odx/internal/compare"
	"github.com/fim/odx/internal/prefs"
	"github.com/fim/odx/internal/secret"
	"github.com/fim/odx/internal/unit"
)

// EQ sets are named band lists kept by the gateway, so a whole room EQ can be swapped in one write (A/B from a
// phone). "Off" stashes the unit's bands and clears its EQ; "on" puts the stash back.
//
// The unit keeps PEQ bands per profile variant (profile, bypassed), and selecting a variant reloads its own bands. A
// stash therefore belongs to the variant it was taken from: it survives switching away and back, "on" restores it
// only while that variant is active, and an EQ write drops only the stash of the variant it writes. Several stashes,
// one per variant, may exist at once.

// peqVariant names one stored band list on the unit.
type peqVariant struct {
	Profile  string `json:"profile"`
	Bypassed bool   `json:"bypassed"`
}

func (v peqVariant) String() string {
	if v.Bypassed {
		return fmt.Sprintf("%q (bypassed)", v.Profile)
	}
	return fmt.Sprintf("%q", v.Profile)
}

// peqStash is what "off" took away from one variant.
type peqStash struct {
	peqVariant
	Bands []unit.Band `json:"bands"`
}

// eqFile is the persisted form: every set, every variant's stash, and the variant the unit last reported active, so
// a gateway that starts while the unit is offline still knows whether that variant's EQ is off. Targets holds the
// target each set was designed to, by set name (sets saved without one have none; older files have no map).
//
// Created holds when each set was saved and Runs the run that made it (runs.go), by set name; sets saved before
// either was kept have neither, and are read from the name's stamp and linked to runs by time when listed.
type eqFile struct {
	Sets    map[string][]unit.Band `json:"sets"`
	Targets map[string]*setTarget  `json:"targets,omitempty"`
	Created map[string]time.Time   `json:"created,omitempty"`
	Runs    map[string]string      `json:"runs,omitempty"`
	Off     []peqStash             `json:"off,omitempty"`
	Last    *peqVariant            `json:"last,omitempty"`
}

// errUnchanged, returned by a mutate function, skips the save: nothing changed.
var errUnchanged = errors.New("unchanged")

// eqStore holds the sets and the stashes, persisted as one JSON file (path empty: memory only).
type eqStore struct {
	path    string
	mu      sync.Mutex
	data    eqFile
	loadErr error  // the file exists but could not be read; it is never overwritten
	gen     uint64 // generation
	// loadWarn: the file could not be read and its backup was loaded instead (loadWarning).
	loadWarn string
	// fileTime is the file's modification time when it was loaded: the latest a set saved before creation times were
	// kept, with no stamp in its name, can have been made.
	fileTime time.Time
}

func newEQStore(path string) *eqStore {
	return &eqStore{path: path, data: eqFile{Sets: map[string][]unit.Band{}}}
}

// parseEQFile reads the persisted form, older ones included.
func parseEQFile(b []byte) (eqFile, error) {
	var raw struct {
		Sets    map[string][]unit.Band `json:"sets"`
		Targets map[string]*setTarget  `json:"targets"`
		Created map[string]time.Time   `json:"created"`
		Runs    map[string]string      `json:"runs"`
		Off     json.RawMessage        `json:"off"`
		Last    *peqVariant            `json:"last"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return eqFile{}, err
	}
	d := eqFile{Sets: raw.Sets, Targets: raw.Targets, Created: raw.Created, Runs: raw.Runs, Last: raw.Last}
	if d.Sets == nil {
		d.Sets = map[string][]unit.Band{}
	}
	switch off := strings.TrimSpace(string(raw.Off)); {
	case off == "" || off == "null":
	case strings.HasPrefix(off, "{"): // the first format held a single stash
		var one peqStash
		if err := json.Unmarshal(raw.Off, &one); err != nil {
			return eqFile{}, err
		}
		d.Off = []peqStash{one}
	default:
		if err := json.Unmarshal(raw.Off, &d.Off); err != nil {
			return eqFile{}, err
		}
	}
	return d, nil
}

// eqBackupExt is added to the sets file's name for the copy of the previous good file every save keeps.
const eqBackupExt = ".bak"

// load reads the file; none is an empty store. A file whose bytes were read and are no sets file (empty or cut short
// by a crash mid-write, or edited wrong) is replaced by its backup when that reads: the store then holds the
// backup's sets (one save behind), the file as found is kept beside it (<file>.unreadable-<UTC time>, unless it is
// empty) and loadWarning says all of it. With no readable backup the file is reported and never overwritten.
//
// A file that could not be read at all (permission denied, an I/O error, no descriptors left) is another matter:
// nothing says its contents are bad, and they are one save newer than the backup's. The store is then unavailable
// and nothing is saved over the file; the backup is not loaded in its place.
func (s *eqStore) load() error {
	if s.path == "" {
		return nil
	}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		s.loadErr = fmt.Errorf("EQ sets file %s could not be read (%v); nothing is saved over it, and its backup is not loaded in its place: the file may be good. Make it readable and restart", s.path, err)
		return s.loadErr
	}
	if fi, serr := os.Stat(s.path); serr == nil {
		s.fileTime = fi.ModTime()
	}
	var d0 eqFile
	if d0, err = parseEQFile(b); err == nil {
		s.data = d0
		return nil
	}
	bak := s.path + eqBackupExt
	bb, berr := os.ReadFile(bak)
	if errors.Is(berr, os.ErrNotExist) {
		s.loadErr = fmt.Errorf("EQ sets file %s could not be read (%v); fix or remove it", s.path, err)
		return s.loadErr
	}
	var d eqFile
	if berr == nil {
		d, berr = parseEQFile(bb)
	}
	if berr != nil {
		s.loadErr = fmt.Errorf("EQ sets file %s could not be read (%v), and neither could its backup %s (%v); fix or remove them", s.path, err, bak, berr)
		return s.loadErr
	}
	kept := ""
	if len(b) > 0 {
		kept = s.path + ".unreadable-" + time.Now().UTC().Format("20060102-150405")
		if cerr := secret.WriteFileAtomic(kept, b); cerr != nil {
			s.loadErr = fmt.Errorf("EQ sets file %s could not be read (%v); its backup %s reads, but the file could not be copied to %s before being replaced (%v); fix or remove it",
				s.path, err, bak, kept, cerr)
			return s.loadErr
		}
		kept = fmt.Sprintf(" The file as it was found is kept as %s.", kept)
	}
	if fi, serr := os.Stat(bak); serr == nil {
		s.fileTime = fi.ModTime()
	}
	s.data = d
	s.loadWarn = fmt.Sprintf("EQ sets file %s could not be read (%v): its backup %s was loaded instead, which is the file as it was one save earlier, so the last change made to the sets (or to which EQ is off) may be missing.%s",
		s.path, err, bak, kept)
	return nil
}

// loadWarning says what load did other than read the file (the backup was loaded); empty when nothing.
func (s *eqStore) loadWarning() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadWarn
}

func (s *eqStore) loadError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadErr
}

// mutate applies fn to a copy of the data and keeps the copy only once it is on disk. fn returns errUnchanged to
// skip the save.
func (s *eqStore) mutate(fn func(d *eqFile) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return s.loadErr
	}
	next := eqFile{Sets: maps.Clone(s.data.Sets), Targets: maps.Clone(s.data.Targets), Created: maps.Clone(s.data.Created), Runs: maps.Clone(s.data.Runs),
		Off: slices.Clone(s.data.Off), Last: s.data.Last}
	if next.Targets == nil {
		next.Targets = map[string]*setTarget{}
	}
	if next.Created == nil {
		next.Created = map[string]time.Time{}
	}
	if next.Runs == nil {
		next.Runs = map[string]string{}
	}
	if err := fn(&next); err != nil {
		if errors.Is(err, errUnchanged) {
			return nil
		}
		return err
	}
	if err := s.save(next); err != nil {
		return err
	}
	s.data = next
	s.gen++
	return nil
}

// generation counts the changes made to the sets and stashes: what was computed from them at one generation holds
// while it stands.
func (s *eqStore) generation() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

// save writes d through a synced temporary file and a rename (secret.WriteFileAtomic), so a crash or a power cut
// never leaves an empty or half-written sets file. The file it replaces is first kept as <file>.bak when it parses
// (one that does not never replaces a good backup), so there is always one earlier good file to fall back on. A
// file that is there and cannot be read is not replaced at all: it could not be kept, and it may be good.
func (s *eqStore) save(d eqFile) error {
	if s.path == "" {
		return nil
	}
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	cur, err := os.ReadFile(s.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("the EQ sets were not saved: the file they would replace could not be read: %w", err)
	default:
		if _, perr := parseEQFile(cur); perr == nil {
			if err := secret.WriteFileAtomic(s.path+eqBackupExt, cur); err != nil {
				return fmt.Errorf("the EQ sets were not saved: the backup %s could not be written: %w", s.path+eqBackupExt, err)
			}
		}
	}
	return secret.WriteFileAtomic(s.path, b)
}

type eqSet struct {
	Name   string      `json:"name"`
	Bands  []unit.Band `json:"bands"`
	Target *setTarget  `json:"target,omitempty"` // what it was designed to: saved with it, or inferred from its name
	// Created is when it was saved; CreatedFrom "name" says an older set's was read from the stamp its name ends with
	// (local time). An older set with no stamp has only CreatedBefore (CreatedFrom "file"): the sets file's time when
	// it was loaded, the latest it can have been made, kept apart so no page shows it as when the set was made.
	Created       *time.Time `json:"created,omitempty"`
	CreatedBefore *time.Time `json:"createdBefore,omitempty"`
	CreatedFrom   string     `json:"createdFrom,omitempty"`
	// Run is the run that made it: stored with it, or (RunInferred) the auto run it was made just after.
	Run         string `json:"run,omitempty"`
	RunInferred bool   `json:"runInferred,omitempty"`
}

// targetLocked is set name's target: the one saved with it, else the one its name names (inferred), else nil.
func (s *eqStore) targetLocked(name string) *setTarget {
	if t := s.data.Targets[name]; t != nil {
		c := *t
		return &c
	}
	return inferTarget(name)
}

func (s *eqStore) list() []eqSet {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []eqSet{}
	for _, name := range slices.Sorted(maps.Keys(s.data.Sets)) {
		out = append(out, s.setLocked(name))
	}
	return out
}

// setLocked is set name as listed: its bands, target, creation time and run (stored, or read from its name or the
// file). The caller holds s.mu.
func (s *eqStore) setLocked(name string) eqSet {
	e := eqSet{Name: name, Bands: nonNil(s.data.Sets[name]), Target: s.targetLocked(name), Run: s.data.Runs[name]}
	if t, ok := s.data.Created[name]; ok {
		e.Created = &t
	} else if t, ok := nameStamp(name, time.Local); ok {
		e.Created, e.CreatedFrom = &t, "name"
	} else if !s.fileTime.IsZero() {
		t := s.fileTime
		e.CreatedBefore, e.CreatedFrom = &t, "file"
	}
	return e
}

// one is set name as listed, and whether it exists.
func (s *eqStore) one(name string) (eqSet, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.data.Sets[name]; !ok {
		return eqSet{}, false
	}
	return s.setLocked(name), true
}

// target is set name's target (saved or inferred) and whether the set exists.
func (s *eqStore) target(name string) (*setTarget, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.data.Sets[name]; !ok {
		return nil, false
	}
	return s.targetLocked(name), true
}

func (s *eqStore) get(name string) ([]unit.Band, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.data.Sets[name]
	return nonNil(b), ok
}

// stash returns the stash of variant v, or nil.
func (s *eqStore) stash(v peqVariant) *peqStash {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range s.data.Off {
		if st.peqVariant == v {
			return &st
		}
	}
	return nil
}

// last is the variant the unit last reported active, or nil.
func (s *eqStore) last() *peqVariant {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.Last == nil {
		return nil
	}
	v := *s.data.Last
	return &v
}

// setLast persists v as the last active variant, writing the file only when it changed.
func (s *eqStore) setLast(v peqVariant) error {
	return s.mutate(func(d *eqFile) error {
		if d.Last != nil && *d.Last == v {
			return errUnchanged
		}
		d.Last = &v
		return nil
	})
}

// stashedVariants lists the variants that have a stash.
func (s *eqStore) stashedVariants() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, st := range s.data.Off {
		out = append(out, st.peqVariant.String())
	}
	return out
}

func nonNil(b []unit.Band) []unit.Band {
	if b == nil {
		return []unit.Band{}
	}
	return b
}

// setName validates a set name from the URL: trimmed, 1–64 characters, not "." or "..", not "off" or "unit" in any
// case (the analysis endpoints' ?eq= reserves them), no "/" and no control characters.
func setName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	switch {
	case name == "":
		return "", fmt.Errorf("%w: give the set a name", errBadRequest)
	case name == "." || name == "..":
		return "", fmt.Errorf("%w: a set cannot be called %q", errBadRequest, name)
	case strings.EqualFold(name, "off") || strings.EqualFold(name, "unit"):
		return "", fmt.Errorf("%w: %q is reserved (the analysis views use eq=off and eq=unit); choose another name", errBadRequest, name)
	case !utf8.ValidString(name):
		return "", fmt.Errorf("%w: set name is not valid UTF-8", errBadRequest)
	case utf8.RuneCountInString(name) > 64:
		return "", fmt.Errorf("%w: set name is longer than 64 characters", errBadRequest)
	case strings.Contains(name, "/"):
		return "", fmt.Errorf("%w: set name must not contain \"/\"", errBadRequest)
	case strings.IndexFunc(name, unicode.IsControl) >= 0:
		return "", fmt.Errorf("%w: set name must not contain control characters", errBadRequest)
	}
	return name, nil
}

// activeVariant asks the unit which profile variant is active; the snapshot can be stale.
func (g *Gateway) activeVariant(ctx context.Context, c *unit.Client) (peqVariant, error) {
	_, active, bypassed, err := c.Profiles(ctx)
	if err != nil {
		return peqVariant{}, fmt.Errorf("the unit did not say which profile is active: %w", err)
	}
	if active == "" {
		return peqVariant{}, errors.New("the unit did not say which profile is active")
	}
	return peqVariant{Profile: active, Bypassed: bypassed}, nil
}

// variantForWrite is the variant an EQ write lands on, in the unit's word. ok is false when the unit cannot say: the
// write still happens, but no stash may be read or dropped on a guess, since a wrong guess destroys another
// variant's only copy of its bands.
func (g *Gateway) variantForWrite(ctx context.Context, c *unit.Client) (v peqVariant, ok bool) {
	v, err := g.activeVariant(ctx, c)
	if err != nil {
		g.log.Warn("EQ write: the unit did not name the active profile, so every off state is left as it is", "err", err)
		return peqVariant{}, false
	}
	return v, true
}

// offVariant is the variant whose off state the snapshot reports: the snapshot's active one, or before the unit has
// named one, the last it reported (persisted). ok is false when neither is known.
func (g *Gateway) offVariant(s *Snapshot) (peqVariant, bool) {
	if s.Profile != "" {
		return peqVariant{Profile: s.Profile, Bypassed: s.Bypassed}, true
	}
	if last := g.eq.last(); last != nil {
		return *last, true
	}
	return peqVariant{}, false
}

// refreshOff publishes whether the active variant has a stash.
func (g *Gateway) refreshOff() {
	g.update(func(s *Snapshot) bool {
		v, ok := g.offVariant(s)
		off := ok && g.eq.stash(v) != nil
		changed := s.PEQOff != off
		s.PEQOff = off
		return changed
	})
}

// sawActive records the variant the unit reports active, so a restart while the unit is offline still knows it.
func (g *Gateway) sawActive(v peqVariant) {
	if v.Profile == "" || g.eq.loadError() != nil { // an unreadable file was reported at startup and is never written
		return
	}
	if err := g.eq.setLast(v); err != nil {
		g.log.Warn("EQ sets: the active profile could not be recorded", "err", err)
	}
}

// reconcileStashes keeps the stashes in step with the unit's profile list after a profile operation. had and has are
// the profile names before and after it; renameFrom/renameTo name a rename, if that was the operation. A rename that
// happened moves both variants' stashes to the new name; a profile that is gone loses its stashes; a name that is new
// starts without any (a stash still filed under it belonged to an earlier profile of that name). A duplicate is a new
// name, so the copy never inherits the original's off state.
func (g *Gateway) reconcileStashes(had, has map[string]bool, renameFrom, renameTo string) error {
	if g.eq.loadError() != nil {
		return nil // an unreadable file holds no stash in effect (reported at startup); it is never written
	}
	g.peqMu.Lock()
	defer g.peqMu.Unlock()
	renamed := renameFrom != "" && had[renameFrom] && !has[renameFrom] && has[renameTo]
	err := g.eq.mutate(func(d *eqFile) error {
		changed := false
		keep := d.Off[:0:0]
		for _, st := range d.Off {
			switch p := st.Profile; {
			case renamed && p == renameFrom:
				st.Profile = renameTo
				changed = true
			case had[p] && !has[p], has[p] && !had[p]:
				changed = true
				continue
			}
			keep = append(keep, st)
		}
		if !changed {
			return errUnchanged
		}
		d.Off = keep
		return nil
	})
	if err != nil {
		return err
	}
	g.refreshOff()
	return nil
}

// forgetProfile drops any stash filed under name, before a profile of that name is created: a stash left there
// belonged to an earlier profile and must not turn the new one's EQ "off".
func (g *Gateway) forgetProfile(name string) error {
	if g.eq.loadError() != nil {
		return nil // as in reconcileStashes
	}
	g.peqMu.Lock()
	defer g.peqMu.Unlock()
	err := g.eq.mutate(func(d *eqFile) error {
		n := len(d.Off)
		d.Off = slices.DeleteFunc(d.Off, func(x peqStash) bool { return x.Profile == name })
		if len(d.Off) == n {
			return errUnchanged
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("the old off state for %q could not be cleared, so the profile was not created: %w", name, err)
	}
	g.refreshOff()
	return nil
}

// setStash records (or, with nil bands, clears) variant v's stash. Callers hold peqMu.
func (g *Gateway) setStash(v peqVariant, st *peqStash) error {
	err := g.eq.mutate(func(d *eqFile) error {
		d.Off = slices.DeleteFunc(d.Off, func(x peqStash) bool { return x.peqVariant == v })
		if st != nil {
			d.Off = append(d.Off, *st)
		}
		return nil
	})
	if err != nil {
		return err
	}
	g.refreshOff()
	return nil
}

// readBackPEQ re-reads the unit's bands into the snapshot. Callers hold peqMu. When the read fails the snapshot keeps
// the bands from before the write and says they are stale.
func (g *Gateway) readBackPEQ(ctx context.Context, c *unit.Client) error {
	read, err := c.PEQ(ctx)
	if err != nil {
		g.peqUnread()
		return err
	}
	g.update(func(s *Snapshot) bool { s.PEQ, s.PEQStale = read, false; return true })
	return nil
}

// peqUnread marks the snapshot's bands as not what the unit is known to hold (Snapshot.PEQStale): a read of them
// failed where they may have changed.
func (g *Gateway) peqUnread() {
	g.update(func(s *Snapshot) bool {
		if s.PEQStale {
			return false
		}
		s.PEQStale = true
		return true
	})
}

// writePEQLocked is every EQ write except "off": it replaces the active variant's bands and drops that variant's
// stash, so a later "on" cannot resurrect bands from before this write. Callers hold peqMu.
func (g *Gateway) writePEQLocked(ctx context.Context, c *unit.Client, bands []unit.Band) error {
	v, ok := g.variantForWrite(ctx, c)
	return g.writeVariantLocked(ctx, c, v, ok, bands)
}

// activeBandsLocked returns the active variant's real bands: its stash while it is off (the unit's EQ is empty
// then), otherwise the unit's own (not the cached snapshot, which can be stale). known is false when the unit could
// not name the variant; the bands are then the unit's. Callers hold peqMu.
func (g *Gateway) activeBandsLocked(ctx context.Context, c *unit.Client) (v peqVariant, known bool, bands []unit.Band, err error) {
	v, known = g.variantForWrite(ctx, c)
	if known {
		if st := g.eq.stash(v); st != nil {
			return v, true, slices.Clone(st.Bands), nil
		}
	}
	bands, err = c.PEQ(ctx)
	return v, known, bands, err
}

// modifyPEQLocked is every read-modify-write of the EQ (REW import, room EQ apply): edit gets the active variant's
// real bands (the stash while off) and its result is written, which turns the EQ back on with the merge and drops
// the stash. Callers hold peqMu.
func (g *Gateway) modifyPEQLocked(ctx context.Context, c *unit.Client, edit func(current []unit.Band) []unit.Band) error {
	v, known, current, err := g.activeBandsLocked(ctx, c)
	if err != nil {
		return err
	}
	return g.writeVariantLocked(ctx, c, v, known, edit(current))
}

func (g *Gateway) writeVariantLocked(ctx context.Context, c *unit.Client, v peqVariant, known bool, bands []unit.Band) error {
	// A write of the run that holds the restore point: this variant's EQ is recorded first, if it is not yet.
	if err := g.recordOtherVariant(ctx, c, v, known); err != nil {
		return err
	}
	if err := c.SetPEQ(ctx, nonNil(bands)); err != nil {
		return err
	}
	// The bands are on the unit now: the stash goes even if the read-back below fails.
	var dropErr error
	if known && g.eq.stash(v) != nil {
		if err := g.setStash(v, nil); err != nil {
			dropErr = fmt.Errorf("the EQ was written, but its off state could not be cleared: %w", err)
		}
	}
	return errors.Join(g.readBackPEQ(ctx, c), dropErr)
}

func (g *Gateway) getEQSets(w http.ResponseWriter, r *http.Request) {
	if err := g.eq.loadError(); err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	_, sets := g.runsNow() // with the runs older sets were made by, inferred
	out := map[string]any{"sets": sets, "off": g.public(g.Snapshot()).PEQOff}
	if w := g.eq.loadWarning(); w != "" { // the backup was loaded: said for as long as this gateway runs
		out["warning"] = w
	}
	writeJSON(w, http.StatusOK, out)
}

// putEQSet saves a set: the bands given, or without them the active variant's current bands (its stash while off).
func (g *Gateway) putEQSet(w http.ResponseWriter, r *http.Request) {
	name, err := setName(r.PathValue("name"))
	if err != nil {
		fail(w, err)
		return
	}
	var req struct {
		Bands  *[]unit.Band `json:"bands"`
		Target *setTarget   `json:"target"`
		Run    string       `json:"run"` // the run that made it (a run ID, see MeasureRun)
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	var target *setTarget
	if req.Target != nil {
		if target, err = req.Target.clean(); err != nil {
			fail(w, err)
			return
		}
	}
	if req.Run != "" {
		if err := checkRunID(req.Run); err != nil {
			fail(w, err)
			return
		}
	}
	var bands []unit.Band
	if req.Bands != nil {
		bands = nonNil(*req.Bands)
		if err := unit.ValidateBands(bands); err != nil {
			fail(w, err)
			return
		}
	} else {
		err := g.write(r, func(ctx context.Context, c *unit.Client) error {
			g.peqMu.Lock()
			defer g.peqMu.Unlock()
			var err error
			_, _, bands, err = g.activeBandsLocked(ctx, c) // while off, the stash: the unit's EQ is empty
			return err
		})
		if err != nil {
			fail(w, err)
			return
		}
	}
	// A new set must not inherit notes an earlier set of this name left (they become an orphan); this happens first,
	// so a failure leaves no set behind that would show them. Saving over an existing set keeps its notes.
	if _, exists := g.eq.get(name); !exists {
		if err := g.prefsHook(func(p *prefs.Store) error { return p.ClaimNew(prefs.EQSet, name, "a new EQ set took this name") }); err != nil {
			fail(w, fmt.Errorf("the set was not saved: notes an earlier set of this name left could not be set aside: %w", err))
			return
		}
	}
	// The target and the run go with these bands: a save without them drops what the earlier bands were designed to
	// and made by. It is made now.
	now := time.Now()
	if err := g.eq.mutate(func(d *eqFile) error {
		d.Sets[name] = bands
		if target != nil {
			d.Targets[name] = target
		} else {
			delete(d.Targets, name)
		}
		d.Created[name] = now
		if req.Run != "" {
			d.Runs[name] = req.Run
		} else {
			delete(d.Runs, name)
		}
		return nil
	}); err != nil {
		fail(w, err)
		return
	}
	set, _ := g.eq.one(name)
	writeJSON(w, http.StatusOK, set)
}

// deleteEQSet deletes a set. Refused (409) while the comparison in progress names the set, as a rename is: a
// comparison plays its sets by name, and the next switch to that contender would fail.
func (g *Gateway) deleteEQSet(w http.ResponseWriter, r *http.Request) {
	name, err := setName(r.PathValue("name"))
	if err != nil {
		fail(w, err)
		return
	}
	if g.comparisonUsesSet(name) {
		fail(w, fmt.Errorf("%w: the comparison in progress plays EQ set %q; end or abandon it first", errConflict, name))
		return
	}
	err = g.eq.mutate(func(d *eqFile) error {
		if _, ok := d.Sets[name]; !ok {
			return fmt.Errorf("%w: no EQ set named %q", errNotFound, name)
		}
		delete(d.Sets, name)
		delete(d.Targets, name)
		delete(d.Created, name)
		delete(d.Runs, name)
		return nil
	})
	if err != nil {
		fail(w, err)
		return
	}
	if err := g.prefsHook(func(p *prefs.Store) error { return p.Remove(prefs.EQSet, name, "EQ set deleted") }); err != nil {
		fail(w, fmt.Errorf("the set was deleted, but its notes could not be set aside: %w", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": name})
}

// renameEQSet renames a set: {"to": name} (the rules of a set name; 409 when a set of that name exists). Its
// favourite and notes follow it. Refused while the comparison in progress names the set, since a comparison plays
// its sets by name.
func (g *Gateway) renameEQSet(w http.ResponseWriter, r *http.Request) {
	from, err := setName(r.PathValue("name"))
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
	to, err := setName(req.To)
	if err != nil {
		fail(w, err)
		return
	}
	if g.comparisonUsesSet(from) {
		fail(w, fmt.Errorf("%w: the comparison in progress plays EQ set %q; end or abandon it first", errConflict, from))
		return
	}
	err = g.eq.mutate(func(d *eqFile) error {
		b, ok := d.Sets[from]
		if !ok {
			return fmt.Errorf("%w: no EQ set named %q", errNotFound, from)
		}
		if from == to {
			return errUnchanged
		}
		if _, taken := d.Sets[to]; taken {
			return fmt.Errorf("%w: an EQ set named %q already exists", errConflict, to)
		}
		delete(d.Sets, from)
		d.Sets[to] = b
		if t, ok := d.Targets[from]; ok {
			delete(d.Targets, from)
			d.Targets[to] = t
		} else if t := inferTarget(from); t != nil && inferTarget(to) == nil {
			// What the old name said would be lost with it: keep it, still marked as read from a name.
			d.Targets[to] = t
		}
		// When it was made and by which run follow it too; a time read from the old name is kept as a stored one.
		if c, ok := d.Created[from]; ok {
			delete(d.Created, from)
			d.Created[to] = c
		} else if c, ok := nameStamp(from, time.Local); ok {
			d.Created[to] = c
		}
		if r, ok := d.Runs[from]; ok {
			delete(d.Runs, from)
			d.Runs[to] = r
		}
		return nil
	})
	if err != nil {
		fail(w, err)
		return
	}
	if err := g.prefsHook(func(p *prefs.Store) error { return p.Rename(prefs.EQSet, from, to) }); err != nil {
		fail(w, fmt.Errorf("the set was renamed, but its favourite and notes could not follow: %w", err))
		return
	}
	set, _ := g.eq.one(to)
	writeJSON(w, http.StatusOK, set)
}

// comparisonUsesSet reports whether the comparison in progress has a contender playing set name.
func (g *Gateway) comparisonUsesSet(name string) bool {
	g.cmp.mu.Lock()
	defer g.cmp.mu.Unlock()
	if g.cmp.active == nil {
		return false
	}
	return slices.ContainsFunc(g.cmp.active.Contenders, func(c compare.Contender) bool { return c.EQ == name })
}

func (g *Gateway) applyEQSet(w http.ResponseWriter, r *http.Request) {
	name, err := setName(r.PathValue("name"))
	if err != nil {
		fail(w, err)
		return
	}
	bands, ok := g.eq.get(name)
	if !ok {
		fail(w, fmt.Errorf("%w: no EQ set named %q", errNotFound, name))
		return
	}
	err = g.write(r, func(ctx context.Context, c *unit.Client) error {
		g.peqMu.Lock()
		defer g.peqMu.Unlock()
		return g.undoableLocked(ctx, c, fmt.Sprintf("EQ set %q applied", name), func() error { return g.writePEQLocked(ctx, c, bands) })
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]unit.Band{"bands": g.Snapshot().PEQ})
}

// postEQOff stashes the active variant's bands and clears its EQ. The variant comes from the unit, and "off" is
// refused when the unit cannot name it. Already off is a no-op: stashing again would keep the empty EQ and lose the
// real one.
func (g *Gateway) postEQOff(w http.ResponseWriter, r *http.Request) {
	err := g.write(r, func(ctx context.Context, c *unit.Client) error {
		g.peqMu.Lock()
		defer g.peqMu.Unlock()
		v, err := g.activeVariant(ctx, c)
		if err != nil {
			return fmt.Errorf("the EQ was not turned off: %w", err)
		}
		if g.eq.stash(v) != nil {
			return nil
		}
		return g.undoableLocked(ctx, c, "EQ turned off", func() error { return g.eqOffLocked(ctx, c, v) })
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"off": true, "bands": g.Snapshot().PEQ})
}

// eqOffLocked stashes variant v's bands and clears the unit's EQ. Callers hold peqMu.
func (g *Gateway) eqOffLocked(ctx context.Context, c *unit.Client, v peqVariant) error {
	if err := g.recordOtherVariant(ctx, c, v, true); err != nil { // as writeVariantLocked
		return err
	}
	current, err := c.PEQ(ctx)
	if err != nil {
		return err
	}
	// Stash first: if the gateway stops after clearing the unit, the bands are already on disk.
	if err := g.setStash(v, &peqStash{peqVariant: v, Bands: nonNil(current)}); err != nil {
		return err
	}
	if err := c.SetPEQ(ctx, []unit.Band{}); err != nil {
		// The clear did not happen: the bands are still on the unit, so the stash must go.
		return errors.Join(err, g.setStash(v, nil))
	}
	// The unit's EQ is empty now and the stash is the only copy of the bands: a failed read-back keeps it.
	return g.readBackPEQ(ctx, c)
}

// postEQOn writes the active variant's stash back and clears it; 409 when that variant is not off (naming the
// variants that are).
func (g *Gateway) postEQOn(w http.ResponseWriter, r *http.Request) {
	err := g.write(r, func(ctx context.Context, c *unit.Client) error {
		g.peqMu.Lock()
		defer g.peqMu.Unlock()
		v, err := g.activeVariant(ctx, c)
		if err != nil {
			return fmt.Errorf("the EQ was not turned on: %w", err)
		}
		st := g.eq.stash(v)
		if st == nil {
			if others := g.eq.stashedVariants(); len(others) > 0 {
				return fmt.Errorf("%w: the EQ is not off on %s; it was turned off on %s, so select that to turn it back on",
					errConflict, v, strings.Join(others, ", "))
			}
			return fmt.Errorf("%w: the EQ is not off", errConflict)
		}
		return g.undoableLocked(ctx, c, "EQ turned on", func() error { return g.writeVariantLocked(ctx, c, v, true, st.Bands) })
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"off": false, "bands": g.Snapshot().PEQ})
}
