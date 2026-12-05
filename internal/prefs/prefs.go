// Package prefs keeps the listener's own annotations, persisted by the gateway in one JSON file so the phone, the
// Mac, the CLI and MCP share them: favourite profiles and EQ sets, dated notes on profiles, EQ sets, comparisons and
// measurements, and local names for the unit's inputs. See docs/DESIGN.md, "Favourites, notes and input names".
//
// Items are filed by name (a profile's or set's name, a comparison's or measurement's ID). When an item goes away its
// notes are not lost but moved to the orphans, where they can be read, restored onto an item or cleared; a name that
// a new item takes never inherits what an earlier item of that name left.
package prefs

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Kind is what a note or favourite is attached to.
type Kind string

const (
	Profile     Kind = "profile"     // a profile on the unit, by name
	EQSet       Kind = "eqset"       // a saved EQ set, by name
	Compare     Kind = "compare"     // a listening comparison, by ID
	Measurement Kind = "measurement" // a stored measurement, by ID
)

// Kinds lists every kind a note can be attached to; FavouriteKinds the ones that can be favourites.
var (
	Kinds          = []Kind{Profile, EQSet, Compare, Measurement}
	FavouriteKinds = []Kind{Profile, EQSet}
)

// Limits, in characters (not bytes).
const (
	MaxNoteLen      = 500 // a note's text
	MaxAuthorLen    = 40  // the device label a note may carry
	MaxLabelLen     = 32  // a local input name
	MaxNameLen      = 128 // an item's name or ID
	MaxNotesPerItem = 200
)

// fileVersion is the format written. A file of a newer version is refused (never overwritten), since writing it back
// would drop what this version does not know.
const fileVersion = 1

var (
	ErrInvalid  = errors.New("invalid")
	ErrNotFound = errors.New("not found")
	// ErrStorage: the file cannot be used (unreadable, so never overwritten) or could not be written.
	ErrStorage = errors.New("storage")
)

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

var kindAliases = map[string]Kind{
	"profile": Profile, "profiles": Profile,
	"eqset": EQSet, "eq-set": EQSet, "eq": EQSet, "set": EQSet, "eqsets": EQSet,
	"compare": Compare, "comparison": Compare,
	"measurement": Measurement, "measure": Measurement, "measurements": Measurement,
}

// ParseKind accepts a kind's name and the aliases the CLI uses (eq, set, comparison, measure).
func ParseKind(s string) (Kind, error) {
	if k, ok := kindAliases[strings.ToLower(strings.TrimSpace(s))]; ok {
		return k, nil
	}
	return "", invalid("unknown kind %q (want one of %v)", s, Kinds)
}

func checkKind(k Kind) error {
	if !slices.Contains(Kinds, k) {
		return invalid("unknown kind %q (want one of %v)", k, Kinds)
	}
	return nil
}

// cleanText trims s and checks it: valid UTF-8, at most max characters, no control characters (line breaks allowed
// when lines is set).
func cleanText(what, s string, max int, lines bool) (string, error) {
	s = strings.TrimSpace(s)
	switch {
	case !utf8.ValidString(s):
		return "", invalid("%s is not valid UTF-8", what)
	case utf8.RuneCountInString(s) > max:
		return "", invalid("%s is longer than %d characters", what, max)
	case strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) && !(lines && r == '\n') }) >= 0:
		return "", invalid("%s must not contain control characters", what)
	}
	return s, nil
}

// CleanNote trims a note's text and checks it: 1–MaxNoteLen characters, line breaks allowed.
func CleanNote(s string) (string, error) {
	s, err := cleanText("the note", strings.ReplaceAll(s, "\r\n", "\n"), MaxNoteLen, true)
	if err == nil && s == "" {
		err = invalid("the note is empty")
	}
	return s, err
}

// CleanAuthor trims a note's device label and checks it: at most MaxAuthorLen characters; empty is none.
func CleanAuthor(s string) (string, error) { return cleanText("the author", s, MaxAuthorLen, false) }

// CleanLabel trims a local input name and checks it: at most MaxLabelLen characters; empty clears it.
func CleanLabel(s string) (string, error) { return cleanText("the input name", s, MaxLabelLen, false) }

