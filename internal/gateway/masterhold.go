package gateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// masterHold keeps the DEQX's Master where it should be while the DEQX's own streamer starts playing the gateway's
// stream, and is what lets that stream's audio through. The streamer applies its stored volume to the unit as it
// begins (seen live 2026-11-11: 19 % ↔ −35 dB; it could as well be louder), a write the gateway's volume ceiling
// does not bound, and the unit can go on REPORTING the gateway's value while the hardware plays at the streamer's.
//
// So the wireless output is gated (streamer.WirelessConfig.OnPlayerJoin): every connection of the streamer hears
// silence until this hold RELEASES that connection, which it does only after vouching for Master. Whatever goes
// wrong, whatever sequence nobody thought of (reviews found such sequences in holds that merely watched from the
// side, 2026-11-14): no release, so silence, never music at a volume nobody vouched for.
//
// The rules, each with a test in masterhold_test.go:
//   - The target is the UNIT's Master, read when the hold begins, never the gateway's snapshot (Master pushes go
//     missing, and a stale louder value would be restored). Unreadable: the streamer is not started.
//   - Master is nudged half a dB down and back (only a change makes the unit apply the gateway's value when it is
//     reporting it already), never above the target, from the moment the streamer is told to play.
//   - A start while a hold runs (a skip to a track at another rate, the next session: the streamer is told again;
//     or the streamer connecting by itself) EXTENDS that hold: target and ownership are kept.
//   - When anyone else sets the volume through the gateway (the listener, a comparison, a playback), their value
//     becomes the target and the hold goes on at it. A hold's own write never replaces one of theirs. A request of
//     theirs that failed changes nothing: the hold keeps its target.
//   - A connection is released when its lead has run AND a nudge was written just before AND the unit then reads at
//     or below the target. It is released for itself only: if the streamer has reconnected meanwhile, the hold
//     goes on through the new connection's lead.
//   - Anything else (writes failing, the unit unreadable, Master still above the target, a streamer that never
//     connects) ends the hold without a release and asks the streamer to stop.
//   - After a hold that failed, the unit may hold the streamer's value: the next start takes the LOWER of what the
//     unit reads and the target that could not be restored (never a remembered value over a quieter unit), until
//     someone sets the volume.
//   - While it runs, the gateway shows and computes from the hold's target, not what the unit reports in those
//     seconds (the mask); as it ends, the gateway is told what Master then is (settle).
//   - When what it guards is over (gone), it ends at once and quietly.
//
// What it cannot see: a change made on the unit itself (its knob or remote) during the hold is taken for the
// streamer's push and put back. The hold lasts seconds.
type masterHold struct {
	every  time.Duration // between nudges
	margin time.Duration // the check comes this long before the lead ends
	limit  time.Duration // how long to wait for the streamer to connect, after it was last told, before giving up
	lead   time.Duration // a connection's silent start: it is not released before this has run

	read    func(ctx context.Context) (float64, error)              // the unit's own Master
	vol     func() (gen uint64, commanded float64, known bool)      // ordinary volume writes: how many, and what was last asked for
	write   func(ctx context.Context, gen uint64, db float64) error // errHoldOverridden once gen is no longer current
	player  func() (seq int, joined time.Time, connected bool)      // the streamer's connection to the stream
	release func(seq int)                                           // let that connection hear the audio
	stop    func(ctx context.Context, why string)                   // ask the streamer to stop
	logf    func(format string, args ...any)
	// note, when set, is told what the hold does and sees (its target, the unit found above it, each release), so a
	// live start leaves a record; while it is set the hold also reads the unit before each nudge, for that record.
	note func(format string, args ...any)
	// gone, when set, says that what the hold guards is over (the playback ended): the hold ends at once, quietly.
	gone func() bool
	// settle, when set, is told what Master is as the hold ends and its mask comes off: the target (or what whoever
	// set the volume last asked for) after a hold that vouched, the unit's own reading after one that could not.
	settle func(db float64)
	// mem, when set, is where the memory of a failed hold lives, so that holds made one after another (one per
	// playback) share it with the wireless output's.
	mem *holdMemory

	mu     sync.Mutex
	active bool
	target float64
	told   time.Time // when the streamer was last told to play (or the hold began)
	done   chan struct{}
	own    holdMemory // used when mem is nil

	// The mask, readable without h.mu (the gateway reads it under its own lock, which the hold's reads and writes
	// take in the other order).
	maskOn  atomic.Bool
	maskDB  atomic.Uint64 // math.Float64bits of the target
	maskGen atomic.Uint64 // the generation of volume writes the target stands for
}

