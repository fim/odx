package measure

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
)

// The unit and DEQX's cloud exchange filters as a little-endian float32 byte array: a header of three float32
// (channels, taps, sample rate) then the taps (docs/API-MAP.md §12.5). Inside an RPC argument it is
// JSON-serialised as an array of byte values.

const blobHeader = 12

// EncodeBlob encodes one channel of taps at fs as a blob.
func EncodeBlob(taps []float32, fs int) []byte {
	b := make([]byte, blobHeader+4*len(taps))
	binary.LittleEndian.PutUint32(b[0:], math.Float32bits(1))
	binary.LittleEndian.PutUint32(b[4:], math.Float32bits(float32(len(taps))))
	binary.LittleEndian.PutUint32(b[8:], math.Float32bits(float32(fs)))
	for i, v := range taps {
		binary.LittleEndian.PutUint32(b[blobHeader+4*i:], math.Float32bits(v))
	}
	return b
}

// DecodeBlob decodes a single-channel blob.
func DecodeBlob(b []byte) (taps []float32, fs int, err error) {
	if len(b) < blobHeader || (len(b)-blobHeader)%4 != 0 {
		return nil, 0, fmt.Errorf("measure: blob of %d bytes is not a header plus float32 taps", len(b))
	}
	f := func(off int) float64 { return float64(math.Float32frombits(binary.LittleEndian.Uint32(b[off:]))) }
	ch, n, rate := f(0), f(4), f(8)
	if ch != 1 {
		return nil, 0, fmt.Errorf("measure: blob has %g channels, want 1", ch)
	}
	if got := (len(b) - blobHeader) / 4; float64(got) != n {
		return nil, 0, fmt.Errorf("measure: blob header says %g taps but holds %d", n, got)
	}
	taps = make([]float32, int(n))
	for i := range taps {
		taps[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[blobHeader+4*i:]))
	}
	return taps, int(rate), nil
}

// BlobJSON is the blob as the JSON number array the unit's RPCs carry it in.
func BlobJSON(b []byte) json.RawMessage {
	out := make([]byte, 0, 4*len(b)+2)
	out = append(out, '[')
	for i, v := range b {
		if i > 0 {
			out = append(out, ',')
		}
		out = fmt.Appendf(out, "%d", v)
	}
	return append(out, ']')
}

// UnitImpulse is a pass-through filter of n taps.
func UnitImpulse(n int) []float32 {
	h := make([]float32, n)
	h[0] = 1
	return h
}
