package raop

import (
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)

func pk(seq uint16, at time.Time) packet {
	return packet{seq: seq, ts: 1000 + uint32(seq)*352, data: []byte{byte(seq)}, at: at}
}

func wantPop(t *testing.T, j *jitter, now time.Time, res popResult, seq uint16) packet {
	t.Helper()
	p, got, _, _ := j.pop(now)
	if got != res {
		t.Fatalf("pop: got result %v, want %v", got, res)
	}
	if res != popWait && p.seq != seq {
		t.Fatalf("pop: got seq %d, want %d", p.seq, seq)
	}
	return p
}

func TestJitterInOrder(t *testing.T) {
	j := newJitter(352)
	wantPop(t, j, t0, popWait, 0)
	for s := uint16(10); s < 14; s++ {
		if _, n := j.put(pk(s, t0)); n != 0 {
			t.Fatalf("in-order packet %d asked for a resend", s)
		}
	}
	if j.depth() != 4 {
		t.Fatalf("depth %d, want 4", j.depth())
	}
	for s := uint16(10); s < 14; s++ {
		p := wantPop(t, j, t0, popReady, s)
		if p.ts != 1000+uint32(s)*352 || p.data[0] != byte(s) {
			t.Fatalf("packet %d came back as %+v", s, p)
		}
	}
	wantPop(t, j, t0, popWait, 0)
}

func TestJitterReordersAndAsksForTheGapAtOnce(t *testing.T) {
	j := newJitter(352)
	j.put(pk(1, t0))
	first, n := j.put(pk(4, t0))
	if first != 2 || n != 2 {
		t.Fatalf("resend request %d×%d, want 2×2", first, n)
	}
	j.put(pk(3, t0))
	j.put(pk(2, t0))
	if _, n := j.put(pk(2, t0)); n != 0 || j.depth() != 4 {
		t.Fatalf("a duplicate changed the buffer (depth %d)", j.depth())
	}
	for s := uint16(1); s <= 4; s++ {
		wantPop(t, j, t0, popReady, s)
	}
}

func TestJitterWaitsForARetransmitThenConcealsWithSilence(t *testing.T) {
	j := newJitter(352)
	j.put(pk(1, t0))
	j.put(pk(3, t0))
	wantPop(t, j, t0, popReady, 1)
	// 2 is missing: wait, asking again now and then
	_, res, first, n := j.pop(t0.Add(resendEvery))
	if res != popWait || first != 2 || n != 1 {
		t.Fatalf("got %v resend %d×%d, want a wait asking for 2×1", res, first, n)
	}
	if _, res, _, n := j.pop(t0.Add(resendEvery + time.Millisecond)); res != popWait || n != 0 {
		t.Fatalf("asked again too soon (%v, %d)", res, n)
	}
	p := wantPop(t, j, t0.Add(gapWait), popLost, 2)
	if p.ts != 1000+2*352 || p.data != nil {
		t.Fatalf("the concealed packet is %+v", p)
	}
	// the retransmit arrives too late: not played twice, not out of order
	j.put(pk(2, t0.Add(gapWait)))
	wantPop(t, j, t0.Add(gapWait), popReady, 3)
	wantPop(t, j, t0.Add(gapWait), popWait, 0)
}

func TestJitterARetransmitInTimeFillsTheGap(t *testing.T) {
	j := newJitter(352)
	j.put(pk(1, t0))
	j.put(pk(3, t0))
	wantPop(t, j, t0, popReady, 1)
	wantPop(t, j, t0.Add(50*time.Millisecond), popWait, 0)
	j.put(pk(2, t0.Add(60*time.Millisecond)))
	wantPop(t, j, t0.Add(60*time.Millisecond), popReady, 2)
	wantPop(t, j, t0.Add(60*time.Millisecond), popReady, 3)
}

