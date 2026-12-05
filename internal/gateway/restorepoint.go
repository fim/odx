package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fim/odx/internal/secret"
	"github.com/fim/odx/internal/unit"
)

// The restore point (docs/DESIGN.md, "The restore point"). A measurement run changes what the unit plays and must put
// it back: Tune's Auto writes trial EQs, a validation that picks another profile switches to it and changes its EQ,
// Speaker Auto turns the correction's bypass on and the room EQ off. The way back used to live in the page, which
// dies with its tab. It lives here instead:
//
//   - before its first write a run asks for a restore point (POST /api/restore-point): the gateway records, from a
//     fresh read of the unit, the active profile variant and its EQ (its bands, on or off), on disk;
//   - the run sends its writes with its run id (the X-Odx-Run header). Before one of them changes the EQ of another
//     variant than the recorded one, that variant's EQ is recorded too (the unit keeps EQ per variant); after each,
//     the gateway notes what the unit then held ("what the run last left"). Only the run's own writes move that
//     note. Whenever the run is heard from (a touch, before each of its writes, its own restore at its end) the
//     unit is read and compared with it: a unit that holds something else was changed by somebody else, and the
//     point is marked disturbed, for good: the run is told to stop, and nothing is put back unless a person asks;
//   - POST /api/restore-point/restore puts all of it back in one request, step by step, verified, past failures, and
//     says what failed; all back, the point is cleared and the undo step dropped; otherwise it stays;
//   - POST /api/restore-point/release clears it without a write (the listener keeps what plays);
//   - a watchdog puts it back by itself when the run has not been heard from for Config.RestoreIdle (restoreIdle has
//     the exact rule), which covers a tab that died without a word. It acts behind the listener's back, so whenever
//     there is doubt about whose state the unit is in it does not act: the point is offered and the banner asks.
//
// One point exists at a time. Nothing is sent to the unit but a profile selection, EQ bands and their read-backs,
// through the same operations every other EQ and profile write uses. Master is not part of a point: no run that
// holds one leaves Master changed (docs/DESIGN.md, "The restore point", Master).

// DefaultRestoreIdle is how long a run may stay silent before the gateway puts its restore point back by itself.
const DefaultRestoreIdle = 3 * time.Minute

// DefaultRestoreMaxAge is how old a restore point may be for the gateway to put it back by itself: an older one is
// only offered.
const DefaultRestoreMaxAge = 30 * time.Minute

// restoreJumpSlack is how much later than asked the watchdog's timer may fire before the gateway concludes that the
// machine slept (or its clock was set): the silence was then not the run's, and the point is only offered.
const restoreJumpSlack = 30 * time.Second

// restoreSeenEvery is how often at most "last heard from" is written to disk for its own sake.
const restoreSeenEvery = 5 * time.Second

// restoreLiveMax is the longest a silent run still counts as living (the pages then offer the way back): half the
// idle limit, at most this. A browser slows a hidden tab's timers to one a minute.
const restoreLiveMax = 90 * time.Second

// restoreRunHeader carries a run's id on its requests, so the gateway knows its writes from anybody else's.
const restoreRunHeader = "X-Odx-Run"

const restorePointFileVersion = 1

var (
	restoreReasons   = []string{"auto", "validate", "speaker"}
	restoreRunFormat = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
)

// VariantEQ is one profile variant with its EQ: the bands it has, and whether they are off (kept aside by the
// gateway, the unit's own EQ empty).
type VariantEQ struct {
	Profile  string      `json:"profile"`
	Bypassed bool        `json:"bypassed"`
	EQOff    bool        `json:"eqOff"`
	Bands    []unit.Band `json:"bands"`
}

func (v VariantEQ) variant() peqVariant { return peqVariant{Profile: v.Profile, Bypassed: v.Bypassed} }

func (v VariantEQ) same(o VariantEQ) bool {
	return v.variant() == o.variant() && v.EQOff == o.EQOff && unitSameBands(v.Bands, o.Bands)
}

// eqText is the EQ in words: "3 EQ bands", "its EQ off (3 bands kept aside)".
func (v VariantEQ) eqText() string {
	n := fmt.Sprintf("%d EQ bands", len(v.Bands))
	if len(v.Bands) == 1 {
		n = "1 EQ band"
	}
	if v.EQOff {
		return "the EQ off (" + strings.Replace(n, "EQ ", "", 1) + " kept aside)"
	}
	return n
}

// unitSameBands compares two band lists as sets, to the precision the unit keeps (0.1 Hz, 0.01 dB, 0.001 of Q), as
// the pages do: bands read back from the unit must compare equal to the ones written.
func unitSameBands(a, b []unit.Band) bool {
	if len(a) != len(b) {
		return false
	}
	key := func(x unit.Band) string { return fmt.Sprintf("%s|%.1f|%.2f|%.3f", x.Channel, x.Fc, x.DB, x.Q) }
	ka, kb := make([]string, len(a)), make([]string, len(b))
	for i := range a {
		ka[i], kb[i] = key(a[i]), key(b[i])
	}
	slices.Sort(ka)
	slices.Sort(kb)
	return slices.Equal(ka, kb)
}

