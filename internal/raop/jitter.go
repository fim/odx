package raop

import (
	"sync"
	"time"
)

const (
	jitterSlots  = 1024 // 8 s of 352-frame packets
	jitterMax    = 875  // deeper than this (7 s: the output runs slower than the sender, or stalled) skips ahead …
	jitterTarget = 250  // … to the 2 s a RAOP sender expects a receiver to hold
	// gapWait is how long a missing packet is waited for, counted from the arrival of the first packet after it, so
	// a burst of loss costs one wait and not one per packet.
	gapWait     = 200 * time.Millisecond
	resendEvery = 60 * time.Millisecond
	resendMax   = 64 // packets asked for in one request
	// lateResync is how many packets behind the play point, on the audio port and each following the one before,
	// mean the sender restarted its numbering. Answers to resend requests never count: one answer is resendMax
	// packets in a row, and when it comes after its place was played it looks exactly like a restart.
	lateResync = 64
	// floorHold is how long after a FLUSH packets from before its timestamp are still thrown away (they were in
	// flight); bounded so a sender that restarts its timestamps lower is not shut out.
	floorHold = 500 * time.Millisecond
)

// packet is one RTP audio packet: its payload still as sent (encrypted, encoded). A nil payload is a packet that
// never came, to be played as silence.
type packet struct {
	seq  uint16
	ts   uint32
	data []byte
	at   time.Time // when it arrived
	// resent: it came on the control port, as the answer to a resend request.
	resent bool
}

type popResult int

const (
	popWait  popResult = iota // nothing to play yet
	popReady                  // the next packet
	popLost                   // the next packet never came: conceal it
)

// jitter is the receive buffer: packets in, by sequence number, and out in order. It asks for what is missing and
// gives up on it after gapWait. Safe for concurrent use.
type jitter struct {
	mu       sync.Mutex
	frameLen uint32
	slots    [jitterSlots]struct {
		packet
		ok bool
	}
	started      bool
	next, newest uint16 // the window held: next … newest (empty when newest is next-1)
	lastTS       uint32 // the timestamp of the packet before next
	late         int    // the run of packets behind the play point that may be a restart
	lateSeq      uint16 // the last of them
	floor        uint32
	floorUntil   time.Time
	lastResend   time.Time

	lost, skipped int // for the log
}

func newJitter(frameLen int) *jitter { return &jitter{frameLen: uint32(frameLen)} }

func (j *jitter) clear() {
	for i := range j.slots {
		j.slots[i].ok, j.slots[i].data = false, nil
	}
	j.started, j.late = false, 0
}

func (j *jitter) startAt(p packet) {
	j.clear()
	j.started, j.next, j.newest = true, p.seq, p.seq
	j.lastTS = p.ts - j.frameLen
	j.slots[p.seq%jitterSlots].packet, j.slots[p.seq%jitterSlots].ok = p, true
}

func (j *jitter) depthLocked() int {
	if !j.started {
		return 0
	}
	return int(int16(j.newest-j.next)) + 1
}

// depth is how many packets the window spans.
func (j *jitter) depth() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.depthLocked()
}

// put takes a packet in. When it reveals a gap, the missing run is returned to be asked for (count 0 otherwise).
func (j *jitter) put(p packet) (resendFirst uint16, resendCount int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.floorUntil.IsZero() {
		if p.at.Before(j.floorUntil) && int32(p.ts-j.floor) < 0 {
			return 0, 0
		}
		j.floorUntil = time.Time{}
	}
	if !j.started {
		// An answer to a resend request fills a gap in what is held; it never begins the stream. One that
		// arrives with nothing held is from before a pause or a flush: begun at, it played as one stale
		// packet, and the audio that followed, far ahead of it, waited behind the gap it left.
		if p.resent {
			return 0, 0
		}
		j.startAt(p)
		return 0, 0
	}
	d := int(int16(p.seq - j.next))
	if d < 0 {
		if p.resent { // an answer that came after its place was played
			return 0, 0
		}
		if j.late > 0 && p.seq == j.lateSeq+1 {
			j.late++
		} else {
			j.late = 1
		}
		if j.lateSeq = p.seq; j.late >= lateResync {
			j.startAt(p)
		}
		return 0, 0
	}
	if !p.resent { // the stream goes on where it was
		j.late = 0
	}
	if d >= jitterSlots {
		if !p.resent { // nothing that far ahead was asked for: an answer does not start the buffer over
			j.startAt(p)
		}
		return 0, 0
	}
	s := &j.slots[p.seq%jitterSlots]
	if s.ok {
		return 0, 0 // a duplicate
	}
	if ahead := int(int16(p.seq - j.newest)); ahead > 0 {
		if ahead > 1 {
			resendFirst, resendCount = j.newest+1, min(ahead-1, resendMax)
			j.lastResend = p.at
		}
		j.newest = p.seq
	}
	s.packet, s.ok = p, true
	if j.depthLocked() > jitterMax {
		for j.depthLocked() > jitterTarget {
			o := &j.slots[j.next%jitterSlots]
			o.ok, o.data = false, nil
			j.next++
			j.lastTS += j.frameLen
			j.skipped++
		}
		if h := &j.slots[j.next%jitterSlots]; h.ok {
			j.lastTS = h.ts - j.frameLen
		}
	}
	return resendFirst, resendCount
}

// firstHeld is the arrival time of the first packet held after a missing head.
func (j *jitter) firstHeld() time.Time {
	for q := j.next + 1; q != j.newest+1; q++ {
		if s := &j.slots[q%jitterSlots]; s.ok {
			return s.at
		}
	}
	return time.Time{}
}

// pop hands out the next packet in order; popLost with an empty packet once a missing one has been waited for long
// enough. While it waits it returns, every resendEvery, the run to ask the sender for again.
func (j *jitter) pop(now time.Time) (p packet, res popResult, resendFirst uint16, resendCount int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.depthLocked() <= 0 {
		return packet{}, popWait, 0, 0
	}
	if s := &j.slots[j.next%jitterSlots]; s.ok {
		p = s.packet
		s.ok, s.data = false, nil
		j.next++
		j.lastTS = p.ts
		return p, popReady, 0, 0
	}
	if now.Sub(j.firstHeld()) >= gapWait {
		p = packet{seq: j.next, ts: j.lastTS + j.frameLen}
		j.next++
		j.lastTS = p.ts
		j.lost++
		return p, popLost, 0, 0
	}
	if now.Sub(j.lastResend) >= resendEvery {
		j.lastResend = now
		n := 0
		for q := j.next; q != j.newest+1 && n < resendMax && !j.slots[q%jitterSlots].ok; q++ {
			n++
		}
		return packet{}, popWait, j.next, n
	}
	return packet{}, popWait, 0, 0
}

// peek is the timestamp of the packet pop would hand out next and when it (or, if it is missing, the first one
// after it) arrived.
func (j *jitter) peek() (ts uint32, at time.Time, ok bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.depthLocked() <= 0 {
		return 0, time.Time{}, false
	}
	if s := &j.slots[j.next%jitterSlots]; s.ok {
		return s.ts, s.at, true
	}
	return j.lastTS + j.frameLen, j.firstHeld(), true
}

// flush empties the buffer. With a floor, packets timestamped before it that arrive in the next floorHold are
// dropped too: they were sent before the sender flushed.
func (j *jitter) flush(floor uint32, hasFloor bool, now time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.clear()
	j.floorUntil = time.Time{}
	if hasFloor {
		j.floor, j.floorUntil = floor, now.Add(floorHold)
	}
}

func (j *jitter) counters() (lost, skipped int) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.lost, j.skipped
}