// CleanName trims an item's name and checks it: 1–MaxNameLen characters.
func CleanName(s string) (string, error) {
	s, err := cleanText("the name", s, MaxNameLen, false)
	if err == nil && s == "" {
		err = invalid("give the item's name")
	}
	return s, err
}

// Note is one dated note.
type Note struct {
	ID     string     `json:"id"`
	Text   string     `json:"text"`
	At     time.Time  `json:"at"`
	Edited *time.Time `json:"edited,omitempty"`
	Author string     `json:"author,omitempty"` // the device it was written on, if the client said
}

// Ref names an item.
type Ref struct {
	Kind Kind   `json:"kind"`
	Name string `json:"name"`
}

// Orphan is what an item that went away left: its notes, and whether it was a favourite.
type Orphan struct {
	ID        string    `json:"id"`
	Kind      Kind      `json:"kind"`
	Name      string    `json:"name"`
	Favourite bool      `json:"favourite,omitempty"`
	Notes     []Note    `json:"notes"`
	Removed   time.Time `json:"removed"`
	Reason    string    `json:"reason"`
}

// Data is everything the store holds. Data() returns a deep copy.
type Data struct {
	Version    int                        `json:"version"`
	Favourites map[Kind][]string          `json:"favourites"` // per kind, sorted
	Notes      map[Kind]map[string][]Note `json:"notes"`      // per kind and name, oldest first
	Orphans    []Orphan                   `json:"orphans"`    // oldest first
	// SourceLabels are local names for the unit's inputs, by canonical source (optical1, …), which take precedence
	// over the names the unit gives them.
	SourceLabels map[string]string `json:"sourceLabels"`
	// Streamer is what the gateway as a network player remembers (docs/STREAMER.md).
	Streamer Streamer `json:"streamer"`
}

// Streamer is the gateway-as-a-streamer's remembered choices. The gateway checks the values; the store only keeps
// them.
type Streamer struct {
	Output     string `json:"output,omitempty"`     // "wired", "wireless" or "" (none chosen)
	Device     string `json:"device,omitempty"`     // the wired output's CoreAudio device, by name or id
	VolumeMode string `json:"volumeMode,omitempty"` // "fixed" (also when empty) or "down"
	// Frontends holds the front ends switched on or off by hand, by id; one not listed is on when the gateway was
	// started with it.
	Frontends map[string]bool `json:"frontends,omitempty"`
}

func emptyData() Data {
	return Data{Version: fileVersion, Favourites: map[Kind][]string{}, Notes: map[Kind]map[string][]Note{}, Orphans: []Orphan{}, SourceLabels: map[string]string{}}
}

// clone deep-copies d (it is small).
func (d Data) clone() Data {
	out := Data{Version: d.Version, Favourites: map[Kind][]string{}, Notes: map[Kind]map[string][]Note{}, Orphans: []Orphan{}, SourceLabels: maps.Clone(d.SourceLabels)}
	if out.SourceLabels == nil {
		out.SourceLabels = map[string]string{}
	}
	out.Streamer = d.Streamer
	out.Streamer.Frontends = maps.Clone(d.Streamer.Frontends)
	for k, v := range d.Favourites {
		out.Favourites[k] = slices.Clone(v)
	}
	for k, byName := range d.Notes {
		m := map[string][]Note{}
		for n, notes := range byName {
			m[n] = cloneNotes(notes)
		}
		out.Notes[k] = m
	}
	for _, o := range d.Orphans {
		o.Notes = cloneNotes(o.Notes)
		out.Orphans = append(out.Orphans, o)
	}
	return out
}

func cloneNotes(ns []Note) []Note {
	out := make([]Note, len(ns))
	for i, n := range ns {
		if n.Edited != nil {
			e := *n.Edited
			n.Edited = &e
		}
		out[i] = n
	}
	return out
}

// Store is safe for concurrent use. A path of "" keeps everything in memory.
type Store struct {
	path    string
	now     func() time.Time
	mu      sync.Mutex
	data    Data
	loadErr error // the file exists but could not be read; it is never overwritten
}

func New(path string) *Store { return &Store{path: path, now: time.Now, data: emptyData()} }

