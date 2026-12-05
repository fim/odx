package spotify

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fim/odx/internal/streamer"
)

func testBridge(t *testing.T) (*bridge, *fakeSink, *atomic.Int32) {
	t.Helper()
	sink := &fakeSink{}
	pauses := &atomic.Int32{}
	b := newBridge(sink, t.Logf, streamer.Controls{}, func() error { pauses.Add(1); return nil })
	return b, sink, pauses
}

var (
	track1 = map[string]any{"uri": "spotify:track:1", "name": "So What", "artist_names": []string{"Miles Davis", "John Coltrane"},
		"album_name": "Kind of Blue", "album_cover_url": "https://i.scdn.co/image/abc", "position": 0, "duration": 545000}
	track2 = map[string]any{"uri": "spotify:track:2", "name": "Freddie Freeloader", "artist_names": []string{"Miles Davis"},
		"album_name": "Kind of Blue", "album_cover_url": nil, "position": 0, "duration": 589000}
)

const (
	begin1 = "begin 44100/2/24 So What|Miles Davis, John Coltrane|Kind of Blue|https://i.scdn.co/image/abc|9m5s"
	begin2 = "begin 44100/2/24 Freddie Freeloader|Miles Davis|Kind of Blue||9m49s"
)

func wantCalls(t *testing.T, sink *fakeSink, want ...string) {
	t.Helper()
	if got := sink.calls(); !reflect.DeepEqual(got, want) {
		t.Fatalf("sink calls:\n got %q\nwant %q", got, want)
	}
}

func TestEventsMapToTheSession(t *testing.T) {
	b, sink, _ := testBridge(t)
	b.handle("volume", raw(map[string]any{"value": 40, "max": 100})) // before anything plays: kept for the session
	b.handle("will_play", raw(map[string]any{"uri": "spotify:track:1"}))
	b.handle("metadata", raw(track1))
	wantCalls(t, sink) // nothing opens the hub until Spotify says it plays
	b.handle("playing", raw(map[string]any{"uri": "spotify:track:1", "resume": false}))
	b.handle("paused", raw(map[string]any{"uri": "spotify:track:1"}))
	b.handle("paused", raw(map[string]any{"uri": "spotify:track:1"})) // a repeat is not a second Pause
	b.handle("playing", raw(map[string]any{"uri": "spotify:track:1", "resume": true}))
	b.handle("seek", raw(map[string]any{"uri": "spotify:track:1", "position": 120000, "duration": 545000}))
	b.handle("volume", raw(map[string]any{"value": 25, "max": 50}))
	wantCalls(t, sink, "open spotify/Spotify", "volume 0.40", begin1, "pause", "resume", "flush", "position 2m0s", "volume 0.50")
	if title, playing := b.nowPlaying(); !playing || title != "So What · Miles Davis, John Coltrane" {
		t.Fatalf("nowPlaying = %q, %v", title, playing)
	}
}

func TestNextTrackIsANewBeginGaplessWhenThePreviousOneEnded(t *testing.T) {
	b, sink, _ := testBridge(t)
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(map[string]any{"resume": false}))
	// The track runs out: no flush, the hub joins the next one to it.
	b.handle("not_playing", raw(map[string]any{"uri": "spotify:track:1"}))
	b.handle("will_play", raw(map[string]any{"uri": "spotify:track:2"}))
	b.handle("metadata", raw(track2))
	b.handle("playing", raw(map[string]any{"resume": false}))
	wantCalls(t, sink, "open spotify/Spotify", begin1, begin2)
	// A skip: what the hub still holds of the old track is dropped first.
	b.handle("will_play", raw(map[string]any{"uri": "spotify:track:1"}))
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(map[string]any{"resume": false}))
	wantCalls(t, sink, "open spotify/Spotify", begin1, begin2, "flush", begin1)
}

func TestStoppedAndInactiveEndTheSession(t *testing.T) {
	b, sink, _ := testBridge(t)
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(nil))
	b.handle("not_playing", raw(nil))
	b.handle("stopped", raw(nil)) // the queue ran out: what is buffered plays out
	wantCalls(t, sink, "open spotify/Spotify", begin1, "close")
	if _, playing := b.nowPlaying(); playing {
		t.Fatal("still playing after stopped")
	}
	b.handle("metadata", raw(track2))
	b.handle("playing", raw(nil))
	b.handle("inactive", raw(nil)) // another Spotify device took over: silence now
	wantCalls(t, sink, "open spotify/Spotify", begin1, "close", "open spotify/Spotify", begin2, "flush", "close")
}

