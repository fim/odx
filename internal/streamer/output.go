package streamer

import (
	"errors"
	"sync"
	"time"
)

// Output is where the hub plays: the wired CoreAudio device or the wireless HTTP stream. The hub calls one output
// from one goroutine at a time, except Stop, which may come from another to unblock a Write, and may come twice.
type Output interface {
	// Start prepares the output for PCM in f (s32le interleaved stereo at f.Rate). The hub stops and starts the
	// output again when the rate changes, so nothing has to be resampled.
	Start(f Format) error
	// Write plays whole frames, blocking so that the output's clock paces the hub.
	Write(p []byte) (int, error)
	// Delay is how long after Write returns the last frame written is heard, as best the output knows.
	Delay() time.Duration
	// Stop ends playback, letting what the output still holds play out where it can.
	Stop() error
}

// Errors the hub returns besides ErrPreempted.
var (
	// ErrFormat: a format the hub cannot play (Format.Valid).
	ErrFormat = errors.New("streamer: not a format the hub plays")
	// ErrClosed: the hub was shut down.
	ErrClosed = errors.New("streamer: the hub is closed")
	// ErrNoSession: a control with nothing playing.
	ErrNoSession = errors.New("streamer: nothing is playing")
	// ErrNoControl: the source playing does not offer that control.
	ErrNoControl = errors.New("streamer: the source does not offer that control")
	// ErrBadControl: not a control at all.
	ErrBadControl = errors.New("streamer: unknown control")
)

// Volume modes: what the hub does with the level a controller asks for (Session.Volume).
const (
	VolumeFixed = "fixed" // ignore it: the DEQX's own volume is the only one
	VolumeDown  = "down"  // attenuate digitally, never above unity
)

// nullOutput is what the hub plays to while no output is selected: it discards the audio at the audio's own pace, so
// a source is not stalled forever and its controller shows time passing; the state says that nothing is heard.
type nullOutput struct {
	mu     sync.Mutex
	rate   int
	start  time.Time
	frames int64
	stop   chan struct{}
}

func (n *nullOutput) Start(f Format) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.rate, n.frames, n.start, n.stop = f.Rate, 0, time.Time{}, make(chan struct{})
	return nil
}

func (n *nullOutput) Write(p []byte) (int, error) {
	n.mu.Lock()
	now := time.Now()
	due := n.start.Add(time.Duration(n.frames) * time.Second / time.Duration(max(n.rate, 1)))
	if n.start.IsZero() || now.Sub(due) > 100*time.Millisecond { // the first write, or after a pause: a new clock
		n.start, n.frames, due = now, 0, now
	}
	n.frames += int64(len(p) / 8)
	stop := n.stop
	n.mu.Unlock()
	if wait := due.Sub(now); wait > 0 {
		select {
		case <-time.After(wait):
		case <-stop:
			return 0, ErrClosed
		}
	}
	return len(p), nil
}

func (n *nullOutput) Delay() time.Duration { return 0 }

func (n *nullOutput) Stop() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stop != nil {
		select {
		case <-n.stop:
		default:
			close(n.stop)
		}
	}
	return nil
}