// restorePoint is what a run found on the unit, as kept on disk. It is never changed in place: a change makes a copy
// (restoreHub.mutate), so a snapshot can hold one.
type restorePoint struct {
	ID     string    `json:"id"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
	Run    string    `json:"run,omitempty"`
	// What the unit had: the active variant and its EQ.
	VariantEQ
	// Others are other variants whose EQ the run changed, as they were before it did. Each goes once it is back.
	Others []VariantEQ `json:"others,omitempty"`
	// Ran is what the run last left: what the unit held, read from it, after the last of the run's own writes; nil
	// while that is what the point says. Nothing else moves it. RanUnknown: the unit could not be read then.
	Ran        *VariantEQ `json:"ran,omitempty"`
	RanUnknown bool       `json:"ranUnknown,omitempty"`
	// Disturbed: the unit was found holding something the run did not leave, so somebody else changed it while the
	// point was pending. It stays for the point's life: the gateway never puts such a point back by itself.
	Disturbed bool `json:"disturbed,omitempty"`
}

// restorePointFile is the point on disk, with what the hub knows beside it.
type restorePointFile struct {
	Version int           `json:"version"`
	Point   *restorePoint `json:"point"`
	Seen    time.Time     `json:"seen"`              // when the run was last heard from
	Offered bool          `json:"offered,omitempty"` // nobody is working on it: it is only offered
}

// RestorePointBrief is the pending restore point as every snapshot carries it.
type RestorePointBrief struct {
	ID     string    `json:"id"`
	Reason string    `json:"reason"`
	Run    string    `json:"run,omitempty"`
	At     time.Time `json:"at"`
	// Matches: the unit holds what the point says, so there is nothing to put back.
	Matches bool `json:"matches"`
	// Live: its run is still heard from. A page offers the way back only for a point that is not live.
	Live bool `json:"live"`
	// Disturbed: somebody else changed the unit while the run was at work (never live then).
	Disturbed bool `json:"disturbed,omitempty"`
}

// restorePointView is the pending point as GET and POST /api/restore-point answer it.
type restorePointView struct {
	*restorePoint
	EQSet   string `json:"eqSet"` // the saved set its bands equal, if any
	Matches bool   `json:"matches"`
	Live    bool   `json:"live"`
}

// RestoreStep is one step of a restore: what was put back, and whether the unit took it.
type RestoreStep struct {
	What  string `json:"what"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

type restoreResult struct {
	Restored bool              `json:"restored"`
	Pending  bool              `json:"pending"` // the point is still there (something could not be put back)
	Steps    []RestoreStep     `json:"steps"`
	Point    *restorePointView `json:"restorePoint,omitempty"`
	// Disturbed: the run's own restore found the unit changed by somebody else and wrote nothing.
	Disturbed bool `json:"disturbed,omitempty"`
}

type restoreHub struct {
	mu      sync.Mutex
	path    string
	loadErr error // the file exists but cannot be read: it is never overwritten
	point   *restorePoint
	// seen is when the run was last heard from: a touch, a request with its run id, a measurement request, a sweep
	// found running. Wall-clock time (no monotonic reading), so a machine that slept shows as silence. savedSeen is
	// the value on disk.
	seen, savedSeen time.Time
	// offered: nobody is working on the point, so the pages offer it at once and the watchdog leaves it alone (a
	// restore failed, the watchdog declined, the point is disturbed or was found at startup). Hearing from the run
	// again lifts it, unless the point is disturbed.
	offered bool
	// loaded: the point was found at startup. The gateway never puts such a point back by itself.
	loaded bool
	// writing counts the run's own writes that are under way, their stock-taking included: until it is 0 again the
	// unit may hold something the run is still putting there.
	writing int
	stopped bool
	now     func() time.Time // the wall clock, for tests; nil: time.Now
	maxAge  time.Duration    // 0: DefaultRestoreMaxAge; negative: no limit
	// armedAt and armedFor are when the idle timer was set and for how long, to tell a machine that slept.
	armedAt   time.Time
	armedFor  time.Duration
	idleTimer *time.Timer
	liveTimer *time.Timer
}

// clock is the wall clock, without a monotonic reading: differences are then wall time, which goes on while the
// machine sleeps. Call with mu held.
func (h *restoreHub) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now().Round(0)
}

func (h *restoreHub) wall() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.clock()
}

// maxAgeLocked is the age limit in force, or 0 for none.
func (h *restoreHub) maxAgeLocked() time.Duration {
	switch {
	case h.maxAge == 0:
		return DefaultRestoreMaxAge
	case h.maxAge < 0:
		return 0
	}
	return h.maxAge
}

func (h *restoreHub) beginRunWrite() {
	h.mu.Lock()
	h.writing++
	h.mu.Unlock()
}

func (h *restoreHub) endRunWrite() {
	h.mu.Lock()
	h.writing--
	h.mu.Unlock()
}

func (h *restoreHub) runWriting() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.writing > 0
}

type restoreRunKey struct{}

// restoreIdleLimit is the idle limit in force, or 0 for none.
func (g *Gateway) restoreIdleLimit() time.Duration {
	switch d := g.cfg.RestoreIdle; {
	case d == 0:
		return DefaultRestoreIdle
	case d < 0:
		return 0
	default:
		return d
	}
}

func (g *Gateway) restoreLiveWindow() time.Duration {
	if limit := g.restoreIdleLimit(); limit > 0 {
		return min(limit/2, restoreLiveMax)
	}
	return restoreLiveMax
}

