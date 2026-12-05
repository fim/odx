package raop

import (
	"errors"
	"fmt"
	"math/bits"
)

// An ALAC (Apple Lossless) decoder for what RAOP carries: one mono or stereo element per packet, 16-bit (20- and
// 24-bit decode too). Written from the format as Apple published it (the Apache-licensed reference decoder's
// bitstream: adaptive Golomb-Rice residuals, an adaptive FIR predictor, mid/side unmixing).

// alacConfig is the stream's "magic cookie": the numbers a RAOP sender puts in the SDP's fmtp line.
type alacConfig struct {
	FrameLength int // frames per packet: 352 on RAOP
	BitDepth    int
	PB, MB, KB  int // the Rice coder's tuning: 40, 10, 14
	Channels    int
	MaxRun      int
	SampleRate  int
}

const (
	alacMaxFrameLength = 16384
	alacEscapePrefix   = 9 // this many 1 bits mean "the value follows verbatim"
	alacTagBits        = 3 // an element's tag
	alacEnd            = 7 // the tag after a packet's last element
)

var errALAC = errors.New("alac: damaged packet")

type alacDecoder struct {
	cfg  alacConfig
	pred []int32
	mix  [2][]int32
	// shift holds the low bytes a 24-bit stream carries beside the predicted high bits.
	shift []uint32
}

func newALAC(c alacConfig) (*alacDecoder, error) {
	switch {
	case c.FrameLength <= 0 || c.FrameLength > alacMaxFrameLength:
		return nil, fmt.Errorf("alac: frame length %d", c.FrameLength)
	case c.BitDepth != 16 && c.BitDepth != 20 && c.BitDepth != 24:
		return nil, fmt.Errorf("alac: %d-bit audio", c.BitDepth)
	case c.Channels != 1 && c.Channels != 2:
		return nil, fmt.Errorf("alac: %d channels", c.Channels)
	case c.KB <= 0 || c.KB > 24 || c.PB <= 0 || c.PB > 255 || c.MB < 0 || c.MB > 255:
		return nil, fmt.Errorf("alac: coder tuning pb=%d mb=%d kb=%d", c.PB, c.MB, c.KB)
	}
	d := &alacDecoder{cfg: c, pred: make([]int32, c.FrameLength), shift: make([]uint32, 2*c.FrameLength)}
	d.mix[0] = make([]int32, c.FrameLength)
	d.mix[1] = make([]int32, c.FrameLength)
	return d, nil
}

