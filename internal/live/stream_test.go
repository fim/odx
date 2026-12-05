package live

import (
	"math"
	"testing"
)

// A streamed reference: the engine is given what plays as it plays (a little before the microphone hears it), keeps
// only the recent past, and measures as it does with a whole track.
func TestAStreamedReferenceLocksAndMeasures(t *testing.T) {
	const seconds = 44
	ref := pink(seconds*fs, 3, 0, 0)
	identity := func(x []float64) []float64 { return x }
	// The room: half the level, heard 2.3 s after the reference says (an output's delay the hub misjudged), the
	// microphone's clock 20 ppm fast.
	capt := room(ref, identity, 0.5, 2.3*fs, 20, -80, (seconds-4)*fs)
	e, err := NewStream(Config{RealignEvery: 1})
	if err != nil {
		t.Fatal(err)
	}
	e.SetState("a")
	const step = fs / 10
	lead := fs // the reference runs a second ahead of the recording
	fed := 0
	for c := 0; c < len(capt); c += step {
		for fed < min(c+step+lead, len(ref)) {
			n := min(4096, len(ref)-fed)
			e.WriteRef(ref[fed : fed+n])
			fed += n
		}
		e.Write(capt[c:min(c+step, len(capt))])
	}
	st := e.Status()
	if !st.Locked || st.Blocks < 20 {
		t.Fatalf("status %+v", st)
	}
	if math.Abs(st.DriftPPM-20) > 5 {
		t.Errorf("drift %.1f ppm, want 20", st.DriftPPM)
	}
	if held := len(e.ref[0]); held > (refKeepSeconds+refTrimSeconds+1)*fs {
		t.Errorf("the engine holds %.1f s of reference", float64(held)/fs)
	}
	if e.refBase == 0 {
		t.Error("nothing of the reference was dropped in 44 s: the test does not reach the trimming")
	}
	c, secs, ok := e.Snapshot("a", DefaultGrid())
	if !ok || secs < 10 {
		t.Fatalf("snapshot: %v, %.1f s", ok, secs)
	}
	for i, hz := range c.Hz {
		if hz < 100 || hz > 10000 {
			continue
		}
		if db := c.Sides[0].DB[i]; math.Abs(db+6.02) > 0.5 {
			t.Fatalf("%.0f Hz: %.2f dB, want −6", hz, db)
		}
		if c.Sides[0].Coh[i] < 0.9 {
			t.Fatalf("%.0f Hz: coherence %.2f", hz, c.Sides[0].Coh[i])
		}
	}
}

func TestAStreamedReferenceWithTwoInputs(t *testing.T) {
	e, err := NewStream(Config{Inputs: 2})
	if err != nil {
		t.Fatal(err)
	}
	l, r := pink(fs, 1, 0, 0), pink(fs, 2, 0, 0)
	e.WriteRef(l, r)
	if len(e.mono) != fs || e.mono[100] != l[100]+r[100] {
		t.Fatal("the alignment's sum is not the channels' sum")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("one channel for two inputs was accepted")
		}
	}()
	e.WriteRef(l)
}

func TestSilenceBeforeAStreamedReferenceIsNotAMatch(t *testing.T) {
	e, _ := NewStream(Config{})
	e.Write(make([]float64, 5*fs)) // the microphone runs, nothing plays yet
	if e.Status().Locked {
		t.Fatal("locked onto nothing")
	}
}