// holdMemory is what a failed hold leaves for the next: the target it could not restore, and the generation of
// volume writes at that time (once anyone sets the volume, it is forgotten).
type holdMemory struct {
	mu     sync.Mutex
	failed bool
	at     uint64
	db     float64
}

func (m *holdMemory) set(failed bool, at uint64, db float64) {
	m.mu.Lock()
	m.failed, m.at, m.db = failed, at, db
	m.mu.Unlock()
}

// limitTo is db, or the remembered target when the last hold failed at this generation and db is above it: nobody
// has set the volume since, and the unit may hold the streamer's.
func (m *holdMemory) limitTo(gen uint64, db float64) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failed && m.at == gen && db > m.db {
		return m.db
	}
	return db
}

func (h *masterHold) memory() *holdMemory {
	if h.mem != nil {
		return h.mem
	}
	return &h.own
}

// setMask publishes the target while the hold runs; h.mu held.
func (h *masterHold) setMask(db float64, gen uint64, on bool) {
	h.maskDB.Store(math.Float64bits(db))
	h.maskGen.Store(gen)
	h.maskOn.Store(on)
}

// holdSlack is how far above the target the unit's reading may be and still count as the target (its 0.5 dB steps).
const holdSlack = 0.3

// start begins the hold, or extends the one running, and returns its target. Call it BEFORE the streamer is told to
// play, and when the streamer connects by itself. There is no way to call it off: a streamer that turns out not to
// have started never connects, and the hold ends by itself.
func (h *masterHold) start(ctx context.Context) (float64, error) { return h.begin(ctx, nil) }

// startAt begins the hold at a target read earlier: for a caller that had to read the unit before it told the
// streamer to play and starts the hold only once the streamer plays.
func (h *masterHold) startAt(db float64) { _, _ = h.begin(context.Background(), &db) }

func (h *masterHold) begin(ctx context.Context, known *float64) (float64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.active {
		h.told = time.Now()
		return h.target, nil
	}
	// The generation first, the unit after: someone setting the volume while the unit is being read is then seen
	// as "since", and their value taken, at the hold's first look.
	gen, _, _ := h.vol()
	var db float64
	if known != nil {
		db = *known
	} else {
		got, err := h.read(ctx)
		if err != nil {
			return 0, fmt.Errorf("the DEQX's volume could not be read, so the gateway could not hold it while the DEQX's streamer starts: %w", err)
		}
		db = got
	}
	db = h.memory().limitTo(gen, db)
	h.active, h.target, h.told, h.done = true, db, time.Now(), make(chan struct{})
	h.notef("volume hold: began at %.1f dB (the unit's own Master, limited by any failed hold)", db)
	h.setMask(db, gen, true)
	done := h.done
	go func() {
		defer close(done)
		h.run(context.Background(), db, gen)
	}()
	return db, nil
}

// masking is the hold's target while it runs, and the generation of volume writes it stands for: what the gateway
// shows and computes from as the volume, instead of whatever the unit reports during those seconds (the streamer's
// push, the hold's own half-dB dips), so that a volume step or a playback begun then starts from the listener's
// value. Once the generation has moved, someone else has set the volume and theirs is what counts, before the hold
// itself has looked. Lock-free.
func (h *masterHold) notef(format string, args ...any) {
	if h.note != nil {
		h.note(format, args...)
	}
}

func (h *masterHold) masking() (db float64, gen uint64, on bool) {
	if h == nil || !h.maskOn.Load() {
		return 0, 0, false
	}
	return math.Float64frombits(h.maskDB.Load()), h.maskGen.Load(), true
}

// wait blocks until the hold has ended.
func (h *masterHold) wait() {
	if h == nil {
		return
	}
	h.mu.Lock()
	done := h.done
	h.mu.Unlock()
	if done != nil {
		<-done
	}
}

