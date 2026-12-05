package live

import (
	"math"
	"math/cmplx"
	"math/rand/v2"
	"testing"
)

const fs = 48000

// pink is deterministic pink-ish noise (white through a three-pole approximation), with optional quiet gaps every
// gapEvery seconds (gapLen long), as music has.
func pink(n int, seed uint64, gapEvery, gapLen float64) []float32 {
	rng := rand.New(rand.NewPCG(seed, 7))
	out := make([]float32, n)
	var b0, b1, b2 float64
	for i := range out {
		w := rng.NormFloat64()
		b0 = 0.99765*b0 + w*0.0990460
		b1 = 0.96300*b1 + w*0.2965164
		b2 = 0.57000*b2 + w*1.0526913
		v := (b0 + b1 + b2 + w*0.1848) * 0.05
		if gapEvery > 0 {
			t := math.Mod(float64(i)/fs, gapEvery)
			if t < gapLen {
				v *= 0.001
			}
		}
		out[i] = float32(v)
	}
	return out
}

// peakEQ is an RBJ peaking biquad.
type biquad struct{ b0, b1, b2, a1, a2 float64 }

func peakEQ(f0, gainDB, q float64) biquad {
	a := math.Pow(10, gainDB/40)
	w := 2 * math.Pi * f0 / fs
	alpha := math.Sin(w) / (2 * q)
	a0 := 1 + alpha/a
	return biquad{(1 + alpha*a) / a0, -2 * math.Cos(w) / a0, (1 - alpha*a) / a0, -2 * math.Cos(w) / a0, (1 - alpha/a) / a0}
}

func (q biquad) run(x []float64) []float64 {
	y := make([]float64, len(x))
	var x1, x2, y1, y2 float64
	for i, v := range x {
		o := q.b0*v + q.b1*x1 + q.b2*x2 - q.a1*y1 - q.a2*y2
		x2, x1, y2, y1 = x1, v, y1, o
		y[i] = o
	}
	return y
}

func (q biquad) at(f float64) complex128 {
	z := cmplx.Exp(complex(0, -2*math.Pi*f/fs))
	return (complex(q.b0, 0) + complex(q.b1, 0)*z + complex(q.b2, 0)*z*z) / (1 + complex(q.a1, 0)*z + complex(q.a2, 0)*z*z)
}

// room plays ref through filter, gain and delay into a microphone whose clock runs ppm fast: capture sample c holds
// the room's output at reference time (c − startDelay)/(1+ppm·1e−6)... expressed as the reference position
// r(c) = (c − delay)·ratio, with noise at noiseDB re full scale.
func room(ref []float32, filter func([]float64) []float64, gain, delay, ppm, noiseDB float64, n int) []float64 {
	x := make([]float64, len(ref))
	for i, v := range ref {
		x[i] = float64(v)
	}
	y := filter(x)
	y32 := make([]float32, len(y))
	for i, v := range y {
		y32[i] = float32(gain * v)
	}
	ratio := 1 / (1 + ppm*1e-6) // a fast microphone clock takes more samples per second of music
	rng := rand.New(rand.NewPCG(99, 1))
	out := make([]float64, n)
	g := math.Pow(10, noiseDB/20)
	for c := range out {
		pos := (float64(c) - delay) * ratio
		if v, ok := interp(y32, pos); ok {
			out[c] = v
		}
		out[c] += g * rng.NormFloat64()
	}
	return out
}

func feed(e *Engine, capt []float64, block int) {
	for i := 0; i < len(capt); i += block {
		e.Write(capt[i:min(i+block, len(capt))])
	}
}

func TestCorrelateFindsAFractionalLag(t *testing.T) {
	ref := pink(1<<15, 1, 0, 0)
	for _, lag := range []float64{0, 3.25, -7.5, 40.4} {
		cap := make([]float64, len(ref))
		for i := range cap {
			v, _ := interp(ref, float64(i)-lag)
			cap[i] = v
		}
		pred := make([]float64, len(ref))
		for i, v := range ref {
			pred[i] = float64(v)
		}
		got, q := lagOf(cap, pred, 64, fs)
		if math.Abs(got-lag) > 0.1 || q < 20 {
			t.Errorf("lag %g: got %.3f (quality %.1f dB)", lag, got, q)
		}
	}
}

