package streamer

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
)

// ErrUnrecognised: the stream does not start as an audio container the decoder knows, or not as the one it was
// labelled. Nothing of it is played: a decoder made to read data as a format it is not turns it into noise at full
// scale (measured: 0 dBFS out of PCM at -43 dBFS read as MP3).
var ErrUnrecognised = errors.New("streamer: not a recognised audio stream")

const (
	sniffBytes  = 64 << 10 // how much of a stream is looked at before it is refused
	sniffMax    = 4 << 20  // the same when it starts with a tag that long (embedded artwork)
	sniffWindow = 8 << 10  // how far past its start a frame-synchronised stream's first frame is looked for
	framesFirst = 3        // consecutive frames that make a stream MP3 or ADTS when they begin it (or follow its tag)
	framesLater = 8        // the same for a stream joined mid-way (a radio), whose first frame is found by searching
)

// SniffCodec names the container head starts as: "flac", "wav", "aiff", "ogg", "mp4" (MP4/M4A, whatever codec is
// inside), "mp3" or "aac" (ADTS). It goes by magic numbers only and never guesses: ok is false for anything else,
// headerless PCM included, and for a head too short to tell (64 kB is always enough, unless a tag is longer). MP3
// and ADTS have no magic number: they are known by consecutive frame headers that agree with each other, three
// when they begin the stream or follow its ID3v2 tag, eight when the stream was joined mid-way.
func SniffCodec(head []byte) (codec string, ok bool) {
	codec, _, ok = sniff(head)
	return codec, ok
}

// sniff is SniffCodec, and where the audio starts: after a tag, or at the first frame of a stream joined mid-way.
func sniff(head []byte) (codec string, start int, ok bool) {
	start = id3v2Size(head)
	if start > len(head) {
		return "", 0, false
	}
	b := head[start:]
	has := func(at int, magic string) bool {
		return len(b) >= at+len(magic) && string(b[at:at+len(magic)]) == magic
	}
	switch {
	case has(0, "fLaC"):
		return "flac", start, true
	case start > 0: // a tag leads MP3, ADTS or FLAC, nothing else
	case (has(0, "RIFF") || has(0, "RF64")) && has(8, "WAVE"):
		return "wav", 0, true
	case has(0, "FORM") && (has(8, "AIFF") || has(8, "AIFC")):
		return "aiff", 0, true
	case has(0, "OggS\x00"):
		return "ogg", 0, true
	case has(4, "ftyp"):
		return "mp4", 0, true
	}
	for at := 0; at < len(b) && at <= sniffWindow; at++ {
		if b[at] != 0xff {
			continue
		}
		need := framesLater
		if at == 0 {
			need = framesFirst
		}
		if frameRun(b[at:], need, mpegFrame) {
			return "mp3", start + at, true
		}
		if frameRun(b[at:], need, adtsFrame) {
			return "aac", start + at, true
		}
	}
	return "", 0, false
}

// id3v2Size is the length of the ID3v2 tag b starts with, 0 when it starts with none.
func id3v2Size(b []byte) int {
	if len(b) < 10 || string(b[:3]) != "ID3" || b[3] == 0xff || b[4] == 0xff || b[6]|b[7]|b[8]|b[9] >= 0x80 {
		return 0
	}
	n := 10 + int(b[6])<<21 + int(b[7])<<14 + int(b[8])<<7 + int(b[9])
	if b[5]&0x10 != 0 {
		n += 10 // a footer
	}
	return n
}

// frameRun reports whether b starts with n consecutive frames (the last may be cut after its header) that parse
// reports the same kind for.
func frameRun(b []byte, n int, parse func([]byte) (size int, kind uint32)) bool {
	var first uint32
	for i := 0; i < n; i++ {
		size, kind := parse(b)
		if size == 0 || (i > 0 && kind != first) {
			return false
		}
		first = kind
		if i == n-1 {
			break
		}
		if size > len(b) {
			return false
		}
		b = b[size:]
	}
	return true
}

var (
	mpegRates = [4][3]int{{11025, 12000, 8000}, {}, {22050, 24000, 16000}, {44100, 48000, 32000}} // by version bits
	mpegKbps  = [5][15]int{
		{0, 32, 64, 96, 128, 160, 192, 224, 256, 288, 320, 352, 384, 416, 448}, // MPEG-1 Layer I
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384},    // MPEG-1 Layer II
		{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320},     // MPEG-1 Layer III
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256},    // MPEG-2/2.5 Layer I
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160},         // MPEG-2/2.5 Layer II and III
	}
)