func (h *masterHold) run(ctx context.Context, db float64, gen uint64) {
	// rebase takes someone else's volume as the target: they own the value, the hold still guards it.
	rebase := func() {
		g, commanded, known := h.vol()
		if g == gen {
			return
		}
		gen = g
		if known {
			db = commanded
		}
		h.mu.Lock()
		h.target = db
		h.setMask(db, gen, true)
		h.mu.Unlock()
	}
	// nudge writes the target by a step down and back, following anyone else's writes for up to patience.
	nudge := func(patience time.Duration) error {
		deadline := time.Now().Add(patience)
		for {
			rebase()
			err := h.write(ctx, gen, db-0.5)
			if err == nil {
				err = h.write(ctx, gen, db)
			}
			if !errors.Is(err, errHoldOverridden) || time.Now().After(deadline) {
				return err
			}
			time.Sleep(min(h.every/8, 50*time.Millisecond)) // their write is on its way: look again
		}
	}
	isGone := func() bool { return h.gone != nil && h.gone() }
	// end takes the mask off and says what Master is: after a hold that vouched, the target, or what whoever set
	// the volume since it last looked asked for; after one that could not, what the unit itself reads.
	end := func(failed bool) {
		rebase()
		h.mu.Lock()
		h.active = false
		h.setMask(db, gen, false)
		h.mu.Unlock()
		h.memory().set(failed, gen, db)
		if h.settle == nil {
			return
		}
		if !failed {
			h.settle(db)
		} else if got, err := h.read(ctx); err == nil {
			h.settle(got)
		}
	}
	fail := func(why string) {
		end(true)
		h.logf("streamer: %s: its connection is not released (it hears silence), and it is asked to stop", why)
		h.stop(ctx, why)
	}
	// pause sleeps for d, waking early when what the hold guards is gone.
	pause := func(d time.Duration) {
		for until := time.Now().Add(d); !isGone(); {
			left := time.Until(until)
			if left <= 0 {
				return
			}
			time.Sleep(min(left, 50*time.Millisecond))
		}
	}
	logged := false
	var lastConnected time.Time
	for {
		if isGone() {
			end(false) // nothing left to guard: no failure, nothing to stop
			return
		}
		if h.note != nil {
			if got, err := h.read(ctx); err == nil && got > db+holdSlack {
				h.notef("volume hold: the unit read %.1f dB, above the %.1f dB held: put back", got, db)
			}
		}
		if err := nudge(h.every); err != nil && !errors.Is(err, errHoldOverridden) && !logged {
			logged = true
			h.logf("streamer: holding the volume while the DEQX's streamer starts: %v", err)
		}
		h.mu.Lock()
		told := h.told
		h.mu.Unlock()
		seq, joined, connected := h.player()
		if connected {
			lastConnected = time.Now()
		}
		if !connected {
			// Counted from whichever is later: when the streamer was last told, or when it was last seen on the
			// stream (a restart drops its connection a moment before it is told again).
			if lastConnected.After(told) {
				told = lastConnected
			}
			if time.Since(told) > h.limit {
				fail(fmt.Sprintf("the DEQX's streamer did not fetch the stream within %s", h.limit.Round(time.Second)))
				return
			}
			pause(h.every)
			continue
		}
		if left := time.Until(joined.Add(h.lead)) - h.margin; left > 0 {
			pause(min(h.every, left))
			continue
		}
		if isGone() {
			end(false)
			return
		}
		// This connection's lead is about to end: vouch for Master, or it is not released. Vouching is a nudge
		// written now (so the unit has applied the gateway's value) and the unit then reading at or below it.
		why, vouched := "", 0.0
		for attempt := 0; attempt < 2; attempt++ {
			if err := nudge(2 * time.Second); err != nil {
				why = fmt.Sprintf("the DEQX's volume could not be set while its streamer started (%v)", err)
				continue
			}
			got, err := h.read(ctx)
			if err != nil {
				why = fmt.Sprintf("the DEQX's volume could not be read while its streamer started (%v)", err)
				continue
			}
			if got > db+holdSlack {
				why = fmt.Sprintf("the DEQX's volume went to %.1f dB as its streamer started and could not be put back to %.1f dB", got, db)
				continue
			}
			why = ""
			vouched = got
			break
		}
		if why != "" {
			fail(why)
			return
		}
		h.release(seq)
		h.notef("volume hold: released the streamer's connection %d, %s after it connected; the unit read %.1f dB (held %.1f dB)",
			seq, time.Since(joined).Round(10*time.Millisecond), vouched, db)
		// Released for itself only. If the streamer reconnected while this was being checked, that connection is
		// still shut: the hold goes on through its lead.
		if now, _, still := h.player(); !still || now == seq {
			// Done: this connection is released, or the streamer has gone (a connection it makes later is
			// called out to start, and gets a hold of its own).
			end(false)
			return
		}
	}
}
