package spotify

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fim/odx/internal/streamer"
)

// quietPCM is frames of a square wave at −96 dBFS: small values of both signs, so that read from the wrong byte it
// is close to full scale.
func quietPCM(frames int) []byte {
	p := make([]byte, frames*frameBytes)
	for i := range frames {
		v := int32(0x8500) // 2³¹ × 10^(−96/20), on a 24-bit step
		if i%2 == 1 {
			v = -v
		}
		binary.LittleEndian.PutUint32(p[i*8:], uint32(v))
		binary.LittleEndian.PutUint32(p[i*8+4:], uint32(v))
	}
	return p
}

func peakOf(p []byte) int64 {
	var peak int64
	for i := 0; i+4 <= len(p); i += 4 {
		v := int64(int32(binary.LittleEndian.Uint32(p[i:])))
		peak = max(peak, v, -v)
	}
	return peak
}

// wantQuiet fails unless got is exactly the quiet audio sent.
func wantQuiet(t *testing.T, got, sent []byte) {
	t.Helper()
	if !bytes.Equal(got, sent) {
		t.Fatalf("the hub got %d bytes peaking at %#x, want the %d sent peaking at %#x", len(got), peakOf(got), len(sent), peakOf(sent))
	}
}

// given reports whether the bridge holds no session.
func (b *bridge) given() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sess == nil
}

// settle waits for the sink to hold n bytes, or (so that a stream read from the wrong byte is seen as that, not as a
// timeout) for it to stay a frame short of n.
func settle(t *testing.T, sink *fakeSink, n int) {
	t.Helper()
	eventually(t, "the audio", func() bool { return len(sink.audio()) >= n-frameBytes })
	for range 50 {
		if len(sink.audio()) >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// fifoBridge is a bridge pumping a real FIFO, and the sidecar's end of it.
func fifoBridge(t *testing.T) (b *bridge, sink *fakeSink, w *os.File, path string) {
	t.Helper()
	b, sink, _ = testBridge(t)
	path = filepath.Join(t.TempDir(), "audio.fifo")
	fifo, err := openFIFO(path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); b.pump(fifo) }()
	t.Cleanup(func() { fifo.Close(); <-done })
	eventually(t, "the pump", b.pumping)
	return b, sink, writeEnd(t, path), path
}

// pumping reports whether a pump has taken the pipe: what is written from then on is its to carry.
func (b *bridge) pumping() bool {
	b.rmu.Lock()
	defer b.rmu.Unlock()
	return b.pipe != nil
}

func writeEnd(t *testing.T, path string) *os.File {
	t.Helper()
	w, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w
}

// A sidecar killed in the middle of a write leaves part of a frame behind. The one started after it must be read from
// its own first byte: read three bytes late, a stream at −96 dBFS reaches the hub as full-scale noise.
func TestATornFrameDoesNotOutliveTheSidecar(t *testing.T) {
	for tear := 1; tear < frameBytes; tear++ {
		t.Run(fmt.Sprintf("%d bytes", tear), func(t *testing.T) {
			b, sink, w, path := fifoBridge(t)
			b.handle("metadata", raw(track1))
			b.handle("playing", raw(nil))
			w.Write(append(quietPCM(1), quietPCM(1)[:tear]...))
			eventually(t, "the whole frame", func() bool { return len(sink.audio()) == frameBytes })
			w.Close() // killed
			b.reset()

			b.realign() // as each start of the sidecar does
			w = writeEnd(t, path)
			b.handle("metadata", raw(track1))
			b.handle("playing", raw(nil))
			pcm := quietPCM(4000)
			w.Write(pcm)
			settle(t, sink, frameBytes+len(pcm))
			wantQuiet(t, sink.audio()[frameBytes:], pcm)
		})
	}
}

// The same when the torn bytes were never read: they sit in the pipe while nothing pumps (the front end switched off
// and on again), or behind a hub that was full when the sidecar died.
func TestATornFrameLeftInThePipeIsDrained(t *testing.T) {
	for tear := 1; tear < frameBytes; tear++ {
		t.Run(fmt.Sprintf("off and on, %d bytes", tear), func(t *testing.T) {
			b, sink, _ := testBridge(t)
			path := filepath.Join(t.TempDir(), "audio.fifo")
			fifo, err := openFIFO(path)
			if err != nil {
				t.Fatal(err)
			}
			w := writeEnd(t, path)
			// A first life that ends holding part of a frame.
			done := make(chan struct{})
			go func() { defer close(done); b.pump(fifo) }()
			eventually(t, "the pump", b.pumping)
			b.handle("metadata", raw(track1))
			b.handle("playing", raw(nil))
			w.Write(append(quietPCM(1), quietPCM(1)[:tear]...))
			eventually(t, "the whole frame", func() bool { return len(sink.audio()) == frameBytes })
			b.reset()
			fifo.Close()
			<-done
			// Switched on again, and a writer that outlived the first life has left bytes in the pipe before anything
			// pumps.
			if fifo, err = openFIFO(path); err != nil {
				t.Fatal(err)
			}
			w.Write(quietPCM(1)[:1+tear%5])
			done = make(chan struct{})
			go func() { defer close(done); b.pump(fifo) }()
			t.Cleanup(func() { fifo.Close(); <-done })
			eventually(t, "the pump, which empties the pipe as it starts", b.pumping)
			b.handle("metadata", raw(track1))
			b.handle("playing", raw(nil))
			pcm := quietPCM(4000)
			w.Write(pcm)
			settle(t, sink, frameBytes+len(pcm))
			wantQuiet(t, sink.audio()[frameBytes:], pcm)
		})
	}
	t.Run("restart behind a full hub", func(t *testing.T) {
		b, sink, w, path := fifoBridge(t)
		b.handle("metadata", raw(track1))
		b.handle("playing", raw(nil))
		hold := make(chan struct{})
		sink.mu.Lock()
		sink.hold = hold
		sink.mu.Unlock()
		w.Write(quietPCM(1))
		eventually(t, "the pump to wait on the full hub", func() bool { return sink.held.Load() == 1 })
		w.Write(append(quietPCM(2), 1, 2, 3)) // unread when the sidecar dies
		w.Close()
		b.reset()
		sink.mu.Lock()
		sink.hold = nil
		sink.mu.Unlock()
		close(hold)

		b.realign()
		w = writeEnd(t, path)
		before := len(sink.audio())
		b.handle("metadata", raw(track1))
		b.handle("playing", raw(nil))
		pcm := quietPCM(4000)
		w.Write(pcm)
		settle(t, sink, before+len(pcm))
		wantQuiet(t, sink.audio()[before:], pcm)
	})
}

// A reader that ends is a frame boundary: what was held of a frame is not joined to the next reader's bytes.
func TestEndOfTheReaderDropsAPartialFrame(t *testing.T) {
	b, sink, _ := testBridge(t)
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(nil))
	b.pump(bytes.NewReader(append(quietPCM(2), 9, 9, 9, 9, 9)))
	pcm := quietPCM(100)
	b.pump(bytes.NewReader(pcm))
	wantQuiet(t, sink.audio()[2*frameBytes:], pcm)
}

