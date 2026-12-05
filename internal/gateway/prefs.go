package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/fim/odx/internal/prefs"
	"github.com/fim/odx/internal/unit"
)

// Favourites, notes and input names (docs/DESIGN.md, "Favourites, notes and input names"), kept by internal/prefs in
// one file beside the EQ sets. They are filed by item name, so the gateway keeps them in step with the items: a
// rename moves them; an item that goes away (a deleted profile, set or measurement, an abandoned comparison, a
// profile gone from the unit) leaves its notes as an orphan the user can read, restore or clear; a name a new item
// takes is cleared of anything an earlier item left. Nothing here says what plays, so none of it is masked during a
// blind comparison; renaming an EQ set is refused then, like every EQ-set write.

func (g *Gateway) prefsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/prefs", g.getPrefs)
	mux.HandleFunc("PUT /api/prefs/favourite", g.putFavourite)
	mux.HandleFunc("POST /api/prefs/notes", g.postNote)
	mux.HandleFunc("PUT /api/prefs/notes/{id}", g.putNote)
	mux.HandleFunc("DELETE /api/prefs/notes/{id}", g.deleteNote)
	mux.HandleFunc("DELETE /api/prefs/orphans", g.deleteOrphans)
	mux.HandleFunc("DELETE /api/prefs/orphans/{id}", g.deleteOrphans)
	mux.HandleFunc("POST /api/prefs/orphans/{id}/restore", g.restoreOrphan)
	mux.HandleFunc("PUT /api/prefs/source-label", g.putSourceLabel)
}

// prefsErr maps the store's errors to the API's.
func prefsErr(err error) error {
	for _, m := range []struct{ from, to error }{
		{prefs.ErrInvalid, errBadRequest}, {prefs.ErrNotFound, errNotFound}, {prefs.ErrStorage, errStorage},
	} {
		if errors.Is(err, m.from) {
			return fmt.Errorf("%w: %s", m.to, strings.TrimPrefix(err.Error(), m.from.Error()+": "))
		}
	}
	return err
}

// bumpPrefs tells clients (through the snapshot) that the favourites or notes changed.
func (g *Gateway) bumpPrefs() {
	g.update(func(s *Snapshot) bool { s.PrefsRev++; return true })
}

// prefsHook applies fn to the preferences, unless their file could not be read: that was reported at startup and
// the file is never written, so an operation on the items goes ahead without filing anything.
func (g *Gateway) prefsHook(fn func(p *prefs.Store) error) error {
	if g.prefs.LoadError() != nil {
		return nil
	}
	if err := fn(g.prefs); err != nil {
		return prefsErr(err)
	}
	g.bumpPrefs()
	return nil
}

// prefsView is everything stored, with every kind present (empty) so clients need not test for them.
func (g *Gateway) prefsView() prefs.Data {
	d := g.prefs.Data()
	for _, k := range prefs.FavouriteKinds {
		if d.Favourites[k] == nil {
			d.Favourites[k] = []string{}
		}
	}
	for _, k := range prefs.Kinds {
		if d.Notes[k] == nil {
			d.Notes[k] = map[string][]prefs.Note{}
		}
	}
	return d
}

// itemExists checks that an item a note or favourite is attached to exists now.
func (g *Gateway) itemExists(k prefs.Kind, name string) error {
	switch k {
	case prefs.Profile:
		if s := g.Snapshot(); len(s.Profiles) == 0 && !s.Connected {
			return errOffline // the profile list is not known yet
		}
		return g.requireProfile(name, false)
	case prefs.EQSet:
		if _, ok := g.eq.get(name); !ok {
			return fmt.Errorf("%w: no EQ set named %q", errNotFound, name)
		}
	case prefs.Measurement:
		if _, ok := g.measure.store.get(name); !ok {
			return fmt.Errorf("%w: no measurement %q", errNotFound, name)
		}
	case prefs.Compare:
		g.cmp.mu.Lock()
		_, err := g.cmp.find(name)
		g.cmp.mu.Unlock()
		return err
	}
	return nil
}

// itemRef parses and checks a kind and a name from a request.
func (g *Gateway) itemRef(kind, name string) (prefs.Kind, string, error) {
	k, err := prefs.ParseKind(kind)
	if err != nil {
		return "", "", prefsErr(err)
	}
	name, err = prefs.CleanName(name)
	if err != nil {
		return "", "", prefsErr(err)
	}
	return k, name, g.itemExists(k, name)
}

func (g *Gateway) getPrefs(w http.ResponseWriter, r *http.Request) {
	if err := g.prefs.LoadError(); err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, g.prefsView())
}

func (g *Gateway) putFavourite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
		On   *bool  `json:"on"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if req.On == nil {
		fail(w, fmt.Errorf("%w: give on: true or false", errBadRequest))
		return
	}
	if k, err := prefs.ParseKind(req.Kind); err == nil && !slices.Contains(prefs.FavouriteKinds, k) {
		fail(w, fmt.Errorf("%w: only profiles and EQ sets can be favourites", errBadRequest))
		return
	}
	k, name, err := g.itemRef(req.Kind, req.Name)
	if err == nil {
		err = prefsErr(g.prefs.SetFavourite(k, name, *req.On))
	}
	if err != nil {
		fail(w, err)
		return
	}
	g.bumpPrefs()
	writeJSON(w, http.StatusOK, map[string]any{"favourites": g.prefsView().Favourites})
}

// noteReply is a note with the item it belongs to.
type noteReply struct {
	prefs.Note
	Kind prefs.Kind `json:"kind"`
	Name string     `json:"name"`
}

func (g *Gateway) postNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Kind   string `json:"kind"`
		Name   string `json:"name"`
		Text   string `json:"text"`
		Author string `json:"author"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	k, name, err := g.itemRef(req.Kind, req.Name)
	if err != nil {
		fail(w, err)
		return
	}
	n, err := g.prefs.AddNote(k, name, req.Text, req.Author)
	if err != nil {
		fail(w, prefsErr(err))
		return
	}
	g.bumpPrefs()
	writeJSON(w, http.StatusOK, noteReply{n, k, name})
}

