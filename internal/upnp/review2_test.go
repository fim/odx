package upnp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// id3Tag is an ID3v2.4 tag with size bytes of (empty) frames.
func id3Tag(size int) []byte {
	tag := []byte{'I', 'D', '3', 4, 0, 0, byte(size >> 21 & 0x7f), byte(size >> 14 & 0x7f), byte(size >> 7 & 0x7f), byte(size & 0x7f)}
	return append(tag, make([]byte, size)...)
}

func (h *harness) refusedTrack(what string) {
	h.t.Helper()
	eventually(h.t, what+" to be refused", func() bool {
		ti := h.avt("GetTransportInfo")
		return ti["CurrentTransportState"] == "STOPPED" && ti["CurrentTransportStatus"] == "ERROR_OCCURRED"
	})
}

// l16AsHub is big-endian 16-bit stereo as the hub is to get it: s32le, left-justified.
func l16AsHub(in []byte) []byte {
	out := make([]byte, 0, len(in)*2)
	for i := 0; i+1 < len(in); i += 2 {
		out = append(out, 0, 0, in[i+1], in[i])
	}
	return out
}

// U-a. The finding: the control point's res element said audio/L16 and that was enough: whatever the server sent
// (a web page, MP3 frames, anything but five magic numbers) went to the hub as samples.
func TestRawPCMIsNotTakenOnTheControlPointsWordAgainstTheServers(t *testing.T) {
	const l16 = "audio/L16;rate=8000;channels=2"
	page := []byte("<!DOCTYPE html><html><head><title>404</title></head><body>" + strings.Repeat("no such track. ", 400) + "</body></html>")
	radio := append(make([]byte, 131), mpegFrames(40)...) // an MP3 stream joined mid-frame
	farRadio := append(lpcm(4500), mpegFrames(40)...)     // frames that begin beyond the decoder's own 8 kB window
	for name, tc := range map[string]struct {
		serverType, resType string
		body                []byte
		decodedAs           string // "" when nothing may reach the decoder
	}{
		"the server says text/html":                     {"text/html; charset=utf-8", l16, page, ""},
		"the server says audio/mpeg and sends LPCM":     {"audio/mpeg", l16, lpcm(8000), ""},
		"the server says audio/x-unknown":               {"audio/x-unknown", l16, lpcm(8000), ""},
		"the server says audio/mpeg and sends MP3":      {"audio/mpeg", l16, mpegFrames(40), "mp3"},
		"the server says L16 and sends a web page":      {l16, l16, page, ""},
		"the server says L16 and sends JSON":            {l16, "", []byte(`{"error":"not found","detail":"` + strings.Repeat("é", 600) + `"}`), ""},
		"the server says L16 and sends XML with a BOM":  {l16, "", append([]byte("\xef\xbb\xbf<?xml version=\"1.0\"?><e>"), bytes.Repeat([]byte{0xc3, 0xa9}, 600)...), ""},
		"the server says L16 and sends plain text":      {l16, "", []byte(strings.Repeat("File not found.\r\n", 100)), ""},
		"the server says L16 and sends MP3 frames":      {l16, l16, mpegFrames(40), "mp3"},
		"the server says L16 and sends ADTS frames":     {l16, l16, adtsFrames(80), "aac"},
		"the server says nothing, the res L16: MP3":     {"", l16, mpegFrames(40), "mp3"},
		"octet-stream, the res L16: a radio mid-frame":  {"application/octet-stream", l16, radio, "mp3"},
		"octet-stream, the res L16: frames further in":  {"application/octet-stream", l16, farRadio, ""},
		"octet-stream, the res L16: a web page":         {"application/octet-stream", l16, page, ""},
		"octet-stream, the res L16 without channels":    {"application/octet-stream", "audio/L16;rate=8000", lpcm(8000), ""},
		"the server says nothing, the res L16, no rate": {"", "audio/L16;channels=2", lpcm(8000), ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.media.mux.HandleFunc("/a", func(w http.ResponseWriter, r *http.Request) {
				w.Header()["Content-Type"] = nil // none, unless the case names one
				if tc.serverType != "" {
					w.Header().Set("Content-Type", tc.serverType)
				}
				w.Header().Set("Content-Length", fmt.Sprint(len(tc.body)))
				w.Write(tc.body)
			})
			url := h.media.URL + "/a"
			h.avt("SetAVTransportURI", "CurrentURI", url, "CurrentURIMetaData", didlFor(url, tc.resType, "A", ""))
			h.play()
			if tc.decodedAs == "" {
				h.refusedTrack(name)
				if n := h.dec.count(); n != 0 {
					t.Fatalf("the decoder was handed the bytes (%q)", h.dec.codecs())
				}
				if w := h.sink.tracks(); len(w) != 0 {
					t.Fatalf("%d tracks begun: %d bytes reached the hub as samples", len(w), len(w[0].data))
				}
				return
			}
			eventually(t, "the decoder to be asked", func() bool { return h.dec.count() > 0 })
			h.waitState("STOPPED")
			if got := h.dec.codecs(); len(got) != 1 || got[0] != tc.decodedAs {
				t.Fatalf("decoded as %q, want %q", got, tc.decodedAs)
			}
		})
	}
}

