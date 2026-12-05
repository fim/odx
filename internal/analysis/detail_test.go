package analysis

import (
	"fmt"
	"math"
	"math/cmplx"
	"testing"
)

// fracDelay is a band-limited impulse at the fractional sample d: a Hann-windowed sinc, ±20 samples wide (inside the
// window's 0.5 ms lead-in), symmetric so its phase is exactly linear.
func fracDelay(n int, d, gain float64) []float64 {
	h := make([]float64, n)
	for i := range h {
		x := float64(i) - d
		if math.Abs(x) > 20 {
			continue
		}
		s := 1.0
		if x != 0 {
			s = math.Sin(math.Pi*x) / (math.Pi * x)
		}
		h[i] = gain * s * (0.5 + 0.5*math.Cos(math.Pi*x/20))
	}
	return h
}

// biquadHP filters h through an RBJ second-order high-pass at f0 (minimum phase).
func biquadHP(h []float64, f0, q float64) []float64 {
	w := 2 * math.Pi * f0 / fs
	al := math.Sin(w) / (2 * q)
	c := math.Cos(w)
	b0, b1, b2 := (1+c)/2, -(1 + c), (1+c)/2
	a0, a1, a2 := 1+al, -2*c, 1-al
	out := make([]float64, len(h))
	var x1, x2, y1, y2 float64
	for i, x := range h {
		y := (b0*x + b1*x1 + b2*x2 - a1*y1 - a2*y2) / a0
		out[i] = y
		x2, x1, y2, y1 = x1, x, y1, y
	}
	return out
}

// onePoleLP filters h through y[n] = (1-a)x[n] + a·y[n-1] (minimum phase).
func onePoleLP(h []float64, a float64) []float64 {
	out := make([]float64, len(h))
	y := 0.0
	for i, x := range h {
		y = (1-a)*x + a*y
		out[i] = y
	}
	return out
}

// allPass filters h through the first-order all-pass (-a + z^-1)/(1 - a z^-1).
func allPass(h []float64, a float64) []float64 {
	out := make([]float64, len(h))
	var x1, y1 float64
	for i, x := range h {
		y := -a*x + x1 + a*y1
		out[i] = y
		x1, y1 = x, y
	}
	return out
}

func impulseAt(n, at int, gain float64) []float64 {
	h := make([]float64, n)
	h[at] = gain
	return h
}