func TestEngineLocksTracksDriftAndMeasuresTheTransferFunction(t *testing.T) {
	for _, ppm := range []float64{50, -50, 0} {
		ref := pink(40*fs, 3, 7, 0.4)
		eq := peakEQ(1000, 6, 1.4)
		capt := room(ref, eq.run, 0.5, 1.7*fs, ppm, -70, 36*fs) // the music reaches the mic 1.7 s after capture starts
		e, err := New(Config{FS: fs, Inputs: 1}, [][]float32{ref})
		if err != nil {
			t.Fatal(err)
		}
		feed(e, capt, 960)
		st := e.Status()
		if !st.Locked {
			t.Fatalf("%g ppm: not locked: %+v", ppm, st)
		}
		if math.Abs(st.DriftPPM-ppm) > 1 {
			t.Errorf("%g ppm: drift read %.2f ppm", ppm, st.DriftPPM)
		}
		if st.Points < 5 || st.ScatterSamples > 0.5 {
			t.Errorf("%g ppm: %d alignment points scattered %.2f samples about the line, want several within half a sample", ppm, st.Points, st.ScatterSamples)
		}
		if math.Abs(st.OffsetSeconds-1.7) > 0.001 {
			t.Errorf("%g ppm: offset %.4f s, want 1.7", ppm, st.OffsetSeconds)
		}
		cv := e.Live(DefaultGrid())
		side := cv.Sides[0]
		for i, f := range cv.Hz {
			if f < 60 || f > 12000 {
				continue
			}
			want := 20*math.Log10(cmplx.Abs(eq.at(f))) - 6.02
			if d := side.DB[i] - want; math.Abs(d) > 0.5 {
				t.Errorf("%g ppm: %.0f Hz: %.2f dB, want %.2f", ppm, f, side.DB[i], want)
			}
			if side.Coh[i] < 0.95 {
				t.Errorf("%g ppm: %.0f Hz: coherence %.3f", ppm, f, side.Coh[i])
			}
		}
	}
}

// Without drift correction a 50 ppm clock difference smears the treble: the control for the test above.
func TestWithoutDriftCorrectionTheTrebleLosesCoherence(t *testing.T) {
	ref := pink(40*fs, 3, 0, 0)
	capt := room(ref, func(x []float64) []float64 { return x }, 0.5, 0.5*fs, 50, -70, 36*fs)
	e, _ := New(Config{FS: fs, Inputs: 1, NoDrift: true, RealignEvery: 1e9}, [][]float32{ref})
	feed(e, capt, 4800)
	cv := e.Live(DefaultGrid())
	worst := 1.0
	for i, f := range cv.Hz {
		if f > 8000 && f < 12000 {
			worst = math.Min(worst, cv.Sides[0].Coh[i])
		}
	}
	if worst > 0.8 {
		t.Fatalf("coherence at 8-12 kHz stayed at %.3f without drift tracking", worst)
	}
}

func TestStateSnapshotsAverageOnlyTheirOwnTime(t *testing.T) {
	ref := pink(46*fs, 5, 0, 0)
	a, b := peakEQ(200, -8, 2), peakEQ(3000, 5, 1)
	// The first 20 s go through a, the rest through b.
	sw := 20 * fs
	ya := room(ref, a.run, 0.5, 0.3*fs, 20, -70, 42*fs)
	yb := room(ref, b.run, 0.5, 0.3*fs, 20, -70, 42*fs)
	e, _ := New(Config{FS: fs, Inputs: 1}, [][]float32{ref})
	e.SetState("a")
	feed(e, ya[:sw], 960)
	e.SetState("b")
	feed(e, yb[sw:], 960)
	g := DefaultGrid()
	for _, c := range []struct {
		key string
		q   biquad
	}{{"a", a}, {"b", b}} {
		cv, secs, ok := e.Snapshot(c.key, g)
		if !ok || secs < 15 {
			t.Fatalf("%s: %v, %.1f s", c.key, ok, secs)
		}
		for i, f := range cv.Hz {
			if f < 80 || f > 10000 {
				continue
			}
			want := 20*math.Log10(cmplx.Abs(c.q.at(f))) - 6.02
			if d := cv.Sides[0].DB[i] - want; math.Abs(d) > 0.6 {
				t.Errorf("state %s at %.0f Hz: %.2f dB, want %.2f", c.key, f, cv.Sides[0].DB[i], want)
			}
		}
	}
	tl := e.Timeline()
	if len(tl) != 2 || tl[0].Key != "a" || tl[1].Key != "b" || math.Abs(tl[1].At-20) > 0.05 {
		t.Fatalf("timeline %+v", tl)
	}
}

