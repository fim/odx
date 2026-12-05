package measure

import (
	"encoding/json"
	"errors"
	"math"
	"math/cmplx"
	"math/rand"
	"strings"
	"testing"

	"github.com/fim/odx/internal/dsp"
)

// unitSweep is a period shaped like the unit's chirp (docs/API-MAP.md §12.4): a unit-amplitude
// exponential sweep from 20 Hz to half the sample rate in one second, at int32 full scale.
func unitSweep() []float64 {
	const n, fs = 48000, 48000
	L := 1 / math.Log(24000.0/20)
	c := make([]float64, n)
	for i := range c {
		t := float64(i) / fs
		c[i] = int32FS * math.Sin(2*math.Pi*20*L*(math.Exp(t/L)-1))
	}
	return c
}

// acoustic plays chirp through a memoryless nonlinearity y = x + a2·x² + a3·x³ and then a linear system (a delay and
// an optional one-pole low-pass), as a speaker would: the nonlinearity runs at 8× the rate, so its harmonics above
// half the sample rate are removed instead of folding back, which is what the converters do with a real one.
func acoustic(chirp []float64, a2, a3, lowpassHz float64, delay int, gain, noise float64) []float64 {
	n := len(chirp)
	const up = 8
	X := dsp.DFT(toComplex(chirp))
	big := make([]complex128, n*up)
	for i := 0; i <= n/2; i++ {
		v := X[i] / int32FS
		if i == n/2 {
			v /= 2 // the Nyquist bin splits between the two halves
		}
		big[i] = v
		if i > 0 {
			big[n*up-i] = cmplx.Conj(v)
		}
	}
	xu := dsp.IDFT(big)
	for i, v := range xu {
		x := real(v) * up
		xu[i] = complex(x+a2*x*x+a3*x*x*x, 0)
	}
	Y := dsp.DFT(xu)
	out := make([]complex128, n)
	for i := 0; i < n; i++ {
		j := i
		if i > n/2 {
			j = n*up - (n - i)
		}
		f := float64(min(i, n-i)) * 48000 / float64(n)
		v := Y[j] / up
		if lowpassHz > 0 {
			lp := 1 / complex(1, f/lowpassHz)
			if i > n/2 {
				lp = cmplx.Conj(lp)
			}
			v *= lp
		}
		v *= cmplx.Rect(1, -2*math.Pi*float64(i)*float64(delay)/float64(n))
		out[i] = v
	}
	y := dsp.IDFT(out)
	rng := rand.New(rand.NewSource(1))
	mic := make([]float64, n)
	for i := range mic {
		mic[i] = (gain*real(y[i]) + noise*rng.NormFloat64() - 0.18) * int32FS // the unit's mic sits at a DC offset
	}
	return mic
}

func toComplex(x []float64) []complex128 {
	c := make([]complex128, len(x))
	for i, v := range x {
		c[i] = complex(v, 0)
	}
	return c
}

func lpDB(f, fc float64) float64 {
	if fc == 0 {
		return 0
	}
	return -10 * math.Log10(1+(f/fc)*(f/fc))
}

