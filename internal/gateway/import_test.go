package gateway_test

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"testing"

	"github.com/fim/odx/internal/fir"
)

// floatWAV builds a 32-bit float WAV from per-channel samples.
func floatWAV(rate int, chans ...[]float64) []byte {
	var b bytes.Buffer
	frames := len(chans[0])
	data := make([]byte, 4*frames*len(chans))
	for k := 0; k < frames; k++ {
		for c, ch := range chans {
			binary.LittleEndian.PutUint32(data[4*(k*len(chans)+c):], math.Float32bits(float32(ch[k])))
		}
	}
	fmtc := make([]byte, 16)
	binary.LittleEndian.PutUint16(fmtc[0:], 3)
	binary.LittleEndian.PutUint16(fmtc[2:], uint16(len(chans)))
	binary.LittleEndian.PutUint32(fmtc[4:], uint32(rate))
	binary.LittleEndian.PutUint32(fmtc[8:], uint32(rate*4*len(chans)))
	binary.LittleEndian.PutUint16(fmtc[12:], uint16(4*len(chans)))
	binary.LittleEndian.PutUint16(fmtc[14:], 32)
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(4+8+16+8+len(data)))
	b.WriteString("WAVE")
	b.WriteString("fmt ")
	_ = binary.Write(&b, binary.LittleEndian, uint32(16))
	b.Write(fmtc)
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(data)))
	b.Write(data)
	return b.Bytes()
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func TestImportFIRPlacesAStereoFilterOnTheOutputs(t *testing.T) {
	h, _ := startMeasuring(t, "")
	// A stereo filter at 96 kHz: left a pure 2 dB gain, right a unit impulse. Resampled to 48 kHz and padded to 4096.
	left := make([]float64, 2001)
	left[1000] = math.Pow(10, 2.0/20)
	right := make([]float64, 2001)
	right[1000] = 1
	code, out := h.do("POST", "/api/import/fir", fmt.Sprintf(`{"name":"from rephase","wav":%q,"outputs":{"left":2,"right":3}}`, b64(floatWAV(96000, left, right))))
	if code != 200 {
		t.Fatalf("import: %d %v", code, out)
	}
	if len(h.unit.imported) != 1 {
		t.Fatalf("%d imports reached the unit", len(h.unit.imported))
	}
	var doc struct {
		ProfileName string `json:"profileName"`
		Fir         struct {
			Wav      string
			MaxCoeff float64
		} `json:"fir"`
	}
	_ = json.Unmarshal([]byte(h.unit.imported[0]), &doc)
	b, _ := base64.StdEncoding.DecodeString(doc.Fir.Wav)
	f, err := fir.ParseScaled(b, doc.Fir.MaxCoeff)
	if err != nil {
		t.Fatal(err)
	}
	if doc.ProfileName != "from rephase" || f.Rate != 48000 || f.Taps() != 4096 {
		t.Fatalf("profile %q, %d Hz, %d taps", doc.ProfileName, f.Rate, f.Taps())
	}
	if g := f.MagnitudeDB(2, 1000); math.Abs(g-2) > 0.1 {
		t.Errorf("left filter is %.2f dB at 1 kHz after resampling, want +2", g)
	}
	if g := f.MagnitudeDB(3, 1000); math.Abs(g) > 0.1 {
		t.Errorf("right filter is %.2f dB at 1 kHz, want 0", g)
	}
	for _, ch := range []int{0, 1, 4, 5, 6, 7} {
		for _, v := range f.Channels[ch] {
			if v != 0 {
				t.Fatalf("output %d is not silent", ch)
			}
		}
	}
}

func TestImportFIRRefusesWhatCannotGoOnTheUnit(t *testing.T) {
	h, _ := startMeasuring(t, "")
	long := make([]float64, 10000)
	long[5000] = 1
	code, out := h.do("POST", "/api/import/fir", fmt.Sprintf(`{"name":"too long","wav":%q}`, b64(floatWAV(48000, long))))
	if code != 400 || !bytes.Contains([]byte(fmt.Sprint(out["error"])), []byte("10000")) {
		t.Fatalf("10000 taps: %d %v", code, out)
	}
	// 10000 taps at 96 kHz become 5000 at 48 kHz: still over.
	code, _ = h.do("POST", "/api/import/fir", fmt.Sprintf(`{"name":"still long","wav":%q}`, b64(floatWAV(96000, long))))
	if code != 400 {
		t.Fatalf("5000 taps after resampling: %d", code)
	}
	three := make([]float64, 100)
	three[10] = 1
	if code, _ := h.do("POST", "/api/import/fir", fmt.Sprintf(`{"name":"three","wav":%q}`, b64(floatWAV(48000, three, three, three)))); code != 400 {
		t.Fatalf("3-channel file without a channel map: %d", code)
	}
	if code, _ := h.do("POST", "/api/import/fir", fmt.Sprintf(`{"name":"tweeter","wav":%q,"outputs":{"left":6,"right":7}}`, b64(floatWAV(48000, three, three)))); code != 400 {
		t.Fatalf("full-range filter on the tweeter outputs: %d", code)
	}
	if code, _ := h.do("POST", "/api/import/fir", `{"name":"x","wav":"bm90IGEgd2F2"}`); code != 400 {
		t.Fatalf("garbage: %d", code)
	}
	if len(h.unit.imported) != 0 {
		t.Fatal("a refused import reached the unit")
	}
}

