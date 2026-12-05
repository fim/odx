package wavio_test

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	"github.com/fim/odx/internal/wavio"
)

// wav builds a RIFF file: tag 1 (PCM) or 3 (float), or extensible when ext is set.
func wav(tag uint16, ext bool, channels int, rate int, bits int, data []byte) []byte {
	var b bytes.Buffer
	fmtc := make([]byte, 16)
	binary.LittleEndian.PutUint16(fmtc[0:], tag)
	binary.LittleEndian.PutUint16(fmtc[2:], uint16(channels))
	binary.LittleEndian.PutUint32(fmtc[4:], uint32(rate))
	binary.LittleEndian.PutUint32(fmtc[8:], uint32(rate*channels*bits/8))
	binary.LittleEndian.PutUint16(fmtc[12:], uint16(channels*bits/8))
	binary.LittleEndian.PutUint16(fmtc[14:], uint16(bits))
	if ext {
		binary.LittleEndian.PutUint16(fmtc[0:], 0xFFFE)
		extra := make([]byte, 24)
		binary.LittleEndian.PutUint16(extra[0:], 22)
		binary.LittleEndian.PutUint16(extra[2:], uint16(bits))
		guid := []byte{byte(tag), 0, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71}
		copy(extra[8:], guid)
		fmtc = append(fmtc, extra...)
	}
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(0))
	b.WriteString("WAVE")
	b.WriteString("fmt ")
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(fmtc)))
	b.Write(fmtc)
	b.WriteString("LIST") // an unrelated chunk in the way
	_ = binary.Write(&b, binary.LittleEndian, uint32(3))
	b.Write([]byte{1, 2, 3, 0}) // odd size, padded
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(data)))
	b.Write(data)
	out := b.Bytes()
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(out)-8))
	return out
}

func TestDecodesEverySampleFormat(t *testing.T) {
	cases := []struct {
		name string
		tag  uint16
		ext  bool
		bits int
		enc  func(v float64) []byte
	}{
		{"pcm16", 1, false, 16, func(v float64) []byte {
			b := make([]byte, 2)
			binary.LittleEndian.PutUint16(b, uint16(int16(math.Round(v*32767))))
			return b
		}},
		{"pcm24", 1, false, 24, func(v float64) []byte {
			n := int32(math.Round(v * 8388607))
			return []byte{byte(n), byte(n >> 8), byte(n >> 16)}
		}},
		{"pcm32", 1, true, 32, func(v float64) []byte {
			b := make([]byte, 4)
			binary.LittleEndian.PutUint32(b, uint32(int32(math.Round(v*2147483647))))
			return b
		}},
		{"float32", 3, false, 32, func(v float64) []byte {
			b := make([]byte, 4)
			binary.LittleEndian.PutUint32(b, math.Float32bits(float32(v)))
			return b
		}},
		{"float64", 3, true, 64, func(v float64) []byte {
			b := make([]byte, 8)
			binary.LittleEndian.PutUint64(b, math.Float64bits(v))
			return b
		}},
	}
	samples := [][]float64{{0.5, -0.25}, {0, 1}, {-1, 0.125}} // 3 frames, 2 channels
	for _, c := range cases {
		var data []byte
		for _, fr := range samples {
			for _, v := range fr {
				data = append(data, c.enc(v)...)
			}
		}
		f, err := wavio.Decode(wav(c.tag, c.ext, 2, 44100, c.bits, data))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if f.Rate != 44100 || len(f.Channels) != 2 || len(f.Channels[0]) != 3 || f.Bits != c.bits {
			t.Fatalf("%s: rate %d, %d ch × %d, %d bits", c.name, f.Rate, len(f.Channels), len(f.Channels[0]), f.Bits)
		}
		for i, fr := range samples {
			for ch, want := range fr {
				tol := 1e-9
				if c.tag == 1 {
					tol = 1.5 / math.Pow(2, float64(c.bits-1)) // one integer step
				}
				if got := f.Channels[ch][i]; math.Abs(got-want) > tol {
					t.Errorf("%s: ch%d[%d] = %v, want %v", c.name, ch, i, got, want)
				}
			}
		}
	}
}

func TestDecodeRefusesWhatItCannotRead(t *testing.T) {
	for name, b := range map[string][]byte{
		"not riff":  []byte("RIFX....WAVE"),
		"8 bit":     wav(1, false, 1, 48000, 8, []byte{128, 255}),
		"mu-law":    wav(7, false, 1, 8000, 8, []byte{0, 0}),
		"no data":   wav(3, false, 1, 48000, 32, nil)[:40],
		"truncated": wav(3, false, 1, 48000, 32, []byte{0, 0, 128, 63})[:44],
	} {
		if _, err := wavio.Decode(b); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestDecodeToleratesStreamingSizes(t *testing.T) {
	data := make([]byte, 8)
	binary.LittleEndian.PutUint32(data[4:], math.Float32bits(0.75))
	b := wav(3, false, 1, 48000, 32, data)
	binary.LittleEndian.PutUint32(b[4:8], 0x7ffffff0) // RIFF size
	i := bytes.LastIndex(b, []byte("data"))
	binary.LittleEndian.PutUint32(b[i+4:], 0xffffffff) // data size "unknown"
	f, err := wavio.Decode(b)
	if err != nil || len(f.Channels[0]) != 2 || f.Channels[0][1] != 0.75 {
		t.Fatalf("streaming sizes: %v %+v", err, f)
	}
}

func TestShortExtensibleHeaderIsReadAsPCM(t *testing.T) {
	b := wav(1, false, 1, 48000, 16, []byte{0, 64, 0, 192}) // 0.5, -0.5
	binary.LittleEndian.PutUint16(b[20:], 0xFFFE)           // extensible tag, but the fmt chunk stays 16 bytes
	f, err := wavio.Decode(b)
	if err != nil || math.Abs(f.Channels[0][0]-0.5) > 1e-4 || f.SourceRate != 48000 {
		t.Fatalf("%v %+v", err, f)
	}
}

func TestEncodePCM24RoundTrips(t *testing.T) {
	l := []float64{0, 0.5, -0.5, 1, -1, 1.5, -2, 1e-7, 0.1}
	r := []float64{0.25, 0, 0, 0, 0, 0, 0, 0, 0}
	b := wavio.EncodePCM24(44100, l, r)
	f, err := wavio.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if f.Rate != 44100 || f.Bits != 24 || f.Float || len(f.Channels) != 2 || f.Frames() != len(l) {
		t.Fatalf("decoded %+v", f)
	}
	want := []float64{0, 0.5, -0.5, 8388607.0 / 8388608, -1, 8388607.0 / 8388608, -1, 1.0 / 8388608, math.Round(0.1*8388608) / 8388608}
	for i, w := range want {
		if math.Abs(f.Channels[0][i]-w) > 1e-12 {
			t.Fatalf("sample %d: %v, want %v (clamped, rounded to 24 bits)", i, f.Channels[0][i], w)
		}
	}
	if f.Channels[1][0] != 0.25 {
		t.Fatalf("right channel %v", f.Channels[1][:2])
	}
	if size := binary.LittleEndian.Uint32(b[4:8]); int(size) != len(b)-8 || len(b)%2 != 0 {
		t.Fatalf("RIFF size %d for %d bytes", size, len(b))
	}
	// One mono frame is 3 bytes: the data chunk is padded to an even length.
	if b := wavio.EncodePCM24(48000, []float64{0.5}); len(b)%2 != 0 || binary.LittleEndian.Uint32(b[4:8]) != uint32(len(b)-8) {
		t.Fatalf("odd data chunk not padded: %d bytes", len(b))
	}
}
