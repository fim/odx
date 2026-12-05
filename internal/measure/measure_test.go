package measure_test

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"testing"

	"github.com/fim/odx/internal/measure"
)

type fixture struct {
	FS          int `json:"fs"`
	Left, Right struct {
		Channel int       `json:"channel"`
		MicPeak float64   `json:"micPeak"`
		H       []float64 `json:"h"`
	}
}

func load(t *testing.T) fixture {
	t.Helper()
	b, err := os.ReadFile("../../fixtures/measure-impulse-2026-11-08.json")
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestParseResultPicksThePlayedChannel(t *testing.T) {
	b, err := os.ReadFile("../../fixtures/measure-result-small.json")
	if err != nil {
		t.Fatal(err)
	}
	var env struct{ Result json.RawMessage }
	if err := json.Unmarshal(b, &env); err != nil {
		t.Fatal(err)
	}
	im, err := measure.ParseResult(env.Result, 2, 48000)
	if err != nil {
		t.Fatal(err)
	}
	if im.Channel != 2 || im.FS != 48000 || len(im.H) != 8 || im.H[2] != -0.5 {
		t.Fatalf("wrong impulse: %+v", im)
	}
	if want := 20 * math.Log10(7.0/2147483648); math.Abs(im.MicPeakDBFS-want) > 1e-9 {
		t.Fatalf("mic peak %v dBFS, want %v", im.MicPeakDBFS, want)
	}
	// A whole-side sweep (-1 left, -2 right) lands in rows 0 and 1.
	if _, err := measure.ParseResult(env.Result, -1, 48000); err == nil {
		t.Fatal("an all-zero row must be an error, not a silent empty measurement")
	}
}

func TestParseResultReportsUnitErrors(t *testing.T) {
	if _, err := measure.ParseResult(json.RawMessage(`{"error":{"error":"Stopped early"}}`), 2, 48000); err == nil {
		t.Fatal("a unit-side error must surface")
	}
}

// The 2026-11-08 run: peak at sample 144, inverted polarity, first reflection 3.25 ms (left) and 3.5 ms (right) after
// the direct sound — the values read off by hand during the session.
func TestAnalyseFindsPeakPolarityAndFirstReflection(t *testing.T) {
	f := load(t)
	for _, c := range []struct {
		name   string
		h      []float64
		reflMs float64
	}{{"left", f.Left.H, 3.25}, {"right", f.Right.H, 3.5}} {
		a := measure.Analyse(c.h, f.FS)
		if a.PeakIndex != 144 || a.Polarity != -1 {
			t.Errorf("%s: peak %d polarity %d, want 144 / -1", c.name, a.PeakIndex, a.Polarity)
		}
		if math.Abs(a.ReflectionMs-c.reflMs) > 0.3 {
			t.Errorf("%s: first reflection %.2f ms, want about %.2f", c.name, a.ReflectionMs, c.reflMs)
		}
		if a.GateMs >= a.ReflectionMs || a.GateMs < a.ReflectionMs-0.5 {
			t.Errorf("%s: suggested gate %.2f ms must sit just before the reflection at %.2f", c.name, a.GateMs, a.ReflectionMs)
		}
	}
}

func TestGatedResponseOfAUnitImpulseIsFlat(t *testing.T) {
	h := make([]float64, 4800)
	h[100] = 1
	for _, p := range measure.GatedResponse(h, 48000, 5, 300, 20000) {
		if math.Abs(p.DB) > 0.1 {
			t.Fatalf("unit impulse not flat: %.2f dB at %.0f Hz", p.DB, p.Hz)
		}
	}
}

func TestGatedResponseCoversTheBandOnALogGrid(t *testing.T) {
	f := load(t)
	r := measure.GatedResponse(f.Left.H, f.FS, 3.2, 300, 20000)
	if len(r) < 100 || r[0].Hz < 300 || r[len(r)-1].Hz > 20000*1.01 {
		t.Fatalf("grid %d points %.0f..%.0f Hz", len(r), r[0].Hz, r[len(r)-1].Hz)
	}
	for i := 1; i < len(r); i++ {
		if ratio := r[i].Hz / r[i-1].Hz; math.Abs(ratio-r[1].Hz/r[0].Hz) > 1e-9 {
			t.Fatal("grid is not logarithmic")
		}
	}
}

// REW imports a mono IEEE-float WAV at the measurement's rate, unnormalised.
func TestWAVIsMonoFloat32(t *testing.T) {
	h := []float64{0, 0.5, -0.25}
	b := measure.WAV(h, 48000)
	if !bytes.Equal(b[0:4], []byte("RIFF")) || !bytes.Equal(b[8:12], []byte("WAVE")) {
		t.Fatal("not a RIFF/WAVE file")
	}
	fmtc := b[20:36]
	if tag, ch, rate, bits := binary.LittleEndian.Uint16(fmtc[0:]), binary.LittleEndian.Uint16(fmtc[2:]),
		binary.LittleEndian.Uint32(fmtc[4:]), binary.LittleEndian.Uint16(fmtc[14:]); tag != 3 || ch != 1 || rate != 48000 || bits != 32 {
		t.Fatalf("fmt tag %d ch %d rate %d bits %d, want 3/1/48000/32", tag, ch, rate, bits)
	}
	data := b[len(b)-12:]
	for i, want := range h {
		if got := math.Float32frombits(binary.LittleEndian.Uint32(data[4*i:])); float64(got) != want {
			t.Fatalf("sample %d = %v, want %v", i, got, want)
		}
	}
	if int(binary.LittleEndian.Uint32(b[4:8])) != len(b)-8 {
		t.Fatal("RIFF size wrong")
	}
}
