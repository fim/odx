package resample_test

import (
	"math"
	"math/cmplx"
	"testing"

	"github.com/fim/odx/internal/resample"
)

// magnitude of h (coefficients at rate fs) at f Hz, in dB
func magDB(h []float64, fs int, f float64) float64 {
	var sum complex128
	w := 2 * math.Pi * f / float64(fs)
	for k, v := range h {
		sum += complex(v, 0) * cmplx.Exp(complex(0, -w*float64(k)))
	}
	return 20 * math.Log10(cmplx.Abs(sum))
}

// A low-pass FIR designed at one rate must have the same frequency response after resampling to 48 kHz, DC gain
// included: the coefficients are scaled by the rate ratio, or a 96→48 conversion would lose 6 dB.
func TestFIRKeepsItsResponseAcross48kConversions(t *testing.T) {
	for _, from := range []int{44100, 96000, 192000} {
		// windowed-sinc low-pass at 3 kHz, 801 taps, with a +2 dB gain
		n := 801
		h := make([]float64, n)
		fc := 3000.0 / float64(from)
		for k := range h {
			x := float64(k - n/2)
			s := 2 * fc
			if x != 0 {
				s = math.Sin(2*math.Pi*fc*x) / (math.Pi * x)
			}
			h[k] = s * (0.42 - 0.5*math.Cos(2*math.Pi*float64(k)/float64(n-1)) + 0.08*math.Cos(4*math.Pi*float64(k)/float64(n-1))) * math.Pow(10, 2.0/20)
		}
		g, err := resample.FIR(h, from, 48000)
		if err != nil {
			t.Fatal(err)
		}
		wantLen := int(math.Round(float64(n) * 48000 / float64(from)))
		if math.Abs(float64(len(g)-wantLen)) > 1 {
			t.Errorf("%d→48k: %d taps, want about %d", from, len(g), wantLen)
		}
		for _, f := range []float64{10, 500, 1000, 2000} {
			if d := magDB(g, 48000, f) - magDB(h, from, f); math.Abs(d) > 0.1 {
				t.Errorf("%d→48k: %.0f Hz off by %.2f dB", from, f, d)
			}
		}
		if g2 := magDB(g, 48000, 6000); g2 > -40 {
			t.Errorf("%d→48k: stop band only %.1f dB at 6 kHz", from, g2)
		}
	}
}

func TestSameRateIsACopy(t *testing.T) {
	h := []float64{0, 0.5, 1, 0.5, 0}
	g, err := resample.FIR(h, 48000, 48000)
	if err != nil || len(g) != len(h) || g[2] != 1 {
		t.Fatalf("%v %v", err, g)
	}
	g[2] = 9
	if h[2] != 1 {
		t.Fatal("not a copy")
	}
}

func TestRefusesNonsense(t *testing.T) {
	if _, err := resample.FIR([]float64{1}, 0, 48000); err == nil {
		t.Error("zero rate accepted")
	}
	if _, err := resample.FIR(nil, 44100, 48000); err == nil {
		t.Error("empty input accepted")
	}
	if _, err := resample.FIR(make([]float64, 3_000_000), 44100, 48000); err == nil {
		t.Error("a 3M-tap input accepted")
	}
}