// Load reads the file. A missing file is an empty store. A file that cannot be read (or is of a newer version, or
// names a kind this version does not know) is reported here and by LoadError, and every write fails until it is
// fixed or removed: it is never overwritten.
func (s *Store) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.path == "" {
		return nil
	}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil {
		var d Data
		dec := json.NewDecoder(bytes.NewReader(b))
		if err = dec.Decode(&d); err == nil {
			err = d.check()
		}
		if err == nil {
			s.data = d.clone()
			s.data.Version = fileVersion
			return nil
		}
	}
	s.loadErr = fmt.Errorf("%w: the preferences file %s could not be read (%v); fix or remove it", ErrStorage, s.path, err)
	return s.loadErr
}

func (d Data) check() error {
	if d.Version > fileVersion {
		return fmt.Errorf("it is version %d, newer than this gateway's %d", d.Version, fileVersion)
	}
	for k := range d.Favourites {
		if !slices.Contains(FavouriteKinds, k) {
			return fmt.Errorf("favourites of unknown kind %q", k)
		}
	}
	for k := range d.Notes {
		if checkKind(k) != nil {
			return fmt.Errorf("notes of unknown kind %q", k)
		}
	}
	for _, o := range d.Orphans {
		if checkKind(o.Kind) != nil {
			return fmt.Errorf("an orphan of unknown kind %q", o.Kind)
		}
	}
	return nil
}

// LoadError is the reason the file could not be read, or nil.
func (s *Store) LoadError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadErr
}

// Data returns a copy of everything.
func (s *Store) Data() Data {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.clone()
}

// errUnchanged, from a mutate function, skips the save.
var errUnchanged = errors.New("unchanged")

// mutate applies fn to a copy and keeps the copy only once it is on disk.
func (s *Store) mutate(fn func(d *Data) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return s.loadErr
	}
	next := s.data.clone()
	if err := fn(&next); err != nil {
		if errors.Is(err, errUnchanged) {
			return nil
		}
		return err
	}
	if err := s.save(next); err != nil {
		return fmt.Errorf("%w: the preferences could not be saved: %v", ErrStorage, err)
	}
	s.data = next
	return nil
}

// save writes d atomically: a temporary file renamed over the old one.
func (s *Store) save(d Data) error {
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func newID(prefix string) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b) // never fails (crypto/rand)
	return prefix + hex.EncodeToString(b)
}

func checkRef(k Kind, name string) (string, error) {
	if err := checkKind(k); err != nil {
		return "", err
	}
	return CleanName(name)
}

// SetFavourite marks (on) or unmarks a profile or EQ set as a favourite.
func (s *Store) SetFavourite(k Kind, name string, on bool) error {
	if !slices.Contains(FavouriteKinds, k) {
		return invalid("only profiles and EQ sets can be favourites, not %q", k)
	}
	name, err := CleanName(name)
	if err != nil {
		return err
	}
	return s.mutate(func(d *Data) error {
		list := d.Favourites[k]
		has := slices.Contains(list, name)
		switch {
		case on && !has:
			list = append(list, name)
			slices.Sort(list)
		case !on && has:
			list = slices.DeleteFunc(list, func(x string) bool { return x == name })
		default:
			return errUnchanged
		}
		setFavourites(d, k, list)
		return nil
	})
}

func setFavourites(d *Data, k Kind, list []string) {
	if len(list) == 0 {
		delete(d.Favourites, k)
		return
	}
	d.Favourites[k] = list
}

func setNotes(d *Data, k Kind, name string, notes []Note) {
	if len(notes) == 0 {
		if m := d.Notes[k]; m != nil {
			delete(m, name)
			if len(m) == 0 {
				delete(d.Notes, k)
			}
		}
		return
	}
	if d.Notes[k] == nil {
		d.Notes[k] = map[string][]Note{}
	}
	d.Notes[k][name] = notes
}

// AddNote adds a note to an item. Whether the item exists is the caller's check.
func (s *Store) AddNote(k Kind, name, text, author string) (Note, error) {
	name, err := checkRef(k, name)
	if err != nil {
		return Note{}, err
	}
	if text, err = CleanNote(text); err != nil {
		return Note{}, err
	}
	if author, err = CleanAuthor(author); err != nil {
		return Note{}, err
	}
	n := Note{ID: newID("n"), Text: text, At: s.now().UTC(), Author: author}
	err = s.mutate(func(d *Data) error {
		notes := d.Notes[k][name]
		if len(notes) >= MaxNotesPerItem {
			return invalid("%s %q already has %d notes, the most it can keep", k, name, MaxNotesPerItem)
		}
		setNotes(d, k, name, append(notes, n))
		return nil
	})
	if err != nil {
		return Note{}, err
	}
	return n, nil
}

