package upnp

import (
	"encoding/xml"
	"io"
	"strconv"
	"strings"
	"time"
)

// maxDIDLRes bounds how many res elements of one item are kept: a control point lists a handful of transcodes.
const maxDIDLRes = 16

// didlRes is one res element of a DIDL-Lite item: a URL the track can be fetched from and what is known about it.
type didlRes struct {
	URL          string
	ProtocolInfo string
	MIME         string // the third field of ProtocolInfo
	Duration     time.Duration
	Rate         int
	Bits         int
	Channels     int
}

// didlItem is what the renderer uses of a DIDL-Lite document: its first item.
type didlItem struct {
	Title, Artist, Album, ArtURL string
	Res                          []didlRes
}

// parseDIDL reads the first item of a DIDL-Lite document. Control points send metadata that is not well-formed
// (bare ampersands, missing namespaces, cut short), so this never fails: it returns what it could read.
func parseDIDL(s string) didlItem {
	var (
		item           didlItem
		creator, other string // dc:creator, and an artist with a role such as AlbumArtist
		text           strings.Builder
		res            *didlRes
		role           string
		depth, itemAt  int
	)
	d := xml.NewDecoder(strings.NewReader(s))
	d.Strict = false
	d.Entity = xml.HTMLEntity
	d.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	for {
		tok, err := d.Token()
		if err != nil {
			break
		}
		switch e := tok.(type) {
		case xml.StartElement:
			depth++
			text.Reset()
			switch e.Name.Local {
			case "item":
				if itemAt == 0 {
					itemAt = depth
				}
			case "artist":
				role = attr(e, "role")
			case "res":
				res = &didlRes{ProtocolInfo: attr(e, "protocolInfo")}
				if f := strings.Split(res.ProtocolInfo, ":"); len(f) >= 3 {
					res.MIME = strings.TrimSpace(f[2])
				}
				res.Duration, _ = parseDuration(attr(e, "duration"))
				res.Rate, _ = strconv.Atoi(attr(e, "sampleFrequency"))
				res.Bits, _ = strconv.Atoi(attr(e, "bitsPerSample"))
				res.Channels, _ = strconv.Atoi(attr(e, "nrAudioChannels"))
			}
		case xml.CharData:
			text.Write(e)
		case xml.EndElement:
			v := strings.TrimSpace(text.String())
			text.Reset()
			switch e.Name.Local {
			case "title":
				setOnce(&item.Title, v)
			case "creator":
				setOnce(&creator, v)
			case "artist":
				if role == "" || strings.EqualFold(role, "Performer") {
					setOnce(&item.Artist, v)
				} else {
					setOnce(&other, v)
				}
			case "album":
				setOnce(&item.Album, v)
			case "albumArtURI":
				setOnce(&item.ArtURL, v)
			case "res":
				if res != nil && v != "" && len(item.Res) < maxDIDLRes {
					res.URL = v
					item.Res = append(item.Res, *res)
				}
				res = nil
			}
			if depth == itemAt && itemAt != 0 {
				return item.withArtist(creator, other)
			}
			depth--
		}
	}
	return item.withArtist(creator, other)
}

func (d didlItem) withArtist(fallbacks ...string) didlItem {
	for _, f := range fallbacks {
		setOnce(&d.Artist, f)
	}
	return d
}

// resFor is the res element whose URL is uri: the one a control point chose to play.
func (d didlItem) resFor(uri string) (didlRes, bool) {
	for _, r := range d.Res {
		if r.URL == uri {
			return r, true
		}
	}
	return didlRes{}, false
}

// duration is the track's length: the chosen res element's, else the first any res states.
func (d didlItem) duration(uri string) time.Duration {
	if r, ok := d.resFor(uri); ok && r.Duration > 0 {
		return r.Duration
	}
	for _, r := range d.Res {
		if r.Duration > 0 {
			return r.Duration
		}
	}
	return 0
}

// maxEventMeta bounds the metadata of one track in an event. A control point may set half a megabyte of it, and an
// event carries it, twice escaped, to every subscriber; what control points send for a track is a kilobyte or two.
const maxEventMeta = 16 << 10

// eventXML is the metadata as events carry it: metaXML itself when it is of a size to send on, otherwise a
// DIDL-Lite document, well-formed, of what the renderer read from it (title, artist, album, artwork and the res
// element for uri).
func (d didlItem) eventXML(metaXML, uri string) string {
	if len(metaXML) <= maxEventMeta {
		return metaXML
	}
	short := func(s string, n int) string {
		s = sanitize(s)
		if len(s) > n {
			s = strings.ToValidUTF8(s[:n], "")
		}
		return s
	}
	link := func(s string) string { // a URL cut short is another URL: whole or not at all
		if len(s) > 2<<10 {
			return ""
		}
		return sanitize(s)
	}
	var b strings.Builder
	b.WriteString(`<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" ` +
		`xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/"><item id="0" parentID="-1" restricted="1">`)
	b.WriteString("<dc:title>" + xmlText(short(d.Title, 1<<10)) + "</dc:title>")
	if d.Artist != "" {
		b.WriteString("<upnp:artist>" + xmlText(short(d.Artist, 1<<10)) + "</upnp:artist>")
	}
	if d.Album != "" {
		b.WriteString("<upnp:album>" + xmlText(short(d.Album, 1<<10)) + "</upnp:album>")
	}
	if art := link(d.ArtURL); art != "" {
		b.WriteString("<upnp:albumArtURI>" + xmlText(art) + "</upnp:albumArtURI>")
	}
	if res, ok := d.resFor(uri); ok && link(res.URL) != "" {
		b.WriteString(`<res protocolInfo="` + xmlAttr(short(res.ProtocolInfo, 512)) + `"`)
		if res.Duration > 0 {
			b.WriteString(` duration="` + formatDuration(res.Duration) + `"`)
		}
		b.WriteString(">" + xmlText(link(res.URL)) + "</res>")
	}
	b.WriteString("<upnp:class>object.item.audioItem.musicTrack</upnp:class></item></DIDL-Lite>")
	return b.String()
}

func setOnce(dst *string, v string) {
	if *dst == "" {
		*dst = v
	}
}

func attr(e xml.StartElement, name string) string {
	for _, a := range e.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// parseDuration reads a UPnP time (H+:MM:SS[.F+], as res@duration and Seek's REL_TIME carry it). It also takes the
// MM:SS and plain-seconds forms some control points send.
func parseDuration(s string) (time.Duration, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "+")
	if s == "" {
		return 0, false
	}
	var frac time.Duration
	if i := strings.IndexAny(s, ".,"); i >= 0 {
		if f := s[i+1:]; f != "" && strings.Trim(f, "0123456789") == "" {
			v, _ := strconv.ParseFloat("0."+f, 64)
			frac = time.Duration(v * float64(time.Second))
		}
		s = s[:i]
	}
	parts := strings.Split(s, ":")
	if len(parts) > 3 {
		return 0, false
	}
	var total time.Duration
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 31)
		if err != nil {
			return 0, false
		}
		if len(parts) > 1 && i > 0 && n > 59 {
			return 0, false
		}
		if n > 100000 {
			return 0, false
		}
		total = total*60 + time.Duration(n)
	}
	return total*time.Second + frac, true
}

// formatDuration writes d as UPnP's H:MM:SS; a negative d is zero.
func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	s := int64(d / time.Second)
	return strconv.FormatInt(s/3600, 10) + ":" + two(s/60%60) + ":" + two(s%60)
}

func two(n int64) string {
	if n < 10 {
		return "0" + strconv.FormatInt(n, 10)
	}
	return strconv.FormatInt(n, 10)
}
