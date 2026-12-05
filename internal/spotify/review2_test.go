package spotify

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/fim/odx/internal/streamer"
)

// The finding: with nothing to read the pump looked at the pipe every 20 ms for ever, playing or not: fifty wake-ups
// a second for as long as the gateway runs. While Spotify is not playing to us it now looks every 250 ms.
func TestAnIdlePumpLooksAtThePipeFourTimesASecond(t *testing.T) {
	b, _, _, _ := fifoBridge(t)
	time.Sleep(600 * time.Millisecond) // the wait has grown to its limit
	before := b.polls.Load()
	time.Sleep(time.Second)
	if n := b.polls.Load() - before; n > 8 {
		t.Fatalf("the pump looked at an empty pipe %d times in a second with nothing playing, want about 4", n)
	}

	// Paused is idle too.
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(nil))
	b.handle("paused", raw(nil))
	time.Sleep(600 * time.Millisecond)
	before = b.polls.Load()
	time.Sleep(time.Second)
	if n := b.polls.Load() - before; n > 8 {
		t.Fatalf("the pump looked at an empty pipe %d times in a second while paused, want about 4", n)
	}
}

// The slow look costs nothing when playback starts: the event that opens the gate wakes the pump.
func TestThePumpWakesAtOnceWhenSpotifyStarts(t *testing.T) {
	for name, wake := range map[string]func(b *bridge){
		"playing":           func(b *bridge) { b.handle("metadata", raw(track1)); b.handle("playing", raw(nil)) },
		"a resume":          func(b *bridge) { b.handle("playing", raw(nil)) },
		"a sidecar started": func(b *bridge) { b.fresh(); b.handle("metadata", raw(track1)) },
	} {
		t.Run(name, func(t *testing.T) {
			b, sink, w, _ := fifoBridge(t)
			b.mu.Lock()
			b.idleSlow = time.Minute // nothing but a wake-up ends this wait
			b.mu.Unlock()
			if name == "a resume" {
				b.handle("metadata", raw(track1))
				b.handle("playing", raw(nil))
				b.handle("paused", raw(nil))
			}
			time.Sleep(700 * time.Millisecond) // the pump is in its long wait
			began := time.Now()
			wake(b)
			pcm := quietPCM(64)
			w.Write(pcm)
			eventually(t, "the audio", func() bool { return len(sink.audio()) == len(pcm) })
			if d := time.Since(began); d > 500*time.Millisecond {
				t.Fatalf("the audio took %v to reach the hub", d)
			}
			wantQuiet(t, sink.audio(), pcm)
		})
	}
}

// The finding: audio nobody wants (another source has the hub and go-librespot has not paused yet, or never does)
// was read as fast as go-librespot could write it, so Spotify ran through the track, and the playlist, at many
// times its speed. It is now read at the pace it would have played.
func TestAudioNobodyWantsIsReadAtItsOwnPace(t *testing.T) {
	b, _, w, _ := fifoBridge(t)
	pcm := quietPCM(2 * 44100) // two seconds
	go w.Write(pcm)
	time.Sleep(500 * time.Millisecond)
	if n := b.discarded.Load(); n > int64(len(pcm))/2 {
		t.Fatalf("%d bytes (%.1f s of audio) were taken from the pipe in half a second with the gate shut", n, float64(n)/(44100*frameBytes))
	}
	// And it does not hold up audio that is wanted: the gate opens, and what follows flows.
	b.handle("metadata", raw(track1))
	b.handle("playing", raw(nil))
	began := time.Now()
	eventually(t, "the rest", func() bool { return b.discarded.Load()+int64(b.heard()) >= int64(len(pcm)) })
	if d := time.Since(began); d > time.Second {
		t.Fatalf("the rest of the audio took %v with the gate open", d)
	}
}

// heard is how many bytes the fake hub has been written.
func (b *bridge) heard() int { return len(b.sink.(*fakeSink).audio()) }

// startTuned is start with the front end adjusted before it runs.
func startTuned(t *testing.T, mode string, tune func(*Frontend)) *harness {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	sink := &fakeSink{}
	f := NewWithOptions(streamer.Config{Name: "odx", Host: "127.0.0.1", Sink: sink, Logf: t.Logf, DataDir: data},
		Options{Binary: self})
	f.env = append(f.env, fakeEnv+"="+mode)
	f.backoffMin, f.backoffMax = 20*time.Millisecond, 50*time.Millisecond
	f.killAfter = 300 * time.Millisecond
	tune(f)
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{t: t, f: f, sink: sink, dir: filepath.Join(data, "spotify"), cancel: cancel, done: make(chan error, 1)}
	go func() { h.done <- f.Run(ctx) }()
	t.Cleanup(h.stop)
	return h
}

// The finding: when reading the pipe failed the pump logged it and ended, and nothing started another: Spotify
// stayed "ready" and silent until the gateway was restarted. Now the status says so, go-librespot is stopped (what
// it had written cannot be counted any more, and a reader that joins mid-frame plays noise), the pipe is opened
// again after a pause and a new go-librespot started, on a frame boundary.
func TestAPipeThatFailsIsOpenedAgainAndSaysSo(t *testing.T) {
	var mu sync.Mutex
	var pipes []*os.File
	var statuses []streamer.Status
	var h *harness
	h = startTuned(t, "ok", func(f *Frontend) {
		f.backoffMin, f.backoffMax = 150*time.Millisecond, 300*time.Millisecond // long enough to see the status
		f.openPipe = func(path string) (*os.File, error) {
			p, err := openFIFO(path)
			mu.Lock()
			pipes = append(pipes, p)
			mu.Unlock()
			return p, err
		}
	})
	h.ready()
	first := h.pid()
	h.emit("metadata", track1)
	h.emit("playing", map[string]any{"resume": false})
	h.fake("/_test/pcm", append(quietPCM(8), 1, 2, 3)) // and part of a frame left in the pump's hands
	eventually(t, "the whole frames", func() bool { return len(h.sink.audio()) == 8*frameBytes })

	// The pipe's descriptor starts failing: a directory is put in its place, and reading one is an error (EISDIR).
	dir, err := syscall.Open(t.TempDir(), syscall.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(dir)
	mu.Lock()
	pipe := pipes[0]
	mu.Unlock()
	rc, err := pipe.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Control(func(fd uintptr) { err = syscall.Dup2(dir, int(fd)) }); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the status to say the pipe failed", func() bool {
		st := h.f.Status()
		mu.Lock()
		statuses = append(statuses, st)
		mu.Unlock()
		return st.State == "error" && strings.Contains(st.Detail, "audio pipe")
	})
	eventually(t, "a new pipe, a new go-librespot, ready", func() bool {
		mu.Lock()
		n := len(pipes)
		mu.Unlock()
		p := h.pid()
		return n >= 2 && p != first && alive(p) && h.f.Status().State == "ready"
	})
	if alive(first) {
		t.Fatal("the go-librespot that wrote to the failed pipe is still running")
	}
	h.emit("metadata", track1)
	h.emit("playing", map[string]any{"resume": false})
	pcm := quietPCM(1000)
	h.fake("/_test/pcm", pcm)
	settle(t, h.sink, 8*frameBytes+len(pcm))
	wantQuiet(t, h.sink.audio()[8*frameBytes:], pcm)
}
