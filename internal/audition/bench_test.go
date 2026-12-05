package audition

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/fim/odx/internal/unit"
)

// BenchmarkEngine runs 4096-tap filters made at 48 kHz (resampled to the stream's rate, so 8192 taps at 96 kHz)
// on stereo music in the hub's 50 ms chunks, with a room EQ of five bands, and reports how many times faster than
// real time it runs: one filtered branch (steady), and both during a crossfade (the worst case, as if the listener
// switched without pause).
func BenchmarkEngine(b *testing.B) {
	r := rand.New(rand.NewPCG(1, 1))
	quiet := func() []float64 { // noise taps scaled to a few dB of peak gain, as a correction's
		h := noise(r, 4096)
		for i := range h {
			h[i] *= 0.01
		}
		h[240] = 1
		return h
	}
	f := func() Filter { return Filter{Rate: 48000, L: quiet(), R: quiet()} }
	eq := []unit.Band{{Fc: 40, DB: -6, Q: 4}, {Fc: 63, DB: -4, Q: 5}, {Fc: 120, DB: -3, Q: 3}, {Fc: 250, DB: 2, Q: 1}, {Fc: 2000, DB: -1, Q: 2}}
	for _, rate := range []int{44100, 48000, 96000, 192000} {
		for _, both := range []bool{false, true} {
			name := fmt.Sprintf("%dHz/steady", rate)
			if both {
				name = fmt.Sprintf("%dHz/crossfading", rate)
			}
			b.Run(name, func(b *testing.B) {
				e, err := New(Config{Installed: f(), Candidate: f(), EQ: eq, Fade: time.Hour}) // a fade that never ends
				if err != nil {
					b.Fatal(err)
				}
				e.Force(Installed)
				if both {
					e.Select(Candidate)
				}
				chunk := rate / 20
				in := pcm(noise(r, chunk), noise(r, chunk))
				e.Process(rate, in) // prepare the rate outside the timing
				b.SetBytes(int64(len(in)))
				b.ResetTimer()
				start := time.Now()
				for i := 0; i < b.N; i++ {
					e.Process(rate, in)
				}
				audio := float64(b.N) * 0.05
				b.ReportMetric(audio/time.Since(start).Seconds(), "x-realtime")
			})
		}
	}
}
