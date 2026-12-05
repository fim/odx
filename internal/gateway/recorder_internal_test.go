package gateway

import (
	"io"
	"testing"

	"github.com/fim/odx/internal/capture"
)

// countingStream delivers n samples numbered from 0, then EOF.
type countingStream struct{ at, n int }

func (s *countingStream) Read(p []float64) (int, error) {
	k := 0
	for ; k < len(p) && s.at < s.n; k++ {
		p[k] = float64(s.at)
		s.at++
	}
	if s.at >= s.n {
		return k, io.EOF
	}
	return k, nil
}
func (s *countingStream) Rate() int              { return 48000 }
func (s *countingStream) Device() capture.Device { return capture.Device{} }
func (s *countingStream) Close() error           { return nil }

// However long the streamer took to start, the recorder keeps the newest samples: the sweep ends just before the
// recording stops, so it is always in them.
func TestRecorderKeepsTheNewestSamples(t *testing.T) {
	rc := &recorder{limit: 1000, first: make(chan struct{})}
	if err := rc.run(&countingStream{n: 5555}); err != nil {
		t.Fatal(err)
	}
	got := rc.samples()
	if len(got) != 1000 || got[0] != 4555 || got[999] != 5554 {
		t.Fatalf("%d samples, %v … %v", len(got), got[0], got[len(got)-1])
	}
	short := &recorder{limit: 1000, first: make(chan struct{})}
	_ = short.run(&countingStream{n: 10})
	if s := short.samples(); len(s) != 10 || s[0] != 0 {
		t.Fatalf("short recording %v", s)
	}
}