func detail(t *testing.T, h []float64, p DetailParams) *DetailResult {
	t.Helper()
	if p.LowHz == 0 {
		p.LowHz, p.HighHz, p.Points = 20, 20000, 200
	}
	d, err := Detail(h, fs, p)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A pure delay between samples: the fit finds it to a hundredth of a sample and leaves the phase flat, where the
// peak (a whole sample) leaves a slope.
func TestDetailFitsTheDelayBetweenSamples(t *testing.T) {
	const d0 = 144.37
	h := fracDelay(16000, d0, 1)
	d := detail(t, h, DetailParams{GateMs: 10, Ref: -1})
	if d.DelayMethod != DelayFit {
		t.Fatalf("method %q, want fit by default", d.DelayMethod)
	}
	near(t, "fitted delay (samples)", d.DelayMs*fs/1000, d0, 0.01)
	near(t, "peak", d.PeakMs, 3, 1e-9)
	near(t, "fit band low", d.FitBandHz[0], FitLowHz, 1e-9)
	near(t, "fit band high", d.FitBandHz[1], FitHighHz, 1e-9)
	for i, f := range d.Freqs {
		if f >= 200 && f <= 15000 {
			near(t, "phase after the fit", d.PhaseDeg[i], 0, 1)
			near(t, "group delay after the fit", d.GroupDelayMs[i], 0, 0.002)
		}
	}
	p := detail(t, h, DetailParams{GateMs: 10, Ref: -1, Delay: DelayPeak})
	near(t, "peak delay", p.DelayMs, 3, 1e-9)
	// 0.37 samples left in: −360°·f·0.37/48000.
	k := at(p.Freqs, 10000)
	near(t, "phase with the peak's delay", p.PhaseDeg[k], -360*p.Freqs[k]*0.37/fs, 1.5)
}

// The unwrapped phase is anchored so the fit band sits around 0°, not a whole turn away from it.
func TestUnwrappedPhaseIsAnchoredOnTheFitBand(t *testing.T) {
	h := fracDelay(16000, 144, -1) // inverted: 180° everywhere, which would read +180 or −180 from DC
	d := detail(t, h, DetailParams{GateMs: 10, Ref: -1, Polarity: PolarityAsIs})
	if d.PolarityFlipped {
		t.Fatal("flipped with polarity as is")
	}
	k := at(d.Freqs, 1000)
	if v := d.PhaseDeg[k]; math.Abs(math.Abs(v)-180) > 1 {
		t.Fatalf("an inverted impulse reads %v° at 1 kHz, want ±180°", v)
	}
	for i, f := range d.Freqs {
		if f >= 200 && math.Abs(d.PhaseDeg[i]-d.PhaseDeg[k]) > 1 {
			t.Fatalf("%v Hz: %v°, 1 kHz %v°: an inverted impulse is one value", f, d.PhaseDeg[i], d.PhaseDeg[k])
		}
	}
}

// An inverted measurement is flipped first, by default: its phase and step read as the upright one's.
func TestPolarityIsNormalised(t *testing.T) {
	up := biquadHP(onePoleLP(impulseAt(16000, 144, 1), 0.6), 300, 0.707)
	down := make([]float64, len(up))
	for i, v := range up {
		down[i] = -v
	}
	a := detail(t, up, DetailParams{GateMs: 20, Ref: -1})
	b := detail(t, down, DetailParams{GateMs: 20, Ref: -1})
	if a.PolarityFlipped || !b.PolarityFlipped {
		t.Fatalf("flipped: upright %v, inverted %v", a.PolarityFlipped, b.PolarityFlipped)
	}
	for i := range a.PhaseDeg {
		near(t, "phase", b.PhaseDeg[i], a.PhaseDeg[i], 1e-9)
	}
	for i := range a.Step {
		near(t, "step", b.Step[i], a.Step[i], 1e-12)
	}
	c := detail(t, down, DetailParams{GateMs: 20, Ref: -1, Polarity: PolarityAsIs})
	if c.PolarityFlipped {
		t.Fatal("as is was flipped")
	}
	k := at(c.Freqs, 2000)
	if diff := math.Abs(math.Mod(c.PhaseDeg[k]-a.PhaseDeg[k]+720, 360) - 180); diff > 1 {
		t.Fatalf("as is: %v° against %v° upright, want 180° apart", c.PhaseDeg[k], a.PhaseDeg[k])
	}
	if c.Step[len(c.Step)/10] >= 0 {
		t.Fatal("the inverted step kept as is should start negative")
	}
}

// Below 1/window the windowed impulse cannot resolve the response: those points are sent, flagged.
func TestPointsBelowTheWindowsResolutionAreFlagged(t *testing.T) {
	h := biquadHP(impulseAt(16000, 144, 1), 60, 0.707)
	d := detail(t, h, DetailParams{GateMs: 3.15, Ref: -1})
	near(t, "trusted from", d.TrustedFromHz, 1000/3.15, 1e-9)
	if len(d.Trusted) != len(d.Freqs) {
		t.Fatalf("%d flags for %d points", len(d.Trusted), len(d.Freqs))
	}
	for i, f := range d.Freqs {
		if d.Trusted[i] != (f >= d.TrustedFromHz) {
			t.Fatalf("%v Hz flagged %v", f, d.Trusted[i])
		}
	}
	// The fit starts there too when that is above 200 Hz.
	near(t, "fit band low", d.FitBandHz[0], 1000/3.15, 1e-9)
}

// The excess phase of a minimum-phase system is nothing but its delay: flat once that is fitted.
func TestExcessPhaseOfAMinimumPhaseSystemIsFlat(t *testing.T) {
	h := onePoleLP(biquadHP(fracDelay(16000, 144, 1), 120, 0.9), 0.5)
	d := detail(t, h, DetailParams{GateMs: 60, Ref: -1, Phase: PhaseExcess})
	if d.Phase != PhaseExcess {
		t.Fatalf("phase %q", d.Phase)
	}
	near(t, "fitted delay (samples)", d.DelayMs*fs/1000, 144, 0.05)
	for i, f := range d.Freqs {
		if f >= d.TrustedFromHz && f <= 15000 {
			near(t, fmt.Sprintf("excess phase at %.0f Hz", f), d.PhaseDeg[i], 0, 2)
		}
	}
	// The measured phase of the same system is anything but flat: the high-pass leads by up to 180°.
	m := detail(t, h, DetailParams{GateMs: 60, Ref: -1})
	if v := m.PhaseDeg[at(m.Freqs, 120)]; v < 60 {
		t.Fatalf("measured phase at the high-pass corner %v°, want a lead near 90°", v)
	}
}

// A delay and an all-pass: with the delay taken out the excess phase is the all-pass's own. (Its first sample is
// negative, so the polarity is kept as is.)
func TestExcessPhaseShowsAnAllPass(t *testing.T) {
	const a = 0.5
	h := allPass(impulseAt(16000, 144, 1), a)
	d := detail(t, h, DetailParams{GateMs: 20, Ref: 144, Delay: DelayPeak, Phase: PhaseExcess, Polarity: PolarityAsIs})
	for i, f := range d.Freqs {
		if f < d.TrustedFromHz || f > 15000 {
			continue
		}
		z := cmplx.Exp(complex(0, -2*math.Pi*f/fs))
		want := cmplx.Phase((complex(-a, 0)+z)/(1-complex(a, 0)*z)) * 180 / math.Pi
		near(t, fmt.Sprintf("excess phase at %.0f Hz", f), d.PhaseDeg[i], want, 2)
	}
}

// The ideal step is the minimum-phase version's: for a minimum-phase system it is the step itself.
func TestTheIdealStepOfAMinimumPhaseSystemIsItsStep(t *testing.T) {
	h := onePoleLP(biquadHP(fracDelay(16000, 144, 1), 200, 0.7), 0.7)
	d := detail(t, h, DetailParams{GateMs: 60, Ref: -1})
	if len(d.StepMinPhase) != len(d.Step) {
		t.Fatalf("%d ideal points for %d", len(d.StepMinPhase), len(d.Step))
	}
	peak := 0.0
	for _, v := range d.Step {
		peak = math.Max(peak, math.Abs(v))
	}
	for i := range d.Step {
		near(t, "ideal step", d.StepMinPhase[i], d.Step[i], 0.03*peak)
	}
}

// The step runs 5 ms by default (less when the record is shorter), on time zero; the first reflection is placed on
// the same axis.
func TestStepDefaultsAndTheFirstReflection(t *testing.T) {
	h := fracDelay(16000, 144.5, 1)
	d := detail(t, h, DetailParams{GateMs: 3, Ref: -1, ReflectionMs: 3.25})
	if last := d.StepTimes[len(d.StepTimes)-1]; last < DefaultStepMs-0.05 || last > DefaultStepMs {
		t.Fatalf("step ends at %v ms, want %v", last, DefaultStepMs)
	}
	if d.ReflectionMs == nil {
		t.Fatal("no reflection")
	}
	// The peak is at 144 or 145, time zero at 144.5: the reflection, 3.25 ms after the peak, moves by ±0.5 sample.
	near(t, "reflection after time zero", *d.ReflectionMs, 3.25+d.PeakMs-d.DelayMs, 1e-9)
	near(t, "time zero", d.DelayMs*fs/1000, 144.5, 0.01)
	// Time zero is between samples: the step is still ~0 before it and ~1 a little after.
	for i, tm := range d.StepTimes {
		switch {
		case tm < -0.3:
			near(t, "step before", d.Step[i], 0, 0.02)
		case tm > 1.5:
			near(t, "step after", d.Step[i], 1, 0.02)
		}
	}
	short := detail(t, h[:144+96], DetailParams{GateMs: 1, Ref: -1})
	// The record ends 96 samples after the peak; time zero is fitted half a sample from it, so the step ends with the
	// record, not on into silence.
	end := (240 - short.DelayMs*fs/1000) * 1000 / fs
	if last := short.StepTimes[len(short.StepTimes)-1]; last > end+1e-3 {
		t.Fatalf("a 2 ms record's step runs to %v ms, past its end at %v ms", last, end)
	}
	if d := detail(t, h, DetailParams{GateMs: 3, Ref: -1}); d.ReflectionMs != nil {
		t.Fatal("a reflection without one given")
	}
}

func TestDetailRefusesUnknownOptions(t *testing.T) {
	h := fracDelay(16000, 144, 1)
	for _, p := range []DetailParams{
		{GateMs: 3, Ref: -1, Delay: "guess"},
		{GateMs: 3, Ref: -1, Phase: "group"},
		{GateMs: 3, Ref: -1, Polarity: "upside"},
	} {
		p.LowHz, p.HighHz, p.Points = 20, 20000, 50
		if _, err := Detail(h, fs, p); err == nil {
			t.Fatalf("%+v accepted", p)
		}
	}
}
