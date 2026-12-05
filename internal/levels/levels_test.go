package levels_test

import (
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/fim/odx/internal/levels"
)

var layout = levels.Layout{HeaderCount: 4, HeaderOffset: 0, Inputs: 2, Outputs: 8} // as read live from :9002

func frame(ints ...int32) []byte {
	b := make([]byte, 4*len(ints))
	for i, v := range ints {
		binary.LittleEndian.PutUint32(b[4*i:], uint32(v))
	}
	return b
}

const fullScale = math.MaxInt32

func TestDecodeRecordedSilence(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "fixtures", "levels-9002.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fx struct {
		Pushes []struct {
			Args []json.RawMessage `json:"args"`
		} `json:"pushes"`
	}
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatal(err)
	}
	l, err := levels.DecodePush(fx.Pushes[0].Args[0], layout)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.In) != 2 || len(l.Out) != 8 {
		t.Fatalf("got %d in, %d out", len(l.In), len(l.Out))
	}
	for _, v := range append(l.In, l.Out...) {
		if v != levels.Floor {
			t.Fatalf("silence decoded as %v dB", v)
		}
	}
}

func TestDecodeScales(t *testing.T) {
	buf := frame(0, 1, 2, 3, fullScale, fullScale/10, fullScale/100, -fullScale/2, 0, 0, 0, 0, 0, 0)
	l, err := levels.Decode(buf, layout)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []float64{0, -20, -40, -6.02} {
		got := append(l.In, l.Out...)[i]
		if math.Abs(got-want) > 0.05 {
			t.Errorf("value %d = %.2f dB, want %.2f", i, got, want)
		}
	}
}

func TestDecodeTakesTheLastCompleteFrameAndFindsTheHeader(t *testing.T) {
	// junk, a full old frame, a full new frame, then half a frame
	buf := append(frame(7, 7), frame(0, 1, 2, 3, 1000, 1000, 0, 0, 0, 0, 0, 0, 0, 0)...)
	buf = append(buf, frame(0, 1, 2, 3, fullScale, fullScale, 0, 0, 0, 0, 0, 0, 0, 0)...)
	buf = append(buf, frame(0, 1, 2, 3, 5)...)
	l, err := levels.Decode(buf, layout)
	if err != nil {
		t.Fatal(err)
	}
	if l.In[0] != 0 || l.In[1] != 0 {
		t.Fatalf("did not take the newest complete frame: %v", l.In)
	}
}

func TestDecodeRejectsGarbage(t *testing.T) {
	if _, err := levels.Decode(frame(9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9), layout); err == nil {
		t.Fatal("frame without a header accepted")
	}
	if _, err := levels.DecodePush(json.RawMessage(`{"type":"Buffer","data":"nope"}`), layout); err == nil {
		t.Fatal("malformed push accepted")
	}
}

func TestDecodeRejectsANegativeLayout(t *testing.T) {
	bad := levels.Layout{HeaderCount: 4, HeaderOffset: 0, Inputs: -1, Outputs: 9}
	if _, err := levels.Decode(frame(0, 1, 2, 3, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0), bad); err == nil {
		t.Fatal("negative input count accepted")
	}
}