func (g *Gateway) putNote(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	n, ref, err := g.prefs.EditNote(r.PathValue("id"), req.Text)
	if err != nil {
		fail(w, prefsErr(err))
		return
	}
	g.bumpPrefs()
	writeJSON(w, http.StatusOK, noteReply{n, ref.Kind, ref.Name})
}

func (g *Gateway) deleteNote(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := g.prefs.DeleteNote(id); err != nil {
		fail(w, prefsErr(err))
		return
	}
	g.bumpPrefs()
	writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
}

// deleteOrphans clears one orphan (by ID) or all of them.
func (g *Gateway) deleteOrphans(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := g.prefs.ClearOrphans(id); err != nil {
		fail(w, prefsErr(err))
		return
	}
	g.bumpPrefs()
	if id == "" {
		id = "all"
	}
	writeJSON(w, http.StatusOK, map[string]string{"cleared": id})
}

// restoreOrphan puts an orphan's notes (and favourite) back onto an existing item of its kind: the one named, or by
// default the item now holding its old name.
func (g *Gateway) restoreOrphan(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	o, ok := g.prefs.Orphan(r.PathValue("id"))
	if !ok {
		fail(w, fmt.Errorf("%w: no orphaned notes %q", errNotFound, r.PathValue("id")))
		return
	}
	if req.Name == "" {
		req.Name = o.Name
	}
	_, name, err := g.itemRef(string(o.Kind), req.Name)
	if err == nil {
		err = prefsErr(g.prefs.RestoreOrphan(o.ID, name))
	}
	if err != nil {
		fail(w, err)
		return
	}
	g.bumpPrefs()
	writeJSON(w, http.StatusOK, g.prefsView())
}

// putSourceLabel sets or clears ({"label": null} or "") the local name of an input, given by its canonical name, an
// alias or its current name. A name another input already answers to is refused.
func (g *Gateway) putSourceLabel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Source string  `json:"source"`
		Label  *string `json:"label"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	current := g.currentLabels()
	src, err := unit.MatchSource(req.Source, current)
	if err != nil {
		fail(w, err)
		return
	}
	label := ""
	if req.Label != nil {
		if label, err = prefs.CleanLabel(*req.Label); err != nil {
			fail(w, prefsErr(err))
			return
		}
	}
	if label != "" {
		if err := unit.CheckLocalLabel(src, label, current); err != nil {
			fail(w, err)
			return
		}
	}
	if err := g.prefs.SetSourceLabel(string(src), label); err != nil {
		fail(w, prefsErr(err))
		return
	}
	g.refreshLabels()
	g.bumpPrefs()
	writeJSON(w, http.StatusOK, map[string]any{"source": src, "sourceLabels": g.Snapshot().SourceLabels})
}

// prefsSeeProfiles sets aside what is filed under profiles no longer on the unit, when the list changed without a
// profile operation of ours (the vendor app deleted or renamed one): a later profile of that name must not inherit
// it. During one of ours it does nothing; the operation reconciles with its own before and after (reconcilePrefs).
// An empty list is not trusted to mean the unit has no profiles.
func (g *Gateway) prefsSeeProfiles(list []unit.Profile) {
	if len(list) == 0 || g.prefs.LoadError() != nil || !g.profileBusy.TryLock() {
		return
	}
	defer g.profileBusy.Unlock()
	names := profileNames(list)
	gone, err := g.prefs.RemoveAbsent(prefs.Profile, func(n string) bool { return names[n] }, "no longer on the unit")
	if err != nil {
		g.log.Warn("preferences: notes of profiles gone from the unit could not be set aside", "err", err)
		return
	}
	if len(gone) > 0 {
		g.log.Info("preferences: profiles gone from the unit; their notes are kept as orphans", "profiles", gone)
		g.bumpPrefs()
	}
}

// reconcilePrefs keeps the preferences in step with the unit's profile list after a profile operation, as
// reconcileStashes does the EQ off states: a rename that happened moves them to the new name, a name that is new
// starts clean, and every profile no longer on the unit leaves its notes as an orphan.
func (g *Gateway) reconcilePrefs(had, has map[string]bool, renameFrom, renameTo string) error {
	return g.prefsHook(func(p *prefs.Store) error {
		renamed := renameFrom != "" && had[renameFrom] && !has[renameFrom] && has[renameTo]
		var errs []error
		if renamed {
			errs = append(errs, p.Rename(prefs.Profile, renameFrom, renameTo))
		}
		for n := range has {
			if !had[n] && !(renamed && n == renameTo) {
				errs = append(errs, p.ClaimNew(prefs.Profile, n, "a new profile took this name"))
			}
		}
		if len(has) > 0 {
			_, err := p.RemoveAbsent(prefs.Profile, func(n string) bool { return has[n] }, "no longer on the unit")
			errs = append(errs, err)
		}
		return errors.Join(errs...)
	})
}