// loadRestorePoint reads the point a previous gateway left. Such a point is only ever offered: its run's page is
// most likely gone, nobody knows how long ago, and what happened to the unit meanwhile was not seen. If the run is
// heard from after all it works on (the pages stop offering the point while it does), but the watchdog stays out.
func (g *Gateway) loadRestorePoint() error {
	h := &g.rp
	h.path = g.cfg.RestorePointPath
	if h.path == "" {
		return nil
	}
	b, err := os.ReadFile(h.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var f restorePointFile
	if err == nil {
		if err = json.Unmarshal(b, &f); err == nil && f.Version != restorePointFileVersion {
			err = fmt.Errorf("format version %d, and this gateway reads %d", f.Version, restorePointFileVersion)
		}
	}
	if err != nil {
		h.loadErr = fmt.Errorf("%w: the restore point file %s cannot be read (%v); it is left as it is, and no new restore point is taken until it is moved away", errStorage, h.path, err)
		return h.loadErr
	}
	if f.Point == nil || f.Point.ID == "" {
		return nil
	}
	f.Point.Bands = nonNil(f.Point.Bands)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.point, h.seen, h.offered, h.loaded = f.Point, f.Seen.Round(0), true, true
	if h.seen.IsZero() {
		h.seen = f.Point.At.Round(0)
	}
	h.savedSeen = h.seen
	if !f.Offered {
		g.saveRestoreLocked()
	}
	g.log.Info("restore point: one is pending from before this start; it is offered, and the gateway will not put it back by itself",
		"id", f.Point.ID, "reason", f.Point.Reason, "run", f.Point.Run, "taken", f.Point.At, "lastHeardFrom", h.seen, "disturbed", f.Point.Disturbed)
	g.publishRestoreLocked()
	g.armRestoreLocked()
	return nil
}

// saveLocked writes p (nil: none) with the hub's seen and offered, through a temporary file and a rename, as the
// other stores do.
func (h *restoreHub) saveLocked(p *restorePoint) error {
	if h.path == "" {
		return nil
	}
	if h.loadErr != nil {
		return h.loadErr
	}
	if p == nil {
		if err := os.Remove(h.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %v", errStorage, err)
		}
		return nil
	}
	b, err := json.MarshalIndent(restorePointFile{Version: restorePointFileVersion, Point: p, Seen: h.seen, Offered: h.offered}, "", "  ")
	if err != nil {
		return err
	}
	if err := secret.WriteFileAtomic(h.path, b); err != nil {
		return fmt.Errorf("%w: the restore point could not be written: %v", errStorage, err)
	}
	h.savedSeen = h.seen
	return nil
}

// saveRestoreLocked writes the pending point again because seen or offered changed. A failure is logged: the point
// itself is on disk already, and a point found at startup is only offered whatever its file says. Call with rp.mu
// held.
func (g *Gateway) saveRestoreLocked() {
	if g.rp.point == nil {
		return
	}
	if err := g.rp.saveLocked(g.rp.point); err != nil {
		g.log.Error("restore point: its file could not be brought up to date", "path", g.rp.path, "err", err)
	}
}

func (h *restoreHub) pending() *restorePoint {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.point
}

func (h *restoreHub) liveLocked(window time.Duration) bool {
	return h.point != nil && !h.offered && !h.point.Disturbed && h.clock().Sub(h.seen) < window
}

// publishRestoreLocked puts the point and whether it is live into the snapshot. Call with rp.mu held.
func (g *Gateway) publishRestoreLocked() {
	p, live := g.rp.point, g.rp.liveLocked(g.restoreLiveWindow())
	g.update(func(s *Snapshot) bool {
		if s.rp == p && s.rpLive == live {
			return false
		}
		s.rp, s.rpLive = p, live
		return true
	})
}

// armRestoreLocked (re)arms the two timers of a pending point: the moment it stops counting as live, and the idle
// limit (never for a point found at startup). Call with rp.mu held, after anything that sets, touches or clears the
// point.
func (g *Gateway) armRestoreLocked() {
	h := &g.rp
	for _, t := range []*time.Timer{h.idleTimer, h.liveTimer} {
		if t != nil {
			t.Stop()
		}
	}
	h.idleTimer, h.liveTimer = nil, nil
	if h.point == nil || h.offered || h.stopped {
		return
	}
	now := h.clock()
	h.liveTimer = time.AfterFunc(max(h.seen.Add(g.restoreLiveWindow()).Sub(now), 0)+time.Millisecond, func() {
		if g.measuringNow() {
			g.touchRestore(false) // a sweep is the run at work
			return
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		g.publishRestoreLocked()
	})
	if limit := g.restoreIdleLimit(); limit > 0 && !h.loaded {
		h.armIdleLocked(max(h.seen.Add(limit).Sub(now), 0), g.restoreIdle)
	}
}

// armIdleLocked sets the idle timer and notes when and for how long, so that the watchdog can tell a timer that
// fired on time from one that sat through a sleep.
func (h *restoreHub) armIdleLocked(d time.Duration, fn func()) {
	h.armedAt, h.armedFor = h.clock(), d
	h.idleTimer = time.AfterFunc(d, fn)
}

// retryRestoreIdle looks again in a moment: something the watchdog must not act under (a comparison, another profile
// operation, a unit that is away) is in the way.
func (g *Gateway) retryRestoreIdle() {
	h := &g.rp
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.point == nil || h.offered || h.stopped {
		return
	}
	if h.idleTimer != nil {
		h.idleTimer.Stop()
	}
	h.armIdleLocked(min(max(g.restoreIdleLimit()/4, 20*time.Millisecond), 5*time.Second), g.restoreIdle)
}

// stopRestore ends the timers: the gateway is going down. The point stays on disk for the next one.
func (g *Gateway) stopRestore() {
	h := &g.rp
	h.mu.Lock()
	defer h.mu.Unlock()
	h.stopped = true
	g.armRestoreLocked()
}

// touchRestore notes measurement activity. lift: it is the run itself (its id, its touch), so a point that was
// offered is the run's again; never a disturbed one.
func (g *Gateway) touchRestore(lift bool) {
	h := &g.rp
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.point == nil {
		return
	}
	h.seen = h.clock()
	lifted := lift && h.offered && !h.point.Disturbed
	if lifted {
		h.offered = false
	}
	if lifted || h.seen.Sub(h.savedSeen) >= restoreSeenEvery {
		g.saveRestoreLocked()
	}
	g.publishRestoreLocked()
	g.armRestoreLocked()
}

// offerRestore marks the pending point as one nobody is working on: the pages offer it at once.
func (g *Gateway) offerRestore(id string) {
	h := &g.rp
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.point == nil || h.point.ID != id {
		return
	}
	if !h.offered {
		h.offered = true
		g.saveRestoreLocked()
	}
	g.publishRestoreLocked()
	g.armRestoreLocked()
}

// restoreDisturbedText is what a run is told when somebody else changed the unit under it.
const restoreDisturbedText = "someone changed what the unit plays while this measurement run was at work; the run was stopped and nothing was put back (the notice at the top of the page offers what the unit had before the run)"

// disturbRestore marks the pending point id as disturbed: the unit holds something its run did not leave. For the
// rest of the point's life the gateway does not put it back by itself; it is offered. The mark holds in memory even
// if the file cannot be written (a point found at startup is only offered anyway).
func (g *Gateway) disturbRestore(id, found string) {
	h := &g.rp
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.point == nil || h.point.ID != id || h.point.Disturbed {
		return
	}
	next := *h.point
	next.Others = slices.Clone(h.point.Others)
	next.Disturbed = true
	h.offered = true
	if err := h.saveLocked(&next); err != nil {
		g.log.Error("restore point: that it is disturbed could not be written to its file", "path", h.path, "err", err)
	}
	h.point = &next
	g.log.Warn("restore point: the unit holds something that is not what the run last wrote: somebody else changed it, so the gateway will not put the point back by itself; the pages offer it",
		"id", next.ID, "run", next.Run, "reason", next.Reason, "found", found)
	g.publishRestoreLocked()
	g.armRestoreLocked()
}

// mutateRestore changes the pending point id through a copy, kept only once it is on disk. It returns the point now
// pending (nil when id is no longer the one).
func (g *Gateway) mutateRestore(id string, fn func(p *restorePoint)) (*restorePoint, error) {
	h := &g.rp
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.point == nil || h.point.ID != id {
		return nil, nil
	}
	next := *h.point
	next.Others = slices.Clone(h.point.Others)
	fn(&next)
	if err := h.saveLocked(&next); err != nil {
		return h.point, err
	}
	h.point = &next
	g.publishRestoreLocked()
	return h.point, nil
}

// setRestore makes p the pending point (nil: none), on disk first.
func (g *Gateway) setRestore(p *restorePoint) error {
	h := &g.rp
	h.mu.Lock()
	defer h.mu.Unlock()
	seen, offered := h.seen, h.offered
	h.seen, h.offered = h.clock(), false
	if err := h.saveLocked(p); err != nil {
		h.seen, h.offered = seen, offered
		return err
	}
	h.point, h.loaded = p, false
	g.publishRestoreLocked()
	g.armRestoreLocked()
	return nil
}

// clearRestore forgets the pending point id. A file that cannot be removed is logged: the point is over either way,
// and a later start would only find the unit matching it.
func (g *Gateway) clearRestore(id string) bool {
	h := &g.rp
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.point == nil || h.point.ID != id {
		return false
	}
	if err := h.saveLocked(nil); err != nil {
		g.log.Error("restore point: its file could not be removed", "path", h.path, "err", err)
	}
	h.point, h.offered, h.loaded = nil, false, false
	g.publishRestoreLocked()
	g.armRestoreLocked()
	return true
}

// snapshotEQ is the active variant and its EQ as a snapshot shows them. known is false when the snapshot cannot
// vouch for them (no profile named yet, bands that could not be read).
func (g *Gateway) snapshotEQ(s Snapshot) (v VariantEQ, known bool) {
	v = VariantEQ{Profile: s.Profile, Bypassed: s.Bypassed, EQOff: s.PEQOff, Bands: nonNil(s.PEQ)}
	if s.PEQOff {
		st := g.eq.stash(v.variant())
		if st == nil {
			return v, false
		}
		v.Bands = nonNil(slices.Clone(st.Bands))
	}
	return v, s.Profile != "" && !s.PEQStale
}

// restoreMatches reports whether the snapshot shows the unit holding all the point says.
func (g *Gateway) restoreMatches(p *restorePoint, s Snapshot) bool {
	if len(p.Others) > 0 {
		return false // another variant still holds an EQ of the run's; only selecting it would show otherwise
	}
	cur, known := g.snapshotEQ(s)
	return known && cur.same(p.VariantEQ)
}

func (g *Gateway) restoreBrief(s Snapshot) *RestorePointBrief {
	if s.rp == nil {
		return nil
	}
	return &RestorePointBrief{ID: s.rp.ID, Reason: s.rp.Reason, Run: s.rp.Run, At: s.rp.At, Matches: g.restoreMatches(s.rp, s), Live: s.rpLive, Disturbed: s.rp.Disturbed}
}

func (g *Gateway) restoreView(p *restorePoint) *restorePointView {
	s := g.Snapshot()
	v := &restorePointView{restorePoint: p, Matches: g.restoreMatches(p, s), Live: s.rp == p && s.rpLive}
	if len(p.Bands) > 0 {
		for _, set := range g.eq.list() { // sorted by name
			if unitSameBands(set.Bands, p.Bands) {
				v.EQSet = set.Name
				break
			}
		}
	}
	return v
}

func (p *restorePoint) String() string {
	run := ""
	if p.Run != "" {
		run = " of run " + p.Run
	}
	return fmt.Sprintf("restore point %s%s (%s, taken %s)", p.ID, run, p.Reason, p.At.Format("15:04:05"))
}

// errEQOffBands: the gateway holds a variant's EQ as off (its bands kept aside, the unit's own EQ emptied), and the
// unit has bands all the same. The gateway did not write them.
var errEQOffBands = errors.New("the unit holds EQ bands although its EQ is off here: they were written from elsewhere (the vendor's app); turn the EQ on or off again to settle which bands count")

// unitEQLocked reads the active variant and its EQ from the unit: its bands, or the ones kept aside while it is off.
// Callers hold peqMu. The snapshot's bands follow the read.
func (g *Gateway) unitEQLocked(ctx context.Context, c *unit.Client) (VariantEQ, error) {
	v, err := g.activeVariant(ctx, c)
	if err != nil {
		return VariantEQ{}, err
	}
	return g.variantEQLocked(ctx, c, v)
}

// variantEQLocked is the EQ of v, which the caller knows to be the active variant. Callers hold peqMu. The unit's
// bands are read whatever the gateway's own notes say: with the EQ off (bands kept aside) the unit must hold none,
// and one that does answers errEQOffBands with what the notes say.
func (g *Gateway) variantEQLocked(ctx context.Context, c *unit.Client, v peqVariant) (VariantEQ, error) {
	out := VariantEQ{Profile: v.Profile, Bypassed: v.Bypassed}
	bands, err := c.PEQ(ctx)
	if err != nil {
		g.peqUnread()
		return out, fmt.Errorf("the unit's EQ could not be read: %w", err)
	}
	g.update(func(s *Snapshot) bool { s.PEQ, s.PEQStale = bands, false; return true })
	if st := g.eq.stash(v); st != nil {
		out.EQOff, out.Bands = true, nonNil(slices.Clone(st.Bands))
		if len(bands) > 0 {
			return out, fmt.Errorf("%w (%d on %s)", errEQOffBands, len(bands), v)
		}
		return out, nil
	}
	out.Bands = nonNil(slices.Clone(bands))
	return out, nil
}

// ---- the run's own writes -------------------------------------------------------------------------------------------

// restoreRuns marks the requests of the run that holds the restore point, by their X-Odx-Run header: they keep the
// point alive, and so do measurement requests from anyone (a sweep, a recording, a validation). Around each of the
// run's own writes: before it, the unit is checked against what the run last left (runDisturbed: somebody else's
// change is noted, and the write still happens, since it may be the run's clean-up); an EQ write to another variant
// has that variant recorded first (recordOtherVariant); after it, what the unit then holds becomes what the run
// last left (noteRunState).
func (g *Gateway) restoreRuns(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := g.rp.pending()
		if p == nil {
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/restore-point") { // its own handlers say what they mean for the point
			next.ServeHTTP(w, r)
			return
		}
		mine := p.Run != "" && r.Header.Get(restoreRunHeader) == p.Run
		if mine || isMeasuring(r) {
			// The run's own request lifts an offer (the run is back); somebody's sweep only keeps the watchdog waiting.
			g.touchRestore(mine)
			defer g.touchRestore(mine) // a sweep is one long request
		}
		if !mine || r.Method == http.MethodGet || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		g.runDisturbed(p.ID)
		g.rp.beginRunWrite()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r.WithContext(context.WithValue(r.Context(), restoreRunKey{}, p.Run)))
		if sw.status != 0 && sw.status != http.StatusGatewayTimeout {
			g.noteRunState(p.ID)
			g.rp.endRunWrite()
			return
		}
		// Nothing was answered, or "the unit has not answered yet": a profile operation goes on after its request
		// (profileOpWithin), and what the run left is only on the unit once it is over.
		go func() {
			defer g.rp.endRunWrite()
			g.awaitProfileIdle(operationGrace + time.Minute)
			g.noteRunState(p.ID)
		}()
	})
}

