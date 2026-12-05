package raop

import (
	"encoding/binary"
	"testing"
	"time"
)

func TestTheHubRefusingAudioEndsTheSendersConnection(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, nil)
	sn := play(t, s, nil)
	sink.session(t, 0).Close() // the hub ended the session under us: its writer now fails
	payloads, _ := raopFixtures(t, "ffmpeg-music")
	sn.send(sn.next(payloads[0]))
	if !sn.closedByServer() {
		t.Fatal("the sender's connection stayed open though its audio goes nowhere")
	}
}

// TestSyncIsReadThroughTheSendersClock: once the timing exchange has measured the sender's clock, a sync packet's
// own time places the audio, not the moment the packet happened to arrive.
func TestSyncIsReadThroughTheSendersClock(t *testing.T) {
	sink := &fakeSink{}
	s := startServer(t, sink, func(s *Server) { s.fallbackLatency = 3 * time.Second })
	sn := play(t, s, nil)

	// the timing exchange: the sender's clock reads an hour ahead of the receiver's
	const ahead = 3600 << 32
	buf := make([]byte, 64)
	sn.timing.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, from, err := sn.timing.ReadFromUDP(buf)
	if err != nil || n != 32 {
		t.Fatal("no timing request:", err)
	}
	asked := time.Now()
	theirs := binary.BigEndian.Uint64(buf[24:32]) + ahead
	reply := make([]byte, 32)
	reply[0], reply[1] = 0x80, 0xd3
	copy(reply[8:16], buf[24:32])
	binary.BigEndian.PutUint64(reply[16:], theirs)
	binary.BigEndian.PutUint64(reply[24:], theirs)
	sn.timing.WriteToUDP(reply, from)
	time.Sleep(30 * time.Millisecond)

	// "half a second ago by my clock, the frame 0.8 s before your first one was playing" — so the first frame is
	// due in 0.3 s; by the packet's arrival it would be 0.8 s. The flags say an AirPort Express's quarter second
	// is expected on top, which the receiver takes off the timestamp.
	b := make([]byte, 20)
	b[0], b[1], b[3] = 0x80, 0xd4, 7
	binary.BigEndian.PutUint32(b[4:], sn.ts-35280+extraLatencyFrames)
	binary.BigEndian.PutUint64(b[8:], theirs+durationToNTP(time.Since(asked)-500*time.Millisecond+time.Hour)-ahead)
	binary.BigEndian.PutUint32(b[16:], sn.ts)
	if _, err := sn.control.WriteToUDP(b, sn.toControl); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	sent := time.Now()
	payloads, want := raopFixtures(t, "ffmpeg-music")
	sn.send(sn.next(payloads[0]))
	sess := sink.session(t, 0)
	wantPCM(t, sess, want)
	if d := sess.snap().firstPCM.Sub(sent); d < 150*time.Millisecond || d > 650*time.Millisecond {
		t.Fatalf("audio started %v after it was sent, want about 0.3 s", d)
	}
}

func TestNTPConversionRoundTrips(t *testing.T) {
	for _, d := range []time.Duration{0, time.Nanosecond, 1500 * time.Millisecond, 3*time.Hour + 123456789} {
		if got := ntpToDuration(durationToNTP(d)); (got - d).Abs() > time.Nanosecond {
			t.Errorf("%v came back as %v", d, got)
		}
	}
	if got := durationToNTP(1500 * time.Millisecond); got != 1<<32|1<<31 {
		t.Errorf("1.5 s is %#x", got)
	}
}
