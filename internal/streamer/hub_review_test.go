package streamer

import (
	"bytes"
	"encoding/binary"
	"strconv"
	"testing"
	"time"
)

// framesOf fails unless b is whole frames as pcm makes them (left v<<8, right -v<<8): audio that lost its frame
// alignment is anything but.
func framesOf(t *testing.T, b []byte) {
	t.Helper()
	if len(b)%8 != 0 {
		t.Fatalf("%d bytes reached the output: not whole frames", len(b))
	}
	for i := 0; i+8 <= len(b); i += 8 {
		l, r := int32(binary.LittleEndian.Uint32(b[i:])), int32(binary.LittleEndian.Uint32(b[i+4:]))
		if l&0xff != 0 || l != -r {
			t.Fatalf("frame %d at the output is % x: the stream lost its frame alignment", i/8, b[i:i+8])
		}
	}
}

// A flush that lands under a blocked write of data that is not whole frames must leave the stream on a frame
// boundary: off it, every sample that follows is noise at full scale.
func TestAFlushUnderABlockedWriteKeepsFrameAlignment(t *testing.T) {
	for _, tc := range []struct{ first, extra int }{{3, 0}, {3, 4}, {1, 0}, {5, 1}, {7, 7}, {4, 4}, {0, 5}, {0, 0}, {8, 0}} {
		t.Run(strconv.Itoa(tc.first)+"+"+strconv.Itoa(tc.extra), func(t *testing.T) {
			out := &fakeOutput{gate: make(chan struct{})}
			h := newTestHub(t, out)
			s, _ := h.Open("upnp", "x", Controls{})
			w, _ := s.Begin(cd, Meta{})
			all := pcm(1, 5*44100+2000)
			big := 5*44100*8 + tc.extra // 5 s into a 2 s buffer
			if _, err := w.Write(all[:tc.first]); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { _, err := w.Write(all[tc.first : tc.first+big]); done <- err }()
			eventually(t, "the buffer fills", func() bool { return s.Buffered() >= 1900*time.Millisecond })
			s.Flush()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("the writer stayed blocked after a flush")
			}
			// The source goes on where its stream is; what is played from here starts at its next frame boundary.
			at := tc.first + big
			if _, err := w.Write(all[at : at+801]); err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write(all[at+801:]); err != nil {
				t.Fatal(err)
			}
			want := all[(at+7)/8*8:]
			close(out.gate)
			eventually(t, "what followed the flush plays", func() bool { return bytes.HasSuffix(out.got(), want) })
			got := out.got()
			framesOf(t, got)
			if n := len(got) - len(want); n > 2205*8 {
				t.Fatalf("%d bytes from before the flush were played, more than the chunk in flight", n)
			}
		})
	}
}

// The same between two writes: the part of a frame held from before the flush goes with what was flushed, and the
// stream continues on its own frame boundary.
func TestAFlushBetweenWritesKeepsFrameAlignment(t *testing.T) {
	out := &fakeOutput{}
	h := newTestHub(t, out)
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	all := pcm(1, 1000)
	w.Write(all[:803])
	eventually(t, "the whole frames play", func() bool { return len(out.got()) == 800 })
	s.Flush()
	w.Write(all[803:])
	eventually(t, "the rest plays", func() bool { return len(out.got()) == 800+len(all)-808 })
	got := out.got()
	framesOf(t, got)
	if !bytes.Equal(got[800:], all[808:]) {
		t.Fatal("the stream did not continue at its next frame boundary")
	}
}

