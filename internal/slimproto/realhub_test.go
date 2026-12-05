package slimproto

import (
	"io"
	"sync"
	"testing"
	"time"

	"github.com/fim/odx/internal/streamer"
)

// gatedOutput is an output for the real hub that plays nothing: each Write waits for a token, so the test decides
// how far the output has got.
type gatedOutput struct {
	gate    chan struct{}
	mu      sync.Mutex
	stopped chan struct{}
}

func (o *gatedOutput) Start(streamer.Format) error {
	o.mu.Lock()
	o.stopped = make(chan struct{})
	o.mu.Unlock()
	return nil
}

func (o *gatedOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	stopped := o.stopped
	o.mu.Unlock()
	select {
	case <-o.gate:
		return len(p), nil
	case <-stopped:
		return 0, io.ErrClosedPipe
	}
}

func (o *gatedOutput) Delay() time.Duration { return 0 }

func (o *gatedOutput) Stop() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	select {
	case <-o.stopped:
	default:
		close(o.stopped)
	}
	return nil
}

// Against the hub itself, not the fake: a short track queued gaplessly behind one still in the hub's buffer is
// started when the output reaches it, and playback ends when it, not its predecessor, has played out.
func TestGaplessJoinOnTheRealHub(t *testing.T) {
	out := &gatedOutput{gate: make(chan struct{})}
	hub := streamer.NewHub(streamer.HubConfig{})
	t.Cleanup(hub.Close)
	hub.SetOutput("wired", out)
	e := &env{t: t, srv: newFakeServer(t), sink: &fakeSink{}, hub: hub, dec: &fakeDecoder{}, dir: t.TempDir()}
	e.run(WithServer(e.srv.addr()))
	c, _ := e.connect()
	step := func() { // the output takes one 50 ms chunk
		t.Helper()
		select {
		case out.gate <- struct{}{}:
		case <-time.After(wait):
			t.Fatal("the hub has nothing for its output")
		}
	}

	sc := e.play(c)
	sc.send([]byte(okHeaders))
	sc.send(fakeEncoded(44100, 16, 2, pcm(3*2205, 1))) // three chunks
	c.expect("STMf", "STMc", "STMh")
	step()
	c.expect("STMs")
	sc.close()
	c.expect("STMd")
	sc2 := e.play(c)
	sc2.send([]byte(okHeaders))
	sc2.send(fakeEncoded(44100, 16, 2, pcm(500, 9000))) // far shorter than what the hub still holds of the first
	sc2.close()
	c.expect("STMf", "STMc", "STMh", "STMd")
	noEvents(t, c, 100*time.Millisecond, "with most of the first track still to play")
	if st := c.timer(1); st.elapsedMs != 50 {
		t.Fatalf("elapsed %d ms, want the first track's 50", st.elapsedMs)
	}
	// The output takes the rest of the first track, chunk by chunk (however the hub cut it): its elapsed time runs
	// to its end, and nothing else is reported on the way.
	for n := 0; ; n++ {
		step()
		var ms uint32
		for until := time.Now().Add(100 * time.Millisecond); time.Now().Before(until) && ms != 150; {
			ms = c.timer(2).elapsedMs
		}
		if ms == 150 {
			break
		}
		if ms > 150 || n > 8 {
			t.Fatalf("elapsed %d ms after %d more chunks, want to arrive at the first track's 150", ms, n+1)
		}
	}
	// The first track is out; the hub's pump now holds the second track's one chunk at the output, unplayed.
	noEvents(t, c, 100*time.Millisecond, "before any of the second track has left for the output")
	if hub.State().Session == nil {
		t.Fatal("the session was closed before the second track played")
	}
	step()
	if st := c.expect("STMs"); st.elapsedMs > 12 {
		t.Fatalf("elapsed %d ms as the second track starts, want its own (at most its 11 ms)", st.elapsedMs)
	}
	c.expect("STMu")
	eventually(t, "the session ends", func() bool { return hub.State().Session == nil })
}