// find locates note id: its item and index.
func (d *Data) find(id string) (Ref, int, bool) {
	for k, byName := range d.Notes {
		for name, notes := range byName {
			for i, n := range notes {
				if n.ID == id {
					return Ref{k, name}, i, true
				}
			}
		}
	}
	return Ref{}, 0, false
}

// NoteRef names the item note id belongs to.
func (s *Store) NoteRef(id string) (Ref, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ref, _, ok := s.data.find(id)
	return ref, ok
}

// EditNote replaces a note's text, keeping its time and author, and records when it was edited.
func (s *Store) EditNote(id, text string) (Note, Ref, error) {
	text, err := CleanNote(text)
	if err != nil {
		return Note{}, Ref{}, err
	}
	var out Note
	var ref Ref
	err = s.mutate(func(d *Data) error {
		r, i, ok := d.find(id)
		if !ok {
			return fmt.Errorf("%w: no note %q", ErrNotFound, id)
		}
		notes := d.Notes[r.Kind][r.Name]
		if notes[i].Text == text {
			out, ref = notes[i], r
			return errUnchanged
		}
		at := s.now().UTC()
		notes[i].Text, notes[i].Edited = text, &at
		out, ref = notes[i], r
		return nil
	})
	return out, ref, err
}

// DeleteNote removes a note.
func (s *Store) DeleteNote(id string) (Ref, error) {
	var ref Ref
	err := s.mutate(func(d *Data) error {
		r, i, ok := d.find(id)
		if !ok {
			return fmt.Errorf("%w: no note %q", ErrNotFound, id)
		}
		ref = r
		setNotes(d, r.Kind, r.Name, slices.Delete(d.Notes[r.Kind][r.Name], i, i+1))
		return nil
	})
	return ref, err
}

// detach takes everything filed under (k, name) off its item and into the orphans when there are notes; a favourite
// alone is just dropped (the orphan records that it was one). It reports whether anything was there.
func (s *Store) detach(d *Data, k Kind, name, reason string) bool {
	notes := d.Notes[k][name]
	fav := slices.Contains(d.Favourites[k], name)
	if len(notes) == 0 && !fav {
		return false
	}
	if fav {
		setFavourites(d, k, slices.DeleteFunc(d.Favourites[k], func(x string) bool { return x == name }))
	}
	if len(notes) > 0 {
		setNotes(d, k, name, nil)
		d.Orphans = append(d.Orphans, Orphan{ID: newID("o"), Kind: k, Name: name, Favourite: fav, Notes: notes, Removed: s.now().UTC(), Reason: reason})
	}
	return true
}

// Remove detaches an item that went away (deleted): its notes become an orphan, its favourite is dropped.
func (s *Store) Remove(k Kind, name, reason string) error {
	if err := checkKind(k); err != nil {
		return err
	}
	return s.mutate(func(d *Data) error {
		if !s.detach(d, k, name, reason) {
			return errUnchanged
		}
		return nil
	})
}

// ClaimNew is called for a name a new item has just taken: anything still filed under it belonged to an earlier
// item of that name and becomes an orphan, so the new item starts clean.
func (s *Store) ClaimNew(k Kind, name, reason string) error { return s.Remove(k, name, reason) }

// RemoveAbsent detaches every item of kind k whose name present() denies, and returns their names, sorted.
func (s *Store) RemoveAbsent(k Kind, present func(name string) bool, reason string) ([]string, error) {
	if err := checkKind(k); err != nil {
		return nil, err
	}
	var gone []string
	err := s.mutate(func(d *Data) error {
		gone = nil
		names := map[string]bool{}
		for n := range d.Notes[k] {
			names[n] = true
		}
		for _, n := range d.Favourites[k] {
			names[n] = true
		}
		for _, n := range slices.Sorted(maps.Keys(names)) {
			if !present(n) && s.detach(d, k, n, reason) {
				gone = append(gone, n)
			}
		}
		if len(gone) == 0 {
			return errUnchanged
		}
		return nil
	})
	return gone, err
}

