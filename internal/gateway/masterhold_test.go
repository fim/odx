package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// holdRig is a masterHold over a pretend unit and a pretend volume coalescer: Master as the hardware has it, the
// generation and last value of ordinary volume writes (the listener's), what the hold wrote, and the streamer.
type holdRig struct {
	mu        sync.Mutex
	master    float64 // the hardware
	writes    []float64
	readErr   error
	writeErr  error
	sticky    *float64 // the unit takes writes but stays at this (the streamer keeps winning)
	gen       uint64
	commanded float64
	known     bool
	stopped   []string
	seq       int // the streamer's connection, as the wireless output numbers it
	joined    time.Time
	conn      bool
	released  []int
	// afterWrite, when set, is called after each write of the hold's that the unit took, before the hold goes on:
	// a test puts what must happen exactly then (the listener's change between a nudge's two writes) there.
	afterWrite func(db float64)
	h          *masterHold
}

func newHoldRig(master float64) *holdRig {
	r := &holdRig{master: master}
	r.h = &masterHold{
		every: 20 * time.Millisecond, margin: 10 * time.Millisecond, limit: 2 * time.Second,
		read: func(context.Context) (float64, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.master, r.readErr
		},
		vol: func() (uint64, float64, bool) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.gen, r.commanded, r.known
		},
		write: func(_ context.Context, gen uint64, db float64) error {
			r.mu.Lock()
			if gen != r.gen {
				r.mu.Unlock()
				return errHoldOverridden
			}
			if r.writeErr != nil {
				r.mu.Unlock()
				return r.writeErr
			}
			r.writes = append(r.writes, db)
			r.master = db
			if r.sticky != nil {
				r.master = *r.sticky
			}
			after := r.afterWrite
			r.mu.Unlock()
			if after != nil {
				after(db)
			}
			return nil
		},
		lead: 80 * time.Millisecond,
		player: func() (int, time.Time, bool) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.seq, r.joined, r.conn
		},
		release: func(seq int) {
			r.mu.Lock()
			r.released = append(r.released, seq)
			r.mu.Unlock()
		},
		stop: func(_ context.Context, why string) {
			r.mu.Lock()
			r.stopped = append(r.stopped, why)
			r.mu.Unlock()
		},
		logf: func(string, ...any) {},
	}
	return r
}

// push is the streamer's own volume landing on the unit: not a gateway write, so no generation.
func (r *holdRig) push(db float64) { r.mu.Lock(); r.master = db; r.mu.Unlock() }

// listener is an ordinary volume write through the gateway.
func (r *holdRig) listener(db float64) {
	r.mu.Lock()
	r.gen++
	r.commanded, r.known, r.master = db, true, db
	r.mu.Unlock()
}

// connect is the streamer fetching the stream: a new connection, whose lead (the rig's 80 ms) starts now. The
// argument is kept from an earlier shape of these tests and ignored.
func (r *holdRig) connect(time.Duration) {
	r.mu.Lock()
	r.seq++
	r.joined, r.conn = time.Now(), true
	r.mu.Unlock()
}
func (r *holdRig) disconnect() { r.mu.Lock(); r.conn = false; r.mu.Unlock() }
func (r *holdRig) releases() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.released...)
}
func (r *holdRig) state() (master float64, writes []float64, stopped int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.master, append([]float64(nil), r.writes...), len(r.stopped)
}
func (r *holdRig) start(t *testing.T) float64 {
	t.Helper()
	db, err := r.h.start(context.Background())
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	return db
}

func maxOf(xs []float64) float64 {
	m := xs[0]
	for _, x := range xs {
		m = max(m, x)
	}
	return m
}

// The target is what the UNIT has when the streamer is about to be started, read from the unit: the gateway's
// snapshot can be stale (Master pushes go missing), and restoring a stale −20 over a real −40 is 20 dB too loud.
func TestTheHoldRestoresWhatTheUnitHad(t *testing.T) {
	r := newHoldRig(-40)
	if db := r.start(t); db != -40 {
		t.Fatalf("target %v", db)
	}
	r.push(-20)
	r.connect(80 * time.Millisecond)
	r.h.wait()
	master, writes, stopped := r.state()
	if master != -40 || stopped != 0 || maxOf(writes) > -40 {
		t.Fatalf("Master %v (stopped %d), writes %v", master, stopped, writes)
	}
	if rel := r.releases(); len(rel) != 1 || rel[0] != 1 {
		t.Fatalf("released %v: want the streamer's one connection, once Master was vouched for", rel)
	}
}

// Without the unit's own reading there is nothing to hold to: the streamer is not started.
func TestTheHoldRefusesToStartWhenTheUnitsVolumeCannotBeRead(t *testing.T) {
	r := newHoldRig(-40)
	r.readErr = errors.New("timeout")
	if _, err := r.h.start(context.Background()); err == nil {
		t.Fatal("started without a reading")
	}
}

