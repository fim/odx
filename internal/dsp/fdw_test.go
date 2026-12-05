package dsp

import (
	"math"
	"math/cmplx"
	"testing"
)

const fdwFS = 48000

// peaking is the impulse response of an RBJ peaking biquad (gainDB at hz, quality q), n samples long: a minimum-phase
// resonance standing in for a room mode, which rings for about q/(π·hz) seconds.
func peaking(hz, gainDB, q float64, n int) []float64 {
	a := math.Pow(10, gainDB/40)
	w := 2 * math.Pi * hz / fdwFS
	alpha := math.Sin(w) / (2 * q)
	b0, b1, b2 := 1+alpha*a, -2*math.Cos(w), 1-alpha*a
	a0, a1, a2 := 1+alpha/a, -2*math.Cos(w), 1-alpha/a
	out := make([]float64, n)
	var x1, x2, y1, y2 float64
	for i := range out {
		x := 0.0
		if i == 0 {
			x = 1
		}
		y := (b0*x + b1*x1 + b2*x2 - a1*y1 - a2*y2) / a0
		out[i], x2, x1, y2, y1 = y, x1, x, y1, y
	}
	return out
}

// shifted is h delayed by d samples, n long.
func shifted(h []float64, d, n int) []float64 {
	out := make([]float64, n)
	copy(out[d:], h)
	return out
}

func logGrid(lo, hi float64, perOct int) []float64 {
	var out []float64
	for f := lo; f <= hi; f *= math.Pow(2, 1/float64(perOct)) {
		out = append(out, f)
	}
	return out
}

func db(c complex128) float64 { return 20 * math.Log10(cmplx.Abs(c)) }

// A unit impulse at the reference sample is flat at 0 dB with no phase, whatever the window.
func TestFDWOfAnImpulseIsFlat(t *testing.T) {
	h := make([]float64, fdwFS)
	h[500] = 1
	hz := logGrid(20, 20000, 6)
	got, err := FDW(h, fdwFS, 500, hz, DefaultFDW())
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range got.H {
		if math.Abs(db(c)) > 1e-9 || math.Abs(cmplx.Phase(c)) > 1e-9 {
			t.Fatalf("%.0f Hz: %.3f dB, %.3f rad", hz[i], db(c), cmplx.Phase(c))
		}
	}
}

// The direct sound and a reflection 5 ms later at half its level comb the response by +3.5/−6 dB every 200 Hz.
// The frequency-dependent window must leave the comb in the bass (the window there is many times 5 ms long) and
// take it out in the treble (shorter than 5 ms), while a room mode at 40 Hz (a +10 dB, Q 5 resonance) keeps its
// height: the window is long enough at 40 Hz to hold its ringing.
func TestFDWRemovesTheReflectionAtHighFrequenciesAndKeepsTheModeAtLow(t *testing.T) {
	const ref, n = 1000, fdwFS // a second of record
	mode := peaking(40, 10, 5, n)
	h := make([]float64, n)
	for i, v := range shifted(mode, ref, n) {
		h[i] += v
	}
	for i, v := range shifted(mode, ref+fdwFS*5/1000, n) {
		h[i] += 0.5 * v
	}
	hz := logGrid(20, 20000, 48)
	got, err := FDW(h, fdwFS, ref, hz, DefaultFDW())
	if err != nil {
		t.Fatal(err)
	}
	ripple := func(lo, hi float64) (minDB, maxDB float64) {
		minDB, maxDB = math.Inf(1), math.Inf(-1)
		for i, f := range hz {
			if f >= lo && f <= hi {
				minDB, maxDB = math.Min(minDB, db(got.H[i])), math.Max(maxDB, db(got.H[i]))
			}
		}
		return
	}
	if lo, hi := ripple(3000, 20000); hi-lo > 1 {
		t.Errorf("3–20 kHz: the reflection's comb survived the window (%.2f to %.2f dB)", lo, hi)
	}
	if lo, hi := ripple(150, 400); hi-lo < 4 {
		t.Errorf("150–400 Hz: the comb should still be there (%.2f to %.2f dB)", lo, hi)
	}
	// At 40 Hz the reflection adds in phase almost (5 ms is 0.2 cycles: |1 + 0.5·e^{-j0.4π}| = 1.27, +2.1 dB).
	want := 10 + 20*math.Log10(cmplx.Abs(1+0.5*cmplx.Rect(1, -2*math.Pi*40*0.005)))
	i40 := 0
	for i, f := range hz {
		if math.Abs(f-40) < math.Abs(hz[i40]-40) {
			i40 = i
		}
	}
	if d := db(got.H[i40]) - want; math.Abs(d) > 1.5 {
		t.Errorf("40 Hz mode: %.2f dB, want %.2f ±1.5", db(got.H[i40]), want)
	}
}

// The window's length in cycles runs from Low at 20 Hz to High at 20 kHz, straight in log frequency, and a record
// too short for it cuts it to what is there; Cycles reports what each frequency got.
func TestFDWCyclesTaperAndAreCappedByTheRecord(t *testing.T) {
	h := make([]float64, 10000) // 200 ms after the reference at sample 400
	h[400] = 1
	p := FDWParams{Low: 15, High: 5}
	hz := []float64{20, 200, 632.46, 20000, 22000}
	got, err := FDW(h, fdwFS, 400, hz, p)
	if err != nil {
		t.Fatal(err)
	}
	// 20 Hz asks 750 ms; the record holds 9600 samples (200 ms): 4 cycles. 632 Hz is halfway: 10 cycles. Above
	// 20 kHz the count holds.
	for i, want := range []float64{4, 15 - 10.0/3, 10, 5, 5} {
		if math.Abs(got.Cycles[i]-want) > 0.6*hz[i]/fdwFS { // the window is a whole number of samples

			t.Errorf("cycles[%d] = %.3f, want %.3f", i, got.Cycles[i], want)
		}
	}
}

func TestFDWRefusesBadInput(t *testing.T) {
	h := make([]float64, 1000)
	h[10] = 1
	for name, c := range map[string]struct {
		ref int
		hz  []float64
		p   FDWParams
	}{
		"ref outside":    {2000, []float64{100}, DefaultFDW()},
		"no cycles":      {10, []float64{100}, FDWParams{Low: 0, High: 5}},
		"too many":       {10, []float64{100}, FDWParams{Low: 15, High: MaxFDWCycles + 1}},
		"above nyquist":  {10, []float64{30000}, DefaultFDW()},
		"zero frequency": {10, []float64{0}, DefaultFDW()},
		"no frequencies": {10, nil, DefaultFDW()},
	} {
		if _, err := FDW(h, fdwFS, c.ref, c.hz, c.p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