// Rename moves an item's favourite and notes to its new name. Anything already filed under the new name belonged to
// an earlier item of that name and becomes an orphan first.
func (s *Store) Rename(k Kind, from, to string) error {
	if err := checkKind(k); err != nil {
		return err
	}
	if from == to {
		return nil
	}
	return s.mutate(func(d *Data) error {
		changed := s.detach(d, k, to, fmt.Sprintf("%s %q was renamed to this name", k, from))
		if notes := d.Notes[k][from]; len(notes) > 0 {
			setNotes(d, k, from, nil)
			setNotes(d, k, to, notes)
			changed = true
		}
		if list := d.Favourites[k]; slices.Contains(list, from) {
			list = slices.DeleteFunc(list, func(x string) bool { return x == from })
			list = append(list, to)
			slices.Sort(list)
			setFavourites(d, k, list)
			changed = true
		}
		if !changed {
			return errUnchanged
		}
		return nil
	})
}

// Orphan returns orphan id.
func (s *Store) Orphan(id string) (Orphan, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.data.Orphans {
		if o.ID == id {
			o.Notes = cloneNotes(o.Notes)
			return o, true
		}
	}
	return Orphan{}, false
}

// ClearOrphans deletes orphan id, or every orphan when id is "".
func (s *Store) ClearOrphans(id string) error {
	return s.mutate(func(d *Data) error {
		if id == "" {
			if len(d.Orphans) == 0 {
				return errUnchanged
			}
			d.Orphans = []Orphan{}
			return nil
		}
		n := len(d.Orphans)
		d.Orphans = slices.DeleteFunc(d.Orphans, func(o Orphan) bool { return o.ID == id })
		if len(d.Orphans) == n {
			return fmt.Errorf("%w: no orphaned notes %q", ErrNotFound, id)
		}
		return nil
	})
}

// RestoreOrphan puts orphan id's notes (and favourite) onto item name of the same kind: the notes join that item's,
// oldest first. Whether the item exists is the caller's check.
func (s *Store) RestoreOrphan(id, name string) error {
	name, err := CleanName(name)
	if err != nil {
		return err
	}
	return s.mutate(func(d *Data) error {
		i := slices.IndexFunc(d.Orphans, func(o Orphan) bool { return o.ID == id })
		if i < 0 {
			return fmt.Errorf("%w: no orphaned notes %q", ErrNotFound, id)
		}
		o := d.Orphans[i]
		notes := append(d.Notes[o.Kind][name], o.Notes...)
		slices.SortStableFunc(notes, func(a, b Note) int { return a.At.Compare(b.At) })
		setNotes(d, o.Kind, name, notes)
		if o.Favourite && slices.Contains(FavouriteKinds, o.Kind) && !slices.Contains(d.Favourites[o.Kind], name) {
			list := append(d.Favourites[o.Kind], name)
			slices.Sort(list)
			setFavourites(d, o.Kind, list)
		}
		d.Orphans = slices.Delete(d.Orphans, i, i+1)
		return nil
	})
}

// SetSourceLabel sets the local name of input src (a canonical source name; the caller checks it), or clears it
// when label is empty, so the unit's own name (or the default) shows again.
func (s *Store) SetSourceLabel(src, label string) error {
	label, err := CleanLabel(label)
	if err != nil {
		return err
	}
	return s.mutate(func(d *Data) error {
		if d.SourceLabels[src] == label {
			return errUnchanged
		}
		if label == "" {
			delete(d.SourceLabels, src)
		} else {
			d.SourceLabels[src] = label
		}
		return nil
	})
}

// SetStreamer changes the streamer's remembered choices: fn edits a copy, kept once it is on disk.
func (s *Store) SetStreamer(fn func(st *Streamer)) error {
	return s.mutate(func(d *Data) error {
		if d.Streamer.Frontends == nil {
			d.Streamer.Frontends = map[string]bool{}
		}
		fn(&d.Streamer)
		if len(d.Streamer.Frontends) == 0 {
			d.Streamer.Frontends = nil
		}
		return nil
	})
}