// mpegFrame reads an MPEG audio frame header: the frame's size (0: not one) and its version, layer and rate.
func mpegFrame(b []byte) (size int, kind uint32) {
	if len(b) < 4 || b[0] != 0xff || b[1]&0xe0 != 0xe0 {
		return 0, 0
	}
	version, layer := int(b[1]>>3&3), 4-int(b[1]>>1&3) // layer 1, 2 or 3
	bitrate, rate, pad := int(b[2]>>4), int(b[2]>>2&3), int(b[2]>>1&1)
	if version == 1 || layer == 4 || bitrate == 0 || bitrate == 15 || rate == 3 {
		return 0, 0 // reserved values, and the "free" bitrate, whose frames cannot be walked
	}
	table := layer - 1
	if version != 3 {
		table = 3 + min(layer-1, 1)
	}
	bps, hz := mpegKbps[table][bitrate]*1000, mpegRates[version][rate]
	switch {
	case layer == 1:
		size = (12*bps/hz + pad) * 4
	case layer == 3 && version != 3:
		size = 72*bps/hz + pad
	default:
		size = 144*bps/hz + pad
	}
	return size, uint32(version)<<16 | uint32(layer)<<8 | uint32(rate)
}

// adtsFrame reads an ADTS (AAC) frame header: the frame's size (0: not one) and its profile, rate and channels.
func adtsFrame(b []byte) (size int, kind uint32) {
	if len(b) < 7 || b[0] != 0xff || b[1]&0xf6 != 0xf0 { // the sync word, and layer 0 (which MPEG audio never has)
		return 0, 0
	}
	if b[2]>>2&0xf > 12 { // the rate index
		return 0, 0
	}
	size = int(b[3]&3)<<11 | int(b[4])<<3 | int(b[5])>>5
	if size < 7+2*int(^b[1]&1) { // shorter than its own header (and checksum)
		return 0, 0
	}
	return size, uint32(b[1])<<16 | uint32(b[2]&0xfd)<<8 | uint32(b[3]&0xc0)
}

// containers says, for each codec hint, what the stream may start as. With no hint it may be any of them; under a
// hint not listed here nothing is decoded.
var containers = map[string][]string{
	"flac": {"flac"}, "mp3": {"mp3"}, "wav": {"wav"}, "aiff": {"aiff"}, "aif": {"aiff"},
	"ogg": {"ogg"}, "vorbis": {"ogg"}, "opus": {"ogg"},
	"aac": {"aac", "mp4"}, "alac": {"mp4"}, "mp4": {"mp4"}, "m4a": {"mp4"},
}

// demuxers are ffmpeg's names for the containers: the decoder always says which one, so ffmpeg never probes.
var demuxers = map[string]string{"flac": "flac", "wav": "wav", "aiff": "aiff", "ogg": "ogg", "mp4": "mov", "mp3": "mp3", "aac": "aac"}

// identify reads the start of enc until it is known for a container (at once, for most) or cannot be one, and
// returns ffmpeg's name for it and the stream from where its audio starts. hint must agree with what is found.
func identify(enc io.Reader, hint string) (demuxer string, src io.Reader, err error) {
	allowed, known := containers[hint]
	if hint != "" && !known {
		return "", nil, fmt.Errorf("%w: it is labelled %q, which the decoder does not know", ErrUnrecognised, hint)
	}
	head := make([]byte, 0, 4<<10)
	limit := sniffBytes
	for {
		if len(head) == cap(head) {
			head = append(head, 0)[:len(head)]
		}
		n, rerr := enc.Read(head[len(head):cap(head)])
		head = head[:len(head)+n]
		if codec, start, ok := sniff(head); ok {
			if hint != "" && !slices.Contains(allowed, codec) {
				return "", nil, fmt.Errorf("%w: it was labelled %s and starts as %s", ErrUnrecognised, hint, codec)
			}
			return demuxers[codec], io.MultiReader(bytes.NewReader(head[start:]), enc), nil
		}
		if tag := id3v2Size(head); tag > 0 {
			limit = min(max(limit, tag+sniffBytes), sniffMax)
		}
		label := "not labelled"
		if hint != "" {
			label = "labelled " + hint
		}
		switch {
		case rerr == io.EOF:
			return "", nil, fmt.Errorf("%w: its %d bytes (%s) start as no audio container", ErrUnrecognised, len(head), label)
		case rerr != nil:
			return "", nil, fmt.Errorf("streamer: decode: reading the stream: %w", rerr)
		case len(head) >= limit:
			return "", nil, fmt.Errorf("%w: its first %d bytes (%s) start as no audio container", ErrUnrecognised, len(head), label)
		}
	}
}
