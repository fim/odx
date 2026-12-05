package raop

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"strconv"
	"strings"
)

// volumeLevel maps AirPlay's volume to the 0…1 a Session takes. A sender sends its slider as −30…0 dB (and −144 for
// mute); the level is the slider's position. Nothing maps above 1: a sender cannot make the system louder.
func volumeLevel(db float64) float64 {
	switch {
	case math.IsNaN(db) || db <= -30:
		return 0
	case db >= 0:
		return 1
	}
	return (db + 30) / 30
}

// parseParameters reads a text/parameters body: "name: value" lines.
func parseParameters(body []byte) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(string(body), "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			out[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	return out
}

// parseProgress reads "start/current/end": the track's first, playing and last RTP timestamps.
func parseProgress(v string) (start, cur, end uint32, err error) {
	f := strings.Split(v, "/")
	if len(f) != 3 {
		return 0, 0, 0, errors.New("progress is not start/current/end")
	}
	var n [3]uint32
	for i, s := range f {
		u, err := strconv.ParseUint(strings.TrimSpace(s), 10, 32)
		if err != nil {
			return 0, 0, 0, errors.New("progress is not start/current/end")
		}
		n[i] = uint32(u)
	}
	return n[0], n[1], n[2], nil
}

// parseDMAP reads a track's text from DMAP-tagged metadata (iTunes's DAAP encoding: four-letter code, big-endian
// length, value; "mlit" wraps the item). ok is false when it holds none of title, artist and album.
func parseDMAP(b []byte) (title, artist, album string, ok bool) {
	for len(b) >= 8 {
		code, n := string(b[:4]), int(binary.BigEndian.Uint32(b[4:8]))
		if n < 0 || n > len(b)-8 {
			break
		}
		val := b[8 : 8+n]
		b = b[8+n:]
		switch code {
		case "mlit":
			if t, ar, al, in := parseDMAP(val); in {
				title, artist, album, ok = t, ar, al, true
			}
		case "minm":
			title, ok = strings.ToValidUTF8(string(val), "�"), true
		case "asar":
			artist, ok = strings.ToValidUTF8(string(val), "�"), true
		case "asal":
			album, ok = strings.ToValidUTF8(string(val), "�"), true
		}
	}
	return title, artist, album, ok
}

// artDataURL turns artwork a sender pushed into a data: URL for Meta.ArtURL; "" for anything but a JPEG or PNG.
func artDataURL(contentType string, body []byte) string {
	ct, _, _ := strings.Cut(contentType, ";")
	ct = strings.ToLower(strings.TrimSpace(ct))
	if (ct != "image/jpeg" && ct != "image/png") || len(body) == 0 {
		return ""
	}
	return "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(body)
}
