package raop

import (
	"encoding/binary"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
)

// fixture is one testdata pair (testdata/gen.py): an encoder's packets and the PCM they must decode to.
type fixture struct {
	packets [][]byte
	pcm     []int16 // interleaved stereo
}

func loadFixture(t testing.TB, name string) fixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name+".alac"))
	if err != nil {
		t.Fatal(err)
	}
	var f fixture
	for len(raw) > 0 {
		n := int(binary.BigEndian.Uint32(raw))
		f.packets = append(f.packets, raw[4:4+n])
		raw = raw[4+n:]
	}
	pcm, err := os.ReadFile(filepath.Join("testdata", name+".pcm"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(pcm); i += 2 {
		f.pcm = append(f.pcm, int16(binary.LittleEndian.Uint16(pcm[i:])))
	}
	return f
}

// stripSize turns a packet that carries its own frame count (an encoder's short last frame) into the form a RAOP
// sender transmits: no count, the stream's frame length implied. The count is the 32 bits after the 23-bit header.
func stripSize(t testing.TB, pkt []byte) []byte {
	t.Helper()
	const sizeFlagBit, sizeAt = 19, 23
	if pkt[sizeFlagBit/8]&(0x80>>(sizeFlagBit%8)) == 0 {
		t.Fatal("packet carries no frame count")
	}
	out := make([]byte, len(pkt)-4)
	bit := func(b []byte, i int) byte { return b[i/8] >> (7 - i%8) & 1 }
	for i := 0; i < len(out)*8; i++ {
		src := i
		if i >= sizeAt {
			src = i + 32
		}
		if i != sizeFlagBit && bit(pkt, src) == 1 {
			out[i/8] |= 0x80 >> (i % 8)
		}
	}
	return out
}

// verbatimALAC encodes one uncompressed stereo ALAC frame, as early iTunes sent every frame.
func verbatimALAC(pcm []int16) []byte {
	w := &bitWriter{}
	w.put(1, 3)  // a stereo element
	w.put(0, 4)  // its instance
	w.put(0, 12) // unused
	w.put(0, 1)  // the frame count is the stream's
	w.put(0, 2)  // no shifted bytes
	w.put(1, 1)  // not compressed
	for _, s := range pcm {
		w.put(uint32(uint16(s)), 16)
	}
	w.put(7, 3) // end
	return w.b
}

type bitWriter struct {
	b []byte
	n int
}

func (w *bitWriter) put(v uint32, bits int) {
	for i := bits - 1; i >= 0; i-- {
		if w.n%8 == 0 {
			w.b = append(w.b, 0)
		}
		if v>>i&1 == 1 {
			w.b[w.n/8] |= 0x80 >> (w.n % 8)
		}
		w.n++
	}
}

var raopALAC = alacConfig{FrameLength: 352, BitDepth: 16, PB: 40, MB: 10, KB: 14, Channels: 2, MaxRun: 255, SampleRate: 44100}

func decodeAll(t *testing.T, cfg alacConfig, packets [][]byte) []int16 {
	t.Helper()
	d, err := newALAC(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var got []int16
	out := make([]int32, 2*cfg.FrameLength)
	for i, p := range packets {
		n, err := d.decode(p, out)
		if err != nil {
			t.Fatalf("packet %d: %v", i, err)
		}
		for _, s := range out[:2*n] {
			if s < -32768 || s > 32767 {
				t.Fatalf("packet %d: sample %d outside 16 bits", i, s)
			}
			got = append(got, int16(s))
		}
	}
	return got
}

func equalPCM(t *testing.T, got, want []int16) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("decoded %d samples, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sample %d (frame %d): got %d, want %d", i, i/2, got[i], want[i])
		}
	}
}

func TestALACDecodesEncoderFixturesExactly(t *testing.T) {
	big := raopALAC
	big.FrameLength = 4096
	for _, name := range []string{"ffmpeg-music", "ffmpeg-music2", "ffmpeg-quiet", "ffmpeg-noise", "ffmpeg-silence", "apple-4096"} {
		t.Run(name, func(t *testing.T) {
			f := loadFixture(t, name)
			equalPCM(t, decodeAll(t, big, f.packets), f.pcm)
		})
	}
}

func TestALACDecodesAFrameWithoutItsOwnCount(t *testing.T) {
	for _, name := range []string{"ffmpeg-music", "ffmpeg-quiet", "ffmpeg-noise", "ffmpeg-silence"} {
		f := loadFixture(t, name)
		equalPCM(t, decodeAll(t, raopALAC, [][]byte{stripSize(t, f.packets[0])}), f.pcm)
	}
}

func TestALACDecodesVerbatimFrames(t *testing.T) {
	pcm := make([]int16, 2*352)
	rng := rand.New(rand.NewSource(1))
	for i := range pcm {
		pcm[i] = int16(rng.Intn(65536) - 32768)
	}
	equalPCM(t, decodeAll(t, raopALAC, [][]byte{verbatimALAC(pcm)}), pcm)
}

func TestALACRejectsDamageWithoutPanicking(t *testing.T) {
	d, err := newALAC(raopALAC)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]int32, 2*352)
	good := stripSize(t, loadFixture(t, "ffmpeg-music").packets[0])
	if _, err := d.decode(good[:len(good)/2], out); err == nil {
		t.Error("a truncated packet decoded without error")
	}
	if _, err := d.decode(nil, out); err == nil {
		t.Error("an empty packet decoded without error")
	}
	rng := rand.New(rand.NewSource(2))
	for i := 0; i < 20000; i++ {
		p := make([]byte, rng.Intn(600))
		rng.Read(p)
		if i%2 == 0 && len(p) > 3 { // steer half of them into the compressed stereo path
			p[0], p[1], p[2] = 0x20, 0x00, p[2]&0x0d
		}
		n, err := d.decode(p, out)
		if err == nil && n > 352 {
			t.Fatalf("decoded %d frames from noise", n)
		}
	}
	// a frame that claims 8192 frames in a stream of 352 per packet
	big := append([]byte{0x20, 0x00, 0x10, 0x00, 0x00, 0x40, 0x00}, make([]byte, 64)...)
	if _, err := d.decode(big, out); err == nil {
		t.Error("an oversized frame count decoded without error")
	}
}

func TestALACConfigIsChecked(t *testing.T) {
	bad := raopALAC
	bad.BitDepth = 12
	if _, err := newALAC(bad); err == nil {
		t.Error("12-bit accepted")
	}
	bad = raopALAC
	bad.FrameLength = 0
	if _, err := newALAC(bad); err == nil {
		t.Error("zero frame length accepted")
	}
	bad = raopALAC
	bad.Channels = 6
	if _, err := newALAC(bad); err == nil {
		t.Error("6 channels accepted")
	}
}
