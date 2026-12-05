package upnp

import (
	"mime"
	"strconv"
	"strings"

	"github.com/fim/odx/internal/streamer"
)

// mediaType is the bare, lower-case media type of a Content-Type or protocolInfo value.
func mediaType(v string) string {
	if t, _, err := mime.ParseMediaType(v); err == nil {
		return t
	}
	v, _, _ = strings.Cut(v, ";")
	return strings.ToLower(strings.TrimSpace(v))
}

// parsePCMType reads audio/L16 and audio/L24 (RFC 2586, RFC 3190: big-endian PCM whose rate and channel count are
// parameters of the type). The format returned describes the source: one channel is a mono stream.
func parsePCMType(v string) (streamer.Format, bool) {
	t, params, err := mime.ParseMediaType(v)
	if err != nil {
		return streamer.Format{}, false
	}
	f := streamer.Format{Channels: 1}
	switch t {
	case "audio/l16":
		f.Bits = 16
	case "audio/l24":
		f.Bits = 24
	default:
		return streamer.Format{}, false
	}
	if f.Rate, err = strconv.Atoi(params["rate"]); err != nil || f.Rate < 8000 || f.Rate > 192000 {
		return streamer.Format{}, false
	}
	if c, ok := params["channels"]; ok {
		if f.Channels, err = strconv.Atoi(c); err != nil || f.Channels < 1 || f.Channels > 2 {
			return streamer.Format{}, false
		}
	}
	return f, true
}
