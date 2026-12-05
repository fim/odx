package live

import (
	"math"
	"math/cmplx"
	"testing"
)

// Seen live (2026-11-14, a browser's microphone and the DEQX's own streamer): the two clocks do not drift along a
// straight line. They wander by a sample or two over seconds (a browser resampling the microphone to its own clock,
// a streamer buffering), which one line through the alignment points cannot follow. A sample of timing error is 75°
// at 10 kHz, so the treble averaged itself away: coherence fell from 0.5 at 4 kHz to 0 at 12 kHz and the level with
// it. Each block is therefore placed by its own residual lag before it is averaged.
func TestAWanderingClockDoesNotSmearTheTreble(t *testing.T) {
	ref := pink(40*fs, 3, 0, 0)
	eq := peakEQ(1000, 6, 1.4)
	x := make([]float64, len(ref))
	for i, v := range ref {
		x[i] = float64(v)
	}
	y := eq.run(x)
	y32 := make([]float32, len(y))
	for i, v := range y {
		y32[i] = float32(0.5 * v)
	}
	capt := make([]float64, 36*fs)
	for c := range capt {
		// two samples either way, every seven seconds
		pos := float64(c) - 0.5*fs + 2*math.Sin(2*math.Pi*float64(c)/(7*fs))
		if v, ok := interp(y32, pos); ok {
			capt[c] = v
		}
	}
	e, err := New(Config{FS: fs, Inputs: 1}, [][]float32{ref})
	if err != nil {
		t.Fatal(err)
	}
	feed(e, capt, 960)
	if st := e.Status(); !st.Locked {
		t.Fatalf("not locked: %+v", st)
	}
	cv := e.Live(DefaultGrid())
	side := cv.Sides[0]
	for i, f := range cv.Hz {
		if f < 60 || f > 12000 {
			continue
		}
		want := 20*math.Log10(cmplx.Abs(eq.at(f))) - 6.02
		if d := side.DB[i] - want; math.Abs(d) > 1 {
			t.Errorf("%.0f Hz: %.2f dB, want %.2f", f, side.DB[i], want)
		}
		if side.Coh[i] < 0.9 {
			t.Errorf("%.0f Hz: coherence %.3f", f, side.Coh[i])
		}
	}
}