func TestImportFIRMonoGoesToBothSidesAndChannelMapIsHonoured(t *testing.T) {
	h, _ := startMeasuring(t, "")
	mono := make([]float64, 512)
	mono[100] = 0.5
	code, _ := h.do("POST", "/api/import/fir", fmt.Sprintf(`{"name":"mono","wav":%q}`, b64(floatWAV(48000, mono))))
	if code != 200 {
		t.Fatalf("mono: %d", code)
	}
	var doc struct {
		Fir struct {
			Wav      string
			MaxCoeff float64
		} `json:"fir"`
	}
	_ = json.Unmarshal([]byte(h.unit.imported[0]), &doc)
	b, _ := base64.StdEncoding.DecodeString(doc.Fir.Wav)
	f, _ := fir.ParseScaled(b, doc.Fir.MaxCoeff)
	if f.Channels[2][100] != 0.5 || f.Channels[3][100] != 0.5 {
		t.Fatalf("mono not on both sides: %v %v", f.Channels[2][100], f.Channels[3][100])
	}
	// A four-channel file with an explicit map: file channel → output.
	a, c := make([]float64, 64), make([]float64, 64)
	a[0], c[0] = 0.25, 0.75
	code, out := h.do("POST", "/api/import/fir", fmt.Sprintf(`{"name":"ways","wav":%q,"channels":{"0":2,"2":3}}`, b64(floatWAV(48000, a, mono[:64], c, mono[:64]))))
	if code != 200 {
		t.Fatalf("mapped: %d %v", code, out)
	}
	_ = json.Unmarshal([]byte(h.unit.imported[1]), &doc)
	b, _ = base64.StdEncoding.DecodeString(doc.Fir.Wav)
	f, _ = fir.ParseScaled(b, doc.Fir.MaxCoeff)
	if f.Channels[2][0] != 0.25 || f.Channels[3][0] != 0.75 {
		t.Fatalf("channel map not honoured: %v %v", f.Channels[2][0], f.Channels[3][0])
	}
}

func TestImportMeasurementStoresAnImpulse(t *testing.T) {
	dir := t.TempDir()
	h, _ := startMeasuring(t, dir)
	ir := make([]float64, 9600) // 100 ms at 96 kHz
	ir[1000] = -0.02
	ir[1000+int(3.25*96)] = 0.004 // a reflection 3.25 ms later
	code, out := h.do("POST", "/api/import/measurement", fmt.Sprintf(`{"name":"from REW","channel":2,"wav":%q}`, b64(floatWAV(96000, ir))))
	if code != 200 {
		t.Fatalf("import: %d %v", code, out)
	}
	if out["fs"] != 48000.0 || out["channel"] != 2.0 || out["name"] != "from REW" {
		t.Fatalf("stored view %v", out)
	}
	an, _ := out["analysis"].(map[string]any)
	if an["polarity"] != -1.0 || math.Abs(an["reflectionMs"].(float64)-3.25) > 0.3 {
		t.Fatalf("analysis %v", an)
	}
	if pk := out["micPeakDbfs"].(float64); math.Abs(pk-20*math.Log10(0.02)) > 0.2 {
		t.Fatalf("peak reported %.2f dBFS, want the file's %.2f", pk, 20*math.Log10(0.02))
	}
	if out["origin"] != "import" {
		t.Fatalf("origin %v", out["origin"])
	}
	huge := make([]float64, 11*48000)
	huge[100] = 1
	if code, _ := h.do("POST", "/api/import/measurement", fmt.Sprintf(`{"name":"long","channel":2,"wav":%q}`, b64(floatWAV(48000, huge)))); code != 400 {
		t.Fatalf("an 11 s impulse must be refused: %d", code)
	}
	_, st := h.do("GET", "/api/measure", "")
	if list, _ := st["measurements"].([]any); len(list) != 1 {
		t.Fatalf("list %v", st)
	}
	if code, _ := h.do("POST", "/api/import/measurement", fmt.Sprintf(`{"name":"two","channel":2,"wav":%q}`, b64(floatWAV(48000, ir[:100], ir[:100])))); code != 400 {
		t.Fatalf("stereo measurement without a channel pick: %d", code)
	}
}
