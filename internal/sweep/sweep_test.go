package sweep

import (
	"math"
	"math/cmplx"
	"testing"

	"github.com/fim/odx/internal/dsp"
)

func TestDefaultsAreValidAndSynchronised(t *testing.T) {
	p := Defaults()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	// Synchronised sweep (Novak): f1·L is a whole number, so every harmonic starts in phase with the fundamental.
	l := p.Rate()
	if k := p.From * l; math.Abs(k-math.Round(k)) > 1e-9 {
		t.Fatalf("f1·L = %v, not a whole number", k)
	}
	if d := math.Abs(p.Duration() - p.Seconds); d > 1/p.From*math.Log(p.To/p.From) {
		t.Fatalf("duration %v strays from the requested %v by more than one rounding step", p.Duration(), p.Seconds)
	}
}

func TestValidateRefusesNonsense(t *testing.T) {
	for name, mod := range map[string]func(*Params){
		"rate":       func(p *Params) { p.FS = 22050 },
		"from 0":     func(p *Params) { p.From = 0 },
		"to above":   func(p *Params) { p.To = 30000 },
		"narrow":     func(p *Params) { p.To = p.From * 1.5 },
		"short":      func(p *Params) { p.Seconds = 0.2 },
		"long":       func(p *Params) { p.Seconds = 60 },
		"loud":       func(p *Params) { p.LevelDB = 1 },
		"fades":      func(p *Params) { p.FadeIn, p.FadeOut = 3, 3 },
		"silence":    func(p *Params) { p.Silence = -1 },
		"tail":       func(p *Params) { p.Tail = 30 },
		"nan":        func(p *Params) { p.LevelDB = math.NaN() },
		"neg fade":   func(p *Params) { p.FadeOut = -0.1 },
		"from > to":  func(p *Params) { p.From, p.To = 1000, 100 },
		"slow start": func(p *Params) { p.From, p.Seconds = 1, 1 }, // f1·L rounds up to 1: the sweep would last 9.9 s
		"inf length": func(p *Params) { p.Seconds = math.Inf(1) },
	} {
		p := Defaults()
		mod(&p)
		if err := p.Validate(); err == nil {
			t.Errorf("%s: accepted %+v", name, p)
		}
	}
}

func TestSweepFollowsTheExponentialLaw(t *testing.T) {
	p := Defaults()
	p.FadeIn, p.FadeOut = 0, 0
	x := p.Sweep()
	if len(x) != int(math.Round(p.Duration()*float64(p.FS))) {
		t.Fatalf("%d samples for %.4f s", len(x), p.Duration())
	}
	// Instantaneous frequency f(t) = f1·exp(t/L): count zero crossings over a short stretch around t.
	l := p.Rate()
	for _, at := range []float64{0.5, 2, 4} {
		n0 := int(at * float64(p.FS))
		span := 2400
		var first, last float64 // interpolated zero-crossing times, in samples
		zc := 0
		for i := n0; i < n0+span; i++ {
			if (x[i] < 0) != (x[i+1] < 0) {
				c := float64(i) + x[i]/(x[i]-x[i+1])
				if zc == 0 {
					first = c
				}
				last = c
				zc++
			}
		}
		got := float64(zc-1) / 2 / ((last - first) / float64(p.FS))
		mid := (first + last) / 2 / float64(p.FS)
		want := p.From * math.Exp(mid/l)
		if math.Abs(got-want)/want > 0.01 {
			t.Errorf("at %.1f s: %.1f Hz, want %.1f", at, got, want)
		}
	}
	// Peak amplitude is the requested level; a synchronised sweep starts at a zero.
	pk := peakAbs(x)
	if math.Abs(20*math.Log10(pk)-p.LevelDB) > 0.01 {
		t.Fatalf("peak %.3f dBFS, want %.1f", 20*math.Log10(pk), p.LevelDB)
	}
	if math.Abs(x[0]) > 1e-9 {
		t.Fatalf("starts at %v", x[0])
	}
}

func TestFadesShapeTheEnds(t *testing.T) {
	p := Defaults()
	x := p.Sweep()
	a := math.Pow(10, p.LevelDB/20)
	fadeIn := int(p.FadeIn * float64(p.FS))
	if peakAbs(x[:fadeIn/10]) > 0.1*a {
		t.Fatal("the first tenth of the fade-in is not quiet")
	}
	if pk := peakAbs(x[fadeIn : fadeIn+2000]); pk < 0.99*a {
		t.Fatalf("after the fade-in the sweep is at %.3f of full level", pk/a)
	}
	if math.Abs(x[len(x)-1]) > 1e-3*a {
		t.Fatalf("does not end at silence: %v", x[len(x)-1])
	}
}

func TestStimulusLayout(t *testing.T) {
	p := Defaults()
	p.Silence, p.Tail = 0.25, 0.5
	s := p.Stimulus()
	sw := p.Sweep()
	lead := int(math.Round(p.Silence * float64(p.FS)))
	if p.SweepStart() != lead || len(s) != lead+len(sw)+int(math.Round(p.Tail*float64(p.FS))) {
		t.Fatalf("layout: start %d len %d (sweep %d)", p.SweepStart(), len(s), len(sw))
	}
	if peakAbs(s[:lead]) != 0 || peakAbs(s[lead+len(sw):]) != 0 {
		t.Fatal("silence is not silent")
	}
	p.Marker = true
	m := p.Stimulus()
	ms, ml := p.MarkerStart(), len(p.MarkerSignal())
	if ms != lead || p.SweepStart() != lead+ml+int(math.Round(MarkerGap*float64(p.FS))) {
		t.Fatalf("marker at %d (len %d), sweep at %d", ms, ml, p.SweepStart())
	}
	if peakAbs(m[ms:ms+ml]) == 0 {
		t.Fatal("no marker")
	}
	if peakAbs(m[ms+ml:p.SweepStart()]) != 0 {
		t.Fatal("the gap after the marker is not silent")
	}
}