func TestPreemptionPausesSpotifyAndStaysQuietUntilItIsStartedAgain(t *testing.T) {
	b, sink, pauses := testBridge(t)
	pr, pw := io.Pipe()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); b.pump(pr) }()
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(nil))
	frame := make([]byte, 8)
	pw.Write(frame)
	eventually(t, "the first frame", func() bool { return len(sink.audio()) == 8 })

	sink.last().preempt()
	eventually(t, "pause through the API", func() bool { return pauses.Load() == 1 })
	b.handle("paused", raw(nil)) // the sidecar's answer to our pause
	pw.Write(frame)              // what was still in the pipe must not take the hub back
	pw.Write(frame)
	wantCalls(t, sink, "open spotify/Spotify", begin1)
	if _, playing := b.nowPlaying(); playing {
		t.Fatal("still playing after being preempted")
	}

	// The listener presses play in Spotify again: a new session, the same track.
	// Nothing said how far the track had got, so go-librespot is asked.
	b.where = func() (time.Duration, bool) { return 95 * time.Second, true }
	b.handle("playing", raw(map[string]any{"resume": true}))
	wantCalls(t, sink, "open spotify/Spotify", begin1, "open spotify/Spotify", begin1, "position 1m35s")
	pw.Write(frame)
	eventually(t, "audio after resuming", func() bool { return len(sink.audio()) == 16 })
	if pauses.Load() != 1 {
		t.Fatalf("paused %d times", pauses.Load())
	}
	pw.Close()
	wg.Wait()
}

func TestPumpOpensTheSessionWhenAudioBeatsThePlayingEvent(t *testing.T) {
	b, sink, _ := testBridge(t)
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() { defer close(done); b.pump(pr) }()
	pcm := make([]byte, 24)
	for i := range 3 { // three frames, L = R = 0x12345690+i
		binary.LittleEndian.PutUint32(pcm[i*8:], uint32(0x12345690+i))
		binary.LittleEndian.PutUint32(pcm[i*8+4:], uint32(0x12345690+i))
	}
	pw.Write(pcm[:8]) // before any metadata: nothing is known to play, so it is dropped
	eventually(t, "the pump to have dropped it", func() bool { return b.discarded.Load() == 8 })
	b.handle("metadata", raw(track1))
	pw.Write(pcm[8:13]) // a read that splits a frame
	pw.Write(pcm[13:])
	eventually(t, "two frames", func() bool { return len(sink.audio()) == 16 })
	wantCalls(t, sink, "open spotify/Spotify", begin1)
	want := make([]byte, 16)
	for i := range 4 {
		binary.LittleEndian.PutUint32(want[i*4:], 0x12345700) // rounded to 24 bits
	}
	if got := sink.audio(); !bytes.Equal(got, want) {
		t.Fatalf("pcm = % x\nwant  % x", got, want)
	}
	b.handle("playing", raw(nil)) // the late event opens nothing new
	wantCalls(t, sink, "open spotify/Spotify", begin1)
	pw.Close()
	<-done
}

func TestRound24(t *testing.T) {
	cases := []struct{ in, want int32 }{
		{0, 0},
		{0x7fffffff, 0x7fffff00}, // full scale does not wrap
		{-0x80000000, -0x80000000},
		{5*256 - 1, 5 * 256}, // go-librespot's float × (2³¹−1), truncated: one below the 24-bit step
		{-5*256 + 1, -5 * 256},
		{0x12345678, 0x12345600},
		{0x12345680, 0x12345700},
		{-0x12345681, -0x12345700},
	}
	for _, c := range cases {
		p := make([]byte, 4)
		binary.LittleEndian.PutUint32(p, uint32(c.in))
		round24(p)
		if got := int32(binary.LittleEndian.Uint32(p)); got != c.want {
			t.Errorf("round24(%#x) = %#x, want %#x", c.in, got, c.want)
		}
	}
}

