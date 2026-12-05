package measure_test

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/fim/odx/internal/measure"
)

// The unit and DEQX's cloud exchange filters as a float32 little-endian byte array serialised as JSON numbers:
// a 12-byte header (channels, taps, sample rate, all as float32) then the taps (docs/API-MAP.md §12.5).
func TestBlobRoundTripAndHeader(t *testing.T) {
	taps := make([]float32, 4096)
	taps[239] = 0.6919
	taps[240] = 0.31
	b := measure.EncodeBlob(taps, 48000)
	if len(b) != 12+4*4096 {
		t.Fatalf("blob is %d bytes, want %d", len(b), 12+4*4096)
	}
	if b[0] != 0 || b[1] != 0 || b[2] != 128 || b[3] != 63 { // 1.0f
		t.Fatalf("channel header %v, want 1.0f (0,0,128,63)", b[:4])
	}
	if b[4] != 0 || b[5] != 0 || b[6] != 128 || b[7] != 69 { // 4096.0f
		t.Fatalf("taps header %v, want 4096.0f (0,0,128,69)", b[4:8])
	}
	got, fs, err := measure.DecodeBlob(b)
	if err != nil || fs != 48000 || len(got) != 4096 || got[239] != taps[239] || got[240] != taps[240] {
		t.Fatalf("decode: %v fs %d len %d", err, fs, len(got))
	}
	// It travels inside a JSON string argument as an array of numbers.
	var arr []uint8
	if err := json.Unmarshal(measure.BlobJSON(b), &arr); err != nil || len(arr) != len(b) {
		t.Fatalf("not a JSON byte array: %v", err)
	}
}

func TestDecodeBlobRejectsInconsistentHeaders(t *testing.T) {
	b := measure.EncodeBlob(make([]float32, 8), 48000)
	if _, _, err := measure.DecodeBlob(b[:len(b)-4]); err == nil {
		t.Fatal("short blob accepted")
	}
	two := measure.EncodeBlob(make([]float32, 8), 48000)
	two[0], two[1], two[2], two[3] = 0, 0, 0, 64 // 2.0f channels
	if _, _, err := measure.DecodeBlob(two); err == nil {
		t.Fatal("multi-channel blob accepted as single")
	}
}

func TestUnitImpulseIsADirac(t *testing.T) {
	h := measure.UnitImpulse(4096)
	if len(h) != 4096 || h[0] != 1 {
		t.Fatal("not a unit impulse")
	}
	var sum float64
	for _, v := range h[1:] {
		sum += math.Abs(float64(v))
	}
	if sum != 0 {
		t.Fatal("tail not zero")
	}
}