// A change stamped beyond what the engine has taken (blocks still queued from the microphone) holds those blocks
// for the state before it.
func TestAChangeStampedAheadKeepsQueuedAudioInTheStateBefore(t *testing.T) {
	ref := pink(30*fs, 7, 0, 0)
	capt := room(ref, func(x []float64) []float64 { return x }, 0.5, 0.2*fs, 0, -70, 26*fs)
	e, _ := New(Config{FS: fs, Inputs: 1}, [][]float32{ref})
	e.SetState("a")
	feed(e, capt[:10*fs], 960)
	e.SetStateAt("b", 13*fs) // the switch happened at 13 s; 10–13 s is still on its way
	feed(e, capt[10*fs:], 960)
	tl := e.Timeline()
	if len(tl) != 2 || tl[1].At != 13 {
		t.Fatalf("timeline %+v", tl)
	}
	secs := e.StateSeconds()
	// a: from the first analysed block to 13 s; b: from 13 s + settle to the end.
	if secs["a"] < 9 || secs["b"] > 12 {
		t.Fatalf("seconds %v", secs)
	}
	e.SetStateAt("c", 1) // never before the previous change
	if tl := e.Timeline(); tl[2].At != 13 {
		t.Fatalf("an out-of-order change was stamped at %v", tl[2].At)
	}
}

func TestDualInputSeparatesTheSidesWhereTheyDiffer(t *testing.T) {
	n := 40 * fs
	common := pink(n, 11, 0, 0)
	l, r := pink(n, 12, 0, 0), pink(n, 13, 0, 0)
	refL, refR := make([]float32, n), make([]float32, n)
	for i := range refL {
		refL[i] = 0.4*common[i] + l[i] // partly correlated, as stereo music is
		refR[i] = 0.4*common[i] + r[i]
	}
	hl, hr := peakEQ(500, 6, 1), peakEQ(2000, -6, 1)
	yl := room(refL, hl.run, 0.5, 0.2*fs, 30, -70, 36*fs)
	yr := room(refR, hr.run, 0.25, 0.2*fs, 30, -200, 36*fs)
	capt := make([]float64, len(yl))
	for i := range capt {
		capt[i] = yl[i] + yr[i]
	}
	e, err := New(Config{FS: fs, Inputs: 2}, [][]float32{refL, refR})
	if err != nil {
		t.Fatal(err)
	}
	feed(e, capt, 960)
	cv := e.Live(DefaultGrid())
	if len(cv.Sides) != 3 || cv.Sides[0].Name != "L" || cv.Sides[1].Name != "R" || cv.Sides[2].Name != "sum" {
		t.Fatalf("sides %+v", cv.Sides)
	}
	for i, f := range cv.Hz {
		if f < 100 || f > 10000 {
			continue
		}
		wl := 20*math.Log10(cmplx.Abs(hl.at(f))) - 6.02
		wr := 20*math.Log10(cmplx.Abs(hr.at(f))) - 12.04
		if d := cv.Sides[0].DB[i] - wl; math.Abs(d) > 0.6 {
			t.Errorf("L at %.0f Hz: %.2f, want %.2f", f, cv.Sides[0].DB[i], wl)
		}
		if d := cv.Sides[1].DB[i] - wr; math.Abs(d) > 0.6 {
			t.Errorf("R at %.0f Hz: %.2f, want %.2f", f, cv.Sides[1].DB[i], wr)
		}
		if cv.Sides[0].Coh[i] < 0.8 {
			t.Errorf("L at %.0f Hz: trust %.2f", f, cv.Sides[0].Coh[i])
		}
	}
}

func TestDualInputDistrustsIdenticalChannels(t *testing.T) {
	n := 30 * fs
	mono := pink(n, 21, 0, 0)
	capt := room(mono, func(x []float64) []float64 { return x }, 0.5, 0.2*fs, 0, -70, 26*fs)
	e, _ := New(Config{FS: fs, Inputs: 2}, [][]float32{mono, mono})
	feed(e, capt, 4800)
	cv := e.Live(DefaultGrid())
	for i, f := range cv.Hz {
		if f > 100 && f < 10000 && (cv.Sides[0].Coh[i] > 0.2 || cv.Sides[1].Coh[i] > 0.2) {
			t.Fatalf("%.0f Hz: L/R trusted (%.2f/%.2f) with identical channels", f, cv.Sides[0].Coh[i], cv.Sides[1].Coh[i])
		}
		if f > 100 && f < 10000 && cv.Sides[2].Coh[i] < 0.95 {
			t.Fatalf("%.0f Hz: the sum is not trusted (%.2f)", f, cv.Sides[2].Coh[i])
		}
	}
}

