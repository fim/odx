package measure

import (
	"encoding/json"
	"math"
	"math/rand"
	"testing"
)

// sweepPeriod builds a log sweep of n samples (the shape of the unit's one-second chirp) at int32 full scale.
func sweepPeriod(n, fs int) []float64 {
	c := make([]float64, n)
	f1, f2 := 20.0, 20000.0
	T := float64(n) / float64(fs)
	k := math.Log(f2 / f1)
	for i := range c {
		t := float64(i) / float64(fs)
		c[i] = 0.5 * int32FS * math.Sin(2*math.Pi*f1*T/k*(math.Exp(t/T*k)-1))
	}
	// Like the unit's, the sweep has (almost) no DC: its bin 0 is the weakest in the spectrum.
	var mean float64
	for _, v := range c {
		mean += v
	}
	mean /= float64(n)
	for i := range c {
		c[i] -= mean - 1e-6*int32FS
	}
	return c
}

// circular convolves x with h over the length of x, as a periodic sweep is heard.
func circular(x, h []float64) []float64 {
	n := len(x)
	out := make([]float64, n)
	for j, hv := range h {
		if hv == 0 {
			continue
		}
		for i := range out {
			out[(i+j)%n] += x[i] * hv
		}
	}
	return out
}

func resultJSON(t *testing.T, row int, mic, chirp, unitH []float64) json.RawMessage {
	t.Helper()
	mics := make([][]float64, 8)
	hs := make([][]float64, 8)
	for i := range mics {
		mics[i] = make([]float64, len(mic))
		hs[i] = make([]float64, len(unitH))
	}
	mics[row], hs[row] = mic, unitH
	b, err := json.Marshal(map[string]any{"error": 0, "mics": mics, "h": hs, "chirp": chirp})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const testTaps = 1600

// A woofer measured near-field gives the mic almost nothing above a few hundred hertz, and the unit's impulse model
// then returns noise (seen live 2026-11-09). Deconvolving the mic recording by the sweep ourselves still finds it.
func TestParseResultFallsBackToItsOwnDeconvolutionWhenTheUnitsModelIsNoise(t *testing.T) {
	const n, fs = 4800, 48000
	chirp := sweepPeriod(n, fs)
	truth := make([]float64, 400) // a low-passed impulse arriving at sample 144
	for i := range truth {
		if i >= 144 {
			truth[i] = 0.05 * math.Exp(-float64(i-144)/40) * math.Cos(float64(i-144)/30)
		}
	}
	mic := circular(chirp, truth)
	for i := range mic {
		mic[i] -= 0.12 * int32FS // the mic input sat at a constant −18 dBFS during the live woofer sweeps
	}
	rng := rand.New(rand.NewSource(2))
	noise := make([]float64, testTaps)
	for i := range noise {
		noise[i] = 1e-3 * rng.NormFloat64()
	}
	im, err := ParseResult(resultJSON(t, 3, mic, chirp, noise), 3, fs)
	if err != nil {
		t.Fatal(err)
	}
	if im.Method != MethodOwn {
		t.Fatalf("method %q, want %q", im.Method, MethodOwn)
	}
	if len(im.H) != testTaps {
		t.Fatalf("%d taps, want the unit's %d", len(im.H), testTaps)
	}
	if p, _ := peak(im.H); p < 143 || p > 146 {
		t.Fatalf("peak at %d, want about 144 (the unit's time reference)", p)
	}
	for i, want := range truth {
		if math.Abs(im.H[i]-want) > 2e-3 {
			t.Fatalf("h[%d] = %g, want %g", i, im.H[i], want)
		}
	}
}

func TestParseResultKeepsTheUnitsImpulseWhenItIsClean(t *testing.T) {
	const n, fs = 4800, 48000
	chirp := sweepPeriod(n, fs)
	truth := make([]float64, testTaps)
	truth[144] = -0.03
	mic := circular(chirp, truth)
	im, err := ParseResult(resultJSON(t, 2, mic, chirp, truth), 2, fs)
	if err != nil {
		t.Fatal(err)
	}
	if im.Method != MethodUnit || im.H[144] != -0.03 {
		t.Fatalf("method %q h[144] %g, want the unit's impulse untouched", im.Method, im.H[144])
	}
}

// Results without a usable chirp (older fixtures, a truncated reply) keep the unit's impulse.
func TestParseResultWithoutAChirpUsesTheUnitsImpulse(t *testing.T) {
	h := make([]float64, testTaps)
	h[144] = 0.02
	im, err := ParseResult(resultJSON(t, 2, make([]float64, 10), []float64{1, 2}, h), 2, 48000)
	if err != nil {
		t.Fatal(err)
	}
	if im.Method != MethodUnit {
		t.Fatalf("method %q, want %q", im.Method, MethodUnit)
	}
}