// What stays: raw PCM under the server's own type, and under the control point's when the server says nothing and
// the res element spells out rate and channels.
func TestRawPCMPlaysWhenItsOwnServerSaysSo(t *testing.T) {
	const l16 = "audio/L16;rate=8000;channels=2"
	for name, tc := range map[string]struct{ serverType, resType string }{
		"the server's type":                     {l16, ""},
		"the server's type, another in the res": {l16, "audio/mpeg"},
		"no server type, the res spells it out": {"", l16},
		"octet-stream, the res spells it out":   {"application/octet-stream", l16},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			body := lpcm(20000) // more than the 64 kB that is looked at
			h.media.mux.HandleFunc("/a", func(w http.ResponseWriter, r *http.Request) {
				w.Header()["Content-Type"] = nil
				if tc.serverType != "" {
					w.Header().Set("Content-Type", tc.serverType)
				}
				w.Write(body)
			})
			url := h.media.URL + "/a"
			meta := ""
			if tc.resType != "" {
				meta = didlFor(url, tc.resType, "A", "")
			}
			h.avt("SetAVTransportURI", "CurrentURI", url, "CurrentURIMetaData", meta)
			h.play()
			h.begins(1)
			h.waitState("STOPPED")
			w := h.sink.tracks()
			if h.dec.count() != 0 || len(w) != 1 || !bytes.Equal(w[0].data, l16AsHub(body)) {
				t.Fatalf("%d decoder calls, %d tracks, want the 20000 frames sample for sample", h.dec.count(), len(w))
			}
		})
	}
}

func TestWhatIsTextIsNotPCM(t *testing.T) {
	for name, tc := range map[string]struct {
		head []byte
		text bool
	}{
		"a web page":                    {[]byte("<!DOCTYPE html><html>"), true},
		"a web page in capitals":        {[]byte("\r\n  <HTML><BODY>\x00\x01"), true},
		"XML behind a BOM":              {[]byte("\xef\xbb\xbf<?xml version='1.0'?>\xff\xfe"), true},
		"JSON":                          {[]byte("{\"error\": \"é\x00\"}"), true},
		"a JSON array":                  {[]byte(" [{\"a\":1}]\x00"), true},
		"printable text":                {[]byte("Not found\n"), true},
		"512 printable bytes, then not": {append(bytes.Repeat([]byte("abcdefgh"), 64), 0, 1, 2), true},
		"silence":                       {make([]byte, 4096), false},
		"quiet PCM":                     {lpcm(4096), false},
		"noise":                         {noise(4096), false},
		"six bytes of samples":          {[]byte{0x01, 0x02, 0x03, 0xff, 0xff, 0xfe}, false},
		"a sample that is a '<'":        {[]byte{'<', 0x21, 0x00, 0x05, 0xff, 0xf0}, false},
		"nothing":                       {nil, false},
	} {
		if got := looksLikeText(tc.head); got != tc.text {
			t.Errorf("%s: looksLikeText = %v, want %v", name, got, tc.text)
		}
	}
}

