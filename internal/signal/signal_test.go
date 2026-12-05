package signal_test

import (
	"math"
	"math/cmplx"
	"testing"

	"github.com/fim/odx/internal/dsp"
	"github.com/fim/odx/internal/signal"
)

func rmsDB(x []float64) float64 {
	var s float64
	for _, v := range x {
		s += v * v
	}
	return 10 * math.Log10(s/float64(len(x)))
}

func peak(x []float64) float64 {
	var m float64
	for _, v := range x {
		m = math.Max(m, math.Abs(v))
	}
	return m
}

// bandPower is the power of x between lo and hi Hz.
func bandPower(x []float64, fs int, lo, hi float64) float64 {
	n := dsp.NextPow2(len(x))
	a := make([]complex128, n)
	for i, v := range x {
		a[i] = complex(v, 0)
	}
	dsp.FFT(a)
	var p float64
	for k := 1; k < n/2; k++ {
		f := float64(k) * float64(fs) / float64(n)
		if f >= lo && f < hi {
			p += math.Pow(cmplx.Abs(a[k]), 2)
		}
	}
	return p
}

func TestPinkNoiseFallsThreeDBPerOctaveAtItsLevel(t *testing.T) {
	p := signal.Noise{FS: 48000, Seconds: 10, LevelDB: -20, From: 20, To: 20000}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	x := p.Samples()
	if len(x) != 480000 {
		t.Fatalf("%d samples", len(x))
	}
	// Measured away from the fades, which are a few ms at each end.
	if got := rmsDB(x[4800 : len(x)-4800]); math.Abs(got-(-20)) > 0.3 {
		t.Fatalf("RMS %.2f dBFS, want -20", got)
	}
	if pk := peak(x); pk >= 1 {
		t.Fatalf("peak %.3f clips", pk)
	}
	// Pink: equal power per octave.
	ref := bandPower(x, 48000, 250, 500)
	for _, lo := range []float64{40, 80, 1000, 4000, 8000} {
		d := 10 * math.Log10(bandPower(x, 48000, lo, 2*lo)/ref)
		if math.Abs(d) > 0.5 {
			t.Errorf("octave from %g Hz: %+.2f dB against 250-500 Hz", lo, d)
		}
	}
	// Nothing below From.
	if d := 10 * math.Log10(bandPower(x, 48000, 2, 10)/ref); d > -30 {
		t.Errorf("2-10 Hz at %.1f dB", d)
	}
	// Deterministic: the same parameters give the same file.
	y := p.Samples()
	for i := range x {
		if x[i] != y[i] {
			t.Fatal("noise differs between calls")
		}
	}
}

func TestNoiseRefusesLevelsThatWouldClip(t *testing.T) {
	for _, p := range []signal.Noise{
		{FS: 48000, Seconds: 5, LevelDB: -3, From: 20, To: 20000},
		{FS: 48000, Seconds: 0, LevelDB: -20, From: 20, To: 20000},
		{FS: 48000, Seconds: 5, LevelDB: -20, From: 20, To: 30000},
		{FS: 12345, Seconds: 5, LevelDB: -20, From: 20, To: 2000},
	} {
		if err := p.Validate(); err == nil {
			t.Errorf("%+v accepted", p)
		}
	}
}

func TestToneIsTheAskedFrequencyAndLevel(t *testing.T) {
	p := signal.Tone{FS: 48000, Hz: 1000, Seconds: 2, LevelDB: -12}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	x := p.Samples()
	if pk := 20 * math.Log10(peak(x)); math.Abs(pk-(-12)) > 0.01 {
		t.Fatalf("peak %.3f dBFS", pk)
	}
	// The file's ends (fades) leak a little into nearby bins of an unwindowed FFT; ±10 % holds the tone.
	if in, out := bandPower(x, 48000, 900, 1100), bandPower(x, 48000, 20, 900)+bandPower(x, 48000, 1100, 24000); 10*math.Log10(in/out) < 40 {
		t.Fatalf("tone not pure: %.1f dB above the rest", 10*math.Log10(in/out))
	}
	if x[0] != 0 || math.Abs(x[len(x)-1]) > 1e-9 {
		t.Fatal("tone not faded")
	}
	if err := (signal.Tone{FS: 48000, Hz: 25000, Seconds: 2, LevelDB: -12}).Validate(); err == nil {
		t.Fatal("tone above Nyquist accepted")
	}
}

func TestStereoPutsTheSignalOnOneSide(t *testing.T) {
	x := []float64{1, 2}
	for _, c := range []struct {
		ch   string
		l, r float64
	}{{"L", 1, 0}, {"R", 0, 1}, {"LR", 1, 1}, {"", 1, 1}} {
		chans, err := signal.Stereo(x, c.ch)
		if err != nil {
			t.Fatal(err)
		}
		if chans[0][0] != c.l || chans[1][0] != c.r {
			t.Errorf("%q: %v", c.ch, chans)
		}
	}
	if _, err := signal.Stereo(x, "C"); err == nil {
		t.Error("ch=C accepted")
	}
}
