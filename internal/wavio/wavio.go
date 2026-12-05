// Package wavio decodes RIFF WAV files of the kinds measurement and filter-design programs export: 16, 24 and 32-bit
// integer PCM and 32 and 64-bit float, plain or WAVE_FORMAT_EXTENSIBLE, any channel count and sample rate. Samples
// come back as float64 with integer full scale at ±1. Chunk sizes are not trusted beyond the bytes present, because
// some writers (the unit among them) put streaming sizes in the header.
package wavio

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// File is a decoded WAV.
type File struct {
	Rate       int
	SourceRate int         // the rate in the file; Rate may be changed by a caller that converts the samples
	Bits       int         // bits per sample in the file
	Float      bool        // the file held float samples
	Channels   [][]float64 // one slice per channel, all the same length
	Peaks      []float64   // largest |sample| per channel as decoded, before any conversion a caller applies
}

// Frames is the number of samples per channel.
func (f *File) Frames() int {
	if len(f.Channels) == 0 {
		return 0
	}
	return len(f.Channels[0])
}

const (
	tagPCM        = 1
	tagFloat      = 3
	tagExtensible = 0xFFFE
)

var (
	guidPCM   = []byte{0x01, 0, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71}
	guidFloat = []byte{0x03, 0, 0, 0, 0, 0, 0x10, 0, 0x80, 0, 0, 0xaa, 0, 0x38, 0x9b, 0x71}
)

// Decode reads a WAV file from memory.
func Decode(b []byte) (*File, error) {
	if len(b) < 12 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, errors.New("wav: not a RIFF/WAVE file")
	}
	var (
		haveFmt  bool
		isFloat  bool
		channels int
		rate     int
		bits     int
		block    int
	)
	for i := 12; i+8 <= len(b); {
		id := string(b[i : i+4])
		size := int(binary.LittleEndian.Uint32(b[i+4 : i+8]))
		body := b[i+8:]
		if size < 0 || size > len(body) {
			size = len(body) // a streaming or wrong size: take what is there
		}
		body = body[:size]
		switch id {
		case "fmt ":
			if len(body) < 16 {
				return nil, errors.New("wav: short fmt chunk")
			}
			tag := binary.LittleEndian.Uint16(body[0:2])
			channels = int(binary.LittleEndian.Uint16(body[2:4]))
			rate = int(binary.LittleEndian.Uint32(body[4:8]))
			block = int(binary.LittleEndian.Uint16(body[12:14]))
			bits = int(binary.LittleEndian.Uint16(body[14:16]))
			switch {
			case tag == tagFloat:
				isFloat = true
			case tag == tagPCM:
			case tag == tagExtensible && len(body) >= 40 && bytes.Equal(body[24:40], guidFloat):
				isFloat = true
			case tag == tagExtensible && len(body) >= 40 && bytes.Equal(body[24:40], guidPCM):
			case tag == tagExtensible && len(body) < 40:
				// An extensible header without its sub-format: some writers emit this for plain integer PCM.
			case tag == tagExtensible:
				return nil, fmt.Errorf("wav: extensible sub-format %x is not PCM or float", body[24:40])
			default:
				return nil, fmt.Errorf("wav: format tag %#x is not PCM or float", tag)
			}
			switch {
			case isFloat && bits != 32 && bits != 64:
				return nil, fmt.Errorf("wav: %d-bit float is not supported", bits)
			case !isFloat && bits != 16 && bits != 24 && bits != 32:
				return nil, fmt.Errorf("wav: %d-bit PCM is not supported (16, 24 or 32)", bits)
			case channels < 1 || rate < 1:
				return nil, fmt.Errorf("wav: %d channels at %d Hz", channels, rate)
			}
			if block != channels*bits/8 {
				block = channels * bits / 8 // some writers get blockAlign wrong; the sample layout is what counts
			}
			haveFmt = true
		case "data":
			if !haveFmt {
				return nil, errors.New("wav: data before fmt")
			}
			frames := len(body) / block
			if frames == 0 {
				return nil, errors.New("wav: no samples")
			}
			f := &File{Rate: rate, SourceRate: rate, Bits: bits, Float: isFloat, Channels: make([][]float64, channels)}
			for c := range f.Channels {
				f.Channels[c] = make([]float64, frames)
			}
			bps := bits / 8
			f.Peaks = make([]float64, channels)
			for k := 0; k < frames; k++ {
				for c := 0; c < channels; c++ {
					v := sample(body[(k*channels+c)*bps:], bits, isFloat)
					f.Channels[c][k] = v
					f.Peaks[c] = math.Max(f.Peaks[c], math.Abs(v))
				}
			}
			return f, nil
		}
		i += 8 + size + size&1
	}
	return nil, errors.New("wav: no data chunk")
}

func sample(p []byte, bits int, isFloat bool) float64 {
	switch {
	case isFloat && bits == 32:
		return float64(math.Float32frombits(binary.LittleEndian.Uint32(p)))
	case isFloat:
		return math.Float64frombits(binary.LittleEndian.Uint64(p))
	case bits == 16:
		return float64(int16(binary.LittleEndian.Uint16(p))) / 32768
	case bits == 24:
		n := int32(uint32(p[0]) | uint32(p[1])<<8 | uint32(p[2])<<16)
		if n&0x800000 != 0 {
			n -= 1 << 24
		}
		return float64(n) / 8388608
	default:
		return float64(int32(binary.LittleEndian.Uint32(p))) / 2147483648
	}
}

// EncodePCM24 writes channels (all the same length, full scale ±1) as a 24-bit integer PCM WAV, which every player
// and streamer takes. Samples are rounded and clamped to the 24-bit range.
func EncodePCM24(rate int, channels ...[]float64) []byte {
	nc := len(channels)
	frames := 0
	if nc > 0 {
		frames = len(channels[0])
	}
	data := make([]byte, 3*nc*frames, 3*nc*frames+1)
	for k := 0; k < frames; k++ {
		for c, ch := range channels {
			v := math.Max(-8388608, math.Min(8388607, math.Round(ch[k]*8388608)))
			n := int32(v)
			o := 3 * (k*nc + c)
			data[o], data[o+1], data[o+2] = byte(n), byte(n>>8), byte(n>>16)
		}
	}
	size := len(data)
	if size&1 == 1 {
		data = append(data, 0) // chunks are word-aligned; the size field keeps the true length
	}
	fmtc := make([]byte, 16)
	binary.LittleEndian.PutUint16(fmtc[0:], tagPCM)
	binary.LittleEndian.PutUint16(fmtc[2:], uint16(nc))
	binary.LittleEndian.PutUint32(fmtc[4:], uint32(rate))
	binary.LittleEndian.PutUint32(fmtc[8:], uint32(rate*nc*3))
	binary.LittleEndian.PutUint16(fmtc[12:], uint16(nc*3))
	binary.LittleEndian.PutUint16(fmtc[14:], 24)
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(4+8+len(fmtc)+8+len(data)))
	b.WriteString("WAVE")
	b.WriteString("fmt ")
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(fmtc)))
	b.Write(fmtc)
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(size))
	b.Write(data)
	return b.Bytes()
}