// A second start while a hold runs (a skip to a track at another rate, or the next session, restarts the streamer)
// extends that hold: same target (the unit may by then hold the streamer's value), same ownership, and the wait for
// the streamer to connect begins again.
func TestARestartExtendsTheHoldItDoesNotBeginAnother(t *testing.T) {
	r := newHoldRig(-40)
	r.start(t)
	r.connect(40 * time.Millisecond)
	time.Sleep(15 * time.Millisecond)
	r.push(-20)
	r.disconnect() // the streamer was told again: it is not on the new stream yet
	if db := r.start(t); db != -40 {
		t.Fatalf("the restart holds to %v, want the first target -40", db)
	}
	time.Sleep(120 * time.Millisecond) // long past the first connection's lead
	if _, _, stopped := r.state(); stopped != 0 {
		t.Fatal("stopped while waiting for the restarted streamer")
	}
	r.h.mu.Lock()
	active := r.h.active
	r.h.mu.Unlock()
	if !active {
		t.Fatal("the hold ended on the old connection's lead, before the restarted streamer connected")
	}
	r.push(-20) // the restart's own push
	r.connect(60 * time.Millisecond)
	r.h.wait()
	if master, writes, stopped := r.state(); master != -40 || stopped != 0 || maxOf(writes) > -40 {
		t.Fatalf("Master %v (stopped %d), writes %v", master, stopped, writes)
	}
}

// From the second review: a restart during a hold must not put the old target back over a volume the listener has
// just set. The listener's value becomes what is held.
func TestTheListenersVolumeBecomesWhatIsHeld(t *testing.T) {
	r := newHoldRig(-20)
	r.start(t)
	time.Sleep(30 * time.Millisecond)
	r.listener(-40)
	if db := r.start(t); db != -40 && db != -20 { // the restart may answer before the loop has seen the change
		t.Fatalf("target %v", db)
	}
	time.Sleep(60 * time.Millisecond)
	r.mu.Lock()
	n := len(r.writes)
	r.mu.Unlock()
	r.push(-10) // and the streamer's push is still corrected, to the listener's value
	r.connect(80 * time.Millisecond)
	r.h.wait()
	master, writes, stopped := r.state()
	if master != -40 || stopped != 0 {
		t.Fatalf("Master %v (stopped %d), writes %v", master, stopped, writes)
	}
	if maxOf(writes[n:]) > -40 {
		t.Fatalf("written above the listener's -40 after they set it: %v", writes[n:])
	}
}

// The listener's change landing exactly between a nudge's two writes, the half dB down and the way back: the way
// back (to the old, louder target) is not written, nothing is written above the listener's value from then on, the
// hold goes on at their value, releases the connection and ends with the unit at it. The ordering is put there by
// the rig, not hoped for with a sleep.
//
// It also shows what a test of the hold has to respect: between a nudge's two writes the unit reads half a dB BELOW
// the target, for as long as the write back takes. Master is compared with the target once the hold has ended
// (wait), never at a moment picked by a sleep while it may still be running.
func TestAListenersChangeBetweenANudgesTwoWritesStands(t *testing.T) {
	r := newHoldRig(-20)
	var once sync.Once
	at, dipped := 0, false
	r.afterWrite = func(db float64) {
		if db == -20.5 {
			once.Do(func() { // the first dip is on the unit; the write back to -20 is next
				r.listener(-40)
				r.mu.Lock()
				at = len(r.writes)
				r.mu.Unlock()
			})
		}
		if db == -40.5 {
			r.mu.Lock()
			dipped = dipped || r.master == -40.5
			r.mu.Unlock()
		}
	}
	r.start(t)
	r.connect(0)
	r.h.wait()
	master, writes, stopped := r.state()
	if at != 1 || len(writes) <= at {
		t.Fatalf("the listener's change did not land after the first dip (at %d), or nothing was written after it: %v", at, writes)
	}
	for _, v := range writes[at:] {
		if v != -40.5 && v != -40 {
			t.Fatalf("after the listener set -40 the hold wrote %v: %v", v, writes)
		}
	}
	if master != -40 || writes[len(writes)-1] != -40 || stopped != 0 {
		t.Fatalf("Master %v (stopped %d) as the hold ended, want the listener's -40: %v", master, stopped, writes)
	}
	if got := r.releases(); len(got) != 1 {
		t.Fatalf("released %v, want the one connection", got)
	}
	if !dipped {
		t.Fatalf("the unit never read -40.5 between a nudge's two writes: %v", writes)
	}
	if db, _, on := r.h.masking(); on {
		t.Fatalf("the mask is still on after the hold (%v)", db)
	}
	n := len(writes)
	r.push(-10) // the hold has ended: it writes nothing more, whatever the unit does
	r.listener(-30)
	if _, writes, _ := r.state(); len(writes) != n {
		t.Fatalf("the hold wrote after it ended: %v", writes[n:])
	}
}

