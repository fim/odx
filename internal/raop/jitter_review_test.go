package raop

import "testing"

func resent(seq uint16) packet {
	p := pk(seq, t0)
	p.resent = true
	return p
}

// A sender answers one resend request with up to 64 packets. When they arrive after their place was played (the
// answer was slow, or the request was the second for the same gap) they are 64 packets in a row behind the play
// point, which is also what a sender restarting its numbering looks like. They are not that: nothing held is
// dropped and nothing already played is played again.
func TestJitterALateResendBurstDoesNotRewindTheBuffer(t *testing.T) {
	j := newJitter(352)
	for s := uint16(1); s < 80; s++ {
		j.put(pk(s, t0))
	}
	for s := uint16(1); s < 75; s++ {
		wantPop(t, j, t0, popReady, s)
	}
	for s := uint16(10); s < 10+resendMax; s++ { // 10 … 73, all played already
		j.put(resent(s))
	}
	if j.depth() != 5 {
		t.Fatalf("the buffer holds %d packets after the late resends, want the 5 it held (75 … 79)", j.depth())
	}
	for s := uint16(75); s < 80; s++ {
		wantPop(t, j, t0, popReady, s)
	}
	wantPop(t, j, t0, popWait, 0)
}

// Nor does any number of them: resends never say the sender restarted.
func TestJitterResendsNeverCountTowardsARestart(t *testing.T) {
	j := newJitter(352)
	j.put(pk(500, t0))
	for range 3 {
		for s := uint16(100); s < 100+4*lateResync; s++ {
			j.put(resent(s))
		}
	}
	wantPop(t, j, t0, popReady, 500)
	wantPop(t, j, t0, popWait, 0)
}

// Late packets on the audio port that do not follow one another (duplicates, stragglers from before a gap was given
// up on) are not a restart either, however many.
func TestJitterScatteredLatePacketsAreNotARestart(t *testing.T) {
	j := newJitter(352)
	j.put(pk(500, t0))
	for i := range 4 * lateResync {
		j.put(pk(uint16(100+2*(i%150)), t0)) // every other one
		j.put(pk(uint16(100), t0))           // and one duplicate over and over
	}
	// A run that is consecutive but is broken before it is long enough.
	for s := uint16(200); s < 200+lateResync-1; s++ {
		j.put(pk(s, t0))
	}
	j.put(pk(501, t0)) // the stream goes on where it was
	for s := uint16(300); s < 300+lateResync-1; s++ {
		j.put(pk(s, t0))
	}
	wantPop(t, j, t0, popReady, 500)
	wantPop(t, j, t0, popReady, 501)
	wantPop(t, j, t0, popWait, 0)
}

// A real restart is still followed: packets on the audio port, each following the last, lateResync of them. Resends
// for the old numbering that trickle in meanwhile do not hide it.
func TestJitterARestartIsFollowedDespiteResendsInBetween(t *testing.T) {
	j := newJitter(352)
	j.put(pk(40000, t0))
	wantPop(t, j, t0, popReady, 40000)
	for s := uint16(39000); s < 39000+lateResync; s++ {
		j.put(pk(s, t0))
		j.put(resent(38000)) // of the old numbering, long played
	}
	// The restart is taken at the packet that completed the run.
	p, res, _, _ := j.pop(t0)
	if res != popReady || p.seq != 39000+lateResync-1 {
		t.Fatalf("after a restart got %v seq %d, want the packet at which it was recognised", res, p.seq)
	}
}
