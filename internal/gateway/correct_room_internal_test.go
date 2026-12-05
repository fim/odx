package gateway

import (
	"math"
	"strings"
	"testing"

	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/fir"
)

// peaking48 is a 4096-tap filter at 48 kHz, lobe at 240: a +6 dB, Q 2 peak at hz, the rest flat (an RBJ biquad's
// impulse, delayed).
func peaking48(hz float64) []float32 {
	a := math.Pow(10, 6.0/40)
	w := 2 * math.Pi * hz / unitRate
	alpha := math.Sin(w) / 4
	b0, b1, b2 := 1+alpha*a, -2*math.Cos(w), 1-alpha*a
	a0, a1, a2 := 1+alpha/a, -2*math.Cos(w), 1-alpha/a
	out := make([]float32, 4096)
	var x1, x2, y1, y2 float64
	for i := 240; i < len(out); i++ {
		x := 0.0
		if i == 240 {
			x = 1
		}
		y := (b0*x + b1*x1 + b2*x2 - a1*y1 - a2*y2) / a0
		out[i], x2, x1, y2, y1 = float32(y), x1, x, y1, y
	}
	return out
}

// highPass48 is a 4096-tap high-pass at hz (windowed sinc subtracted from a unit impulse), lobe at 240: a crossover.
func highPass48(hz float64) []float32 {
	out := make([]float32, 4096)
	const half = 230
	for n := -half; n <= half; n++ {
		x := 2 * hz / unitRate
		s := x
		if n != 0 {
			s = math.Sin(math.Pi*x*float64(n)) / (math.Pi * float64(n))
		}
		w := 0.5 * (1 + math.Cos(math.Pi*float64(n)/half))
		out[240+n] = float32(-s * w)
	}
	out[240] += 1
	return out
}

func profile8(outs map[int][]float32) *fir.FIR {
	f := &fir.FIR{Rate: unitRate, Channels: make([][]float32, 8)}
	for ch := range f.Channels {
		f.Channels[ch] = make([]float32, 4096)
		if t, ok := outs[ch]; ok {
			f.Channels[ch] = t
		}
	}
	return f
}

// The base comes from the unit's 48 kHz filter resampled to the sweep's rate, so a feature stays at its frequency.
func TestRoomBaseIsResampledToTheSweepsRate(t *testing.T) {
	f := profile8(map[int][]float32{2: peaking48(1000), 3: peaking48(1000)})
	for _, fs := range []int{48000, 44100, 96000} {
		taps, err := roomBaseTaps(f, "p", 2, [2]int{2, 3}, fs)
		if err != nil {
			t.Fatalf("%d Hz: %v", fs, err)
		}
		got := (&fir.FIR{Rate: fs, Channels: [][]float32{taps}}).MagnitudeDB(0, 1000)
		if math.Abs(got-6) > 0.2 {
			t.Errorf("%d Hz: the base reads %.2f dB at 1 kHz, want its +6", fs, got)
		}
		if want := 4096 * fs / unitRate; len(taps) < want-2 || len(taps) > want+2 {
			t.Errorf("%d Hz: %d taps, want about %d", fs, len(taps), want)
		}
	}
}

// The audition's prediction reads the base at the sweep's rate: a 44.1 kHz seat sweep taken through the filter that
// plays now predicts, with it, the seat as measured.
func TestRoomPredictionReadsTheBaseAtTheSweepsRate(t *testing.T) {
	main := profile8(map[int][]float32{2: peaking48(1000), 3: peaking48(1000)})
	base, err := roomBaseTaps(main, "p", 2, [2]int{2, 3}, 44100)
	if err != nil {
		t.Fatal(err)
	}
	var measured []correct.Point
	for hz := 100.0; hz < 10000; hz *= 1.1 {
		measured = append(measured, correct.Point{Hz: hz, DB: math.Sin(hz)})
	}
	cs := correctSide{Output: 2, Measured: measured, Room: &roomSide{}, base: base, baseFS: 44100}
	for _, pt := range roomPrediction(cs, "L", main).Installed {
		var m correct.Point
		for _, x := range measured {
			if x.Hz == pt.Hz {
				m = x
			}
		}
		if math.Abs(pt.DB-m.DB) > 0.1 {
			t.Fatalf("%.0f Hz: installed %.2f dB, measured %.2f: the base was read at the wrong rate", pt.Hz, pt.DB, m.DB)
		}
	}
}

// A pass-through is no base; a profile that drives other outputs too (an active speaker, a subwoofer) or whose filter
// on the output is band-limited (a crossover) is not stacked on: the room correction's profile carries the two outputs
// alone, full range, with a pass-through bypass.
func TestRoomBaseRefusesWhatItCannotStackOn(t *testing.T) {
	unit := make([]float32, 4096)
	unit[0] = 1
	if taps, err := roomBaseTaps(profile8(map[int][]float32{2: unit, 3: unit}), "p", 2, [2]int{2, 3}, unitRate); err != nil || taps != nil {
		t.Fatalf("a pass-through: %v, %d taps", err, len(taps))
	}
	for name, c := range map[string]struct {
		f    *fir.FIR
		says string
	}{
		"another output": {profile8(map[int][]float32{0: peaking48(50), 2: peaking48(1000), 3: peaking48(1000)}), "output 0"},
		"band-limited":   {profile8(map[int][]float32{2: highPass48(300), 3: highPass48(300)}), "full range"},
		"silent":         {profile8(map[int][]float32{3: peaking48(1000)}), "no filter on output 2"},
	} {
		if _, err := roomBaseTaps(c.f, "p", 2, [2]int{2, 3}, unitRate); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