// U-b. The finding: any 206 was taken as the bytes asked for. A server that resumes at another offset shifts every
// sample of what follows; by an odd number of bytes that is noise at full scale.
func TestAResumeAtAnotherOffsetIsNotPlayed(t *testing.T) {
	for name, contentRange := range map[string]func(cut, size int) string{
		"one byte late":       func(cut, size int) string { return fmt.Sprintf("bytes %d-%d/%d", cut+1, size-1, size) },
		"from the start":      func(cut, size int) string { return fmt.Sprintf("bytes 0-%d/%d", size-1, size) },
		"no Content-Range":    func(cut, size int) string { return "" },
		"not a byte range":    func(cut, size int) string { return "items 5-9/10" },
		"an unsatisfied form": func(cut, size int) string { return fmt.Sprintf("bytes */%d", size) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			body := lpcm(40000)
			cut := 100000 // past what is looked at before the track begins
			h.media.mux.HandleFunc("/a.pcm", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "audio/L16;rate=8000;channels=2")
				w.Header().Set("Accept-Ranges", "bytes")
				if r.Header.Get("Range") == "" {
					w.Header().Set("Content-Length", fmt.Sprint(len(body)))
					w.Write(body[:cut])
					w.(http.Flusher).Flush()
					panic(http.ErrAbortHandler)
				}
				// A server that answers the range with something else: here from one byte further on.
				if cr := contentRange(cut, len(body)); cr != "" {
					w.Header().Set("Content-Range", cr)
				}
				w.WriteHeader(http.StatusPartialContent)
				w.Write(body[cut+1:])
			})
			h.avt("SetAVTransportURI", "CurrentURI", h.media.URL+"/a.pcm", "CurrentURIMetaData", "")
			h.play()
			h.begins(1)
			h.waitState("STOPPED")
			w := h.sink.tracks()
			want := l16AsHub(body)
			if len(w) != 1 || len(w[0].data) > cut*2 || !bytes.Equal(w[0].data, want[:len(w[0].data)]) {
				t.Fatalf("the hub got %d bytes; want only the track's own samples up to the break (%d bytes at most)", len(w[0].data), cut*2)
			}
			if reqs := h.media.requests("/a.pcm"); len(reqs) != 2 {
				t.Fatalf("%d requests: a range answered wrongly is not asked for again: %+v", len(reqs), reqs)
			}
		})
	}
}

// A seek by byte range that the server answers from another offset is refused the same way.
func TestASeekAnsweredFromAnotherOffsetIsRefused(t *testing.T) {
	h := newHarness(t)
	h.sink.budget = 0
	body := lpcm(32000)
	h.media.mux.HandleFunc("/a.pcm", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/L16;rate=8000;channels=2")
		if r.Header.Get("Range") == "" {
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			w.Write(body)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 64001-%d/%d", len(body)-1, len(body)))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(body[64001:])
	})
	h.set(h.media.URL+"/a.pcm", "audio/L16;rate=8000;channels=2", "A", "0:00:04")
	h.play()
	h.waitState("PLAYING")
	h.call("AVTransport", "Seek", "InstanceID", "0", "Unit", "ABS_TIME", "Target", "00:00:02")
	h.sink.last().unlimited()
	h.refusedTrack("the seek")
	want := l16AsHub(body)
	for i, w := range h.sink.tracks() {
		if !bytes.Equal(w.data, want[:len(w.data)]) {
			t.Fatalf("track %d: %d bytes that are not the track's own samples from its start", i, len(w.data))
		}
	}
}

func TestContentRangeStart(t *testing.T) {
	for in, want := range map[string]int64{
		"bytes 0-99/100": 0, "bytes 100-199/200": 100, "bytes 7-/*": 7, "BYTES 5-9/10": 5, "bytes  12-20/*": 12,
		"": -1, "bytes */100": -1, "items 5-9/10": -1, "bytes -5/10": -1, "bytes 5": -1, "bytes x-9/10": -1, "bytes 99999999999999999999-1/2": -1,
	} {
		got, ok := contentRangeStart(in)
		if !ok {
			got = -1
		}
		if got != want {
			t.Errorf("contentRangeStart(%q) = %d, want %d", in, got, want)
		}
	}
}

