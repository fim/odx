package live

import (
	"math"
	"math/cmplx"
	"testing"
)

// A recording that loses a few milliseconds now and then (seen live: a browser dropped a 128-frame quantum every ten
// seconds or so) is a step in the timing, not a clock running fast or slow. The engine follows each step and keeps
// its clock: before, a line fitted across the steps ran to the drift limit (−500 ppm for clocks ~2 ppm apart), the
// lock was lost and found over and over, and nothing above a few kHz stayed coherent.
func TestStepsInTheRecordingAreFollowedNotFittedAsDrift(t *testing.T) {
	ref := pink(70*fs, 9, 0, 0)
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
	capt := make([]float64, 0, 64*fs)
	pos := 0.5 * fs // the music reaches the microphone half a second in; each lost quantum brings it nearer
	for c := 0; len(capt) < 64*fs; c++ {
		if c > 0 && c%(11*fs) == 0 {
			pos -= 128 // the recording loses a quantum: what it holds next was played 128 samples later
		}
		v, _ := interp(y32, float64(c)-pos)
		capt = append(capt, v)
	}
	e, err := New(Config{FS: fs, Inputs: 1}, [][]float32{ref})
	if err != nil {
		t.Fatal(err)
	}
	feed(e, capt, 960)
	st := e.Status()
	if !st.Locked {
		t.Fatalf("not locked at the end: %+v", st)
	}
	if math.Abs(st.DriftPPM) > 5 {
		t.Errorf("drift read %.1f ppm for clocks that run together", st.DriftPPM)
	}
	cv := e.Live(DefaultGrid())
	side := cv.Sides[0]
	for i, f := range cv.Hz {
		if f < 100 || f > 12000 {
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