// decode decodes one packet into out as interleaved stereo (a mono stream is duplicated), each sample in the
// stream's own bit depth, and returns the frame count. out must hold 2×FrameLength samples.
func (d *alacDecoder) decode(pkt []byte, out []int32) (int, error) {
	if len(out) < 2*d.cfg.FrameLength {
		return 0, errors.New("alac: output too small")
	}
	r := bitReader{b: pkt}
	var ch int
	switch tag := r.read(alacTagBits); tag {
	case 0, 3: // a single channel, or an LFE coded the same way
		ch = 1
	case 1:
		ch = 2
	default:
		return 0, fmt.Errorf("%w: element %d", errALAC, tag)
	}
	if ch != d.cfg.Channels {
		return 0, fmt.Errorf("%w: %d-channel element in a %d-channel stream", errALAC, ch, d.cfg.Channels)
	}
	r.read(4) // the element's instance
	if r.read(12) != 0 {
		return 0, fmt.Errorf("%w: reserved bits set", errALAC)
	}
	hdr := r.read(4)
	hasCount, shiftBytes, verbatim := hdr>>3 != 0, int(hdr>>1&3), hdr&1 != 0
	n := d.cfg.FrameLength
	if hasCount {
		c := r.read(32)
		if c > uint32(d.cfg.FrameLength) {
			return 0, fmt.Errorf("%w: %d frames in a stream of %d per packet", errALAC, c, d.cfg.FrameLength)
		}
		n = int(c)
	}
	depth := d.cfg.BitDepth
	if shiftBytes*8 >= depth {
		return 0, fmt.Errorf("%w: %d shifted bytes at %d bits", errALAC, shiftBytes, depth)
	}
	mixBits, mixRes := uint(0), int32(0)
	if verbatim {
		shiftBytes = 0
		for i := 0; i < n; i++ {
			for c := 0; c < ch; c++ {
				d.mix[c][i] = signExtend(r.read(depth), depth)
			}
		}
	} else {
		chanBits := depth - shiftBytes*8 + ch - 1
		mixBits = uint(r.read(8))
		mixRes = int32(int8(r.read(8)))
		if mixBits > 31 {
			return 0, fmt.Errorf("%w: mix shift %d", errALAC, mixBits)
		}
		var mode, den, pbf [2]uint32
		var num [2]int
		var coefs [2][32]int16
		for c := 0; c < ch; c++ {
			mode[c], den[c] = r.read(4), r.read(4)
			pbf[c], num[c] = r.read(3), int(r.read(5))
			for i := 0; i < num[c]; i++ {
				coefs[c][i] = int16(r.read(16))
			}
		}
		shiftAt := r.pos
		r.pos += shiftBytes * 8 * ch * n
		for c := 0; c < ch; c++ {
			if err := d.residuals(&r, d.pred[:n], chanBits, uint32(d.cfg.PB)*pbf[c]/4); err != nil {
				return 0, err
			}
			if mode[c] != 0 { // the residuals were themselves delta-coded
				predict(d.pred[:n], d.pred[:n], nil, 31, chanBits, 0)
			}
			predict(d.pred[:n], d.mix[c][:n], coefs[c][:num[c]], num[c], chanBits, uint(den[c]))
		}
		if shiftBytes != 0 {
			end := r.pos
			r.pos = shiftAt
			for i := 0; i < n*ch; i++ {
				d.shift[i] = r.read(shiftBytes * 8)
			}
			r.pos = end
		}
	}
	// A packet is one element, the END tag, and the padding to a whole byte: ffmpeg's and Apple's encoders both end
	// every packet so (TestALACEncodersEndEveryPacketWithTheEndTag). It is the one check with teeth: everything
	// before it is a 15-bit header and numbers that are valid whatever they are, so noise behind a plausible
	// header decodes, to noise near full scale; noise does not also stop, with a 7, in the packet's last byte.
	// (It does under a wrong key, in an uncompressed element of the right length: the cipher leaves the packet's
	// last len%16 bytes alone. The player does not believe a packet that decodes among ones that do not: stream.go.)
	if end := len(pkt) * 8; r.pos+alacTagBits > end {
		return 0, fmt.Errorf("%w: truncated", errALAC)
	} else if r.read(alacTagBits) != alacEnd {
		return 0, fmt.Errorf("%w: no END after the element", errALAC)
	} else if end-r.pos >= 8 {
		return 0, fmt.Errorf("%w: %d bytes after the END", errALAC, (end-r.pos)/8)
	} else if r.read(end-r.pos) != 0 { // both encoders pad with zeros
		return 0, fmt.Errorf("%w: padding that is not zero", errALAC)
	}
	sh := uint(shiftBytes * 8)
	for i := 0; i < n; i++ {
		l := d.mix[0][i]
		rt := l
		if ch == 2 {
			rt = d.mix[1][i]
			if mixRes != 0 { // mid/side
				l = l + rt - (mixRes*rt)>>mixBits
				rt = l - rt
			}
		}
		if sh != 0 {
			l = l<<sh | int32(d.shift[i*ch])
			rt = rt<<sh | int32(d.shift[i*ch+ch-1])
		}
		out[2*i], out[2*i+1] = l, rt
	}
	return n, nil
}

