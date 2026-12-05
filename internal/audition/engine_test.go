package audition

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/fim/odx/internal/unit"
)

// pcm is s32le stereo frames of l and r (full scale ±1).
func pcm(l, r []float64) []byte {
	out := make([]byte, 8*len(l))
	for i := range l {
		binary.LittleEndian.PutUint32(out[8*i:], uint32(int32(math.Round(l[i]*(1<<31-1)))))
		binary.LittleEndian.PutUint32(out[8*i+4:], uint32(int32(math.Round(r[i]*(1<<31-1)))))
	}
	return out
}

func unpcm(p []byte) (l, r []float64) {
	for i := 0; i+8 <= len(p); i += 8 {
		l = append(l, float64(int32(binary.LittleEndian.Uint32(p[i:])))/(1<<31))
		r = append(r, float64(int32(binary.LittleEndian.Uint32(p[i+4:])))/(1<<31))
	}
	return l, r
}

func sine(n, rate int, hz, amp float64) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = amp * math.Sin(2*math.Pi*hz*float64(i)/float64(rate))
	}
	return out
}

// impulse is a filter of n taps: gain at tap at.
func impulse(n, at int, gain float64) []float64 {
	h := make([]float64, n)
	h[at] = gain
	return h
}

func flat(rate, taps int, gain float64) Filter {
	return Filter{Rate: rate, L: impulse(taps, 0, gain), R: impulse(taps, 0, gain)}
}

func db(x float64) float64 { return 20 * math.Log10(x) }

// run feeds n frames of l and r through e in chunks of 50 ms, as the hub does, and returns what came out.
func run(e *Engine, rate int, l, r []float64) (ol, or []float64) {
	chunk := rate / 20
	for at := 0; at < len(l); at += chunk {
		end := min(at+chunk, len(l))
		a, b := unpcm(e.Process(rate, pcm(l[at:end], r[at:end])))
		ol, or = append(ol, a...), append(or, b...)
	}
	return ol, or
}

func peakAbs(x []float64) float64 {
	p := 0.0
	for _, v := range x {
		p = math.Max(p, math.Abs(v))
	}
	return p
}

func TestEngineStartsInPassBitExact(t *testing.T) {
	e, err := New(Config{Installed: flat(48000, 4096, 0.5), Candidate: flat(48000, 4096, 0.25)})
	if err != nil {
		t.Fatal(err)
	}
	if e.Selected() != Pass {
		t.Fatalf("a new engine plays %v, want pass", e.Selected())
	}
	in := pcm(sine(4800, 48000, 997, 0.9), sine(4800, 48000, 501, -0.7))
	in[3] ^= 1 // an odd low bit: pass-through must keep every bit
	if out := e.Process(48000, in); string(out) != string(in) {
		t.Fatal("pass-through changed the samples")
	}
}