// statusWriter notes the status a handler answered with (0: nothing was written).
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// awaitProfileIdle returns once no profile operation holds the unit, or after limit.
func (g *Gateway) awaitProfileIdle(limit time.Duration) {
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if g.profileBusy.TryLock() {
			g.profileBusy.Unlock()
			return
		}
	}
}

// isMeasuring reports a request that only a measurement in progress makes.
func isMeasuring(r *http.Request) bool {
	switch r.URL.Path {
	case "/api/measure/sweep", "/api/measure/recording", "/api/measure/auto", "/api/validate/now":
		return r.Method == http.MethodPost
	}
	return false // GET /api/validate only reads a report
}

// noteRunState takes stock for the run that holds point id, after one of the run's own writes: what the unit holds
// now (read from the unit, not a snapshot that may lag a profile switch) is "what the run last left". Nothing else
// moves that note: not a touch, not anybody else's request. A unit that cannot be read leaves it unknown, and the
// watchdog then never acts by itself.
func (g *Gateway) noteRunState(id string) {
	c := g.unitClient()
	g.peqMu.Lock()
	defer g.peqMu.Unlock()
	p := g.rp.pending()
	if p == nil || p.ID != id {
		return
	}
	var cur VariantEQ
	err := errOffline
	if c != nil {
		ctx, cancel := context.WithTimeout(context.Background(), g.cfg.CallTimeout)
		cur, err = g.unitEQLocked(ctx, c)
		cancel()
	}
	if err == nil && !p.RanUnknown && cur.same(p.left()) {
		return // nothing new to write down
	}
	if _, serr := g.mutateRestore(id, func(p *restorePoint) {
		if err != nil {
			p.RanUnknown = true
			return
		}
		p.Ran, p.RanUnknown = &cur, false
	}); serr != nil {
		g.log.Error("restore point: what the run last left could not be recorded; the gateway will not put it back by itself", "id", id, "err", serr)
		g.offerRestore(id) // the watchdog leaves an offered point alone
	}
}

