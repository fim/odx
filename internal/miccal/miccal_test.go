package miccal

import (
	"fmt"
	"math"
	"math/cmplx"
	"strings"
	"testing"

	"github.com/fim/odx/internal/dsp"
)

// umik is the shape of a miniDSP UMIK-1 calibration file (values made up, layout as miniDSP ships it).
const umik = `"Sens Factor =-1.378dB, SERNO: 7012345"
10.054	-3.2120
10.179	-3.1200
20.0	-1.0
100	-0.25
1000	0
5000	0.75
10000	1.5
20000	-2.5
`

func TestParsesAUMIKFile(t *testing.T) {
	c, err := Parse(umik)
	if err != nil {
		t.Fatal(err)
	}
	if c.SensFactorDB == nil || *c.SensFactorDB != -1.378 || c.Serial != "7012345" {
		t.Fatalf("header: sens %v serial %q", c.SensFactorDB, c.Serial)
	}
	if len(c.Points) != 8 || c.Points[0].Hz != 10.054 || c.Points[7].DB != -2.5 {
		t.Fatalf("points %v", c.Points)
	}
}

func TestParsesREWStyleFilesWithCommentsAndPhase(t *testing.T) {
	text := "* REW calibration file\n* 90 degree\r\n\"Sens Factor =.6807dB, AGain =18dB, SERNO: 8000123\"\r\n20, -1.0, 3.5\r\n1000,0,0\r\n\r\n20000 , 2.0 , -10\r\n"
	c, err := Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	if c.SensFactorDB == nil || math.Abs(*c.SensFactorDB-0.6807) > 1e-12 || c.Serial != "8000123" || c.AGainDB == nil || *c.AGainDB != 18 {
		t.Fatalf("header: %+v", c)
	}
	if len(c.Points) != 3 || c.Points[2].Hz != 20000 || c.Points[2].DB != 2 {
		t.Fatalf("points %v", c.Points)
	}
	// No header at all is fine too: plain "freq dB" lines.
	c, err = Parse("20 1\n20000 -1\n")
	if err != nil || c.SensFactorDB != nil || len(c.Points) != 2 {
		t.Fatalf("plain: %+v %v", c, err)
	}
}

func TestRefusesWhatIsNotACalibration(t *testing.T) {
	for name, text := range map[string]string{
		"empty":      "",
		"one point":  "1000 0\n",
		"garbage":    "<html>not a cal file</html>\n",
		"backwards":  "1000 0\n20 1\n",
		"duplicate":  "20 0\n20 1\n",
		"negative":   "-20 0\n1000 0\n",
		"huge":       "20 0\n1000 90\n",
		"nan":        "20 0\n1000 NaN\n",
		"text tail":  "20 0\n1000 0\nnot a number line 5\n",
		"too many":   strings.Repeat("1 0\n", 0) + manyPoints(maxPoints+1),
		"zero hertz": "0 0\n1000 0\n",
	} {
		if _, err := Parse(text); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func manyPoints(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "%d 0\n", i)
	}
	return b.String()
}

func TestDBAtInterpolatesOnLogFrequencyAndHoldsTheEnds(t *testing.T) {
	c, _ := Parse("100 0\n1000 10\n")
	for _, tc := range []struct{ f, want float64 }{
		{10, 0}, {100, 0}, {math.Sqrt(100 * 1000), 5}, {1000, 10}, {24000, 10},
	} {
		if got := c.DBAt(tc.f); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("DBAt(%g) = %g, want %g", tc.f, got, tc.want)
		}
	}
}

// A minimum-phase system's own magnitude, used as a calibration, is undone exactly by a minimum-phase correction:
// the corrected impulse is a unit impulse. A magnitude-only (zero-phase) correction would leave a smeared impulse.
func TestCorrectionIsMinimumPhase(t *testing.T) {
	const fs = 48000
	// H(z) = (1 − 0.5 z⁻¹) / (1 − 0.2 z⁻¹): zero and pole inside the unit circle, so minimum phase.
	mag := func(f float64) float64 {
		z := cmplx.Rect(1, -2*math.Pi*f/fs)
		return cmplx.Abs((1 - 0.5*z) / (1 - 0.2*z))
	}
	var b strings.Builder
	for f := 2.0; f <= fs/2; f *= math.Pow(2, 1.0/48) {
		fmt.Fprintf(&b, "%.4f %.6f\n", f, 20*math.Log10(mag(f)))
	}
	fmt.Fprintf(&b, "%d %.6f\n", fs/2, 20*math.Log10(mag(fs/2)))
	c, err := Parse(b.String())
	if err != nil {
		t.Fatal(err)
	}
	h := make([]float64, 4096)
	y1 := 0.0
	for i := range h { // impulse response of H
		x, x1 := 0.0, 0.0
		if i == 0 {
			x = 1
		}
		if i == 1 {
			x1 = 1
		}
		h[i] = x - 0.5*x1 + 0.2*y1
		y1 = h[i]
	}
	got := c.Correct(h, fs)
	if len(got) != len(h) {
		t.Fatalf("%d samples back for %d", len(got), len(h))
	}
	if math.Abs(got[0]-1) > 0.01 {
		t.Fatalf("corrected impulse starts at %v, want 1", got[0])
	}
	for i, v := range got[1:] {
		if math.Abs(v) > 0.01 {
			t.Fatalf("sample %d is %v; a minimum-phase correction leaves a clean impulse", i+1, v)
		}
	}
}

func TestCorrectionRemovesTheMicResponse(t *testing.T) {
	c, _ := Parse(umik)
	const fs = 48000
	h := make([]float64, 8192)
	h[100] = 1
	got := c.Correct(h, fs)
	n := 65536
	buf := make([]complex128, n)
	for i, v := range got {
		buf[i] = complex(v, 0)
	}
	dsp.FFT(buf)
	for _, f := range []float64{30, 100, 1000, 5000, 10000, 15000} {
		k := int(math.Round(f * float64(n) / fs))
		g := 20 * math.Log10(cmplx.Abs(buf[k]))
		if want := -c.DBAt(f); math.Abs(g-want) > 0.15 {
			t.Errorf("%g Hz: corrected impulse is %.2f dB, want %.2f", f, g, want)
		}
	}
}

func TestSPLScale(t *testing.T) {
	c, _ := Parse(umik)
	// −18 dBFS at 94 dB SPL nominal, moved by the sens factor: 0 dBFS = 94 + 18 − (−1.378).
	if got, ok := c.FullScaleSPL(); !ok || math.Abs(got-(112+1.378)) > 1e-9 {
		t.Fatalf("full scale %v %v", got, ok)
	}
	plain, _ := Parse("20 0\n1000 0\n")
	if _, ok := plain.FullScaleSPL(); ok {
		t.Fatal("a file without a sensitivity cannot give SPL")
	}
}