// The finding: a stream with in-band metadata that also had a length was resumed by byte range; the resumed bytes
// carry no metadata (it is not asked for), and the reader went on cutting "metadata" out of the audio.
func TestAStreamWithInBandMetadataIsNeverResumed(t *testing.T) {
	h := newHarness(t)
	stream := fakeMP3(4000)
	withMeta := icyBody(stream, 800, "Bill Evans - Peace Piece")
	cut := 800*10 + 40 + 5 // well past the first metadata block
	h.media.mux.HandleFunc("/radio", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Accept-Ranges", "bytes")
		if r.Header.Get("Range") == "" {
			w.Header().Set("icy-metaint", "800")
			w.Header().Set("Content-Length", fmt.Sprint(len(withMeta)))
			w.Write(withMeta[:cut])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(stream)) // the range, without metadata
	})
	h.avt("SetAVTransportURI", "CurrentURI", h.media.URL+"/radio", "CurrentURIMetaData", "")
	h.play()
	h.begins(1)
	h.waitState("STOPPED")
	if reqs := h.media.requests("/radio"); len(reqs) != 1 {
		t.Fatalf("%d requests: the stream was asked for again by byte range: %+v", len(reqs), reqs)
	}
	w := h.sink.tracks()
	if want := pcm(0, 4000); len(w) != 1 || len(w[0].data) == 0 || !bytes.Equal(w[0].data, want[:len(w[0].data)]) {
		t.Fatalf("the hub got %d bytes that are not the stream's audio", len(w[0].data))
	}
}

// U-c. The finding: anything behind an ID3v2 tag longer than the first 512 bytes looked at was called MP3 at once;
// a tagged FLAC file was then refused by the decoder (which reads past the tag) and did not play at all.
func TestFLACBehindAnID3TagPlays(t *testing.T) {
	for name, size := range map[string]int{"a 600-byte tag": 600, "a 300 kB tag": 300 << 10} {
		for _, label := range []string{"audio/flac", "audio/mpeg", "application/octet-stream"} {
			t.Run(name+" as "+label, func(t *testing.T) {
				h := newHarness(t)
				body := append(id3Tag(size), fakeMedia(magicFLAC, 8000, 400)...)
				h.avt("SetAVTransportURI", "CurrentURI", h.media.file("/a", label, body), "CurrentURIMetaData", "")
				h.play()
				h.begins(1)
				h.waitState("STOPPED")
				if got := h.dec.codecs(); len(got) != 1 || got[0] != "flac" {
					t.Fatalf("decoded as %q, want flac", got)
				}
				if w := h.sink.tracks(); len(w) != 1 || !bytes.Equal(w[0].data, pcm(0, 400)) {
					t.Fatalf("the hub did not get the track's audio")
				}
			})
		}
	}
}

// A tag is looked past as far as the decoder looks (4 MiB), and what it hides is never assumed.
func TestBehindATagNothingIsAssumed(t *testing.T) {
	for name, tc := range map[string]struct {
		body []byte
		want string
	}{
		"MP3 behind a 300 kB tag":            {append(id3Tag(300<<10), mpegFrames(8)...), "mp3"},
		"ADTS behind a 300 kB tag":           {append(id3Tag(300<<10), adtsFrames(8)...), "aac"},
		"noise behind a 600-byte tag":        {append(id3Tag(600), noise(100<<10)...), ""},
		"a tag that never ends":              {id3Tag(1 << 20)[:8192], ""},
		"a tag longer than is looked past":   {append(id3Tag(5<<20), mpegFrames(8)...), ""},
		"a WAV file behind a tag (not real)": {append(id3Tag(600), []byte(magicWAV+"fmt ")...), ""},
	} {
		codec, raw, rest, err := identify(bytes.NewReader(tc.body), "audio/mpeg", "audio/mpeg")
		if tc.want == "" {
			if !errors.Is(err, errIllegalMIME) {
				t.Errorf("%s: identify = %q, %v; want a refusal", name, codec, err)
			}
			continue
		}
		if err != nil || codec != tc.want || raw.Rate != 0 {
			t.Errorf("%s: identify = %q, %+v, %v; want %q", name, codec, raw, err, tc.want)
			continue
		}
		var all bytes.Buffer
		if all.ReadFrom(rest); !bytes.Equal(all.Bytes(), tc.body) {
			t.Errorf("%s: what is handed on is %d bytes, want the track from its first byte (%d)", name, all.Len(), len(tc.body))
		}
	}
}