// left is what the run last left on the unit: after its last own write, or, before its first, what the point says.
func (p *restorePoint) left() VariantEQ {
	if p.Ran != nil {
		return *p.Ran
	}
	return p.VariantEQ
}

// whose says whose state cur (the unit, just read; err from that read) is, for a point whose run has no write under
// way: errRestoreDisturbed when the unit holds something the run did not leave (somebody else changed it), nil when
// it holds what the run left or that cannot be told (the unit unreadable, or what the run left unknown).
func (p *restorePoint) whose(cur VariantEQ, err error) error {
	switch {
	case p.Disturbed, errors.Is(err, errEQOffBands):
		return errRestoreDisturbed
	case err != nil, p.RanUnknown, cur.same(p.left()):
		return nil
	}
	return errRestoreDisturbed
}

// runDisturbed checks the unit against what the run that holds point id last left, whenever the run is heard from
// (a touch, before each of its own writes), and reports whether the point is disturbed: the unit holds something
// else, so somebody else changed it. The point is then marked for good. Nothing is concluded while one of the run's
// own writes is under way, when the unit cannot be read, or when what the run left is not known.
func (g *Gateway) runDisturbed(id string) bool {
	c := g.unitClient()
	g.peqMu.Lock()
	defer g.peqMu.Unlock()
	p := g.rp.pending()
	if p == nil || p.ID != id {
		return false
	}
	if p.Disturbed {
		return true
	}
	if c == nil || g.rp.runWriting() {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), g.cfg.CallTimeout)
	defer cancel()
	cur, err := g.unitEQLocked(ctx, c)
	if p.whose(cur, err) == nil {
		return false
	}
	g.disturbRestore(id, foundText(cur, err))
	return true
}

func foundText(cur VariantEQ, err error) string {
	if err != nil {
		return err.Error()
	}
	return cur.variant().String() + " with " + cur.eqText()
}

// recordOtherVariant runs before an EQ write lands on variant v (callers hold peqMu). When the write is the restore
// point's run's own and v is not a variant the point already holds, v's EQ as it is now is added to the point, on
// disk, before anything changes: the unit keeps EQ per variant, so putting back the profile alone would leave this
// one with the run's bands. A write that cannot be recorded is refused; so is one to a variant the unit cannot name.
func (g *Gateway) recordOtherVariant(ctx context.Context, c *unit.Client, v peqVariant, known bool) error {
	run, _ := ctx.Value(restoreRunKey{}).(string)
	p := g.rp.pending()
	if run == "" || p == nil || p.Run != run {
		return nil
	}
	if !known {
		return fmt.Errorf("%w: the unit did not say which profile is active, so this run's EQ write could not be put back afterwards", errConflict)
	}
	if v == p.variant() || slices.ContainsFunc(p.Others, func(o VariantEQ) bool { return o.variant() == v }) {
		return nil
	}
	was, err := g.variantEQLocked(ctx, c, v)
	if err != nil {
		return fmt.Errorf("the EQ of %s could not be recorded before this run's write, so it could not be put back afterwards: %w", v, err)
	}
	if _, err := g.mutateRestore(p.ID, func(p *restorePoint) { p.Others = append(p.Others, was) }); err != nil {
		return fmt.Errorf("the EQ of %s could not be recorded before this run's write: %w", v, err)
	}
	return nil
}

// ---- putting it back ------------------------------------------------------------------------------------------------

// restoreSteps puts back everything the point holds: each other variant the run changed (the one playing first),
// then the variant from before, each selected if it is not active and given its EQ if it does not have it. Every
// step is verified against the unit; a failed one is reported and the rest still happen, except that a variant that
// could not be selected never has its bands written (they would land on whatever is active). A variant that is back
// leaves the point. When a step failed and the unit is not on the variant from before, it is not left on a variant
// the restore only passed through (leftAfterFailure), and the last step says where it is. Callers hold profileBusy
// and peqMu.
func (g *Gateway) restoreSteps(ctx context.Context, c *unit.Client, p *restorePoint) []RestoreStep {
	var steps []RestoreStep
	add := func(what string, err error) {
		st := RestoreStep{What: what, OK: err == nil}
		if err != nil {
			st.Error = err.Error()
		}
		steps = append(steps, st)
	}
	cur, err := g.activeVariant(ctx, c)
	if err != nil {
		add("reading the unit", err)
		return steps
	}
	began := cur
	others := slices.Clone(p.Others)
	slices.SortStableFunc(others, func(a, b VariantEQ) int { // the one playing first: no switch needed for it
		switch {
		case a.variant() == cur && b.variant() != cur:
			return -1
		case b.variant() == cur && a.variant() != cur:
			return 1
		}
		return 0
	})
	for i, t := range append(others, p.VariantEQ) {
		v := t.variant()
		if cur != v {
			err := g.requireProfile(v.Profile, v.Bypassed)
			if err == nil {
				err = g.switchVariant(ctx, c, v)
			}
			add("profile "+v.String(), err)
			if err != nil {
				continue
			}
			cur = v
		}
		what, wrote, err := g.putVariantEQLocked(ctx, c, t)
		if wrote || err != nil {
			add(what+" on "+v.String(), err)
		}
		if err == nil && i < len(others) {
			if _, serr := g.mutateRestore(p.ID, func(p *restorePoint) {
				p.Others = slices.DeleteFunc(p.Others, func(o VariantEQ) bool { return o.variant() == v })
			}); serr != nil {
				g.log.Error("restore point: a variant that is back could not be struck from the file", "variant", v.String(), "err", serr)
			}
		}
	}
	if slices.ContainsFunc(steps, func(st RestoreStep) bool { return !st.OK }) {
		g.leftAfterFailure(ctx, c, began, p.variant(), add)
	}
	return steps
}