func TestDistortionRecoversHarmonics(t *testing.T) {
	chirp := unitSweep()
	const a2, a3, fc = 0.01, 0.004, 2000.0
	mic := acoustic(chirp, a2, a3, fc, 144, 0.1, 1e-5)
	d, err := HarmonicDistortion(mic, chirp, 48000, DistortionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// The sweep law is read from the chirp itself.
	if math.Abs(d.Sweep.StartHz-20) > 0.5 || math.Abs(d.Sweep.RateS-1/math.Log(1200)) > 0.0005 {
		t.Fatalf("sweep %+v", d.Sweep)
	}
	if len(d.Orders) != 4 || d.Orders[0] != 2 || len(d.Harmonics) != 4 {
		t.Fatalf("orders %v, %d harmonic IRs", d.Orders, len(d.Harmonics))
	}
	if h2 := d.Harmonics[0]; math.Abs(h2.OffsetMs-1000*math.Ln2/math.Log(1200)) > 0.05 || len(h2.IR) == 0 {
		t.Fatalf("H2 lands %.3f ms before the fundamental, IR %d taps", h2.OffsetMs, len(h2.IR))
	}
	// x² = (1 − cos 2φ)/2 and x³ = (3 sin φ − sin 3φ)/4: H2 is a2/2 and H3 a3/4 of the fundamental (1 + 3a3/4), each
	// then shaped by the low-pass at its own frequency.
	fund := 1 + 3*a3/4
	checked := 0
	for _, p := range d.Points {
		if p.Hz < 40 || p.Hz > 5000 {
			continue
		}
		want2 := 20*math.Log10(a2/2/fund) + lpDB(2*p.Hz, fc) - lpDB(p.Hz, fc)
		want3 := 20*math.Log10(a3/4/fund) + lpDB(3*p.Hz, fc) - lpDB(p.Hz, fc)
		if p.H[0] == nil || math.Abs(*p.H[0]-want2) > 0.5 {
			t.Errorf("%.0f Hz: H2 %v dB, want %.2f", p.Hz, deref(p.H[0]), want2)
		}
		if p.Hz < 3000 && (p.H[1] == nil || math.Abs(*p.H[1]-want3) > 0.7) {
			t.Errorf("%.0f Hz: H3 %v dB, want %.2f", p.Hz, deref(p.H[1]), want3)
		}
		if p.Noise[0] == nil || *p.Noise[0] > want2-20 {
			t.Errorf("%.0f Hz: noise floor %v dB is not well below H2 %.1f", p.Hz, deref(p.Noise[0]), want2)
		}
		if p.Hz < 3000 {
			want := 100 * math.Hypot(math.Pow(10, want2/20), math.Pow(10, want3/20))
			if p.THDPct == nil || math.Abs(*p.THDPct-want) > 0.05*want {
				t.Errorf("%.0f Hz: THD %v %%, want %.3f", p.Hz, deref(p.THDPct), want)
			}
		}
		checked++
	}
	if checked < 50 {
		t.Fatalf("only %d points between 40 Hz and 5 kHz", checked)
	}
	if _, err := json.Marshal(d); err != nil {
		t.Fatal(err)
	}
}

func TestDistortionOfALinearSystemIsItsNoise(t *testing.T) {
	chirp := unitSweep()
	// An onset 3 ms ahead of the peak, as a woofer measured near-field has: all of it is fundamental, and none of it
	// may be left behind to read as a harmonic.
	mic := acoustic(chirp, 0, 0, 60, 144, 1, 1e-4)
	late := acoustic(chirp, 0, 0, 3000, 288, 0.1, 0)
	for i := range mic {
		mic[i] += late[i]
	}
	d, err := HarmonicDistortion(mic, chirp, 48000, DistortionOptions{MaxOrder: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Orders) != 2 {
		t.Fatalf("orders %v", d.Orders)
	}
	for _, p := range d.Points {
		if p.Hz < 40 {
			continue
		}
		for i := range d.Orders {
			if p.H[i] == nil {
				continue
			}
			// No harmonic was generated: what the window holds is noise, so it reads as the noise floor does, give or
			// take the floor's own scatter. What little of the fundamental leaks through (-68 dB at 40 Hz, from this
			// strongly low-passed onset) stays below -65 dB.
			if *p.H[i] > max(*p.Noise[i]+10, -65) {
				t.Errorf("%.0f Hz H%d: %.1f dB against a floor of %.1f", p.Hz, d.Orders[i], *p.H[i], *p.Noise[i])
			}
		}
	}
	// Above a third of the top of the band only H2 is left, and above half of it nothing.
	last := d.Points[len(d.Points)-1]
	if last.Hz > d.TopHz/2+1e-6 || last.H[0] == nil || last.H[1] != nil {
		t.Fatalf("last point %.0f Hz: %+v (top %.0f)", last.Hz, last, d.TopHz)
	}
}

func TestDistortionWindowCap(t *testing.T) {
	chirp := unitSweep()
	mic := acoustic(chirp, 0.01, 0, 0, 144, 0.1, 1e-5)
	d, err := HarmonicDistortion(mic, chirp, 48000, DistortionOptions{MaxWindowMs: 10, SmoothOctaves: 1.0 / 6})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range d.Harmonics {
		if h.WindowMs > 10 || len(h.IR) != int(math.Round(h.WindowMs*48)) {
			t.Fatalf("H%d window %.2f ms, IR %d", h.Order, h.WindowMs, len(h.IR))
		}
	}
}

func TestDistortionRefusals(t *testing.T) {
	chirp := unitSweep()
	mic := acoustic(chirp, 0, 0, 0, 144, 0.1, 1e-5)
	linear := make([]float64, len(chirp)) // a linear sweep: its harmonics do not land at log-spaced offsets
	for i := range linear {
		t := float64(i) / 48000
		linear[i] = int32FS * math.Sin(2*math.Pi*(20*t+0.5*23980*t*t))
	}
	ramp := append([]float64(nil), chirp...) // not constant-amplitude
	for i := range ramp {
		ramp[i] *= float64(i) / float64(len(ramp))
	}
	offset := make([]float64, len(chirp)) // the unit's mic DC offset and nothing else: nothing was heard
	for i := range offset {
		offset[i] = -0.18 * int32FS
	}
	// The same sweep starting a third of the way in: still exponential and constant-amplitude, but its frequencies are
	// not where the period's sample index puts them.
	third := len(chirp) / 3
	rotated := append(append([]float64(nil), chirp[third:]...), chirp[:third]...)
	rotatedMic := append(append([]float64(nil), mic[third:]...), mic[:third]...)
	for name, c := range map[string]struct {
		mic, chirp []float64
		fs         int
		opt        DistortionOptions
		data       bool // the data is at fault (ErrUnusable), not the options
	}{
		"length":   {mic[:1000], chirp, 48000, DistortionOptions{}, true},
		"silent":   {make([]float64, len(chirp)), chirp, 48000, DistortionOptions{}, true},
		"offset":   {offset, chirp, 48000, DistortionOptions{}, true},
		"short":    {mic[:4800], chirp[:4800], 48000, DistortionOptions{}, true},
		"linear":   {mic, linear, 48000, DistortionOptions{}, true},
		"envelope": {mic, ramp, 48000, DistortionOptions{}, true},
		"rotated":  {rotatedMic, rotated, 48000, DistortionOptions{}, true},
		"fs":       {mic, chirp, 0, DistortionOptions{}, true},
		"order":    {mic, chirp, 48000, DistortionOptions{MaxOrder: 12}, false},
		"smooth":   {mic, chirp, 48000, DistortionOptions{SmoothOctaves: 2}, false},
		"window":   {mic, chirp, 48000, DistortionOptions{MaxWindowMs: -1}, false},
		"tiny":     {mic, chirp, 48000, DistortionOptions{MaxWindowMs: 1}, false},
	} {
		_, err := HarmonicDistortion(c.mic, c.chirp, c.fs, c.opt)
		switch {
		case err == nil:
			t.Errorf("%s: accepted", name)
		case errors.Is(err, ErrUnusable) != c.data:
			t.Errorf("%s: %v (data at fault: %v)", name, err, c.data)
		default:
			t.Logf("%s: %v", name, err)
		}
	}
}

func deref(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// The fundamental's peak is wherever the latency puts it in the period: everything is circular, so a peak in the
// second half (here 0.7 s late, past where a search of the first half would look) reads the same distortion.
func TestDistortionAtAnyLatency(t *testing.T) {
	chirp := unitSweep()
	const a2 = 0.01
	want := 20 * math.Log10(a2/2)
	for _, delay := range []int{144, 33600} {
		d, err := HarmonicDistortion(acoustic(chirp, a2, 0, 0, delay, 0.1, 1e-5), chirp, 48000, DistortionOptions{MaxOrder: 3})
		if err != nil {
			t.Fatalf("delay %d: %v", delay, err)
		}
		for _, p := range d.Points {
			if p.Hz >= 50 && p.Hz <= 5000 && math.Abs(*p.H[0]-want) > 0.5 {
				t.Fatalf("delay %d: H2 at %.0f Hz %.2f dB, want %.2f", delay, p.Hz, *p.H[0], want)
			}
		}
	}
}

// FundDB is on GatedResponse's scale: the same impulse Deconvolve gives, read through a window long enough that a
// flat system reads alike in both.
func TestDistortionFundamentalOnGatedResponseScale(t *testing.T) {
	chirp := unitSweep()
	mic := acoustic(chirp, 0, 0, 0, 144, 0.1, 1e-6)
	d, err := HarmonicDistortion(mic, chirp, 48000, DistortionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	gr := GatedResponse(Deconvolve(mic, chirp, 16000), 48000, 70, 100, 5000)
	checked := 0
	for _, p := range d.Points {
		if p.Hz < 100 || p.Hz > 5000 {
			continue
		}
		for _, g := range gr { // the 1/48-octave point nearest
			if math.Abs(math.Log2(g.Hz/p.Hz)) <= 1.0/96 {
				if math.Abs(p.FundDB-g.DB) > 0.2 {
					t.Fatalf("%.0f Hz: FundDB %.2f, GatedResponse %.2f", p.Hz, p.FundDB, g.DB)
				}
				checked++
				break
			}
		}
	}
	if checked < 50 {
		t.Fatalf("compared %d points", checked)
	}
}

// The sweep law of the unit's chirp, read with the analysis's own band-limited references.
func TestSweepLawOfTheUnitChirp(t *testing.T) {
	s, err := readSweepLaw(unitSweep(), 48000)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(s.RateS-1/math.Log(1200)) > 2.5e-5 || math.Abs(s.StartHz-20) > 0.1 {
		t.Fatalf("sweep %+v, want rate %.6f s from 20 Hz", s, 1/math.Log(1200))
	}
}

// A slower sweep (20 Hz to 3 kHz in a second) keeps harmonics apart only up to H6: asking for more is refused, naming
// the highest order that fits, and the default order stays within it.
func TestDistortionOrderBeyondTheSweep(t *testing.T) {
	slow := make([]float64, 48000)
	L := 1 / math.Log(150.0)
	for i := range slow {
		slow[i] = int32FS * math.Sin(2*math.Pi*20*L*(math.Exp(float64(i)/48000/L)-1))
	}
	mic := acoustic(slow, 0.01, 0, 0, 144, 0.1, 1e-5)
	_, err := HarmonicDistortion(mic, slow, 48000, DistortionOptions{MaxOrder: 9})
	if err == nil || errors.Is(err, ErrUnusable) || !strings.Contains(err.Error(), "at most 6") {
		t.Fatalf("order 9: %v", err)
	}
	d, err := HarmonicDistortion(mic, slow, 48000, DistortionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Orders) != 4 {
		t.Fatalf("default orders %v", d.Orders)
	}
}

// One preparation serves any options, concurrently, and agrees with HarmonicDistortion.
func TestDistortionPreparedOnce(t *testing.T) {
	chirp := unitSweep()
	mic := acoustic(chirp, 0.01, 0.004, 0, 144, 0.1, 1e-5)
	in, err := PrepareDistortion(mic, chirp, 48000)
	if err != nil {
		t.Fatal(err)
	}
	opts := []DistortionOptions{{}, {MaxOrder: 3}, {SmoothOctaves: 1.0 / 6}, {MaxWindowMs: 20}}
	got := make([]*Distortion, len(opts))
	errs := make([]error, len(opts))
	done := make(chan int)
	for i, o := range opts {
		go func() { got[i], errs[i] = in.Distortion(o); done <- i }()
	}
	for range opts {
		<-done
	}
	for i, o := range opts {
		want, err := HarmonicDistortion(mic, chirp, 48000, o)
		if err != nil || errs[i] != nil {
			t.Fatal(err, errs[i])
		}
		a, _ := json.Marshal(got[i])
		b, _ := json.Marshal(want)
		if string(a) != string(b) {
			t.Fatalf("options %+v: prepared and one-shot results differ", o)
		}
	}
}