// Another source has the hub and Spotify was asked to pause. A track change that was already on its way (its
// "metadata", even its "playing") must not take the hub back: only the listener starting Spotify again does, which is
// a "playing" after the "paused" that answers us, or the Play page's own play button.
func TestATrackChangeAfterPreemptionDoesNotTakeTheHubBack(t *testing.T) {
	b, sink, pauses := testBridge(t)
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() { defer close(done); b.pump(pr) }()
	defer func() { pw.Close(); <-done }()
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(nil))
	sink.last().preempt()
	eventually(t, "pause through the API", func() bool { return pauses.Load() == 1 })

	b.handle("not_playing", raw(nil)) // the track ran out just then
	b.handle("metadata", raw(track2))
	pw.Write(quietPCM(4))
	pw.Write(quietPCM(4))
	b.handle("playing", raw(nil)) // sent before go-librespot got to our pause
	pw.Write(quietPCM(4))
	pw.Write(quietPCM(4))
	wantCalls(t, sink, "open spotify/Spotify", begin1)
	b.handle("paused", raw(nil)) // our pause, acknowledged
	b.handle("metadata", raw(track2))
	pw.Write(quietPCM(4))
	pw.Write(quietPCM(4))
	wantCalls(t, sink, "open spotify/Spotify", begin1)

	b.where = func() (time.Duration, bool) { return 0, false }
	b.handle("playing", raw(nil)) // the listener, in the Spotify app
	wantCalls(t, sink, "open spotify/Spotify", begin1, "open spotify/Spotify", begin2)
}

func TestThePlayButtonTakesTheHubBackAfterPreemption(t *testing.T) {
	sink := &fakeSink{}
	resumed := 0
	b := newBridge(sink, t.Logf, streamer.Controls{Play: func() error { resumed++; return nil }}, func() error { return nil })
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(nil))
	sink.last().preempt()
	eventually(t, "the session to be given up", func() bool { _, playing := b.nowPlaying(); return !playing })
	if err := sink.ctl().Play(); err != nil || resumed != 1 { // before the pause was even acknowledged
		t.Fatalf("Play = %v, passed on %d times", err, resumed)
	}
	b.handle("playing", raw(nil))
	wantCalls(t, sink, "open spotify/Spotify", begin1, "open spotify/Spotify", begin1)
}

