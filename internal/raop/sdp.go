package raop

import (
	"crypto/rsa"
	"crypto/sha1"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/fim/odx/internal/streamer"
)

const raopFrameLength = 352 // frames per packet when the sender does not say (PCM)

// announce is what a sender's ANNOUNCE says about the stream to come.
type announce struct {
	codec    string // "alac" or "pcm" (16-bit big-endian, AirPlay's uncompressed mode)
	alac     alacConfig
	format   streamer.Format
	frameLen int
	aesKey   []byte // nil: the audio is not encrypted
	aesIV    []byte
}

// parseAnnounce reads the SDP of an ANNOUNCE, unwrapping the stream's AES key with the AirPort key.
func parseAnnounce(sdp []byte, key *rsa.PrivateKey) (*announce, error) {
	attr := map[string]string{}
	for _, line := range strings.Split(string(sdp), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "a="); ok {
			k, v, _ := strings.Cut(rest, ":")
			attr[k] = strings.TrimSpace(v)
		}
	}
	_, rtpmap, _ := strings.Cut(attr["rtpmap"], " ")
	a := &announce{}
	switch {
	case strings.HasPrefix(rtpmap, "AppleLossless"):
		f := strings.Fields(attr["fmtp"])
		if len(f) != 12 {
			return nil, fmt.Errorf("fmtp has %d fields, want 12", len(f))
		}
		var n [12]int
		for i, s := range f {
			v, err := strconv.Atoi(s)
			if err != nil {
				return nil, fmt.Errorf("fmtp field %q", s)
			}
			n[i] = v
		}
		a.codec = "alac"
		a.alac = alacConfig{FrameLength: n[1], BitDepth: n[3], PB: n[4], MB: n[5], KB: n[6], Channels: n[7], MaxRun: n[8], SampleRate: n[11]}
		if a.alac.FrameLength > 4096 {
			return nil, fmt.Errorf("%d frames per packet", a.alac.FrameLength)
		}
		if _, err := newALAC(a.alac); err != nil {
			return nil, err
		}
		a.frameLen = a.alac.FrameLength
		a.format = streamer.Format{Rate: a.alac.SampleRate, Channels: 2, Bits: a.alac.BitDepth}
		if a.format.Bits == 20 {
			a.format.Bits = 24
		}
	case strings.HasPrefix(rtpmap, "L16"):
		a.codec, a.frameLen = "pcm", raopFrameLength
		a.format = streamer.Format{Rate: 44100, Channels: 2, Bits: 16}
		if f := strings.Split(rtpmap, "/"); len(f) == 3 {
			rate, err := strconv.Atoi(f[1])
			if err != nil || f[2] != "2" {
				return nil, fmt.Errorf("stream %q", rtpmap)
			}
			a.format.Rate = rate
		}
	case rtpmap == "":
		return nil, errors.New("no audio stream announced")
	default:
		return nil, fmt.Errorf("codec %q is not AirPlay 1 audio (ALAC or PCM)", rtpmap)
	}
	if !a.format.Valid() {
		return nil, fmt.Errorf("format %d Hz %d-bit", a.format.Rate, a.format.Bits)
	}
	if _, ok := attr["fpaeskey"]; ok {
		return nil, errors.New("the sender chose FairPlay encryption, which only Apple's receivers have")
	}
	if wrapped, ok := attr["rsaaeskey"]; ok {
		enc, err := unpaddedBase64(wrapped)
		if err != nil {
			return nil, errors.New("rsaaeskey is not base64")
		}
		if a.aesKey, err = rsa.DecryptOAEP(sha1.New(), nil, key, enc, nil); err != nil || len(a.aesKey) != 16 {
			return nil, errors.New("rsaaeskey does not unwrap to an AES-128 key")
		}
		if a.aesIV, err = unpaddedBase64(attr["aesiv"]); err != nil || len(a.aesIV) != 16 {
			return nil, errors.New("aesiv is not 16 bytes of base64")
		}
	}
	return a, nil
}
