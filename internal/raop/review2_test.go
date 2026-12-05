package raop

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// The finding: under a wrong key AES-CBC still leaves a packet's last len%16 bytes as they were sent, so the END
// tag and the padding pass whatever the key, and an "uncompressed" element of the right length then decodes: 12 of
// 3,000,000 such packets, every one above −6 dBFS. Each was played, 8 ms of noise among the silence of the others.
//
// The rule now: after a packet that is refused, the next three that decode are silence as well. A lone packet that
// passes among refused ones is never heard; here it is a real, loud packet, which is the most such a packet can be.
func TestAPacketThatDecodesAmongRefusedOnesIsNotPlayed(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	sn := play(t, s, nil)
	payloads, pcm := raopFixtures(t, "ffmpeg-music")
	good, bad := payloads[0], []byte{0xff, 0xff, 0xff, 0xff}
	audio := pcm[:352*8]
	var want []byte
	for _, p := range []struct {
		payload []byte
		heard   bool
	}{
		{good, true},
		{bad, false},
		{good, false}, // alone between two refusals: what a wrong key's lucky packet looks like
		{bad, false},
		{good, false}, {good, false}, {good, false}, // three that decode, not yet believed
		{good, true}, {good, true},
	} {
		sn.send(sn.next(p.payload))
		if p.heard {
			want = append(want, audio...)
		} else {
			want = append(want, silence352...)
		}
	}
	wantPCM(t, sink.session(t, 0), want)
}

// And a sender whose every packet is refused (a wrong key, or something that is not audio) is not listened to for
// ever: after 250 in a row, two seconds, its connection is closed and the log says why.
func TestASenderWhoseEveryPacketIsRefusedIsDisconnected(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	sink := &fakeSink{}
	s := startServer(t, sink, func(s *Server) {
		s.cfg.Logf = func(format string, args ...any) {
			mu.Lock()
			defer mu.Unlock()
			lines = append(lines, fmt.Sprintf(format, args...))
		}
	})
	sn := play(t, s, nil)
	payloads, _ := raopFixtures(t, "ffmpeg-music")
	noEnd := append([]byte(nil), payloads[0]...)
	noEnd[len(noEnd)-1] = 0
	// A run that stops short of the limit and is followed by audio is no reason to close.
	for i := 0; i < maxRefusedRun-1; i++ {
		sn.send(sn.next(noEnd))
		if i%16 == 15 {
			time.Sleep(time.Millisecond)
		}
	}
	for range 5 {
		sn.send(sn.next(payloads[0]))
	}
	waitFor(t, "the packets so far to be played", func() bool { return len(sink.session(t, 0).snap().pcm) == (maxRefusedRun+4)*352*8 })
	if !sn.stillOpen() {
		t.Fatalf("the connection was closed after %d refused packets and then audio", maxRefusedRun-1)
	}
	for i := 0; i < maxRefusedRun+10; i++ {
		// Not sn.send: once the server has hung up its audio port is closed, and Linux then refuses the sender's
		// next packets ("connection refused", from the ICMP answer to the one before), which is what is waited for.
		if _, err := sn.audio.Write(sn.next(noEnd)); err != nil {
			if i < maxRefusedRun {
				t.Fatalf("packet %d of the run: %v", i, err)
			}
			break
		}
		if i%16 == 15 {
			time.Sleep(time.Millisecond)
		}
	}
	if !sn.closedWithin(5 * time.Second) {
		t.Fatalf("the connection is still open after %d packets in a row that did not decode", maxRefusedRun+10)
	}
	waitFor(t, "the session to be closed", func() bool { return sink.session(t, 0).snap().closed })
	mu.Lock()
	defer mu.Unlock()
	said := 0
	for _, l := range lines {
		if strings.Contains(l, fmt.Sprintf("%d packets in a row did not decode", maxRefusedRun)) {
			said++
		}
	}
	if said != 1 {
		t.Fatalf("the log says why %d times, want once:\n%s", said, strings.Join(lines, "\n"))
	}
}

// The finding: an answer to a resend request (it comes on the control port) started the buffer when nothing was
// held. After a pause the sender's late answer for a packet from before it did: the buffer began at the old
// sequence number, that one stale packet played, and the new audio, a long way ahead, waited behind the gap.
func TestJitterAResentPacketNeverStartsTheBuffer(t *testing.T) {
	j := newJitter(352)
	j.put(resent(100))
	if j.depth() != 0 {
		t.Fatal("a resent packet started an empty buffer")
	}
	wantPop(t, j, t0, popWait, 0)
	j.put(pk(500, t0))
	j.put(resent(101))
	wantPop(t, j, t0, popReady, 500)
	wantPop(t, j, t0, popWait, 0)

	// After a flush (a pause) the same: the stale answer is dropped, the stream starts at its first packet.
	j.flush(0, false, t0)
	j.put(resent(480))
	j.put(pk(900, t0))
	wantPop(t, j, t0, popReady, 900)
	wantPop(t, j, t0, popWait, 0)

	// Nor does one from far outside the window start it over: nothing in the window was asked for there.
	j.put(pk(901, t0))
	j.put(resent(901 + jitterSlots + 5))
	wantPop(t, j, t0, popReady, 901)
	wantPop(t, j, t0, popWait, 0)

	// A resend for a gap that is held open still fills it.
	j.put(pk(903, t0))
	j.put(resent(902))
	wantPop(t, j, t0, popReady, 902)
	wantPop(t, j, t0, popReady, 903)
}