// leftAfterFailure runs when a restore had a failed step. If the unit is on the variant from before (target), what
// failed is named already and nothing more is done. Otherwise the unit must not stay on a variant the restore merely
// passed through, one the listener was never on: it goes back to the variant that played when the restore began.
// The bypass is never left on unless the point's own variant is bypassed: where that would happen (the restore
// began on a bypass the run had turned on), the variant from before is tried once more, then the unbypassed version
// of the profile that plays. The last step says where the unit is, in the unit's word. Callers hold profileBusy and
// peqMu.
func (g *Gateway) leftAfterFailure(ctx context.Context, c *unit.Client, began, target peqVariant, add func(what string, err error)) {
	now, err := g.activeVariant(ctx, c)
	if err != nil {
		add("reading where the unit is left", err)
		return
	}
	if now == target {
		return
	}
	try := func(v peqVariant, why string) {
		if v == now {
			return
		}
		err := g.requireProfile(v.Profile, v.Bypassed)
		if err == nil {
			err = g.switchVariant(ctx, c, v)
		}
		add("profile "+v.String()+" "+why, err)
		if cur, rerr := g.activeVariant(ctx, c); rerr == nil {
			now = cur // the unit's word, whatever the switch answered
		} else if err == nil {
			now = v
		}
	}
	unwanted := func() bool { return now.Bypassed && !target.Bypassed }
	if !(began.Bypassed && !target.Bypassed) {
		try(began, "again, where the restore began")
	}
	if unwanted() {
		try(target, "once more, so that the bypass is not left on")
	}
	if unwanted() {
		try(peqVariant{Profile: now.Profile}, "so that the bypass is not left on")
	}
	if now == target {
		return
	}
	why := "the profile from before (" + target.String() + ") could not be selected"
	switch {
	case unwanted():
		why += ", and neither could a version with the correction on"
	case now == began:
		why += "; this is what played when the restore began"
	}
	add("the unit is left on "+now.String(), errors.New(why))
}

// putVariantEQLocked gives the active variant (the caller made sure it is t's) the EQ t says, unless it has it:
// the bands on, or off with the bands kept aside. wrote is false when nothing had to change. Callers hold peqMu.
func (g *Gateway) putVariantEQLocked(ctx context.Context, c *unit.Client, t VariantEQ) (what string, wrote bool, err error) {
	v, what := t.variant(), t.eqText()
	// The unit's word, now: a selection that timed out may have landed late, and these bands are this variant's only.
	if cur, err := g.activeVariant(ctx, c); err != nil {
		return what, false, err
	} else if cur != v {
		return what, false, fmt.Errorf("the unit plays %s, not %s: nothing was written", cur, v)
	}
	st := g.eq.stash(v)
	have, err := c.PEQ(ctx)
	if err != nil {
		g.peqUnread()
		return what, false, fmt.Errorf("the unit's EQ could not be read: %w", err)
	}
	if t.EQOff {
		if st != nil && unitSameBands(st.Bands, t.Bands) && len(have) == 0 {
			return what, false, nil
		}
		// As "off" leaves it: the bands kept aside first (if the gateway stops after clearing the unit they are on
		// disk already), then the unit's EQ emptied. If the unit refuses, what was kept aside before stands.
		if err := g.setStash(v, &peqStash{peqVariant: v, Bands: nonNil(slices.Clone(t.Bands))}); err != nil {
			return what, true, err
		}
		if len(have) > 0 {
			if err := c.SetPEQ(ctx, []unit.Band{}); err != nil {
				return what, true, errors.Join(err, g.setStash(v, st))
			}
		}
		if err := g.readBackPEQ(ctx, c); err != nil {
			return what, true, err
		}
		if n := len(g.Snapshot().PEQ); n != 0 {
			return what, true, fmt.Errorf("the unit still holds %d bands after its EQ was cleared", n)
		}
		return what, true, nil
	}
	if st == nil && unitSameBands(have, t.Bands) {
		return what, false, nil
	}
	if err := g.writeVariantLocked(ctx, c, v, true, t.Bands); err != nil {
		return what, true, err
	}
	if got := g.Snapshot().PEQ; !unitSameBands(got, t.Bands) {
		return what, true, fmt.Errorf("the unit holds other bands (%d) than the ones written", len(got))
	}
	return what, true, nil
}

var errRestoreBusy = fmt.Errorf("%w: another profile operation is still running on the unit; try again when it finishes", errConflict)