// Begin's writer is a Track: it counts its own frames, so across a gapless join the next track reads 0 until the
// output reaches it while the session still counts the one being heard.
func TestTrackPlayedCountsItsOwnFramesAcrossAGaplessJoin(t *testing.T) {
	out := &fakeOutput{gate: make(chan struct{}), delay: 40 * time.Millisecond}
	h := newTestHub(t, out)
	s, _ := h.Open("squeezebox", "Roon", Controls{})
	wa, _ := s.Begin(cd, Meta{Title: "A"})
	a, ok := wa.(Track)
	if !ok {
		t.Fatal("the writer Begin returns is not a streamer.Track")
	}
	if n, at := a.Played(); n != 0 || !at.IsZero() {
		t.Fatalf("a track nothing was played of reports %d frames at %v", n, at)
	}
	wa.Write(pcm(0, 3*2205)) // three chunks
	wb, _ := s.Begin(cd, Meta{Title: "B"})
	b := wb.(Track)
	wb.Write(pcm(9000, 500))
	played := func(p interface{ Played() (int64, time.Time) }) int64 { n, _ := p.Played(); return n }
	for i := int64(1); i <= 2; i++ {
		out.gate <- struct{}{}
		eventually(t, "A counts", func() bool { return played(a) == i*2205 })
		if got := played(s); got != i*2205 {
			t.Fatalf("the session counts %d while A is heard, want A's %d", got, i*2205)
		}
		if got := played(b); got != 0 {
			t.Fatalf("B counts %d before the output reached it", got)
		}
	}
	before := time.Now()
	out.gate <- struct{}{}
	eventually(t, "A is out", func() bool { return played(a) == 3*2205 })
	if _, at := a.Played(); at.Before(before.Add(40*time.Millisecond)) || at.After(time.Now().Add(40*time.Millisecond)) {
		t.Fatalf("A's last frame is heard at %v: want when it left plus the output's delay", at)
	}
	if got := played(b); got != 0 {
		t.Fatalf("B counts %d before any of it left for the output", got)
	}
	out.gate <- struct{}{}
	eventually(t, "B counts", func() bool { return played(b) == 500 })
	if got := played(s); got != 500 {
		t.Fatalf("the session counts %d once B is heard, want B's 500", got)
	}
	if got := played(a); got != 3*2205 {
		t.Fatalf("A counts %d after it ended, want its final %d", got, 3*2205)
	}
}

// Choosing the output that is already selected restarts it (a wired output takes its new device at Start), in
// order: its stop may not land on the output just started again.
func TestReselectingTheOutputDoesNotStopItAfterItsRestart(t *testing.T) {
	out := &fakeOutput{slowStop: 60 * time.Millisecond}
	h := newTestHub(t, out)
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	stop := make(chan struct{})
	fed := make(chan struct{})
	go func() {
		defer close(fed)
		for {
			select {
			case <-stop:
				return
			default:
				w.Write(pcm(0, 441))
				time.Sleep(time.Millisecond)
			}
		}
	}()
	defer func() { close(stop); <-fed }()
	eventually(t, "playing", func() bool { return out.last() == "start 44100" && len(out.got()) > 0 })
	h.SetOutput("wired", out)
	eventually(t, "restarted", func() bool {
		ev := out.log()
		return len(ev) >= 3 && ev[len(ev)-1] == "start 44100" && ev[len(ev)-2] == "stop"
	})
	time.Sleep(150 * time.Millisecond)
	if ev := out.log(); ev[len(ev)-1] != "start 44100" || !h.State().OutputOn {
		t.Fatalf("output events %v, on %v: the output was stopped after it was started again", ev, h.State().OutputOn)
	}
	if ev := out.log(); len(ev) != 3 {
		t.Fatalf("output events %v, want one stop and one start for the re-selection", ev)
	}
}

// A pause that arrives after Close must not strand the session: what is buffered plays out and the session ends.
func TestPauseAfterCloseDoesNotStrandTheSession(t *testing.T) {
	out := &fakeOutput{gate: make(chan struct{})}
	h := newTestHub(t, out)
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	w.Write(pcm(0, 3*2205))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s.Pause()
	close(out.gate)
	eventually(t, "the closed session ends", func() bool { return h.State().Session == nil })
	if got := len(out.got()); got != 3*2205*8 {
		t.Fatalf("%d bytes played out of a closed session, want all %d", got, 3*2205*8)
	}
}