func TestImpulsePutsThePeakAtThreeMilliseconds(t *testing.T) {
	ref := pink(30*fs, 31, 0, 0)
	capt := room(ref, func(x []float64) []float64 { return x }, 0.5, 0.25*fs, 10, -70, 26*fs)
	e, _ := New(Config{FS: fs, Inputs: 1}, [][]float32{ref})
	e.SetState("x")
	feed(e, capt, 960)
	h, err := e.Impulse("x", 0)
	if err != nil {
		t.Fatal(err)
	}
	pk, at := 0.0, 0
	for i, v := range h {
		if math.Abs(v) > pk {
			pk, at = math.Abs(v), i
		}
	}
	if at != 144 || math.Abs(pk-0.5) > 0.05 {
		t.Fatalf("peak %.3f at %d, want 0.5 at 144", pk, at)
	}
	if _, err := e.Impulse("nope", 0); err == nil {
		t.Fatal("an unknown state gave an impulse")
	}
}

// With two inputs the impulse of both speakers together (the sum, side SideSum) is there too: it reads where the
// sides cannot be told apart, as with identical channels (mono music). Both channels heard at 0.5 in all, L+R as one
// input, is 0.25.
func TestTheSumHasAnImpulseWhereTheSidesCannotBeSeparated(t *testing.T) {
	n := 30 * fs
	mono := pink(n, 21, 0, 0)
	capt := room(mono, func(x []float64) []float64 { return x }, 0.5, 0.25*fs, 0, -70, 26*fs)
	e, _ := New(Config{FS: fs, Inputs: 2}, [][]float32{mono, mono})
	e.SetState("x")
	feed(e, capt, 960)
	h, err := e.Impulse("x", SideSum)
	if err != nil {
		t.Fatal(err)
	}
	pk, at := 0.0, 0
	for i, v := range h {
		if math.Abs(v) > pk {
			pk, at = math.Abs(v), i
		}
	}
	if at != 144 || math.Abs(pk-0.25) > 0.03 {
		t.Fatalf("sum peak %.3f at %d, want 0.25 at 144", pk, at)
	}
	if _, err := e.Impulse("x", SideSum+1); err == nil {
		t.Fatal("a fourth curve gave an impulse")
	}
	one, _ := New(Config{FS: fs, Inputs: 1}, [][]float32{mono})
	one.SetState("x")
	feed(one, capt, 960)
	if _, err := one.Impulse("x", SideSum); err == nil {
		t.Fatal("one input gave a sum")
	}
}

// A long quiet passage after the lock (nothing to realign against, so no block can be analysed) must not let the
// held recording grow without bound, and must eventually drop the lock so the music is found again after it.
func TestALongQuietPassageIsBoundedAndRelocks(t *testing.T) {
	n := 120 * fs
	ref := pink(n, 51, 0, 0)
	for i := 6 * fs; i < 100*fs; i++ {
		ref[i] = 0 // 94 s of silence in the track
	}
	capt := room(ref, func(x []float64) []float64 { return x }, 0.5, 0.3*fs, 0, -70, 118*fs)
	e, _ := New(Config{FS: fs, Inputs: 1}, [][]float32{ref})
	sawLock, lost, most := false, false, 0
	for i := 0; i < 98*fs; i += 960 {
		e.Write(capt[i : i+960])
		most = max(most, len(e.cap))
		sawLock = sawLock || e.locked
		lost = lost || (sawLock && !e.locked)
	}
	if !sawLock || !lost {
		t.Fatalf("locked %v, lock dropped in the quiet %v", sawLock, lost)
	}
	if bound := maxHeldSeconds*fs + acquireLen + e.cfg.NFFT; most > bound {
		t.Fatalf("held %d samples (%.0f s) during the quiet passage, more than %d", most, float64(most)/fs, bound)
	}
	feed(e, capt[98*fs:], 960)
	if !e.Status().Locked {
		t.Fatalf("the music after the quiet passage was not found again: %+v", e.Status())
	}
}

func TestSilenceNeverLocks(t *testing.T) {
	ref := pink(20*fs, 41, 0, 0)
	e, _ := New(Config{FS: fs, Inputs: 1}, [][]float32{ref})
	rng := rand.New(rand.NewPCG(1, 2))
	noise := make([]float64, 10*fs)
	for i := range noise {
		noise[i] = 1e-3 * rng.NormFloat64()
	}
	feed(e, noise, 4800)
	if st := e.Status(); st.Locked {
		t.Fatalf("locked onto noise: %+v", st)
	}
}
