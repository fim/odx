package sweep

import (
	"errors"
	"fmt"
	"math"
	"math/cmplx"
	"math/rand"
	"strings"
	"testing"

	"github.com/fim/odx/internal/dsp"
	"github.com/fim/odx/internal/measure"
	"github.com/fim/odx/internal/miccal"
)

// room is the test system: a direct sound d0 samples late and an inverted reflection, −10.5 dB, refl samples after it.
type room struct {
	d0, refl int
	gain     float64
}

func (r room) ir() []float64 {
	g := make([]float64, r.d0+r.refl+1)
	g[r.d0] = 1
	g[r.d0+r.refl] = r.gain
	return g
}

// magDB is the room's magnitude at f for sample rate fs.
func (r room) magDB(f float64, fs int) float64 {
	return 20 * math.Log10(cmplx.Abs(1+complex(r.gain, 0)*cmplx.Rect(1, -2*math.Pi*f*float64(r.refl)/float64(fs))))
}

// record plays p (generated at the recording's rate fs: the same continuous sweep the file holds) through a
// memoryless nonlinearity y = x + a2·x² + a3·x³ and then the room, into a recording that starts lead seconds before
// the stimulus, with white noise at noiseDB dBFS RMS.
func record(p Params, fs int, a2, a3 float64, r room, lead, noiseDB float64, seed int64) []float64 {
	q := p
	q.FS = fs
	s := q.Stimulus()
	for i, x := range s {
		s[i] = x + a2*x*x + a3*x*x*x
	}
	y := Convolve(s, r.ir())
	off := int(math.Round(lead * float64(fs)))
	rec := make([]float64, off+len(y)+fs/2)
	copy(rec[off:], y)
	rng := rand.New(rand.NewSource(seed))
	sd := math.Pow(10, noiseDB/20)
	for i := range rec {
		rec[i] += sd * rng.NormFloat64()
	}
	return rec
}

func spectrumDB(h []float64, fs int, f float64) float64 {
	n := dsp.NextPow2(max(len(h), 1<<16))
	buf := make([]complex128, n)
	for i, v := range h {
		buf[i] = complex(v, 0)
	}
	dsp.FFT(buf)
	k := int(math.Round(f * float64(n) / float64(fs)))
	return 20 * math.Log10(cmplx.Abs(buf[k]))
}

func TestRecoversTheImpulseFromA441kRecordingOfA48kSweep(t *testing.T) {
	p := Defaults() // the file was generated at 48 kHz
	const fs = 44100
	r := room{d0: 110, refl: 176, gain: -0.3}
	const a2, a3 = 0.1, 0.05
	rec := record(p, fs, a2, a3, r, 0.7, -90, 1)
	res, err := Analyse(rec, fs, p, Options{OutFS: 48000})
	if err != nil {
		t.Fatal(err)
	}
	if res.FS != 48000 || len(res.IR) != 48000 {
		t.Fatalf("IR at %d Hz, %d samples; want 1 s at 48 kHz", res.FS, len(res.IR))
	}
	// Timing: the sweep is heard 0.7 s + the leading silence + the direct sound's delay into the recording.
	want := float64(int(math.Round(0.7*fs))+int(math.Round(p.Silence*fs))+r.d0) / fs
	if math.Abs(res.SweepAt-want) > 1.0/fs {
		t.Fatalf("sweep found at %.5f s, want %.5f", res.SweepAt, want)
	}
	// The peak sits at the fixed pre-delay, positive, and the reflection is where the room put it.
	an := measure.Analyse(res.IR, res.FS)
	if an.PeakIndex != int(math.Round(PreDelay*48000)) || an.Polarity != 1 {
		t.Fatalf("peak at %d (polarity %d), want %d", an.PeakIndex, an.Polarity, int(math.Round(PreDelay*48000)))
	}
	if refl := float64(r.refl) / fs * 1000; math.Abs(an.ReflectionMs-refl) > 0.3 {
		t.Fatalf("reflection at %.2f ms, want %.2f", an.ReflectionMs, refl)
	}
	// Magnitude: the room's comb, within 0.5 dB, across the band (the cubic term lifts the fundamental by 0.08 dB).
	comp := 20 * math.Log10(1+0.75*a3*0.25)
	for _, f := range []float64{40, 100, 315, 1000, 3150, 8000, 15000} {
		got := spectrumDB(res.IR, res.FS, f)
		if w := r.magDB(f, fs) + comp; math.Abs(got-w) > 0.5 {
			t.Errorf("%g Hz: %.2f dB, want %.2f", f, got, w)
		}
	}
	if res.PeakDBFS > -2 || res.PeakDBFS < -8 || res.Clipped { // −6 dBFS, plus the reflection and the x² term
		t.Fatalf("recording peak %.1f dBFS clipped=%v", res.PeakDBFS, res.Clipped)
	}
	if an.NoiseDB > -60 {
		t.Fatalf("noise %.1f dB below the peak; the deconvolution should bury −90 dBFS noise", -an.NoiseDB)
	}
}