func TestInverseFilterTurnsTheSweepIntoAnImpulse(t *testing.T) {
	for _, fs := range []int{44100, 48000, 96000} {
		p := Defaults()
		p.FS = fs
		p.Seconds = 2
		x, inv := p.Sweep(), p.Inverse()
		if len(inv) != len(x) {
			t.Fatalf("inverse has %d taps, sweep %d", len(inv), len(x))
		}
		y := Convolve(x, inv)
		// A band-limited unit impulse at len(x)-1.
		pi := argmaxAbs(y)
		if pi != len(x)-1 {
			t.Fatalf("%d Hz: peak at %d, want %d", fs, pi, len(x)-1)
		}
		// Flat within ±0.5 dB from about 1.3 octaves above f1 up: below that Farina's stationary-phase approximation and the
		// fade-in bend it, which the analysis equalises (see Analyse).
		n := dsp.NextPow2(len(y))
		buf := make([]complex128, n)
		for i, v := range y {
			buf[i] = complex(v, 0)
		}
		dsp.FFT(buf)
		for _, f := range []float64{50, 63, 125, 1000, 4000, 10000, 15000} {
			k := int(math.Round(f / float64(fs) * float64(n)))
			if g := 20 * math.Log10(cmplx.Abs(buf[k])); math.Abs(g) > 0.5 {
				t.Errorf("%d Hz: %.2f dB at %g Hz", fs, g, f)
			}
		}
		// Linear phase: removing the delay leaves the phase near zero mid-band.
		for _, f := range []float64{200, 2000} {
			k := int(math.Round(f / float64(fs) * float64(n)))
			ph := cmplx.Phase(buf[k] * cmplx.Rect(1, 2*math.Pi*float64(k)*float64(len(x)-1)/float64(n)))
			if math.Abs(ph) > 0.2 {
				t.Errorf("%d Hz: phase %.2f rad at %g Hz after removing the delay", fs, ph, f)
			}
		}
	}
}

func TestNarrowSweepHasAFiniteInverse(t *testing.T) {
	p := Defaults()
	p.From, p.To, p.Seconds = 100, 1000, 2 // under four octaves: no "two octaves in from each end" band to average
	inv := p.Inverse()
	for i, v := range inv {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			t.Fatalf("inverse[%d] = %v", i, v)
		}
	}
	// Unit gain at the band's centre.
	y := Convolve(p.Sweep(), inv)
	n := dsp.NextPow2(len(y))
	buf := make([]complex128, n)
	for i, v := range y {
		buf[i] = complex(v, 0)
	}
	dsp.FFT(buf)
	k := int(math.Round(math.Sqrt(100*1000) / float64(p.FS) * float64(n)))
	if g := 20 * math.Log10(cmplx.Abs(buf[k])); math.Abs(g) > 0.1 {
		t.Fatalf("sweep*inverse is %.2f dB at 316 Hz", g)
	}
}

func TestStereoPutsTheSweepOnTheAskedSide(t *testing.T) {
	p := Defaults()
	p.Seconds = 1
	s := p.Stimulus()
	for _, tc := range []struct {
		ch, label string
		l, r      bool
	}{{"L", "L", true, false}, {"r", "R", false, true}, {"", "LR", true, true}, {"both", "LR", true, true}} {
		chans, label, err := p.Stereo(tc.ch)
		if err != nil || label != tc.label || len(chans) != 2 || len(chans[0]) != len(s) {
			t.Fatalf("%q: %v %q %d", tc.ch, err, label, len(chans))
		}
		if (peakAbs(chans[0]) > 0) != tc.l || (peakAbs(chans[1]) > 0) != tc.r {
			t.Fatalf("%q: left %v right %v", tc.ch, peakAbs(chans[0]), peakAbs(chans[1]))
		}
	}
	if _, _, err := p.Stereo("C"); err == nil {
		t.Fatal("C accepted")
	}
}

func TestHarmonicDelaysFollowTheSweepRate(t *testing.T) {
	p := Defaults()
	for n := 2; n <= 5; n++ {
		want := p.Rate() * math.Log(float64(n))
		if d := p.HarmonicDelay(n); math.Abs(d-want) > 1e-12 {
			t.Fatalf("order %d: %v, want %v", n, d, want)
		}
	}
	if p.HarmonicDelay(1) != 0 {
		t.Fatal("the fundamental sits at time zero")
	}
}

func TestConvolveMatchesTheDirectSum(t *testing.T) {
	a := []float64{1, 2, 3, 0, -1}
	b := []float64{0.5, -1, 2}
	want := make([]float64, len(a)+len(b)-1)
	for i, x := range a {
		for j, y := range b {
			want[i+j] += x * y
		}
	}
	got := Convolve(a, b)
	for i := range want {
		if math.Abs(got[i]-want[i]) > 1e-9 {
			t.Fatalf("%v, want %v", got, want)
		}
	}
	if Convolve(nil, b) != nil {
		t.Fatal("empty input")
	}
}

func peakAbs(x []float64) float64 {
	var m float64
	for _, v := range x {
		m = math.Max(m, math.Abs(v))
	}
	return m
}
