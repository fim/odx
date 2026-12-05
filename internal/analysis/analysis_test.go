package analysis

import (
	"math"
	"math/cmplx"
	"math/rand"
	"strings"
	"testing"

	"github.com/fim/odx/internal/dsp"
	"github.com/fim/odx/internal/roomeq"
	"github.com/fim/odx/internal/unit"
)

const fs = 48000

// decayingTone is a sinusoid at f Hz starting at sample at, its amplitude falling by e every tau seconds.
func decayingTone(n, at int, f, tau float64) []float64 {
	h := make([]float64, n)
	for i := at; i < n; i++ {
		t := float64(i-at) / fs
		h[i] = math.Exp(-t/tau) * math.Sin(2*math.Pi*f*t+0.3)
	}
	return h
}

func near(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if math.IsNaN(got) || math.Abs(got-want) > tol {
		t.Fatalf("%s = %.4g, want %.4g ± %.3g", what, got, want, tol)
	}
}

// at returns the grid column whose frequency is closest to f.
func at(freqs []float64, f float64) int {
	best := 0
	for i, v := range freqs {
		if math.Abs(math.Log(v/f)) < math.Abs(math.Log(freqs[best]/f)) {
			best = i
		}
	}
	return best
}

// ---- waterfall --------------------------------------------------------------------------------------------------

func TestWaterfallDecaysAtTheModesRate(t *testing.T) {
	// A room mode at 100 Hz with a 40 ms time constant loses 20·log10(e) = 8.686 dB every 40 ms. Each slice of the
	// CSD is the same signal scaled by exp(-t0/tau), so the slice at 80 ms sits 17.4 dB below the first.
	h := decayingTone(16000, 144, 100, 0.040)
	p := RoomWaterfall()
	p.EndMs = 300
	g, err := Waterfall(h, fs, p)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Times) != p.Slices || len(g.DB) != p.Slices || len(g.Freqs) != p.Points || len(g.DB[0]) != p.Points {
		t.Fatalf("grid %d times × %d freqs, dB %d×%d", len(g.Times), len(g.Freqs), len(g.DB), len(g.DB[0]))
	}
	near(t, "first freq", g.Freqs[0], 15, 1e-9)
	near(t, "last freq", g.Freqs[len(g.Freqs)-1], 500, 1e-6)
	near(t, "slice 16 time", g.Times[16], 80, 1e-9)
	k := at(g.Freqs, 100)
	near(t, "t0 level at the mode", g.DB[0][k], 0, 0.3) // the reference is the t0 slice's peak
	for _, s := range []int{4, 8, 16, 24} {
		want := -20 * math.Log10(math.E) * g.Times[s] / 40
		near(t, "decay at the mode", g.DB[s][k]-g.DB[0][k], want, 1.0)
	}
	// Far from the mode the level is well down from its peak.
	if g.DB[0][at(g.Freqs, 400)] > -20 {
		t.Fatalf("400 Hz is %.1f dB, the mode is at 100 Hz", g.DB[0][at(g.Freqs, 400)])
	}
}

func TestWaterfallUsesAGivenReference(t *testing.T) {
	h := decayingTone(16000, 144, 100, 0.040)
	p := RoomWaterfall()
	own, err := Waterfall(h, fs, p)
	if err != nil {
		t.Fatal(err)
	}
	half := make([]float64, len(h))
	for i, v := range h {
		half[i] = v / 2
	}
	p.RefDB = &own.RefDB
	g, err := Waterfall(half, fs, p)
	if err != nil {
		t.Fatal(err)
	}
	k := at(g.Freqs, 100)
	near(t, "halved signal against the original's reference", g.DB[0][k]-own.DB[0][k], -6.02, 0.05)
}

