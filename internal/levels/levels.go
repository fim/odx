// Package levels decodes the unit's level-meter stream (ws :9002, docs/API-MAP.md §7).
//
// The service pushes IOLevel.updateFIRLevels(buffer), where buffer is a serialised Node Buffer
// ({"type":"Buffer","data":[bytes]}) of little-endian int32 frames:
// [HeaderCount marker ints: HeaderOffset, HeaderOffset+1, …][Inputs levels][Outputs levels].
// Live (2026-10-19): 4 header ints from 0, 2 inputs, 8 outputs, one 56-byte frame per push, ~17 pushes/s.
package levels

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
)

// Layout is the frame shape reported by IOLevels.getFIFOHeaderCnt / getFIFOOffset / getInChCnt / getOutChCnt.
type Layout struct {
	HeaderCount, HeaderOffset, Inputs, Outputs int
}

func (l Layout) frameInts() int { return l.HeaderCount + l.Inputs + l.Outputs }

// Floor is the level reported for silence, in dBFS.
const Floor = -120.0

// Levels are peak levels in dBFS (0 = full scale), Floor for silence.
type Levels struct {
	In  []float64 `json:"in"`
	Out []float64 `json:"out"`
}

// DecodePush decodes one updateFIRLevels argument (a JSON-serialised Node Buffer).
func DecodePush(arg json.RawMessage, l Layout) (Levels, error) {
	// Node serialises Buffer.data as an array of numbers, which encoding/json cannot read into []byte directly.
	var buf struct {
		Data []int `json:"data"`
	}
	if err := json.Unmarshal(arg, &buf); err != nil {
		return Levels{}, fmt.Errorf("levels: push is not a Buffer: %w", err)
	}
	b := make([]byte, len(buf.Data))
	for i, v := range buf.Data {
		if v < 0 || v > 255 {
			return Levels{}, fmt.Errorf("levels: byte %d out of range: %d", i, v)
		}
		b[i] = byte(v)
	}
	return Decode(b, l)
}

// Decode returns the newest complete frame in buf. Frames are located by their header marker, so a buffer that
// starts mid-frame or holds several frames decodes correctly (the stock UI assumes alignment and misreads).
func Decode(buf []byte, l Layout) (Levels, error) {
	n := len(buf) / 4
	ints := make([]int32, n)
	for i := range ints {
		ints[i] = int32(binary.LittleEndian.Uint32(buf[4*i:]))
	}
	size := l.frameInts()
	if l.HeaderCount <= 0 || l.Inputs < 0 || l.Outputs < 0 || size <= l.HeaderCount {
		return Levels{}, errors.New("levels: invalid layout")
	}
	for start := n - size; start >= 0; start-- {
		if isHeader(ints[start:start+l.HeaderCount], l.HeaderOffset) {
			body := ints[start+l.HeaderCount : start+size]
			return Levels{In: toDB(body[:l.Inputs]), Out: toDB(body[l.Inputs:])}, nil
		}
	}
	return Levels{}, errors.New("levels: no complete frame in buffer")
}

func isHeader(ints []int32, offset int) bool {
	for i, v := range ints {
		if int(v) != offset+i {
			return false
		}
	}
	return true
}

func toDB(raw []int32) []float64 {
	out := make([]float64, len(raw))
	for i, v := range raw {
		a := math.Abs(float64(v))
		if a == 0 {
			out[i] = Floor
			continue
		}
		out[i] = math.Max(Floor, 20*math.Log10(a/math.MaxInt32))
	}
	return out
}
