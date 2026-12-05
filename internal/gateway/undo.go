package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/fim/odx/internal/unit"
)

// Undo (docs/DESIGN.md, "Undo"): every EQ or profile-variant write a client makes is preceded by a snapshot of the
// active variant (profile, bypass), its bands and its EQ off stash, and POST /api/undo puts the last snapshot back,
// once. One level: a new write replaces the snapshot, and a write that fails keeps the earlier one (the unit is
// most likely as it was). A snapshot that cannot be taken (the unit does not name its variant) drops the earlier
// one too, since restoring it would undo two writes. Starting a comparison drops it (its switches are not client
// writes, and undoing past them would be a surprise), and undo is refused while a blind test runs. A page drops it
// itself (POST /api/undo/drop) when a run of its own has finished, whose writes are not ones to offer back.

// UndoInfo describes the snapshot an undo would restore, as the state shows it.
type UndoInfo struct {
	ID   int       `json:"id"`
	What string    `json:"what"` // the write it undoes, in words
	At   time.Time `json:"at"`
	// The variant and EQ it goes back to.
	Profile  string `json:"profile"`
	Bypassed bool   `json:"bypassed"`
	Bands    int    `json:"bands"`
	EQOff    bool   `json:"eqOff"`
}

type undoSnapshot struct {
	info  UndoInfo
	v     peqVariant
	bands []unit.Band // the unit's bands (empty while the EQ is off)
	stash *peqStash   // the variant's off stash, if its EQ was off
}

type undoSlot struct {
	mu   sync.Mutex
	seq  int
	last *undoSnapshot
}

// captureLocked snapshots the active variant. Callers hold peqMu.
func (g *Gateway) captureLocked(ctx context.Context, c *unit.Client) (*undoSnapshot, error) {
	v, err := g.activeVariant(ctx, c)
	if err != nil {
		return nil, err
	}
	bands, err := c.PEQ(ctx)
	if err != nil {
		return nil, err
	}
	s := &undoSnapshot{v: v, bands: nonNil(slices.Clone(bands))}
	if st := g.eq.stash(v); st != nil {
		cp := *st
		cp.Bands = slices.Clone(st.Bands)
		s.stash = &cp
	}
	n := len(s.bands)
	if s.stash != nil {
		n = len(s.stash.Bands)
	}
	s.info = UndoInfo{Profile: v.Profile, Bypassed: v.Bypassed, Bands: n, EQOff: s.stash != nil}
	return s, nil
}

func (g *Gateway) setUndo(s *undoSnapshot) {
	g.undo.mu.Lock()
	g.undo.last = s
	var info *UndoInfo
	if s != nil {
		g.undo.seq++
		s.info.ID = g.undo.seq
		s.info.At = time.Now()
		cp := s.info
		info = &cp
	}
	g.undo.mu.Unlock()
	g.update(func(sn *Snapshot) bool {
		if sn.Undo == nil && info == nil {
			return false
		}
		sn.Undo = info
		return true
	})
}

// dropUndo forgets the snapshot.
func (g *Gateway) dropUndo() { g.setUndo(nil) }

// undoableLocked runs an EQ write with a snapshot taken first; the snapshot is kept only when the write succeeds.
// Callers hold peqMu.
func (g *Gateway) undoableLocked(ctx context.Context, c *unit.Client, what string, write func() error) error {
	snap, err := g.captureLocked(ctx, c)
	if err != nil {
		g.log.Warn("undo: no snapshot before this write, so there is nothing to undo after it", "what", what, "err", err)
		g.dropUndo()
	}
	if err := write(); err != nil {
		return err
	}
	if snap != nil {
		snap.info.What = what
		g.setUndo(snap)
	}
	return nil
}

// undoableProfile wraps a profile-variant operation (it runs under profileBusy) the same way. It holds peqMu from
// the snapshot to its record, so no EQ write can land in between and have its own snapshot replaced by this older one.
func (g *Gateway) undoableProfile(what string, op func(ctx context.Context, c *unit.Client) error) func(ctx context.Context, c *unit.Client) error {
	return func(ctx context.Context, c *unit.Client) error {
		g.peqMu.Lock()
		defer g.peqMu.Unlock()
		snap, err := g.captureLocked(ctx, c)
		if err != nil {
			g.log.Warn("undo: no snapshot before this profile switch, so there is nothing to undo after it", "err", err)
			g.dropUndo()
		}
		if err := op(ctx, c); err != nil {
			return err
		}
		if snap != nil {
			snap.info.What = what
			g.setUndo(snap)
		}
		return nil
	}
}