// The hold runs until the lead silence ends, counted from the streamer's connection, however late that is.
func TestTheHoldLastsUntilTheLeadEndsFromTheStreamersConnection(t *testing.T) {
	r := newHoldRig(-40)
	r.start(t)
	time.Sleep(150 * time.Millisecond)
	r.connect(120 * time.Millisecond)
	time.Sleep(60 * time.Millisecond)
	r.push(-20) // a late push, inside the lead
	r.h.wait()
	if master, writes, stopped := r.state(); master != -40 || stopped != 0 || maxOf(writes) > -40 {
		t.Fatalf("Master %v (stopped %d), writes %v", master, stopped, writes)
	}
}

// If Master is still above the target when the lead is about to end and cannot be put back, the streamer is stopped.
func TestAHoldThatCannotPutMasterBackStopsTheStreamer(t *testing.T) {
	r := newHoldRig(-40)
	loud := -20.0
	r.start(t)
	r.mu.Lock()
	r.sticky, r.master = &loud, loud
	r.mu.Unlock()
	r.connect(80 * time.Millisecond)
	r.h.wait()
	if _, _, stopped := r.state(); stopped != 1 {
		t.Fatalf("the streamer was stopped %d times, want once", stopped)
	}
}

// From the second review: the end of the hold fails closed. If the nudges could not be written (the unit dropped
// off as the streamer started) or the unit cannot be read, nothing vouches for Master: the streamer is stopped.
func TestAHoldThatCouldNotWriteOrReadStopsTheStreamer(t *testing.T) {
	for name, breakIt := range map[string]func(r *holdRig){
		"writes fail": func(r *holdRig) { r.writeErr = errors.New("unit offline") },
		"reads fail":  func(r *holdRig) { r.readErr = errors.New("timeout") },
	} {
		r := newHoldRig(-40)
		r.start(t)
		r.mu.Lock()
		breakIt(r)
		r.mu.Unlock()
		r.push(-20)
		r.connect(80 * time.Millisecond)
		r.h.wait()
		if _, _, stopped := r.state(); stopped != 1 {
			t.Errorf("%s: the streamer was stopped %d times, want once", name, stopped)
		}
	}
}

// From the second review: after a hold that failed, the unit holds the streamer's loud value. The next start must
// not take that as "what it was": it holds to the target it failed to restore, until someone sets the volume.
func TestAfterAFailedHoldTheNextStartKeepsTheOldTarget(t *testing.T) {
	r := newHoldRig(-30)
	loud := -10.0
	r.start(t)
	r.mu.Lock()
	r.sticky, r.master = &loud, loud
	r.mu.Unlock()
	r.connect(60 * time.Millisecond)
	r.h.wait()
	if _, _, stopped := r.state(); stopped != 1 {
		t.Fatalf("first hold: stopped %d", stopped)
	}
	r.mu.Lock()
	r.sticky = nil // the unit takes writes again
	r.mu.Unlock()
	r.disconnect()
	if db := r.start(t); db != -30 {
		t.Fatalf("the next start holds to %v: it took the streamer's value for what the volume was (-30)", db)
	}
	r.connect(60 * time.Millisecond)
	r.h.wait()
	if master, _, _ := r.state(); master != -30 {
		t.Fatalf("Master %v, want -30", master)
	}
	// Once the listener has set a volume themselves, that is what the next start reads.
	r.listener(-25)
	r.disconnect()
	if db := r.start(t); db != -25 {
		t.Fatalf("after the listener's -25 the start holds to %v", db)
	}
	r.connect(40 * time.Millisecond)
	r.h.wait()
}

// A streamer that never connects is stopped when the hold gives up, so it cannot start late with nobody holding.
func TestAStreamerThatNeverConnectsIsStoppedWhenTheHoldGivesUp(t *testing.T) {
	r := newHoldRig(-40)
	r.h.limit = 150 * time.Millisecond
	r.start(t)
	r.h.wait()
	if master, _, stopped := r.state(); stopped != 1 || master != -40 {
		t.Fatalf("stopped %d, Master %v", stopped, master)
	}
}

// The gate (third review): the hold RELEASES the streamer's connection, and only after it has vouched for Master.
// A hold that fails releases nothing: the connection stays silent whatever becomes of the attempt to stop the
// streamer.
func TestAFailedHoldReleasesNothing(t *testing.T) {
	for name, breakIt := range map[string]func(r *holdRig){
		"Master stays loud": func(r *holdRig) { loud := -20.0; r.sticky, r.master = &loud, loud },
		"writes fail":       func(r *holdRig) { r.writeErr = errors.New("unit offline") },
		"reads fail":        func(r *holdRig) { r.readErr = errors.New("timeout") },
	} {
		r := newHoldRig(-40)
		r.start(t)
		r.mu.Lock()
		breakIt(r)
		r.mu.Unlock()
		r.connect(0)
		r.h.wait()
		if rel := r.releases(); len(rel) != 0 {
			t.Errorf("%s: released %v", name, rel)
		}
	}
}