func TestWaterfallRefusesWhatTheRecordCannotHold(t *testing.T) {
	h := decayingTone(16000, 144, 100, 0.040)
	for name, mod := range map[string]func(*WaterfallParams){
		"end past the record": func(p *WaterfallParams) { p.EndMs = 400 },
		"too many slices":     func(p *WaterfallParams) { p.Slices = 61 },
		"too many points":     func(p *WaterfallParams) { p.Points = 201 },
		"slices past the end": func(p *WaterfallParams) { p.StepMs = 10 },
		"range upside down":   func(p *WaterfallParams) { p.LowHz, p.HighHz = 500, 15 },
		"above Nyquist":       func(p *WaterfallParams) { p.HighHz = 30000 },
		"absurd smoothing":    func(p *WaterfallParams) { p.SmoothOctaves = 3 },
	} {
		p := RoomWaterfall()
		mod(&p)
		if _, err := Waterfall(h, fs, p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// ---- spectrogram ------------------------------------------------------------------------------------------------

func TestSpectrogramPlacesToneBurstsInTimeAndFrequency(t *testing.T) {
	// 1 kHz from 0 to 40 ms after the peak, 4 kHz from 100 to 140 ms.
	h := make([]float64, 16000)
	pk := 144
	h[pk] = 1 // the peak that is time zero
	for i := 0; i < 1920; i++ {
		h[pk+1+i] += 0.5 * math.Sin(2*math.Pi*1000*float64(i)/fs)
		h[pk+4800+i] += 0.5 * math.Sin(2*math.Pi*4000*float64(i)/fs)
	}
	p := SpectrogramParams{LowHz: 200, HighHz: 20000, WindowMs: 10, StartMs: 0, EndMs: 200, Frames: 41, Points: 120, Ref: -1}
	g, err := Spectrogram(h, fs, p)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Times) != 41 || len(g.Freqs) != 120 || len(g.DB) != 41 {
		t.Fatalf("grid %d × %d", len(g.Times), len(g.Freqs))
	}
	near(t, "time step", g.Times[1]-g.Times[0], 5, 1e-9)
	k1, k4 := at(g.Freqs, 1000), at(g.Freqs, 4000)
	early, late := 4, 24 // 20 ms and 120 ms
	if g.DB[early][k1] < -3 || g.DB[late][k4] < -3 {
		t.Fatalf("bursts not at their cells: 1 kHz@20ms %.1f, 4 kHz@120ms %.1f", g.DB[early][k1], g.DB[late][k4])
	}
	if g.DB[early][k4] > -40 || g.DB[late][k1] > -40 {
		t.Fatalf("energy where there is none: 4 kHz@20ms %.1f, 1 kHz@120ms %.1f", g.DB[early][k4], g.DB[late][k1])
	}
	var mx float64 = -1e9
	for _, row := range g.DB {
		for _, v := range row {
			mx = math.Max(mx, v)
		}
	}
	near(t, "grid maximum", mx, 0, 1e-9)
}

func TestSpectrogramChecksItsParameters(t *testing.T) {
	h := decayingTone(16000, 144, 100, 0.040)
	for name, p := range map[string]SpectrogramParams{
		"no window":       {LowHz: 15, HighHz: 500, WindowMs: 0, EndMs: 200, Frames: 40, Points: 100, Ref: -1},
		"too many frames": {LowHz: 15, HighHz: 500, WindowMs: 50, EndMs: 200, Frames: 101, Points: 100, Ref: -1},
		"end before start": {LowHz: 15, HighHz: 500, WindowMs: 50, StartMs: 100, EndMs: 50, Frames: 40, Points: 100,
			Ref: -1},
	} {
		if _, err := Spectrogram(h, fs, p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// ---- phase, group delay, step -----------------------------------------------------------------------------------

// onePole is h[n] = (1-a)·a^n starting at sample at: a first-order low-pass whose phase and group delay are known in
// closed form.
func onePole(n, at int, a float64) []float64 {
	h := make([]float64, n)
	v := 1 - a
	for i := at; i < n; i++ {
		h[i] = v
		v *= a
	}
	return h
}

func TestDetailMatchesAFirstOrderLowPass(t *testing.T) {
	const a = 0.99
	for _, delay := range []int{0, 144} { // the direct-sound delay is removed: both give the same answer
		h := onePole(16000, delay, a)
		d, err := Detail(h, fs, DetailParams{GateMs: 100, LowHz: 20, HighHz: 20000, Points: 100, StepMs: 10, Ref: -1, Delay: DelayPeak})
		if err != nil {
			t.Fatal(err)
		}
		near(t, "delay removed", d.DelayMs, float64(delay)*1000/fs, 1e-9)
		for _, f := range []float64{50, 200, 1000, 5000} {
			k := at(d.Freqs, f)
			w := 2 * math.Pi * d.Freqs[k] / fs
			H := complex(1-a, 0) / (1 - complex(a, 0)*cmplx.Exp(complex(0, -w)))
			near(t, "magnitude", d.MagDB[k], 20*math.Log10(cmplx.Abs(H)), 0.1)
			near(t, "phase", d.PhaseDeg[k], cmplx.Phase(H)*180/math.Pi, 1)
			gd := (a*math.Cos(w) - a*a) / (1 - 2*a*math.Cos(w) + a*a) // samples
			near(t, "group delay", d.GroupDelayMs[k], gd*1000/fs, 0.02+0.02*gd*1000/fs)
		}
		// Step response of the low-pass: 1 - a^(n+1) samples after the peak.
		for i, tm := range d.StepTimes {
			n := int(math.Round(tm * fs / 1000))
			want := 0.0
			if n >= 0 {
				want = 1 - math.Pow(a, float64(n+1))
			}
			near(t, "step", d.Step[i], want, 1e-9)
		}
		if d.StepTimes[0] >= 0 || d.StepTimes[len(d.StepTimes)-1] < 9.9 {
			t.Fatalf("step spans %.2f..%.2f ms", d.StepTimes[0], d.StepTimes[len(d.StepTimes)-1])
		}
	}
}

func TestPhaseIsUnwrapped(t *testing.T) {
	// The reference is put 48 samples (1 ms) before the impulse, so that much delay stays in: the phase is then
	// -360°·f·1 ms all the way up, turning twenty times by 20 kHz, with no wraps back to ±180°.
	h := make([]float64, 16000)
	h[144] = 1
	d, err := Detail(h, fs, DetailParams{GateMs: 10, LowHz: 20, HighHz: 20000, Points: 200, Ref: 96, Delay: DelayPeak})
	if err != nil {
		t.Fatal(err)
	}
	near(t, "delay removed", d.DelayMs, 2, 1e-9)
	for i, f := range d.Freqs {
		near(t, "phase", d.PhaseDeg[i], -0.36*f, 0.5)
		near(t, "group delay", d.GroupDelayMs[i], 1, 1e-3)
	}
}

// ---- decay ------------------------------------------------------------------------------------------------------

// reverb is a set of room modes, one decaying tone per frequency in hz, each falling 60 dB in t60 seconds, starting
// at sample at, over a steady white-noise floor floorDB below one tone's amplitude. A tone's energy decays as a clean
// exponential, so a band holding one has a decay time known exactly (noise-excited decays scatter by tens of percent
// in a 333 ms record, which would test the dice, not the code).
func reverb(n, at int, t60, floorDB float64, seed int64, hz ...float64) []float64 {
	rng := rand.New(rand.NewSource(seed))
	h := make([]float64, n)
	fl := math.Pow(10, floorDB/20)
	tau := t60 / (3 * math.Ln10) // amplitude time constant: energy falls 60 dB in 3·ln(10)·tau
	for _, f := range hz {
		tone := decayingTone(n, at, f, tau)
		for i := range h {
			h[i] += tone[i]
		}
	}
	for i := range h {
		h[i] += fl * rng.NormFloat64()
	}
	return h
}

func band(d *DecayResult, hz float64) BandDecay {
	for _, b := range d.Bands {
		if math.Abs(b.Hz-hz) < 1 {
			return b
		}
	}
	panic("no band")
}

func TestDecayRecoversAKnownReverberationTime(t *testing.T) {
	h := reverb(16000, 144, 0.25, -80, 1, 31.5, 500, 1000, 4000)
	d, err := Decay(h, fs, DecayParams{Fraction: 1, LowHz: 30, HighHz: 9000, Ref: 144})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Bands) != 9 || d.Bands[0].Hz != 31.5 || d.Bands[8].Hz != 8000 {
		t.Fatalf("bands %+v", d.Bands)
	}
	if d.Limitation == "" || d.RecordMs < 330 || d.RecordMs > 331 {
		t.Fatalf("limitation %q, record %.1f ms", d.Limitation, d.RecordMs)
	}
	for _, hz := range []float64{500, 1000, 4000} {
		b := band(d, hz)
		if b.T20S == nil || b.EDTS == nil || !b.T20Reliable || !b.EDTReliable {
			t.Fatalf("%v Hz: %+v", hz, b)
		}
		near(t, "T20", *b.T20S, 0.25, 0.0125)
		near(t, "EDT", *b.EDTS, 0.25, 0.0125)
		if b.RangeDB < 50 {
			t.Fatalf("%v Hz range %.1f dB", hz, b.RangeDB)
		}
	}
	// 31.5 Hz: an octave 22 Hz wide rings for about as long as this decay lasts (B·T = 5.5 < 16).
	if b := band(d, 31.5); b.T20Reliable || b.EDTReliable || b.Note == "" {
		t.Fatalf("31.5 Hz trusted: %+v", b)
	}
}

func TestDecayFlagsANoiseFloorTooHighForT20(t *testing.T) {
	h := reverb(16000, 144, 0.25, -5, 2, 1000)
	d, err := Decay(h, fs, DecayParams{Fraction: 3, LowHz: 900, HighHz: 1100, Ref: 144})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Bands) != 1 || d.Bands[0].Hz != 1000 {
		t.Fatalf("bands %+v", d.Bands)
	}
	if b := d.Bands[0]; b.T20Reliable || b.Note == "" {
		t.Fatalf("T20 trusted over a %.1f dB range: %+v", b.RangeDB, b)
	}
}

func TestDecayThirdOctaveCentres(t *testing.T) {
	d, err := Decay(reverb(16000, 144, 0.25, -80, 3, 100), fs, DecayParams{Fraction: 3, LowHz: 20, HighHz: 200, Ref: -1})
	if err != nil {
		t.Fatal(err)
	}
	var hz []float64
	for _, b := range d.Bands {
		hz = append(hz, b.Hz)
	}
	want := []float64{20, 25, 31.5, 40, 50, 63, 80, 100, 125, 160, 200}
	if len(hz) != len(want) {
		t.Fatalf("centres %v", hz)
	}
	for i := range want {
		near(t, "centre", hz[i], want[i], 1e-9)
	}
}

// ---- EQ ---------------------------------------------------------------------------------------------------------

func TestPeakingBiquadMatchesTheAnalogPrototype(t *testing.T) {
	for _, b := range []unit.Band{{Fc: 39, DB: -8, Q: 4.3}, {Fc: 92, DB: -6.5, Q: 6.8}, {Fc: 1000, DB: 6, Q: 1}} {
		bq := Peaking(fs, b.Fc, b.DB, b.Q)
		for f := 15.0; f < 3000; f *= 1.07 {
			near(t, "biquad vs PeakingDB", bq.MagnitudeDB(f, fs), roomeq.PeakingDB(b.Fc, b.DB, b.Q, f), 0.05)
		}
		near(t, "gain at fc", bq.MagnitudeDB(b.Fc, fs), b.DB, 1e-6)
	}
}

func TestApplyEQFiltersInTheTimeDomain(t *testing.T) {
	bands := []unit.Band{{Fc: 39, DB: -8, Q: 4.3}, {Fc: 92, DB: -6.5, Q: 6.8}}
	h := make([]float64, 16000)
	h[144] = 1
	out, skipped, err := ApplyEQ(h, fs, bands)
	if err != nil || len(skipped) != 0 {
		t.Fatal(err, skipped)
	}
	if h[145] != 0 {
		t.Fatal("the input was modified")
	}
	n := 65536
	buf := make([]complex128, n)
	for i, v := range out {
		buf[i] = complex(v, 0)
	}
	dsp.FFT(buf)
	for _, f := range []float64{30, 39, 60, 92, 200, 1000} {
		k := int(math.Round(f * float64(n) / fs))
		fk := float64(k) * fs / float64(n)
		want := roomeq.PeakingDB(39, -8, 4.3, fk) + roomeq.PeakingDB(92, -6.5, 6.8, fk)
		near(t, "filtered impulse", 20*math.Log10(cmplx.Abs(buf[k])), want, 0.1)
	}
	if _, _, err := ApplyEQ(h, fs, []unit.Band{{Fc: 30000, DB: -3, Q: 1}}); err == nil {
		t.Fatal("a band outside the unit's limits was accepted")
	}
}

// The unit takes bands up to 24 kHz; a measurement at 48 kHz (or less) cannot carry one at or above half its rate.
// Such a band is skipped and named, not a reason to refuse the whole simulation.
func TestApplyEQSkipsBandsAtOrAboveHalfTheSampleRate(t *testing.T) {
	h := make([]float64, 4000)
	h[144] = 1
	bands := []unit.Band{{Fc: 24000, DB: -3, Q: 1}, {Fc: 1000, DB: -6, Q: 1}, {Fc: 23000, DB: 2, Q: 2}}
	out, skipped, err := ApplyEQ(h, 44100, bands)
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped) != 2 || skipped[0].Fc != 24000 || skipped[1].Fc != 23000 {
		t.Fatalf("skipped %v", skipped)
	}
	want, _, _ := ApplyEQ(h, 44100, bands[1:2])
	for i := range out {
		if out[i] != want[i] {
			t.Fatalf("sample %d: %v, want only the 1 kHz band applied (%v)", i, out[i], want[i])
		}
	}
}

func TestDecayRefusesARecordTooShortAfterTimeZero(t *testing.T) {
	for _, after := range []int{0, 100, 240, 2000} { // 0, 2, 5 and 41.7 ms after the peak
		h := make([]float64, 144+after+1)
		h[144] = 1
		for i := 145; i < len(h); i++ {
			h[i] = 0.1 * math.Sin(float64(i))
		}
		d, err := Decay(h, fs, DecayParams{Fraction: 1, LowHz: 30, HighHz: 9000, Ref: 144})
		if err == nil {
			t.Fatalf("%d samples after the peak: accepted, %+v", after, d)
		}
		if !strings.Contains(err.Error(), "ms") {
			t.Fatalf("error does not say how long the record is: %v", err)
		}
	}
	// Just long enough: every value is a number, never NaN.
	d, err := Decay(reverb(144+2400, 144, 0.05, -60, 4, 1000), fs, DecayParams{Fraction: 1, LowHz: 30, HighHz: 9000, Ref: 144})
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range d.Bands {
		if math.IsNaN(b.RangeDB) || (b.EDTS != nil && math.IsNaN(*b.EDTS)) || (b.T20S != nil && math.IsNaN(*b.T20S)) {
			t.Fatalf("NaN in %+v", b)
		}
	}
}

// A measurement of both speakers together is neither side: its side is "LR", and EQ goes on it only when every band
// acts on both sides alike (what the left side's bands did to the left speaker cannot be taken out of, or put into,
// the two heard together).
func TestBothSidesTogetherIsNeitherSide(t *testing.T) {
	if Side(Both) != "LR" || Side(-1) != "L" || Side(-2) != "R" {
		t.Fatalf("sides %q %q %q", Side(Both), Side(-1), Side(-2))
	}
	common := []unit.Band{{Fc: 120, DB: -2, Q: 2}, {Fc: 300, DB: 1, Q: 1}}
	got, err := BothBands(common)
	if err != nil || len(got) != 2 {
		t.Fatalf("common bands: %v %v", got, err)
	}
	if got, err := BothBands(nil); err != nil || len(got) != 0 {
		t.Fatalf("no bands: %v %v", got, err)
	}
	sided := append([]unit.Band{{Fc: 40, DB: -3, Q: 4, Channel: "L"}}, common...)
	if _, err := BothBands(sided); err == nil || !strings.Contains(err.Error(), "40 Hz") || !strings.Contains(err.Error(), "left") {
		t.Fatalf("a left-only band: %v", err)
	}
	if got := BandsFor(sided, Both); len(got) != 2 || got[0].Fc != 120 {
		t.Fatalf("BandsFor both: %v", got)
	}
}

func TestBandsForPicksTheMeasuredSide(t *testing.T) {
	bands := []unit.Band{{Fc: 40, DB: -3, Q: 4, Channel: "L"}, {Fc: 90, DB: -4, Q: 5, Channel: "R"}, {Fc: 120, DB: -2, Q: 2}}
	for _, c := range []struct {
		ch   int
		want []float64
	}{{2, []float64{40, 120}}, {-1, []float64{40, 120}}, {3, []float64{90, 120}}, {-2, []float64{90, 120}}, {4, []float64{40, 120}}, {5, []float64{90, 120}}} {
		got := BandsFor(bands, c.ch)
		if len(got) != len(c.want) {
			t.Fatalf("channel %d: %v", c.ch, got)
		}
		for i := range got {
			if got[i].Fc != c.want[i] {
				t.Fatalf("channel %d: %v", c.ch, got)
			}
		}
	}
}