// postUndo restores the last snapshot: the variant is selected again if another is active (and confirmed by the
// unit), then its bands and EQ off state are put back. A failed restore keeps the snapshot so it can be retried. It
// holds peqMu throughout, so an EQ write cannot land between the check that the snapshot is still the last one and
// the restore (it would be overwritten unseen).
func (g *Gateway) postUndo(w http.ResponseWriter, r *http.Request) {
	if err := decode(r, &struct{}{}); err != nil {
		fail(w, err)
		return
	}
	g.undo.mu.Lock()
	snap := g.undo.last
	g.undo.mu.Unlock()
	if snap == nil {
		fail(w, fmt.Errorf("%w: nothing to undo", errConflict))
		return
	}
	if err := g.requireProfile(snap.v.Profile, snap.v.Bypassed); err != nil {
		fail(w, fmt.Errorf("cannot undo %q: %w", snap.info.What, err))
		return
	}
	g.profileOp(w, r, func(ctx context.Context, c *unit.Client) error {
		g.peqMu.Lock()
		defer g.peqMu.Unlock()
		g.undo.mu.Lock()
		same := g.undo.last == snap
		g.undo.mu.Unlock()
		if !same {
			return fmt.Errorf("%w: another write replaced what was to be undone; check the state and try again", errConflict)
		}
		if err := g.switchVariant(ctx, c, snap.v); err != nil {
			return err
		}
		if snap.stash != nil {
			// The EQ was off: its bands go back to the stash and the unit's EQ is emptied, as "off" left them. If
			// the unit refuses the clear it still plays its bands, so the stash goes back to what it was.
			prev := g.eq.stash(snap.v)
			if err := g.setStash(snap.v, snap.stash); err != nil {
				return err
			}
			if err := c.SetPEQ(ctx, []unit.Band{}); err != nil {
				return errors.Join(err, g.setStash(snap.v, prev))
			}
			if err := g.readBackPEQ(ctx, c); err != nil {
				return err
			}
		} else if err := g.writeVariantLocked(ctx, c, snap.v, true, snap.bands); err != nil {
			return err
		}
		g.undo.mu.Lock()
		used := g.undo.last == snap
		if used {
			g.undo.last = nil
		}
		g.undo.mu.Unlock()
		if used {
			g.update(func(s *Snapshot) bool { s.Undo = nil; return true })
		}
		return nil
	})
}

// postUndoDrop forgets the snapshot without restoring it: {} → {"dropped": bool} (whether there was one). For a page
// whose run (Auto, Validate) has finished: the run made EQ writes of its own, and the snapshot the last of them left
// is a state the run passed through and rejected, which an Undo afterwards would bring back. Nothing is sent to the
// unit. An undo already restoring is not disturbed (it holds its own snapshot and finishes).
func (g *Gateway) postUndoDrop(w http.ResponseWriter, r *http.Request) {
	if err := decode(r, &struct{}{}); err != nil {
		fail(w, err)
		return
	}
	g.undo.mu.Lock()
	had := g.undo.last != nil
	g.undo.mu.Unlock()
	g.dropUndo()
	writeJSON(w, http.StatusOK, map[string]bool{"dropped": had})
}

// dropUndoFor forgets the snapshot when it names one of these profiles: one deleted, renamed away or created again
// under its name is not the profile the snapshot was taken on.
func (g *Gateway) dropUndoFor(names ...string) {
	g.undo.mu.Lock()
	hit := g.undo.last != nil && slices.Contains(names, g.undo.last.v.Profile)
	g.undo.mu.Unlock()
	if hit {
		g.dropUndo()
	}
}

// switchVariant makes want the active profile variant, unless it is, and waits until the unit reports it. Callers
// hold profileBusy.
func (g *Gateway) switchVariant(ctx context.Context, c *unit.Client, want peqVariant) error {
	if cur, err := g.activeVariant(ctx, c); err == nil && cur == want {
		return nil
	}
	if err := c.SelectProfile(ctx, want.Profile, want.Bypassed); err != nil {
		return err
	}
	deadline := time.Now().Add(switchConfirm)
	for {
		cur, err := g.activeVariant(ctx, c)
		if err == nil && cur == want {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the unit did not confirm the switch to %s within %s", want, switchConfirm)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	g.loadProfileData(ctx, c)
	return nil
}