// restoreNow puts the pending point id back and settles it: all back, the point is cleared and the undo step
// dropped (it holds a state the run passed through); otherwise the point stays, offered at once, for another try.
// decide, when given, is asked with the unit's state read under the locks (and the error of that read) and may call
// the restore off (the watchdog's rule, the rule for a run's own end). A profile operation that holds the unit is waited for up to wait (the run's own last switch may
// still be on its way as its page closes and sends this); after that it returns errRestoreBusy.
func (g *Gateway) restoreNow(ctx context.Context, c *unit.Client, id string, wait time.Duration, decide func(p *restorePoint, cur VariantEQ, readErr error) error) (*restoreResult, error) {
	for deadline := time.Now().Add(wait); !g.profileBusy.TryLock(); {
		if !time.Now().Before(deadline) {
			return nil, errRestoreBusy
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	defer g.profileBusy.Unlock()
	g.peqMu.Lock()
	defer g.peqMu.Unlock()
	p := g.rp.pending()
	if p == nil || p.ID != id {
		return &restoreResult{Steps: []RestoreStep{}}, nil // put back or released while this waited
	}
	if decide != nil {
		cur, err := g.unitEQLocked(ctx, c)
		if err := decide(p, cur, err); err != nil {
			return nil, err
		}
	}
	steps := g.restoreSteps(ctx, c, p)
	res := &restoreResult{Restored: true, Steps: steps}
	if res.Steps == nil {
		res.Steps = []RestoreStep{}
	}
	for _, st := range steps {
		res.Restored = res.Restored && st.OK
	}
	if res.Restored {
		g.clearRestore(id)
		g.dropUndo()
		return res, nil
	}
	g.offerRestore(id)
	if left := g.rp.pending(); left != nil && left.ID == id {
		res.Pending, res.Point = true, g.restoreView(left)
	}
	return res, nil
}

// errRestoreLeft is the watchdog's "not mine to put back": the point is offered. errRestoreDisturbed says more: the
// unit holds something the run did not leave, and the point is marked so for good.
var (
	errRestoreLeft      = errors.New("left as it is")
	errRestoreDisturbed = errors.New("somebody else changed the unit")
)

// restoreIdle is the watchdog: it runs when a pending point's run has not been heard from for the idle limit
// (Config.RestoreIdle, 3 minutes by default; negative: the watchdog never puts anything back, the point is only ever
// offered. "Heard from" is a touch, any request carrying the run's id, a sweep, recording or validation request from
// anyone, or a sweep or test-signal playback found running, which also counts from then on).
//
// It acts behind the listener's back, so the rule is: in doubt, do not put anything back; offer the point, and the
// banner asks. In full:
//
//  1. Never for a point that is offered already (a restore failed, the watchdog declined before: one attempt), that
//     is disturbed, or that was found at startup (loadRestorePoint).
//  2. Never during a comparison (blind, ABX or open: its switches own the unit), nor while a sweep or a test-signal
//     playback runs (that is the run at work), nor while one of the run's own writes or another profile operation is
//     under way, nor while the unit is away or cannot be read: it looks again shortly.
//  3. Not when time is in doubt. A point taken more than the age limit ago (DefaultRestoreMaxAge, 30 minutes) is
//     offered. So is one whose timer fired much later than it was set for (restoreJumpSlack): the machine slept or
//     its clock was set, the silence was not the run's three minutes, and nobody knows what happened meanwhile.
//  4. The unit is read: the profile variant, and its bands, also when the gateway holds its EQ as off (bands the
//     gateway kept aside, and a unit that has bands all the same, is a unit somebody else wrote to). If it holds
//     what the run last left (what the unit held, read from it, after the last of the run's OWN writes; when the
//     run wrote nothing, what the point says), nobody else has touched it: the point is put back, exactly as
//     POST /api/restore-point/restore would, and the log says so. A unit that already holds all the point says has
//     the point cleared the same way.
//  5. Anything else on the unit was put there by somebody else (another page, the remote, the vendor's app): the
//     gateway does NOT put the point back. The point is marked disturbed, on disk, and stays so: offered, and every
//     page's banner asks. When what the run last left is not known (a write whose result could not be read), the
//     point is offered too.
//  6. One automatic attempt: if it fails the point stays, offered, and is not tried again until the run is heard
//     from or someone asks.
func (g *Gateway) restoreIdle() {
	if g.auditioning() { // the unit's bypass is the audition's: look again once it has ended
		time.AfterFunc(time.Second, g.restoreIdle)
		return
	}
	h := &g.rp
	h.mu.Lock()
	p, limit := h.point, g.restoreIdleLimit()
	if p == nil || limit == 0 || h.offered || h.loaded || h.stopped {
		h.mu.Unlock()
		return
	}
	now := h.clock()
	silent := now.Sub(h.seen)
	if silent < limit { // heard from while this waited
		g.armRestoreLocked()
		h.mu.Unlock()
		return
	}
	late := now.Sub(h.armedAt) - h.armedFor // how much later than set this timer fired
	age, maxAge := now.Sub(p.At), h.maxAgeLocked()
	h.mu.Unlock()
	switch {
	case p.Disturbed:
		g.offerRestore(p.ID)
		return
	case late > restoreJumpSlack:
		g.log.Warn("restore point: the run went silent, but this machine was asleep or its clock was set meanwhile, so nothing is put back; the pages offer it",
			"id", p.ID, "run", p.Run, "reason", p.Reason, "silent", silent.Round(time.Second), "timerLate", late.Round(time.Second))
		g.offerRestore(p.ID)
		return
	case maxAge > 0 && age > maxAge:
		g.log.Warn("restore point: the run went silent, but the point was taken more than "+maxAge.String()+" ago, so nothing is put back; the pages offer it",
			"id", p.ID, "run", p.Run, "reason", p.Reason, "age", age.Round(time.Second))
		g.offerRestore(p.ID)
		return
	}
	if g.measuringNow() {
		g.touchRestore(false) // a sweep is the run at work
		return
	}
	s := g.Snapshot()
	c := g.unitClient()
	if s.Blind || s.Compare != nil || c == nil || h.runWriting() {
		g.retryRestoreIdle()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*g.cfg.CallTimeout)
	defer cancel()
	var found string
	res, err := g.restoreNow(ctx, c, p.ID, 0, func(p *restorePoint, cur VariantEQ, readErr error) error {
		// Checked again under the locks: a comparison started, or the run spoke, while this waited for them.
		if s := g.Snapshot(); s.Blind || s.Compare != nil {
			return errRestoreBusy
		}
		h.mu.Lock()
		spoke := h.point == nil || h.point.ID != p.ID || h.clock().Sub(h.seen) < limit || h.writing > 0
		h.mu.Unlock()
		if spoke {
			return errRestoreBusy
		}
		found = foundText(cur, readErr)
		switch {
		case p.Disturbed, errors.Is(readErr, errEQOffBands):
			return errRestoreDisturbed
		case readErr != nil:
			return readErr
		case !p.RanUnknown && cur.same(p.left()):
			return nil
		case len(p.Others) == 0 && cur.same(p.VariantEQ):
			return nil // all of it is back already: only the point is left to clear
		case p.RanUnknown:
			return errRestoreLeft
		}
		return errRestoreDisturbed
	})
	switch {
	case errors.Is(err, errRestoreBusy):
		g.retryRestoreIdle()
	case errors.Is(err, errRestoreDisturbed):
		g.disturbRestore(p.ID, found)
	case errors.Is(err, errRestoreLeft):
		g.log.Warn("restore point: the run went silent, and what it last wrote is not known, so nothing is put back; the pages offer it",
			"id", p.ID, "run", p.Run, "reason", p.Reason, "silent", silent.Round(time.Second))
		g.offerRestore(p.ID)
	case err != nil:
		g.log.Warn("restore point: the unit could not be read; looking again", "id", p.ID, "err", err)
		g.retryRestoreIdle()
	case res.Restored:
		g.log.Info("restore point: the run went silent, so what the unit had was put back", "id", p.ID, "run", p.Run, "reason", p.Reason,
			"silent", silent.Round(time.Second), "steps", stepsText(res.Steps))
	case !res.Pending:
		// put back or released by someone while this waited
	default:
		g.log.Error("restore point: the run went silent, and not all of what the unit had could be put back; the point is kept and the pages offer it",
			"id", p.ID, "run", p.Run, "steps", stepsText(res.Steps))
	}
}

func stepsText(steps []RestoreStep) string {
	if len(steps) == 0 {
		return "nothing to write"
	}
	parts := make([]string, len(steps))
	for i, st := range steps {
		parts[i] = st.What
		if !st.OK {
			parts[i] += " FAILED: " + st.Error
		}
	}
	return strings.Join(parts, "; ")
}

// measuringNow reports a sweep the unit plays, or a test signal or automatic measurement through the streamer.
func (g *Gateway) measuringNow() bool {
	g.measure.mu.Lock()
	sweeping := g.measure.cancel != nil
	g.measure.mu.Unlock()
	if sweeping {
		return true
	}
	a := g.Snapshot().Activity
	return a != nil && a.Kind != "live"
}

// ---- HTTP -----------------------------------------------------------------------------------------------------------

func (g *Gateway) restoreRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/restore-point", g.notBlind(g.getRestorePoint))
	mux.HandleFunc("POST /api/restore-point", g.notBlind(g.notAuditioning(g.postRestorePoint)))
	mux.HandleFunc("POST /api/restore-point/restore", g.notBlind(g.notAuditioning(g.postRestorePointRestore)))
	mux.HandleFunc("POST /api/restore-point/release", g.postRestorePointRelease)
	mux.HandleFunc("POST /api/restore-point/touch", g.postRestorePointTouch)
}

// getRestorePoint answers the pending point, or null. Refused during a blind test: it names a profile and an EQ.
func (g *Gateway) getRestorePoint(w http.ResponseWriter, r *http.Request) {
	p := g.rp.pending()
	if p == nil {
		writeJSON(w, http.StatusOK, nil)
		return
	}
	writeJSON(w, http.StatusOK, g.restoreView(p))
}

// postRestorePoint takes a restore point: {"reason": "auto"|"validate"|"speaker", "run"?: id} → the point. The unit
// is read here and now (the active variant from the unit; its bands from the unit, or the ones kept aside while its
// EQ is off), and the point is on disk before the answer. 409 when one is pending (naming it; the same run gets its
// own back), when the unit is away or its EQ cannot be read (or holds bands behind an EQ the gateway has as off),
// and during a blind test.
func (g *Gateway) postRestorePoint(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
		Run    string `json:"run"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if !slices.Contains(restoreReasons, req.Reason) {
		fail(w, fmt.Errorf("%w: reason must be one of %s", errBadRequest, strings.Join(restoreReasons, ", ")))
		return
	}
	if req.Run != "" && !restoreRunFormat.MatchString(req.Run) {
		fail(w, fmt.Errorf("%w: run must be a run id (lower-case letters, digits and dashes, at most 64)", errBadRequest))
		return
	}
	if err := g.rp.loadErr; err != nil {
		fail(w, err)
		return
	}
	g.peqMu.Lock() // no EQ write between the read and the record, and one point at a time
	defer g.peqMu.Unlock()
	if p := g.rp.pending(); p != nil {
		if req.Run != "" && p.Run == req.Run {
			g.touchRestore(true)
			writeJSON(w, http.StatusOK, g.restoreView(p))
			return
		}
		fail(w, fmt.Errorf("%w: %s is pending: put it back (POST /api/restore-point/restore) or release it first", errConflict, p))
		return
	}
	c := g.unitClient()
	if c == nil {
		fail(w, fmt.Errorf("%w: the unit is not connected, so what it has cannot be recorded", errConflict))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), g.cfg.CallTimeout)
	defer cancel()
	was, err := g.unitEQLocked(ctx, c)
	if err != nil {
		fail(w, fmt.Errorf("%w: what the unit has cannot be recorded, so it could not be put back afterwards: %v", errConflict, err))
		return
	}
	p := &restorePoint{ID: newCompareID(), At: g.rp.wall(), Reason: req.Reason, Run: req.Run, VariantEQ: was}
	if err := g.setRestore(p); err != nil {
		fail(w, err)
		return
	}
	g.log.Info("restore point: taken", "id", p.ID, "run", p.Run, "reason", p.Reason, "profile", p.variant().String(), "eq", p.eqText())
	writeJSON(w, http.StatusOK, g.restoreView(p))
}

// postRestorePointRestore puts the pending point back: {"id"?: the point meant, "run"?: the run that asks} →
// {"restored", "pending", "steps": [{"what", "ok", "error"?}], "restorePoint"? (what is left), "disturbed"?}. With
// nothing pending it answers restored false, pending false and writes nothing; 409 when id names another point than
// the pending one. The work does not stop when the request goes away: a page sends this as it closes.
//
// With "run" naming the point's own run, this is the run's end (Stop, a failure, its page going away), which nobody
// asked for by hand: like the watchdog it does not put the point back over somebody else's choice. The unit is
// read first, and if it holds something the run did not leave, nothing is written: the point is marked disturbed
// and the answer is restored false, pending true, disturbed true, with one failed step that says so. Without
// "run" a person asks (the banner, the CLI), and the point is put back whatever plays.
func (g *Gateway) postRestorePointRestore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID  string `json:"id"`
		Run string `json:"run"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	p := g.rp.pending()
	if p == nil {
		writeJSON(w, http.StatusOK, &restoreResult{Steps: []RestoreStep{}})
		return
	}
	if req.ID != "" && req.ID != p.ID {
		fail(w, fmt.Errorf("%w: restore point %s is not pending; %s is", errConflict, req.ID, p))
		return
	}
	c := g.unitClient()
	if c == nil {
		fail(w, errOffline)
		return
	}
	type outcome struct {
		res *restoreResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 6*g.cfg.CallTimeout)
		defer cancel()
		var decide func(p *restorePoint, cur VariantEQ, readErr error) error
		var found string
		if req.Run != "" && req.Run == p.Run {
			decide = func(p *restorePoint, cur VariantEQ, readErr error) error {
				found = foundText(cur, readErr)
				if !p.Disturbed && (g.rp.runWriting() || (len(p.Others) == 0 && readErr == nil && cur.same(p.VariantEQ))) {
					return nil // its last write is still being taken stock of; or all of it is back already
				}
				return p.whose(cur, readErr)
			}
		}
		res, err := g.restoreNow(ctx, c, p.ID, g.cfg.CallTimeout, decide)
		if errors.Is(err, errRestoreDisturbed) {
			g.disturbRestore(p.ID, found)
			res, err = &restoreResult{Disturbed: true, Steps: []RestoreStep{{What: "nothing was put back", Error: restoreDisturbedText}}}, nil
			if left := g.rp.pending(); left != nil && left.ID == p.ID {
				res.Pending, res.Point = true, g.restoreView(left)
			}
		} else if err == nil {
			g.log.Info("restore point: put back on request", "id", p.ID, "run", p.Run, "restored", res.Restored, "steps", stepsText(res.Steps))
		}
		done <- outcome{res, err}
	}()
	select {
	case o := <-done:
		if o.err != nil {
			fail(w, o.err)
			return
		}
		writeJSON(w, http.StatusOK, o.res)
	case <-r.Context().Done(): // the page is gone; the restore goes on
	}
}