func TestJitterABurstOfLossTimesOutTogether(t *testing.T) {
	j := newJitter(352)
	j.put(pk(1, t0))
	if first, n := j.put(pk(52, t0)); first != 2 || n != 50 {
		t.Fatalf("resend request %d×%d, want 2×50", first, n)
	}
	wantPop(t, j, t0, popReady, 1)
	late := t0.Add(gapWait)
	for s := uint16(2); s < 52; s++ {
		wantPop(t, j, late, popLost, s)
	}
	wantPop(t, j, late, popReady, 52)
}

func TestJitterSequenceWraps(t *testing.T) {
	j := newJitter(352)
	for _, s := range []uint16{65534, 0, 65535, 1} {
		j.put(packet{seq: s, ts: uint32(s) * 352, at: t0})
	}
	for _, s := range []uint16{65534, 65535, 0, 1} {
		wantPop(t, j, t0, popReady, s)
	}
}

func TestJitterFlushDropsEverythingAndStragglersBeforeTheFlushPoint(t *testing.T) {
	j := newJitter(352)
	for s := uint16(1); s <= 5; s++ {
		j.put(pk(s, t0))
	}
	floor := uint32(1000 + 100*352)
	j.flush(floor, true, t0)
	if j.depth() != 0 {
		t.Fatalf("depth %d after a flush", j.depth())
	}
	wantPop(t, j, t0, popWait, 0)
	j.put(pk(6, t0)) // was in flight when the sender flushed
	if j.depth() != 0 {
		t.Fatal("a packet from before the flush point was kept")
	}
	j.put(pk(100, t0))
	j.put(pk(101, t0))
	j.put(pk(7, t0)) // another straggler: now simply late
	wantPop(t, j, t0, popReady, 100)
	wantPop(t, j, t0, popReady, 101)
	wantPop(t, j, t0, popWait, 0)
}

func TestJitterFlushPointExpires(t *testing.T) {
	// a sender that restarts its timestamps below the flush point must not be shut out
	j := newJitter(352)
	j.flush(1_000_000, true, t0)
	j.put(pk(1, t0.Add(floorHold+time.Millisecond)))
	wantPop(t, j, t0.Add(time.Second), popReady, 1)
}

func TestJitterResyncsWhenTheSenderRestartsItsSequence(t *testing.T) {
	j := newJitter(352)
	j.put(pk(30000, t0))
	wantPop(t, j, t0, popReady, 30000)
	// far ahead: start again there
	j.put(pk(40000, t0))
	wantPop(t, j, t0, popReady, 40000)
	// behind, and it keeps coming: start again there
	for s := uint16(39000); s < 39000+lateResync; s++ {
		j.put(pk(s, t0))
	}
	p, res, _, _ := j.pop(t0)
	if res != popReady || p.seq != 39000+lateResync-1 {
		t.Fatalf("after a restart got %v seq %d", res, p.seq)
	}
}

func TestJitterSkipsAheadWhenItOverflows(t *testing.T) {
	j := newJitter(352)
	for s := 0; s <= jitterMax; s++ {
		j.put(pk(uint16(s), t0))
	}
	if d := j.depth(); d != jitterTarget {
		t.Fatalf("depth %d after an overflow, want %d", d, jitterTarget)
	}
	p := wantPop(t, j, t0, popReady, uint16(jitterMax-jitterTarget+1))
	if p.ts != 1000+uint32(p.seq)*352 {
		t.Fatalf("timestamp %d after the skip", p.ts)
	}
}

func TestJitterPeekGivesTheHeadsTimestamp(t *testing.T) {
	j := newJitter(352)
	if _, _, ok := j.peek(); ok {
		t.Fatal("peek on an empty buffer")
	}
	j.put(pk(1, t0))
	j.put(pk(3, t0.Add(time.Millisecond)))
	if ts, at, ok := j.peek(); !ok || ts != 1000+352 || !at.Equal(t0) {
		t.Fatalf("peek %d %v %v", ts, at, ok)
	}
	wantPop(t, j, t0, popReady, 1)
	// the head is missing: its timestamp follows from the one before, its arrival from the one after
	if ts, at, ok := j.peek(); !ok || ts != 1000+2*352 || !at.Equal(t0.Add(time.Millisecond)) {
		t.Fatalf("peek over a gap %d %v %v", ts, at, ok)
	}
}