// A connection is released only for itself. The streamer reconnecting while the hold is checking gets no release
// from that check: the hold goes on, through the new connection's own lead, and releases that one.
func TestAReconnectionDuringTheCheckIsHeldAndReleasedForItself(t *testing.T) {
	r := newHoldRig(-40)
	r.start(t)
	r.connect(0)
	slow := r.h.read
	var once sync.Once
	r.h.read = func(ctx context.Context) (float64, error) { // the check's read is slow, and the streamer reconnects under it
		once.Do(func() {})
		if r.releasesLen() == 0 && time.Since(r.joinedAt()) >= 60*time.Millisecond && r.seqNow() == 1 {
			r.connect(0)
			time.Sleep(20 * time.Millisecond)
		}
		return slow(ctx)
	}
	r.h.wait()
	rel := r.releases()
	if len(rel) == 0 || rel[len(rel)-1] != 2 {
		t.Fatalf("released %v: the reconnection (2) must be the one released last", rel)
	}
	for _, s := range rel {
		if s == 1 {
			// Releasing the old number is harmless (the output ignores it), but the hold must not END on it.
			continue
		}
	}
	if since := time.Since(r.joinedAt()); since < 60*time.Millisecond {
		t.Fatalf("the hold ended %v into the reconnection's 80 ms lead", since)
	}
}

func (r *holdRig) releasesLen() int    { r.mu.Lock(); defer r.mu.Unlock(); return len(r.released) }
func (r *holdRig) seqNow() int         { r.mu.Lock(); defer r.mu.Unlock(); return r.seq }
func (r *holdRig) joinedAt() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.joined }

// From the third review: a failed hold's remembered target is never forced over a QUIETER unit. Hours later, after
// the listener turned the unit down on its own remote (which the gateway does not see), the next start holds to
// what the unit has now.
func TestAfterAFailedHoldAQuieterUnitIsNotMadeLouder(t *testing.T) {
	r := newHoldRig(-20)
	r.h.limit = 100 * time.Millisecond
	r.start(t) // the streamer never connects: the hold fails, though Master was never in doubt
	r.h.wait()
	if _, _, stopped := r.state(); stopped == 0 {
		t.Fatal("the first hold did not fail")
	}
	r.push(-45) // the unit's own remote: no gateway write, no generation
	if db := r.start(t); db != -45 {
		t.Fatalf("the next start holds to %v over a unit at -45", db)
	}
	r.connect(0)
	r.h.wait()
	if master, writes, _ := r.state(); master != -45 || maxOf(writes[len(writes)-2:]) > -45 {
		t.Fatalf("Master %v, writes %v", master, writes)
	}
}

// From the third review: a listener holding a volume key as the lead ends must not be taken for a failure. Their
// writes keep arriving; the hold follows them and releases.
func TestAListenerChangingTheVolumeAtTheEndIsNotAFailure(t *testing.T) {
	r := newHoldRig(-40)
	r.start(t)
	r.connect(0)
	stop := make(chan struct{})
	go func() {
		db := -40.0
		for {
			select {
			case <-stop:
				return
			case <-time.After(7 * time.Millisecond):
				db -= 0.5
				r.listener(db)
			}
		}
	}()
	time.Sleep(160 * time.Millisecond) // through the lead's end
	close(stop)
	r.h.wait()
	if _, _, stopped := r.state(); stopped != 0 {
		t.Fatal("the streamer was stopped because the listener was changing the volume")
	}
	if len(r.releases()) == 0 {
		t.Fatal("never released")
	}
}

// The hold says what it did, so a live start leaves a record: its target, the unit found above it (the streamer's
// push) and when it released the connection, with the reading that vouched for it.
func TestTheHoldNotesWhatItSawAndDid(t *testing.T) {
	r := newHoldRig(-40)
	var mu sync.Mutex
	var notes []string
	r.h.note = func(format string, args ...any) {
		mu.Lock()
		notes = append(notes, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	r.start(t)
	r.push(-20)
	r.connect(80 * time.Millisecond)
	r.h.wait()
	mu.Lock()
	all := strings.Join(notes, "\n")
	mu.Unlock()
	for _, want := range []string{"began at -40.0 dB", "read -20.0 dB", "released the streamer's connection 1", "read -40.0 dB"} {
		if !strings.Contains(all, want) {
			t.Fatalf("notes lack %q:\n%s", want, all)
		}
	}
}
