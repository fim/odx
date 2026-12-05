package upnp

import (
	"bytes"
	"mime"

	"github.com/fim/odx/internal/streamer"
)

// What a track is, is read from its first bytes, never taken from what it is called: the decoder turns data of
// another kind than it was told into noise at full scale (measured: a quiet WAV file labelled audio/mpeg came out
// at 0 dBFS), and the loudspeakers behind this are passive.
//
// The rule for what the bytes are is streamer.SniffCodec, the one the decoder itself applies before it starts: the
// renderer keeps none of its own (it had one, which called anything behind a long ID3v2 tag MP3; the decoder then
// refused the tagged FLAC files it had been told were MP3). What is here is only what the renderer needs around
// that rule: how far to read before giving up, and what raw PCM, which no rule can recognise, must not look like.

const (
	sniffBytes  = 64 << 10 // bytes of a track looked at before it is given up as nothing known: the decoder's own limit
	sniffMax    = 4 << 20  // the same behind an ID3v2 tag that long (embedded artwork), as the decoder allows
	frameWindow = 8 << 10  // how far past its start streamer.SniffCodec looks for a stream joined mid-frame
	textBytes   = 512      // of the head: all printable, and it is text
)

// id3v2Size is the length of the ID3v2 tag b starts with, header and footer included; 0 when it starts with none.
// Only how far to read depends on it: what follows the tag is streamer.SniffCodec's to say.
func id3v2Size(b []byte) int {
	if len(b) < 10 || !bytes.HasPrefix(b, []byte("ID3")) || b[3] == 0xFF || b[4] == 0xFF || b[6]|b[7]|b[8]|b[9] >= 0x80 {
		return 0
	}
	n := 10 + int(b[6])<<21 + int(b[7])<<14 + int(b[8])<<7 + int(b[9])
	if b[5]&0x10 != 0 {
		n += 10
	}
	return n
}

// carriesFrames reports whether a chain of MPEG audio or ADTS frames begins anywhere in head: an MP3 or AAC stream
// joined mid-way, which data labelled raw PCM must not be. streamer.SniffCodec finds such a chain within 8 kB of
// where it is pointed, so it is pointed at every 8 kB of head in turn; only its frame-synchronised answers count
// (a magic number in the middle of samples is chance).
func carriesFrames(head []byte) bool {
	for at := 0; at < len(head); at += frameWindow {
		if c, ok := streamer.SniffCodec(head[at:]); ok && (c == "mp3" || c == "aac") {
			return true
		}
	}
	return false
}

// looksLikeText reports whether head is text and not samples: an error page, a playlist, a JSON answer. It is text
// when it starts as HTML, XML or JSON do (after a byte-order mark and white space), or when its first 512 bytes
// are all printable ASCII. Samples do neither: silence is zeros, and music does not hold every byte between 0x20
// and 0x7E for 512 bytes on end (a DC offset of an eighth of full scale or more with nothing below it).
func looksLikeText(head []byte) bool {
	b := bytes.TrimLeft(bytes.TrimPrefix(head, []byte("\xef\xbb\xbf")), " \t\r\n")
	for _, start := range []string{"<!doctype", "<html", "<head", "<body", "<?xml", "<!--", `{"`, `[{`, `["`} {
		if len(b) >= len(start) && bytes.EqualFold(b[:len(start)], []byte(start)) {
			return true
		}
	}
	if len(head) == 0 {
		return false
	}
	for _, c := range head[:min(len(head), textBytes)] {
		if (c < 0x20 || c > 0x7E) && c != '\t' && c != '\r' && c != '\n' {
			return false
		}
	}
	return true
}

// statesChannels reports whether an audio/L16 or audio/L24 type names its channel count.
func statesChannels(v string) bool {
	_, params, err := mime.ParseMediaType(v)
	_, ok := params["channels"]
	return err == nil && ok
}
