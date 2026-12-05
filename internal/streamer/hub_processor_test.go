package streamer

import (
	"bytes"
	"encoding/binary"
	"sync"
	"testing"
)

// halver is a Processor that halves every sample and remembers the rates it was given.
type halver struct {
	mu    sync.Mutex
	rates []int
}

func (p *halver) Process(rate int, b []byte) []byte {
	p.mu.Lock()
	p.rates = append(p.rates, rate)
	p.mu.Unlock()
	out := make([]byte, len(b))
	for i := 0; i+4 <= len(b); i += 4 {
		binary.LittleEndian.PutUint32(out[i:], uint32(int32(binary.LittleEndian.Uint32(b[i:]))/2))
	}
	return out
}

// TestAProcessorRunsOnTheWayToTheOutput: what a processor returns is what the output plays and what the reference
// keeps; while one is set the state says so (the output is no longer bit-perfect), and removing it puts the samples
// back untouched.
func TestAProcessorRunsOnTheWayToTheOutput(t *testing.T) {
	out := &fakeOutput{}
	h := newTestHub(t, out)
	p := &halver{}
	h.SetProcessor(p)
	if !h.State().Processed {
		t.Fatal("the state does not say a processor is set")
	}
	s, _ := h.Open("upnp", "x", Controls{})
	w, _ := s.Begin(cd, Meta{})
	in := pcm(1, 1000)
	w.Write(in)
	eventually(t, "all frames played", func() bool { return len(out.got()) == len(in) })
	want := (&halver{}).Process(44100, in)
	if !bytes.Equal(out.got(), want) {
		t.Fatal("the output did not get the processed frames")
	}
	chunks, _ := h.Reference().Since(0)
	if got := chunks[0].L[0]; got != float32(1<<7)/float32(1<<31) {
		t.Fatalf("the reference holds %v: not what was sent", got)
	}
	p.mu.Lock()
	rates := append([]int(nil), p.rates...)
	p.mu.Unlock()
	if len(rates) == 0 || rates[0] != 44100 {
		t.Fatalf("processor called with rates %v", rates)
	}
	h.SetProcessor(nil)
	if h.State().Processed {
		t.Fatal("still reported processed after the processor was removed")
	}
	w.Write(in)
	eventually(t, "the second write played", func() bool { return len(out.got()) == 2*len(in) })
	if !bytes.Equal(out.got()[len(in):], in) {
		t.Fatal("without a processor the samples must pass untouched")
	}
}

// TestTheProcessorRunsBeforeTheVolumeAttenuation: "follow downward" still scales what the processor made.
func TestTheProcessorRunsBeforeTheVolumeAttenuation(t *testing.T) {
	out := &fakeOutput{}
	h := newTestHub(t, out)
	h.SetProcessor(&halver{})
	_ = h.SetVolumeMode(VolumeDown)
	s, _ := h.Open("upnp", "x", Controls{})
	s.Volume(0.5)
	w, _ := s.Begin(cd, Meta{})
	one := make([]byte, 8)
	binary.LittleEndian.PutUint32(one, uint32(int32(1<<30)))
	w.Write(one)
	eventually(t, "played", func() bool { return len(out.got()) == 8 })
	if got := int32(binary.LittleEndian.Uint32(out.got())); got != 1<<28 {
		t.Fatalf("sample %d, want %d (halved, then half the level)", got, 1<<28)
	}
}