// residuals reads len(out) prediction residuals: adaptive Golomb-Rice codes whose parameter follows a running mean
// of the magnitudes, with runs of zeros coded as one number when the mean is small.
func (d *alacDecoder) residuals(r *bitReader, out []int32, maxBits int, pb uint32) error {
	kb := d.cfg.KB
	wb := uint32(1)<<kb - 1
	mb := uint32(d.cfg.MB)
	zmode := uint32(0)
	for c := 0; c < len(out); {
		k := bits.Len32(mb>>9+3) - 1
		if k > kb {
			k = kb
		}
		v := r.golomb(uint32(1)<<k-1, k, maxBits)
		nd := v + zmode
		del := int32((nd + 1) >> 1)
		if nd&1 != 0 {
			del = -del
		}
		out[c] = del
		c++
		mb = pb*nd + mb - (pb*mb)>>9
		if v > 0xffff {
			mb = 0xffff
		}
		zmode = 0
		if mb<<2 < 512 && c < len(out) {
			zmode = 1
			k := bits.LeadingZeros32(mb) - 24 + int((mb+16)>>6)
			run := int(r.golomb((uint32(1)<<k-1)&wb, k, 16))
			if c+run > len(out) {
				return fmt.Errorf("%w: a run of zeros past the frame", errALAC)
			}
			clear(out[c : c+run])
			c += run
			if run >= 65535 {
				zmode = 0
			}
			mb = 0
		}
		if r.pos > len(r.b)*8 {
			return fmt.Errorf("%w: truncated", errALAC)
		}
	}
	return nil
}

// predict undoes the encoder's linear prediction: out[j] is the residual in[j] plus what the adaptive FIR filter
// predicts from the samples before it; the filter's coefficients step by the sign of each error as the encoder's
// did. order 31 is the plain first-order delta. in and out may be the same slice.
func predict(in, out []int32, coefs []int16, order, chanBits int, den uint) {
	n := len(in)
	if n == 0 {
		return
	}
	sh := uint(32 - chanBits)
	out[0] = in[0]
	if order == 0 {
		copy(out[1:], in[1:])
		return
	}
	if order == 31 {
		prev := out[0]
		for j := 1; j < n; j++ {
			prev = (in[j] + prev) << sh >> sh
			out[j] = prev
		}
		return
	}
	for j := 1; j <= order && j < n; j++ {
		out[j] = (in[j] + out[j-1]) << sh >> sh
	}
	var half int32
	if den > 0 {
		half = 1 << (den - 1)
	}
	for j := order + 1; j < n; j++ {
		top := out[j-order-1]
		var sum int32
		for k := 0; k < order; k++ {
			sum += int32(coefs[k]) * (out[j-1-k] - top)
		}
		del := in[j]
		out[j] = (del + top + (sum+half)>>den) << sh >> sh
		switch {
		case del > 0:
			for k := order - 1; k >= 0; k-- {
				dd := top - out[j-1-k]
				sg := sign(dd)
				coefs[k] -= int16(sg)
				del -= int32(order-k) * ((sg * dd) >> den)
				if del <= 0 {
					break
				}
			}
		case del < 0:
			for k := order - 1; k >= 0; k-- {
				dd := top - out[j-1-k]
				sg := sign(dd)
				coefs[k] += int16(sg)
				del -= int32(order-k) * ((-sg * dd) >> den)
				if del >= 0 {
					break
				}
			}
		}
	}
}

func sign(v int32) int32 {
	switch {
	case v > 0:
		return 1
	case v < 0:
		return -1
	}
	return 0
}

func signExtend(v uint32, bits int) int32 {
	s := uint(32 - bits)
	return int32(v<<s) >> s
}

// bitReader reads big-endian bit fields; past the end it reads zeros and pos runs on, which the decoder checks.
type bitReader struct {
	b   []byte
	pos int
}

// peek32 is the next 32 bits without consuming them.
func (r *bitReader) peek32() uint32 {
	i := r.pos >> 3
	var v uint64
	for j := 0; j < 5; j++ {
		v <<= 8
		if i+j < len(r.b) {
			v |= uint64(r.b[i+j])
		}
	}
	return uint32(v >> (8 - uint(r.pos&7)))
}

func (r *bitReader) read(n int) uint32 {
	if n == 0 {
		return 0
	}
	v := r.peek32() >> uint(32-n)
	r.pos += n
	return v
}

// golomb reads one code: a unary count of 1 bits, then k-1 or k bits refining it; nine 1 bits escape to a plain
// number of escBits.
func (r *bitReader) golomb(m uint32, k, escBits int) uint32 {
	pre := bits.LeadingZeros32(^r.peek32())
	if pre >= alacEscapePrefix {
		r.pos += alacEscapePrefix
		return r.read(escBits)
	}
	r.pos += pre + 1
	res := uint32(pre) * m
	v := r.peek32() >> uint(32-k)
	if v >= 2 {
		res += v - 1
		r.pos += k
	} else {
		r.pos += k - 1
	}
	return res
}