// U-d. The finding: with the service full and every address holding one subscription, the newcomer cost whoever
// had subscribed first its only one: the control point that has been there longest.
func TestAFullServiceDoesNotDropTheControlPointThatIsThere(t *testing.T) {
	ev := newEventSink(t)
	e := newEventer("", testOptions(), func(string, ...any) {}, func() []kv { return []kv{{name: "A", value: "1"}} })
	defer e.close()
	real := e.subscribe([]string{ev.URL + "/"}, 1800, "192.0.2.200", true)
	ev.wait(t, "A", "1")
	dead := []string{"http://127.0.0.1:1/"}
	for i := 1; i < maxSubscriptions; i++ {
		if e.subscribe(dead, 1800, fmt.Sprintf("192.0.2.%d", i), true) == "" {
			t.Fatalf("subscription %d refused", i)
		}
	}
	// Their first events fail: nobody listens.
	eventually(t, "the dead subscribers' first events to fail", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		n := 0
		for _, s := range e.subs {
			if s.failing {
				n++
			}
		}
		return n == maxSubscriptions-1
	})
	if e.subscribe(dead, 1800, "192.0.2.250", true) == "" {
		t.Fatal("a newcomer was refused")
	}
	if !e.renew(real, 1800) {
		t.Fatal("the one control point whose events arrive lost its subscription to a newcomer")
	}
}

// … and when nothing tells the living from the dead, the one that has gone longest without renewing goes.
func TestAFullServiceDropsTheLeastRecentlyRenewed(t *testing.T) {
	e := newEventer("", testOptions(), func(string, ...any) {}, func() []kv { return nil })
	defer e.close()
	dead := []string{"http://127.0.0.1:1/"}
	var sids []string
	for i := 0; i < maxSubscriptions; i++ {
		sids = append(sids, e.subscribe(dead, 1800, fmt.Sprintf("192.0.2.%d", i+1), false))
		time.Sleep(time.Millisecond)
	}
	if !e.renew(sids[0], 1800) { // the first to subscribe is a control point that renews
		t.Fatal("renewal refused")
	}
	e.subscribe(dead, 1800, "192.0.2.250", false)
	if !e.renew(sids[0], 1800) {
		t.Fatal("the oldest subscription was dropped although it had just been renewed")
	}
	if e.renew(sids[1], 1800) {
		t.Fatal("the subscription longest without a renewal is still held")
	}
}

// Among addresses that hold several, the oldest subscription of them all goes first, whoever holds the most.
func TestAFullServiceDropsTheOldestOfThoseHoldingSeveral(t *testing.T) {
	e := newEventer("", testOptions(), func(string, ...any) {}, func() []kv { return nil })
	defer e.close()
	dead := []string{"http://127.0.0.1:1/"}
	single := e.subscribe(dead, 1800, "192.0.2.200", false) // the oldest of all, its address's only one
	a := e.subscribe(dead, 1800, "192.0.2.1", false)        // the oldest of an address holding two
	e.subscribe(dead, 1800, "192.0.2.1", false)
	var b string
	for i := 0; i < 3; i++ { // an address holding three, all newer
		if sid := e.subscribe(dead, 1800, "192.0.2.2", false); i == 0 {
			b = sid
		}
	}
	for i := 6; i < maxSubscriptions; i++ {
		e.subscribe(dead, 1800, fmt.Sprintf("192.0.2.%d", 10+i), false)
	}
	e.subscribe(dead, 1800, "192.0.2.250", false)
	if !e.renew(single, 1800) || !e.renew(b, 1800) {
		t.Fatal("a subscription other than the oldest of the addresses holding several was dropped")
	}
	if e.renew(a, 1800) {
		t.Fatal("the oldest subscription of an address holding several is still held")
	}
}

// The finding: an announcement that failed after the first was tried again only at the next round, ten minutes
// on, on sockets that may have gone deaf. Serve now ends as it does when the first fails, and the caller opens
// new sockets after its backoff.
func TestALaterAnnouncementThatCannotBeSentEndsServeAsBlocked(t *testing.T) {
	listen, send, group := udp(t), udp(t), udp(t)
	s := testSSDP()
	s.opt.announceEvery = 20 * time.Millisecond
	var rounds []error
	s.report = func(err error) { rounds = append(rounds, err) }
	done := make(chan error, 1)
	go func() { done <- s.serve(context.Background(), listen, send, group.LocalAddr().(*net.UDPAddr)) }()
	for i := 0; i < 6; i++ {
		readPacket(t, group)
	}
	send.Close() // the network went away
	select {
	case err := <-done:
		if !errors.Is(err, errBlocked) {
			t.Fatalf("serve returned %v, want errBlocked", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve went on with a socket that cannot send")
	}
	if n := len(rounds); n < 2 || rounds[0] != nil || rounds[n-1] == nil {
		t.Fatalf("the rounds reported: %v", rounds)
	}
}