func TestEngineBranchesFilterAndShareTheAttenuation(t *testing.T) {
	// Installed flat at 0 dB, candidate boosting +6 dB everywhere: both are attenuated by 6 dB, so the candidate
	// plays at 0 dB net and the installed filter 6 dB down: the same attenuation, level-matched to each other.
	e, err := New(Config{Installed: flat(48000, 4096, 1), Candidate: flat(48000, 4096, 2), Fade: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if g := e.GainDB(); math.Abs(g-db(0.5)) > 0.01 {
		t.Fatalf("gain %.2f dB, want %.2f", g, db(0.5))
	}
	x := sine(48000, 48000, 1000, 0.9)
	e.Select(Installed)
	l, _ := run(e, 48000, x, x)
	if p := peakAbs(l[24000:]); math.Abs(p-0.45) > 0.005 {
		t.Fatalf("installed peak %.4f, want 0.45 (6 dB down)", p)
	}
	e.Select(Candidate)
	l, _ = run(e, 48000, x, x)
	if p := peakAbs(l[24000:]); math.Abs(p-0.9) > 0.005 {
		t.Fatalf("candidate peak %.4f, want 0.9 (0 dB net)", p)
	}
}

// TestEngineNeverAboveZeroDB: a candidate boosting +12 dB in one band, played a full-scale sine at that band, never
// comes out louder than it went in; the boost is all spent on the attenuation.
func TestEngineNeverAboveZeroDB(t *testing.T) {
	const rate = 48000
	cand := peakingFIR(rate, 4096, 1000, 12, 2)
	e, err := New(Config{Installed: flat(rate, 4096, 1), Candidate: Filter{Rate: rate, L: cand, R: cand}, Fade: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if g := e.GainDB(); g > -11.9 || g < -12.1 {
		t.Fatalf("gain %.2f dB, want about -12", g)
	}
	x := sine(2*rate, rate, 1000, 0.999)
	e.Select(Candidate)
	l, r := run(e, rate, x, x)
	if p := math.Max(peakAbs(l), peakAbs(r)); p > 0.999*1.001 {
		t.Fatalf("a +12 dB boost played a full-scale sine at %.4f: above the input (0 dB net is the limit)", p)
	}
	if p := peakAbs(l[rate:]); p < 0.98 {
		t.Fatalf("at the boost's centre the candidate plays %.3f, want about full scale (0 dB net)", p)
	}
	// The installed branch is attenuated by the same 12 dB.
	e.Select(Installed)
	l, _ = run(e, rate, x, x)
	if p := peakAbs(l[rate/2:]); math.Abs(db(p/0.999)+12) > 0.1 {
		t.Fatalf("installed at %.2f dB, want -12", db(p/0.999))
	}
}

func TestEngineNoMakeUpGainForACutOnlyFilter(t *testing.T) {
	e, err := New(Config{Installed: flat(48000, 512, 0.5), Candidate: flat(48000, 512, 0.25)})
	if err != nil {
		t.Fatal(err)
	}
	if g := e.GainDB(); g != 0 {
		t.Fatalf("gain %.2f dB for filters that only cut: nothing may be raised to match", g)
	}
}

func TestEngineRefusesMoreThan12dBOfBoost(t *testing.T) {
	_, err := New(Config{Installed: flat(48000, 512, 1), Candidate: flat(48000, 512, math.Pow(10, 13.0/20))})
	if !errors.Is(err, ErrBoost) {
		t.Fatalf("a +13 dB candidate: %v, want ErrBoost", err)
	}
}

func TestEngineEQRunsOnBothFilteredBranchesAndCountsInTheHeadroom(t *testing.T) {
	const rate = 48000
	eq := []unit.Band{{Fc: 100, DB: 6, Q: 2}, {Fc: 1000, DB: -10, Q: 1, Channel: "R"}}
	e, err := New(Config{Installed: flat(rate, 4096, 1), Candidate: flat(rate, 4096, 1), EQ: eq, Fade: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if g := e.GainDB(); math.Abs(g+6) > 0.1 {
		t.Fatalf("gain %.2f dB, want -6: the EQ's +6 dB is boost like any other", g)
	}
	for _, b := range []Branch{Installed, Candidate} {
		e.Select(b)
		x := sine(rate, rate, 1000, 0.5)
		l, r := run(e, rate, x, x)
		gl, gr := db(peakAbs(l[rate/2:])/0.5), db(peakAbs(r[rate/2:])/0.5)
		if math.Abs(gl+6) > 0.3 || math.Abs(gr+16) > 0.3 {
			t.Fatalf("%v at 1 kHz: left %.2f dB, right %.2f dB; want -6 and -16 (the right-only band and the attenuation)", b, gl, gr)
		}
	}
	// Pass is the unit's bypass alone: no EQ, no attenuation.
	e.Select(Pass)
	x := sine(rate, rate, 100, 0.5)
	l, _ := run(e, rate, x, x)
	if p := peakAbs(l[rate/2:]); math.Abs(p-0.5) > 1e-6 {
		t.Fatalf("pass played %.4f, want 0.5 untouched", p)
	}
}

// TestEngineSwitchIsClickFree: installed and candidate are opposite in polarity, so a hard switch would jump by twice
// the signal; the crossfade takes the output through zero smoothly instead.
func TestEngineSwitchIsClickFree(t *testing.T) {
	const rate = 48000
	e, err := New(Config{Installed: flat(rate, 1024, 1), Candidate: flat(rate, 1024, -1)})
	if err != nil {
		t.Fatal(err)
	}
	x := make([]float64, rate*2)
	for i := range x { // off the zero crossings at the chunk edges, where a hard switch would land unheard
		x[i] = 0.8 * math.Sin(2*math.Pi*200*float64(i)/rate+1)
	}
	maxStep := 2 * math.Pi * 200 / rate * 0.8 // the sine's own steepest step
	var out []float64
	chunk := rate / 20
	sw := map[int]Branch{0: Installed, 10: Candidate, 20: Installed, 21: Candidate, 30: Pass}
	for i, at := 0, 0; at < len(x); i, at = i+1, at+chunk {
		if b, ok := sw[i]; ok {
			e.Select(b)
		}
		l, _ := unpcm(e.Process(rate, pcm(x[at:at+chunk], x[at:at+chunk])))
		out = append(out, l...)
	}
	for i := 1; i < len(out); i++ {
		// A 40 ms raised-cosine fade of ±0.8 adds at most π/2·1.6/1920 per sample to the sine's own slope.
		if d := math.Abs(out[i] - out[i-1]); d > maxStep+0.002 {
			t.Fatalf("a step of %.4f at sample %d: a click (the sine alone steps at most %.4f)", d, i, maxStep)
		}
	}
	if e.Selected() != Pass {
		t.Fatalf("selected %v, want pass", e.Selected())
	}
}

func TestEngineSelectReportsWhenTheFadeIsDone(t *testing.T) {
	e, err := New(Config{Installed: flat(48000, 512, 1), Candidate: flat(48000, 512, 1), Fade: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	done := e.Select(Installed)
	select {
	case <-done:
		t.Fatal("done before any audio went through the fade")
	default:
	}
	e.Process(48000, pcm(make([]float64, 240), make([]float64, 240))) // 5 ms: half way
	select {
	case <-done:
		t.Fatal("done half way through the fade")
	default:
	}
	e.Process(48000, pcm(make([]float64, 480), make([]float64, 480)))
	select {
	case <-done:
	default:
		t.Fatal("not done after the whole fade went through")
	}
	// Force switches at once, for when nothing is playing.
	d2 := e.Select(Pass)
	e.Force(Pass)
	select {
	case <-d2:
	default:
		t.Fatal("Force did not finish the fade")
	}
}

// TestEngineResamplesToTheStreamRate: a filter made at 48 kHz delaying by 1 ms still delays by 1 ms at 96 kHz and
// at 44.1 kHz, and keeps its gain.
func TestEngineResamplesToTheStreamRate(t *testing.T) {
	f := Filter{Rate: 48000, L: impulse(4096, 48, 0.5), R: impulse(4096, 48, 0.5)}
	e, err := New(Config{Installed: f, Candidate: f, Fade: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	e.Select(Installed)
	for _, rate := range []int{96000, 44100, 48000} {
		x := make([]float64, rate/2)
		x[rate/10] = 1
		l, _ := run(e, rate, x, x)
		at := 0
		for i := range l {
			if math.Abs(l[i]) > math.Abs(l[at]) {
				at = i
			}
		}
		if want := rate/10 + rate/1000; at != want {
			t.Fatalf("%d Hz: the impulse came out at %d, want %d (1 ms late)", rate, at, want)
		}
		x = sine(rate, rate, 1000, 0.5)
		l, _ = run(e, rate, x, x)
		if p := peakAbs(l[rate/2:]); math.Abs(db(p/0.5)-db(0.5)) > 0.1 {
			t.Fatalf("%d Hz: 1 kHz at %.2f dB, want %.2f", rate, db(p/0.5), db(0.5))
		}
	}
}

func TestEngineRejectsBadFilters(t *testing.T) {
	ok := flat(48000, 512, 1)
	for name, cfg := range map[string]Config{
		"empty":     {Installed: Filter{Rate: 48000}, Candidate: ok},
		"no rate":   {Installed: ok, Candidate: Filter{L: []float64{1}, R: []float64{1}}},
		"too long":  {Installed: ok, Candidate: flat(48000, MaxTaps+1, 1)},
		"not a num": {Installed: ok, Candidate: Filter{Rate: 48000, L: []float64{math.NaN()}, R: []float64{1}}},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// peakingFIR is a 4096-tap FIR whose magnitude is an RBJ peaking band (linear phase, lobe in the middle).
func peakingFIR(rate, taps int, fc, gainDB, q float64) []float64 {
	n := 1 << 16
	h := make([]float64, taps)
	// Frequency sampling: magnitude per bin, linear phase, inverse DFT on the taps directly (slow but plain).
	mag := make([]float64, n/2+1)
	for k := range mag {
		f := float64(k) * float64(rate) / float64(n)
		mag[k] = math.Pow(10, peakDB(f, rate, fc, gainDB, q)/20)
	}
	c := taps / 2
	for i := range h {
		var s float64
		for k := 0; k <= n/2; k += 16 { // coarse grid: n/16 points across the band
			w := 2 * math.Pi * float64(k) / float64(n)
			v := mag[k] * math.Cos(w*float64(i-c))
			if k == 0 || k == n/2 {
				v /= 2
			}
			s += v
		}
		h[i] = s * 2 / float64(n/16)
		h[i] *= 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/float64(taps-1)) // Hann
	}
	return h
}

func peakDB(f float64, rate int, fc, gainDB, q float64) float64 {
	a := math.Pow(10, gainDB/40)
	w0 := 2 * math.Pi * fc / float64(rate)
	alpha := math.Sin(w0) / (2 * q)
	b0, b1, b2 := 1+alpha*a, -2*math.Cos(w0), 1-alpha*a
	a0, a1, a2 := 1+alpha/a, -2*math.Cos(w0), 1-alpha/a
	w := 2 * math.Pi * f / float64(rate)
	num := complexAbs(b0+b1*math.Cos(-w)+b2*math.Cos(-2*w), b1*math.Sin(-w)+b2*math.Sin(-2*w))
	den := complexAbs(a0+a1*math.Cos(-w)+a2*math.Cos(-2*w), a1*math.Sin(-w)+a2*math.Sin(-2*w))
	return 20 * math.Log10(num/den)
}

func complexAbs(re, im float64) float64 { return math.Hypot(re, im) }
