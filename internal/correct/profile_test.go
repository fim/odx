package correct_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"testing"

	"github.com/fim/odx/internal/correct"
	"github.com/fim/odx/internal/fir"
	"github.com/fim/odx/internal/unit"
)

func TestProfilePlacesTheFiltersAndPassesTheImportRules(t *testing.T) {
	fx := load(t)
	left, err := correct.Design(fx.h["left"], 48000, calibrationParams)
	if err != nil {
		t.Fatal(err)
	}
	right, err := correct.Design(fx.h["right"], 48000, calibrationParams)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := correct.Profile(map[int][]float32{2: left.Taps, 3: right.Taps}, 48000)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unit.ValidateImport(doc, "maple_ours", fir.DefaultRules()); err != nil {
		t.Fatalf("the unit's import rules refuse our profile: %v", err)
	}
	peak := 0.0
	for _, taps := range [][]float32{left.Taps, right.Taps} {
		for _, v := range taps {
			peak = math.Max(peak, math.Abs(float64(v)))
		}
	}
	for key, want := range map[string]map[int]float32{"fir": {2: left.Taps[240], 3: right.Taps[240]}, "firBypass": {2: 1, 3: 1}} {
		sub := doc[key].(map[string]any)
		mc, _ := sub["maxCoeff"].(float64)
		if wantMC := map[string]float64{"fir": peak, "firBypass": 1}[key]; mc != wantMC {
			t.Errorf("%s.maxCoeff %v, want the largest coefficient %v", key, mc, wantMC)
		}
		b, _ := base64.StdEncoding.DecodeString(sub["wav"].(string))
		f, err := fir.ParseScaled(b, mc)
		if err != nil {
			t.Fatal(err)
		}
		if len(f.Channels) != 8 || f.Taps() != 4096 || f.Rate != 48000 {
			t.Fatalf("%s: %d ch × %d taps @ %d", key, len(f.Channels), f.Taps(), f.Rate)
		}
		for ch, taps := range f.Channels {
			if w, ok := want[ch]; ok {
				idx := map[string]int{"fir": 240, "firBypass": 0}[key]
				if d := math.Abs(float64(taps[idx] - w)); d > 1e-6 {
					t.Errorf("%s ch%d[%d] = %v, want %v", key, ch, idx, taps[idx], w)
				}
				continue
			}
			for i, v := range taps {
				if v != 0 {
					t.Fatalf("%s ch%d tap %d is %v; outputs not corrected must be silent", key, ch, i, v)
				}
			}
		}
	}
}

// wavFile is one FIR file of a profile the unit exported, as fixtures/profile-wav-layout.json keeps it. SHA256 is
// empty where the file's content is not ours to rebuild.
type wavFile struct {
	MaxCoeff float64 `json:"maxCoeff"`
	Bytes    int     `json:"bytes"`
	SHA256   string  `json:"sha256"`
	Header   string  `json:"header"`
}