// A seek while the pump holds audio it has read but not yet written: that audio is from before the seek and must not
// follow the flush into the hub.
func TestAudioReadBeforeASeekIsNotWrittenAfterIt(t *testing.T) {
	b, sink, w, _ := fifoBridge(t)
	read, goOn := make(chan struct{}, 64), make(chan struct{})
	b.afterRead = func() { read <- struct{}{}; <-goOn }
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(nil))
	old := bytes.Repeat([]byte{0, 1, 1, 1}, 1000)
	w.Write(old)
	<-read // the pump has it in hand
	b.handle("seek", raw(map[string]any{"position": 60000}))
	fresh := bytes.Repeat([]byte{0, 2, 2, 2}, 1000)
	w.Write(fresh)
	close(goOn)
	eventually(t, "the audio after the seek", func() bool { return len(sink.audio()) >= len(fresh) })
	time.Sleep(50 * time.Millisecond)
	if got := sink.audio(); !bytes.Equal(got, fresh) {
		t.Fatalf("the hub got %d bytes starting % x, want only the %d from after the seek", len(got), got[:8], len(fresh))
	}
}

// Asking go-librespot where the track is takes a round trip (up to a second when it is slow): the bridge stays
// usable meanwhile.
func TestThePositionIsAskedForWithoutHoldingTheBridge(t *testing.T) {
	b, sink, _ := testBridge(t)
	asking, answer := make(chan struct{}), make(chan struct{})
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(nil))
	sink.last().preempt()
	eventually(t, "the session to be given up", func() bool { _, playing := b.nowPlaying(); return !playing })
	b.handle("paused", raw(nil))
	b.where = func() (time.Duration, bool) { close(asking); <-answer; return 7 * time.Second, true }
	handled := make(chan struct{})
	go func() { defer close(handled); b.handle("playing", raw(nil)) }()
	<-asking
	free := make(chan struct{})
	go func() { defer close(free); b.nowPlaying() }()
	select {
	case <-free:
	case <-time.After(time.Second):
		t.Error("the bridge is locked while go-librespot is asked for the position")
	}
	close(answer)
	<-handled
	wantCalls(t, sink, "open spotify/Spotify", begin1, "open spotify/Spotify", begin1, "position 7s")
}

// go-librespot closes its end of the pipe at every stop and opens it again at the next play: the pump must hear the
// second writer as it heard the first.
func TestThePumpHearsAWriterThatOpensAfterAnotherClosed(t *testing.T) {
	b, sink, w, path := fifoBridge(t)
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(nil))
	for round := 1; round <= 3; round++ {
		w.Write(quietPCM(1))
		eventually(t, fmt.Sprintf("frame %d", round), func() bool { return len(sink.audio()) == round*frameBytes })
		w.Close()
		time.Sleep(20 * time.Millisecond)
		w = writeEnd(t, path)
	}
}

// go-librespot writes with a blocking write, of whatever size its buffer is. On macOS a pipe takes 8192 bytes, and
// a reader waiting in kqueue (Go's poller) is not woken for a blocked write larger than that: both ends wait for
// ever. The pump does not depend on it.
func TestAWriteLargerThanThePipeIsCarried(t *testing.T) {
	b, sink, w, _ := fifoBridge(t)
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(nil))
	pcm := quietPCM(12500) // 100 kB in one write
	wrote := make(chan struct{})
	go func() { defer close(wrote); w.Write(pcm) }()
	settle(t, sink, len(pcm))
	wantQuiet(t, sink.audio(), pcm)
	<-wrote
}

// A hold that go-librespot never acknowledges does not lock Spotify out: a "playing" well after the pause was asked
// for is the listener's.
func TestAnUnacknowledgedPauseDoesNotLockSpotifyOut(t *testing.T) {
	b, sink, pauses := testBridge(t)
	b.pauseAckWait = 50 * time.Millisecond
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(nil))
	sink.last().preempt()
	eventually(t, "pause through the API", func() bool { return pauses.Load() == 1 })
	b.handle("playing", raw(nil))
	wantCalls(t, sink, "open spotify/Spotify", begin1)
	time.Sleep(60 * time.Millisecond)
	b.where = func() (time.Duration, bool) { return 0, false }
	b.handle("playing", raw(nil))
	wantCalls(t, sink, "open spotify/Spotify", begin1, "open spotify/Spotify", begin1)
}

// Spotify was already paused when another source took the hub: there is no acknowledgement to wait for.
func TestPreemptedWhilePausedResumesOnPlaying(t *testing.T) {
	b, sink, _ := testBridge(t)
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(nil))
	b.handle("paused", raw(nil))
	sink.last().preempt()
	eventually(t, "the session to be given up", func() bool { return b.given() })
	b.where = func() (time.Duration, bool) { return 0, false }
	b.handle("playing", raw(nil))
	wantCalls(t, sink, "open spotify/Spotify", begin1, "pause", "open spotify/Spotify", begin1)
}
