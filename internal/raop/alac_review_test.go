package raop

import (
	"math/rand"
	"testing"
)

// garbage is n random bytes behind a header that passes every check a header can: a stereo element, reserved bits
// clear, no frame count of its own, no shifted bytes, compressed or not.
func garbage(rng *rand.Rand, n int, verbatim bool) []byte {
	p := make([]byte, n)
	rng.Read(p)
	p[0], p[1] = 0x20, 0x00 // element 1, instance 0, the first 9 reserved bits
	p[2] &= 0x00            // the last 3, count flag, shift, escape: all clear
	if verbatim {
		p[2] |= 0x02
	}
	return p
}

// What follows a real encoder's element is the END tag and then nothing but the padding to a whole byte. Noise that
// happens to carry a plausible header (a wrong key, a packet that is not audio) decodes to noise near full scale, and
// the header is 15 bits: the END tag where the element ends, at the packet's end, is the check that has teeth.
func TestALACRefusesNoiseBehindAPlausibleHeader(t *testing.T) {
	d, err := newALAC(raopALAC)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]int32, 2*352)
	rng := rand.New(rand.NewSource(7))
	const tries = 20000
	for _, verbatim := range []bool{false, true} {
		accepted, loud := 0, 0
		for range tries {
			// The sizes real packets have: up to an uncompressed frame, where noise read as residuals runs out.
			n, err := d.decode(garbage(rng, 900+rng.Intn(600), verbatim), out)
			if err != nil {
				continue
			}
			accepted++
			for _, s := range out[:2*n] {
				if s > 16384 || s < -16384 { // above −6 dBFS
					loud++
					break
				}
			}
		}
		// Before the END tag was asked for: 2441 of the compressed and 2960 of the uncompressed were played, and all
		// but one of them were this loud. With the tag and less than a byte after it: 0 and 6 (uncompressed frames of
		// exactly the right length). With the padding zero as well: 0 and 0.
		t.Logf("verbatim=%v: %d of %d noise packets decoded", verbatim, accepted, tries)
		if accepted > 0 {
			t.Errorf("verbatim=%v: %d of %d noise packets decoded (%d of them above −6 dBFS)", verbatim, accepted, tries, loud)
		}
	}
}

// The same from the other side: a real packet with anything after its END tag, or cut short of it, is not one.
func TestALACWantsTheEndTagAtThePacketsEnd(t *testing.T) {
	d, err := newALAC(raopALAC)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]int32, 2*352)
	pcm := make([]int16, 2*352)
	for i := range pcm {
		pcm[i] = int16(i * 37)
	}
	for name, good := range map[string][]byte{
		"ffmpeg":   stripSize(t, loadFixture(t, "ffmpeg-music").packets[0]),
		"apple":    loadFixture(t, "apple-4096").packets[1],
		"verbatim": verbatimALAC(pcm),
	} {
		cfg := raopALAC
		if name == "apple" {
			cfg.FrameLength = 4096
		}
		if d, err = newALAC(cfg); err != nil {
			t.Fatal(err)
		}
		out = make([]int32, 2*cfg.FrameLength)
		if _, err := d.decode(good, out); err != nil {
			t.Fatalf("%s: the packet itself: %v", name, err)
		}
		if _, err := d.decode(append(append([]byte(nil), good...), 0), out); err == nil {
			t.Errorf("%s: decoded with a byte after its end", name)
		}
		if _, err := d.decode(good[:len(good)-1], out); err == nil {
			t.Errorf("%s: decoded with its last byte missing", name)
		}
		flipped := append([]byte(nil), good...)
		flipped[len(flipped)-1] ^= 0xff // where the END tag is
		if _, err := d.decode(flipped, out); err == nil {
			t.Errorf("%s: decoded with its last byte inverted", name)
		}
	}
}

// Every packet of both encoders ends as the decoder now requires: the END tag (7) straight after the element, then
// fewer than 8 bits to the packet's end, all zero. This is the evidence the check rests on.
func TestALACEncodersEndEveryPacketWithTheEndTag(t *testing.T) {
	for name, frameLen := range map[string]int{"ffmpeg-music": 352, "ffmpeg-music2": 352, "ffmpeg-noise": 352,
		"ffmpeg-quiet": 352, "ffmpeg-silence": 352, "apple-4096": 4096} {
		cfg := raopALAC
		cfg.FrameLength = frameLen
		d, err := newALAC(cfg)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]int32, 2*frameLen)
		fx := loadFixture(t, name)
		for i, p := range fx.packets {
			if _, err := d.decode(p, out); err != nil {
				t.Fatalf("%s packet %d of %d: %v", name, i, len(fx.packets), err)
			}
		}
	}
}