// Our profile is laid out as the unit stores one: 32-bit integer PCM under DEQX's streaming header, each
// coefficient scaled to the largest and truncated, with that largest coefficient beside the file as maxCoeff; a
// filter whose lobe is a sample early (the left's here, at tap 239 against the right's 240) one sample late in the
// file, so the lobes line up; every other output silent. The bypass is undelayed unit impulses, the very bytes the
// unit exported.
func TestProfilePacksAsTheUnitStoresProfiles(t *testing.T) {
	var want struct{ Fir, FirBypass wavFile }
	b, err := os.ReadFile("../../fixtures/profile-wav-layout.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatal(err)
	}
	fx := load(t)
	designed := map[int][]float32{}
	for out, side := range map[int]string{2: "left", 3: "right"} {
		f, err := correct.Design(fx.h[side], 48000, calibrationParams)
		if err != nil {
			t.Fatal(err)
		}
		designed[out] = f.Taps
	}
	// The left filter a sample early, as a design whose lobe lands on tap 239 gives it.
	early := append(append([]float32(nil), designed[2][1:]...), 0)
	doc, err := correct.Profile(map[int][]float32{2: early, 3: designed[3]}, 48000)
	if err != nil {
		t.Fatal(err)
	}
	wavs := map[string][]byte{}
	for key, w := range map[string]wavFile{"fir": want.Fir, "firBypass": want.FirBypass} {
		sub := doc[key].(map[string]any)
		wav, _ := base64.StdEncoding.DecodeString(sub["wav"].(string))
		wavs[key] = wav
		hdr, _ := hex.DecodeString(w.Header)
		if len(hdr) == 0 || !bytes.HasPrefix(wav, hdr) {
			t.Errorf("%s header %x, want %s", key, wav[:min(len(wav), len(hdr))], w.Header)
		}
		if len(wav) != w.Bytes {
			t.Errorf("%s: %d bytes, want %d", key, len(wav), w.Bytes)
		}
		if w.SHA256 == "" {
			continue
		}
		if sub["maxCoeff"] != w.MaxCoeff {
			t.Errorf("%s.maxCoeff %v, want %v", key, sub["maxCoeff"], w.MaxCoeff)
		}
		if sum := sha256.Sum256(wav); hex.EncodeToString(sum[:]) != w.SHA256 {
			t.Errorf("%s: sha256 %x, want %s", key, sum, w.SHA256)
		}
	}
	// The main file, sample by sample: output 2 holds the designed left filter again (the early one, one sample
	// late), output 3 the right one where it was.
	peak := 0.0
	for _, taps := range designed {
		for _, v := range taps {
			peak = math.Max(peak, math.Abs(float64(v)))
		}
	}
	mc := doc["fir"].(map[string]any)["maxCoeff"].(float64)
	if mc != peak {
		t.Fatalf("fir.maxCoeff %v, want the largest coefficient %v", mc, peak)
	}
	data := wavs["fir"][len(want.Fir.Header)/2:]
	if len(data) != 4096*correct.Outputs*4 {
		t.Fatalf("%d bytes of samples, want %d taps × %d outputs × 4", len(data), 4096, correct.Outputs)
	}
	full := false
	for k := 0; k < 4096; k++ {
		for ch := 0; ch < correct.Outputs; ch++ {
			var wantV int32
			if taps, ok := designed[ch]; ok {
				wantV = int32(math.Trunc(float64(taps[k]) * math.MaxInt32 / mc))
			}
			got := int32(binary.LittleEndian.Uint32(data[(k*correct.Outputs+ch)*4:]))
			if got != wantV {
				t.Fatalf("output %d tap %d is %d, want %d", ch, k, got, wantV)
			}
			full = full || got == math.MaxInt32 || got == -math.MaxInt32
		}
	}
	if !full {
		t.Error("no sample is at full scale: the file is not scaled to its largest coefficient")
	}
}

func TestProfileRefusesTweeterOutputsAndMismatchedFilters(t *testing.T) {
	a := make([]float32, 4096)
	a[240] = 1
	for _, in := range []map[int][]float32{
		{6: a}, {7: a}, {8: a}, {-1: a}, {}, {2: a, 3: a[:4000]}, {2: nil}, {2: make([]float32, 4096)},
	} {
		if _, err := correct.Profile(in, 48000); err == nil {
			t.Errorf("%v accepted", keys(in))
		}
	}
}

// Profile lines the filters' main lobes up by delaying the earlier ones, as the stock app does (lrAlignment);
// ProfileWith, for a filter file the user brings, places it exactly as given.
func TestProfileAlignsTheLobesButAnImportIsTakenAsGiven(t *testing.T) {
	a, b := make([]float32, 4096), make([]float32, 4096)
	a[237], b[240] = 0.5, -0.8
	lobe := func(doc map[string]any, ch int) int {
		sub := doc["fir"].(map[string]any)
		raw, _ := base64.StdEncoding.DecodeString(sub["wav"].(string))
		f, err := fir.ParseScaled(raw, sub["maxCoeff"].(float64))
		if err != nil {
			t.Fatal(err)
		}
		pk := 0
		for i, v := range f.Channels[ch] {
			if math.Abs(float64(v)) > math.Abs(float64(f.Channels[ch][pk])) {
				pk = i
			}
		}
		return pk
	}
	doc, err := correct.Profile(map[int][]float32{2: a, 3: b}, 48000)
	if err != nil {
		t.Fatal(err)
	}
	if l, r := lobe(doc, 2), lobe(doc, 3); l != 240 || r != 240 {
		t.Errorf("lobes at %d and %d after alignment, want both at 240", l, r)
	}
	doc, err = correct.ProfileWith(map[int][]float32{2: a, 3: b}, 48000, fir.DefaultRules())
	if err != nil {
		t.Fatal(err)
	}
	if l, r := lobe(doc, 2), lobe(doc, 3); l != 237 || r != 240 {
		t.Errorf("an imported filter was moved: lobes at %d and %d, want 237 and 240", l, r)
	}
}

func keys(m map[int][]float32) []int {
	var out []int
	for k := range m {
		out = append(out, k)
	}
	return out
}