func TestSeparatesTheHarmonics(t *testing.T) {
	p := Defaults()
	const fs = 48000
	// Anechoic: inside the analysis window a reflection would put its comb on the fundamental at f and differently
	// on the harmonic at n·f, so the ratio would no longer be the nonlinearity's alone.
	r := room{d0: 50, refl: 300, gain: 0}
	const a2, a3 = 0.1, 0.05
	a := math.Pow(10, p.LevelDB/20)
	fund := a * (1 + 0.75*a3*a*a)
	wantH2 := 20 * math.Log10(a2*a*a/2/fund)
	wantH3 := 20 * math.Log10(a3*a*a*a/4/fund)
	rec := record(p, fs, a2, a3, r, 0.3, -100, 2)
	res, err := Analyse(rec, fs, p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	d := res.Distortion
	if d == nil || len(d.Points) == 0 || fmt.Sprint(d.Orders) != "[2 3 4 5]" || len(d.Harmonics) != 4 {
		t.Fatalf("distortion %+v", d)
	}
	if d.Sweep.StartHz != p.From || d.Sweep.RateS != p.Rate() || d.FS != fs || d.TopHz != p.To {
		t.Fatalf("sweep %+v, fs %d, top %g", d.Sweep, d.FS, d.TopHz)
	}
	if h := d.Harmonics[0]; h.Order != 2 || math.Abs(h.OffsetMs-1000*p.HarmonicDelay(2)) > 1e-9 || len(h.IR) != int(h.WindowMs*fs/1000) {
		t.Fatalf("H2 impulse %d, %.1f ms, %d samples over %.1f ms", h.Order, h.OffsetMs, len(h.IR), h.WindowMs)
	}
	var checked int
	for _, pt := range d.Points {
		if pt.Hz < 100 || pt.Hz > 3900 { // 5 × 4 kHz is the top of the sweep
			continue
		}
		h2, h3, h4, h5 := pt.H[0], pt.H[1], pt.H[2], pt.H[3]
		if h2 == nil || h3 == nil || h4 == nil || h5 == nil || pt.Noise[0] == nil || pt.THDPct == nil || pt.THDNoisePct == nil {
			t.Fatalf("%g Hz: missing orders %+v", pt.Hz, pt)
		}
		if math.Abs(*h2-wantH2) > 1 || math.Abs(*h3-wantH3) > 1.5 {
			t.Errorf("%.0f Hz: H2 %.1f dB (want %.1f), H3 %.1f dB (want %.1f)", pt.Hz, *h2, wantH2, *h3, wantH3)
		}
		if *h4 > wantH3-15 || *h5 > wantH3-15 {
			t.Errorf("%.0f Hz: H4 %.1f, H5 %.1f dB for a nonlinearity with no 4th or 5th order", pt.Hz, *h4, *h5)
		}
		if *pt.Noise[0] > wantH2-20 {
			t.Errorf("%.0f Hz: noise floor %.1f dB, too close to H2 for −100 dBFS noise", pt.Hz, *pt.Noise[0])
		}
		thd := 100 * math.Sqrt(math.Pow(10, wantH2/10)+math.Pow(10, wantH3/10))
		if math.Abs(20*math.Log10(*pt.THDPct/thd)) > 1 {
			t.Errorf("%.0f Hz: THD %.3f %%, want %.3f", pt.Hz, *pt.THDPct, thd)
		}
		checked++
	}
	if checked < 20 {
		t.Fatalf("only %d points between 100 Hz and 3.9 kHz", checked)
	}
	// Orders are reported only where their harmonic lies inside the sweep.
	for _, pt := range d.Points {
		for j, k := range d.Orders {
			if pt.H[j] != nil && float64(k)*pt.Hz > p.To*1.0001 {
				t.Fatalf("%g Hz reports order %d beyond %g Hz", pt.Hz, k, p.To)
			}
		}
	}
	// A linear system has none.
	clean := record(p, fs, 0, 0, r, 0.3, -100, 3)
	res, err = Analyse(clean, fs, p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, pt := range res.Distortion.Points {
		if pt.Hz > 100 && pt.Hz < 5000 && *pt.THDPct > 0.03 {
			t.Fatalf("%.0f Hz: THD %.4f %% from a linear system", pt.Hz, *pt.THDPct)
		}
	}
}

func TestMarkerFindsTheSweepAmidLouderNoise(t *testing.T) {
	p := Defaults()
	p.Seconds, p.Marker = 2, true
	const fs = 48000
	r := room{d0: 100, refl: 200, gain: 0.2}
	rec := record(p, fs, 0, 0, r, 1.0, -80, 4)
	res, err := Analyse(rec, fs, p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if want := float64(fs+p.MarkerStart()+r.d0) / fs; math.Abs(res.MarkerAt-want) > 2.0/fs {
		t.Fatalf("marker at %.4f s, want %.4f", res.MarkerAt, want)
	}
	if want := 1.0 + float64(p.SweepStart()+r.d0)/fs; math.Abs(res.SweepAt-want) > 1.0/fs {
		t.Fatalf("sweep at %.4f s, want %.4f", res.SweepAt, want)
	}
	if an := measure.Analyse(res.IR, res.FS); an.PeakIndex != int(math.Round(PreDelay*fs)) {
		t.Fatalf("peak at %d", an.PeakIndex)
	}
	// Without a marker the field says so.
	p.Marker = false
	res, err = Analyse(record(p, fs, 0, 0, r, 1.0, -80, 5), fs, p, Options{})
	if err != nil || res.MarkerAt != -1 {
		t.Fatalf("marker %v, err %v", res.MarkerAt, err)
	}
}

func TestRefusesRecordingsWithoutASweep(t *testing.T) {
	p := Defaults()
	p.Seconds = 2
	const fs = 48000
	rng := rand.New(rand.NewSource(6))
	noise := make([]float64, 5*fs)
	for i := range noise {
		noise[i] = 0.01 * rng.NormFloat64()
	}
	if _, err := Analyse(noise, fs, p, Options{}); !errors.Is(err, ErrNoSweep) {
		t.Fatalf("noise: %v", err)
	}
	if _, err := Analyse(make([]float64, 5*fs), fs, p, Options{}); !errors.Is(err, ErrNoSweep) {
		t.Fatalf("silence: %v", err)
	}
	// A recording cut off before the sweep ends.
	rec := record(p, fs, 0, 0, room{d0: 10, refl: 10, gain: 0}, 0.2, -90, 7)
	if _, err := Analyse(rec[:int(2.2*fs)], fs, p, Options{}); err == nil || !strings.Contains(err.Error(), "ends") {
		t.Fatalf("cut short: %v", err)
	}
	// One that stops right after the sweep: the room's decay is not in it.
	full := record(p, fs, 0, 0, room{d0: 10, refl: 10, gain: 0}, 0.2, -90, 10)
	end := int(math.Round(0.2*fs)) + p.SweepStart() + len(p.Sweep()) + 10
	if _, err := Analyse(full[:end+fs/10], fs, p, Options{}); err == nil || !strings.Contains(err.Error(), "after the sweep") {
		t.Fatalf("no tail: %v", err)
	}
	// A 44.1 kHz recording cannot hold a sweep to 24 kHz.
	q := p
	q.To = 24000
	if _, err := Analyse(rec, 44100, q, Options{}); err == nil {
		t.Fatal("a sweep above the recording's Nyquist was accepted")
	}
	if _, err := Analyse(rec, fs, p, Options{IRSeconds: 20}); err == nil {
		t.Fatal("a 20 s impulse was accepted")
	}
}

func TestReportsClipping(t *testing.T) {
	p := Defaults()
	p.Seconds, p.LevelDB = 2, 0
	const fs = 48000
	rec := record(p, fs, 0, 0, room{d0: 10, refl: 100, gain: 0.5}, 0.2, -90, 8)
	for i, v := range rec {
		rec[i] = math.Max(-1, math.Min(1, v))
	}
	res, err := Analyse(rec, fs, p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Clipped {
		t.Fatalf("peak %.2f dBFS not reported as clipped", res.PeakDBFS)
	}
}

func TestCalibrationIsRemovedAndTheDistortionReferencesIt(t *testing.T) {
	p := Defaults()
	p.Seconds = 3
	const fs = 48000
	r := room{d0: 50, refl: 400, gain: 0}
	// The mic reads +6 dB from 2 kHz up (a shelf, log-interpolated over 1–2 kHz).
	cal, err := miccal.Parse("\"Sens Factor =-1.0dB, SERNO: 1\"\n10 0\n1000 0\n2000 6\n24000 6\n")
	if err != nil {
		t.Fatal(err)
	}
	rec := record(p, fs, 0.1, 0, r, 0.3, -100, 9)
	// Simulate the mic: the shelf applied to the recording through the inverse of the inverse (a +6 dB min-phase shelf).
	up, _ := miccal.Parse("10 0\n1000 0\n2000 -6\n24000 -6\n")
	rec = up.Correct(rec, fs)
	plain, err := Analyse(rec, fs, p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := Analyse(rec, fs, p, Options{Cal: cal})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []float64{100, 500, 4000, 10000} {
		if g := spectrumDB(res.IR, res.FS, f); math.Abs(g) > 0.3 {
			t.Errorf("%g Hz: %.2f dB after calibration, want 0", f, g)
		}
	}
	if g := spectrumDB(plain.IR, plain.FS, 4000); math.Abs(g-6) > 0.3 {
		t.Fatalf("uncalibrated 4 kHz: %.2f dB, want +6 (the test's mic)", g)
	}
	// The 2nd harmonic of 800 Hz lands at 1.6 kHz, where the mic reads 4 dB more than at 800 Hz: uncorrected it
	// looks that much worse. At 3 kHz both lie on the shelf and the correction changes nothing.
	at := func(r *Result, hz float64) float64 {
		best := r.Distortion.Points[0]
		for _, d := range r.Distortion.Points {
			if math.Abs(math.Log(d.Hz/hz)) < math.Abs(math.Log(best.Hz/hz)) {
				best = d
			}
		}
		return *best.H[0]
	}
	a := math.Pow(10, p.LevelDB/20)
	want := 20 * math.Log10(0.1*a/2)
	for _, f := range []float64{800, 3000} {
		if g := at(res, f); math.Abs(g-want) > 1 {
			t.Errorf("calibrated H2 at %g Hz %.1f dB, want %.1f", f, g, want)
		}
	}
	if g := at(plain, 3000); math.Abs(g-want) > 1 {
		t.Errorf("uncalibrated H2 at 3 kHz (both on the shelf) %.1f dB, want %.1f", g, want)
	}
	if g, w := at(plain, 800)-at(res, 800), cal.DBAt(1600)-cal.DBAt(800); math.Abs(g-w) > 1 {
		t.Errorf("at 800 Hz the uncorrected H2 should read %.1f dB high, reads %.1f", w, g)
	}
	if res.SPLOffsetDB == nil || plain.SPLOffsetDB != nil {
		t.Fatal("an SPL offset needs a calibration with a sensitivity")
	}
	// response dB + offset = SPL: 0 dBFS reads 113 dB SPL with this file, and the sweep plays at −6 dBFS.
	if got := *res.SPLOffsetDB; math.Abs(got-(113+p.LevelDB)) > 1e-9 {
		t.Fatalf("SPL offset %v", got)
	}
}

func ExampleParams_HarmonicDelay() {
	p := Defaults()
	fmt.Printf("L = %.2f s; 2nd harmonic %.0f ms before the impulse\n", p.Rate(), 1000*p.HarmonicDelay(2))
	// Output: L = 0.70 s; 2nd harmonic 485 ms before the impulse
}

// The DEQX switching to its streaming input swallows the start of what the streamer plays (seen live 2026-11-11):
// a recording that lost the marker still finds the sweep that followed it.
func TestALostMarkerFallsBackToTheSweepItself(t *testing.T) {
	p := Defaults()
	p.Seconds, p.Marker = 2, true
	const fs = 48000
	r := room{d0: 100, refl: 200, gain: 0.2}
	rec := record(p, fs, 0, 0, r, 1.0, -80, 7)
	cut := fs + p.SweepStart() - fs/20 // everything up to 50 ms before the sweep is gone: the marker with it
	for i := 0; i < cut; i++ {
		rec[i] = 0
	}
	res, err := Analyse(rec, fs, p, Options{})
	if err != nil {
		t.Fatalf("lost marker: %v", err)
	}
	if want := 1.0 + float64(p.SweepStart()+r.d0)/fs; math.Abs(res.SweepAt-want) > 1.0/fs {
		t.Fatalf("sweep at %.4f s, want %.4f", res.SweepAt, want)
	}
	if res.MarkerAt != -1 {
		t.Fatalf("marker reported at %v although it was not found", res.MarkerAt)
	}
}

// Noise that is not the sweep (a car going by, a door) lands evenly in time after the deconvolution, also before the
// sweep's arrival where a clean take holds almost nothing: NoiseDB reads it there, relative to the impulse's peak.
func TestNoiseDuringTheSweepShowsBeforeTheArrival(t *testing.T) {
	p := Defaults()
	p.Seconds = 2
	p.LevelDB = -40 // as quiet as a sweep reaches a UMIK-1 at the seat (peaks near -43 dBFS)
	const fs = 48000
	r := room{d0: 100, refl: 200, gain: 0.2}
	clean := record(p, fs, 0, 0, r, 0.5, -90, 11)
	noisy := record(p, fs, 0, 0, r, 0.5, -90, 11)
	rng := rand.New(rand.NewSource(12))
	start := int(1.6 * fs) // half a second of noise at about -30 dBFS in the middle of the sweep: a car outside
	for i := start; i < start+fs/2; i++ {
		noisy[i] += 0.03 * rng.NormFloat64()
	}
	a, err := Analyse(clean, fs, p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Analyse(noisy, fs, p, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !(a.NoiseDB < -60) {
		t.Errorf("clean take: noise %.1f dB re peak, want well below -60", a.NoiseDB)
	}
	if !(b.NoiseDB > a.NoiseDB+15) {
		t.Errorf("noise burst: %.1f dB against %.1f clean: not seen", b.NoiseDB, a.NoiseDB)
	}
}