// postRestorePointRelease clears the pending point without a write: {"id"?} → {"released": bool}. The listener keeps
// what plays. The undo step goes too: it holds a state the run passed through.
func (g *Gateway) postRestorePointRelease(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	p := g.rp.pending()
	if p == nil {
		writeJSON(w, http.StatusOK, map[string]bool{"released": false})
		return
	}
	if req.ID != "" && req.ID != p.ID {
		fail(w, fmt.Errorf("%w: restore point %s is not pending; %s is", errConflict, req.ID, p))
		return
	}
	released := g.clearRestore(p.ID)
	if released {
		g.dropUndo()
		g.log.Info("restore point: released, the unit keeps what plays", "id", p.ID, "run", p.Run)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"released": released})
}

// postRestorePointTouch says the run is alive: {"id"?} → {"id", "live": true}. 409 tells the run to stop: when that
// point is not pending (put back by the watchdog or from another page, or released), since a run must not go on
// measuring a unit that no longer plays what it set up; and when the point is disturbed. A touch VERIFIES: the unit
// is read and compared with what the run last left (its own writes only; a touch never moves that). A unit that
// holds something else was changed by somebody else, who is using it: the point is marked disturbed for good, the
// run is told so here, and nothing is put back by the gateway itself (the banner asks).
func (g *Gateway) postRestorePointTouch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	p := g.rp.pending()
	if p == nil || (req.ID != "" && req.ID != p.ID) {
		fail(w, fmt.Errorf("%w: this run's restore point is not pending any more: what the unit had was put back or released meanwhile (the run was not heard from for too long, or it was done from another page)", errConflict))
		return
	}
	if g.runDisturbed(p.ID) {
		fail(w, fmt.Errorf("%w: %s", errConflict, restoreDisturbedText))
		return
	}
	g.touchRestore(true)
	writeJSON(w, http.StatusOK, map[string]any{"id": p.ID, "live": true})
}