// A seek while the hub is full: what go-librespot had already written to the pipe is from before the seek and is not
// played, and the frames after it arrive whole even when the dropped part ended inside one.
func TestSeekDropsWhatThePipeHeld(t *testing.T) {
	b, sink, _ := testBridge(t)
	path := filepath.Join(t.TempDir(), "audio.fifo")
	fifo, err := openFIFO(path)
	if err != nil {
		t.Fatal(err)
	}
	w, err := os.OpenFile(path, os.O_WRONLY, 0) // go-librespot's end
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	done := make(chan struct{})
	go func() { defer close(done); b.pump(fifo) }()
	eventually(t, "the pump", b.pumping) // what the pipe holds before it starts is not its to play
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(nil))

	frame := func(v byte) []byte { return []byte{0, v, v, v, 0, v, v, v} }
	hold := make(chan struct{})
	sink.mu.Lock()
	sink.hold = hold
	sink.mu.Unlock()
	w.Write(frame(1))
	eventually(t, "the pump to wait on the full hub", func() bool { return sink.held.Load() == 1 })
	w.Write(append(frame(2), frame(2)[:3]...)) // stale, and it ends inside a frame
	b.handle("seek", raw(map[string]any{"position": 60000}))
	sink.mu.Lock()
	sink.hold = nil
	sink.mu.Unlock()
	close(hold)
	w.Write(append(frame(2)[3:], frame(3)...)) // the rest of the torn frame, then the first one after the seek
	// frame(1) was in a write the flush found waiting for room: the hub drops it with what it had buffered.
	eventually(t, "the frame after the seek", func() bool { return len(sink.audio()) == 8 })
	if got, want := sink.audio(), frame(3); !bytes.Equal(got, want) {
		t.Fatalf("pcm = % x\nwant  % x", got, want)
	}
	// The second flush is the pump's own, for a write that returned after a seek: it cannot know the hub dropped it.
	wantCalls(t, sink, "open spotify/Spotify", begin1, "flush", "position 1m0s", "flush")
	fifo.Close() // and closing the pipe ends the pump
	<-done
}

func TestResetEndsTheSessionAtOnce(t *testing.T) {
	b, sink, _ := testBridge(t)
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(nil))
	b.reset() // the sidecar died
	wantCalls(t, sink, "open spotify/Spotify", begin1, "flush", "close")
	b.handle("paused", raw(nil))
	wantCalls(t, sink, "open spotify/Spotify", begin1, "flush", "close")
}

// Spotify hands a track over mid-way (a transfer from the phone), and seeks while the hub is elsewhere: the hub is
// told where the audio belongs, once, on the track it is true of.
func TestPositionReachesTheSession(t *testing.T) {
	b, sink, _ := testBridge(t)
	asked := 0
	b.where = func() (time.Duration, bool) { asked++; return 0, false }
	mid := map[string]any{"name": "So What", "artist_names": []string{"Miles Davis", "John Coltrane"}, "album_name": "Kind of Blue",
		"album_cover_url": "https://i.scdn.co/image/abc", "position": 83500, "duration": 545000}
	b.handle("metadata", raw(mid))
	b.handle("playing", raw(nil))
	wantCalls(t, sink, "open spotify/Spotify", begin1, "position 1m23.5s")
	// The next track starts at its beginning: Begin already says so.
	b.handle("not_playing", raw(nil))
	b.handle("metadata", raw(track2))
	wantCalls(t, sink, "open spotify/Spotify", begin1, "position 1m23.5s", begin2)
	if asked != 0 {
		t.Fatalf("asked go-librespot %d times for a position the events gave", asked)
	}

	// Another source takes the hub; the listener seeks in the Spotify app while paused, then plays.
	sink.last().preempt()
	eventually(t, "the session to be given up", func() bool { _, playing := b.nowPlaying(); return !playing })
	b.handle("paused", raw(nil)) // go-librespot's answer to our pause
	b.handle("seek", raw(map[string]any{"position": 10000}))
	b.handle("playing", raw(map[string]any{"resume": true}))
	wantCalls(t, sink, "open spotify/Spotify", begin1, "position 1m23.5s", begin2, "open spotify/Spotify", begin2, "position 10s")
}
