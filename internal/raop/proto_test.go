package raop

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"math"
	"net"
	"strings"
	"testing"
)

func TestVolumeMapsTheSlidersDecibelsToALevelNeverAboveUnity(t *testing.T) {
	for _, c := range []struct{ db, want float64 }{
		{-144, 0}, // mute
		{-30, 0},
		{-15, 0.5},
		{-7.5, 0.75},
		{0, 1},
		{6, 1},    // nothing a sender says amplifies
		{1000, 1}, //
		{-31, 0},  // below the scale
		{-1e9, 0}, //
		{-22.5, 0.25},
	} {
		if got := volumeLevel(c.db); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("volumeLevel(%v) = %v, want %v", c.db, got, c.want)
		}
	}
	for _, db := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if got := volumeLevel(db); !(got >= 0 && got <= 1) || (math.IsNaN(db) && got != 0) {
			t.Errorf("volumeLevel(%v) = %v", db, got)
		}
	}
}

func TestParametersAndProgress(t *testing.T) {
	p := parseParameters([]byte("volume: -11.123877\r\nprogress: 1000/45100/441000\r\n"))
	if p["volume"] != "-11.123877" || p["progress"] != "1000/45100/441000" {
		t.Fatalf("parameters %v", p)
	}
	start, cur, end, err := parseProgress(p["progress"])
	if err != nil || start != 1000 || cur != 45100 || end != 441000 {
		t.Fatalf("progress %d %d %d %v", start, cur, end, err)
	}
	for _, bad := range []string{"", "1/2", "a/b/c", "1/2/3/4", "-1/2/3"} {
		if _, _, _, err := parseProgress(bad); err == nil {
			t.Errorf("progress %q accepted", bad)
		}
	}
}

func dmapItem(code, val string) []byte {
	b := append([]byte(code), 0, 0, 0, 0)
	binary.BigEndian.PutUint32(b[4:], uint32(len(val)))
	return append(b, val...)
}

func TestDMAPMetadata(t *testing.T) {
	inner := bytes.Join([][]byte{
		dmapItem("mikd", "\x02"),
		dmapItem("minm", "Blue in Green"),
		dmapItem("asar", "Miles Davis"),
		dmapItem("asal", "Kind of Blue"),
		dmapItem("astn", "\x00\x03"),
	}, nil)
	title, artist, album, ok := parseDMAP(dmapItem("mlit", string(inner)))
	if !ok || title != "Blue in Green" || artist != "Miles Davis" || album != "Kind of Blue" {
		t.Fatalf("got %q %q %q %v", title, artist, album, ok)
	}
	// without the container, and with invalid text
	title, artist, _, ok = parseDMAP(append(dmapItem("minm", "Caf\xc3\xa9"), dmapItem("asar", "bad\xff")...))
	if !ok || title != "Café" || artist != "bad�" {
		t.Fatalf("got %q %q %v", title, artist, ok)
	}
	for _, bad := range [][]byte{nil, []byte("mlit"), []byte("minm\x00\x00\x10\x00x"), dmapItem("mikd", "x")} {
		if _, _, _, ok := parseDMAP(bad); ok {
			t.Errorf("%q gave metadata", bad)
		}
	}
}

func TestArtworkBecomesADataURL(t *testing.T) {
	if got := artDataURL("image/jpeg", []byte{0xff, 0xd8, 0xff}); got != "data:image/jpeg;base64,/9j/" {
		t.Errorf("jpeg: %q", got)
	}
	if got := artDataURL("image/png; x=y", []byte{1}); got != "data:image/png;base64,AQ==" {
		t.Errorf("png: %q", got)
	}
	for _, ct := range []string{"image/none", "text/html", "image/svg+xml"} {
		if got := artDataURL(ct, []byte("x")); got != "" {
			t.Errorf("%s gave %q", ct, got)
		}
	}
	if got := artDataURL("image/jpeg", nil); got != "" {
		t.Errorf("empty artwork gave %q", got)
	}
}

func TestReadRequestAndWriteResponse(t *testing.T) {
	raw := "ANNOUNCE rtsp://192.0.2.5/3413821438 RTSP/1.0\r\nCSeq: 3\r\ncontent-length: 5\r\nX-Apple-Client-Name:  Alex's iPhone \r\n\r\nhelloOPTIONS * RTSP/1.0\r\nCSeq: 4\r\n\r\n"
	br := bufio.NewReader(strings.NewReader(raw))
	r, err := readRequest(br)
	if err != nil {
		t.Fatal(err)
	}
	if r.method != "ANNOUNCE" || r.uri != "rtsp://192.0.2.5/3413821438" || r.get("cseq") != "3" || r.get("X-Apple-Client-Name") != "Alex's iPhone" || string(r.body) != "hello" {
		t.Fatalf("request %+v", r)
	}
	if r, err = readRequest(br); err != nil || r.method != "OPTIONS" || len(r.body) != 0 {
		t.Fatalf("second request %+v %v", r, err)
	}
	for _, bad := range []string{
		"\r\n\r\n",
		"OPTIONS *\r\n\r\n",
		"OPTIONS * RTSP/1.0\r\nno colon\r\n\r\n",
		"OPTIONS * RTSP/1.0\r\nContent-Length: -1\r\n\r\n",
		"OPTIONS * RTSP/1.0\r\nContent-Length: 999999999\r\n\r\n",
		"OPTIONS * RTSP/1.0\r\nContent-Length: 10\r\n\r\nshort",
		"OPTIONS * RTSP/1.0\r\nX: " + strings.Repeat("a", 70000) + "\r\n\r\n",
		"OPTIONS * RTSP/1.0\r\n" + strings.Repeat("A: b\r\n", 500) + "\r\n",
	} {
		if _, err := readRequest(bufio.NewReader(strings.NewReader(bad))); err == nil {
			t.Errorf("%.40q accepted", bad)
		}
	}

	var out bytes.Buffer
	resp := &response{code: 200}
	resp.set("CSeq", "3")
	resp.set("Audio-Latency", "11025")
	resp.body = []byte("volume: 0.0\r\n")
	if err := resp.write(&out); err != nil {
		t.Fatal(err)
	}
	want := "RTSP/1.0 200 OK\r\nCSeq: 3\r\nAudio-Latency: 11025\r\nContent-Length: 13\r\n\r\nvolume: 0.0\r\n"
	if out.String() != want {
		t.Fatalf("response %q, want %q", out.String(), want)
	}
}

func TestAppleResponseIsTheAirPortSignatureOverChallengeAddressAndMAC(t *testing.T) {
	key := airportKey()
	mac := [6]byte{0x02, 0x11, 0x22, 0x33, 0x44, 0x55}
	chal := make([]byte, 16)
	rand.Read(chal)
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding} { // senders drop the padding
		got, err := appleResponse(key, enc.EncodeToString(chal), net.IPv4(192, 168, 0, 170), mac)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(got, "=") {
			t.Errorf("response is padded: %q", got)
		}
		sig, err := base64.RawStdEncoding.DecodeString(got)
		if err != nil {
			t.Fatal(err)
		}
		msg := append(append(append([]byte{}, chal...), 192, 168, 0, 170), mac[:]...)
		msg = append(msg, make([]byte, 32-len(msg))...)
		if err := rsa.VerifyPKCS1v15(&key.PublicKey, 0, msg, sig); err != nil {
			t.Errorf("signature does not verify: %v", err)
		}
	}
	if _, err := appleResponse(key, "!!!", net.IPv4(1, 2, 3, 4), mac); err == nil {
		t.Error("a malformed challenge was signed")
	}
	if _, err := appleResponse(key, base64.StdEncoding.EncodeToString(make([]byte, 17)), net.IPv4(1, 2, 3, 4), mac); err == nil {
		t.Error("an oversized challenge was signed")
	}
}

// testSDP is what an iOS sender announces; key and iv as the sender would send them (nil key: unencrypted).
func testSDP(t testing.TB, aesKey, aesIV []byte) string {
	t.Helper()
	sdp := "v=0\r\no=iTunes 3413821438 0 IN IP4 127.0.0.1\r\ns=iTunes\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\n" +
		"m=audio 0 RTP/AVP 96\r\na=rtpmap:96 AppleLossless\r\na=fmtp:96 352 0 16 40 10 14 2 255 0 0 44100\r\n"
	if aesKey != nil {
		enc, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, &airportKey().PublicKey, aesKey, nil)
		if err != nil {
			t.Fatal(err)
		}
		sdp += fmt.Sprintf("a=rsaaeskey:%s\r\na=aesiv:%s\r\n", base64.RawStdEncoding.EncodeToString(enc), base64.RawStdEncoding.EncodeToString(aesIV))
	}
	return sdp
}

func TestAnnounceParsesTheSDP(t *testing.T) {
	aesKey, aesIV := bytes.Repeat([]byte{7}, 16), bytes.Repeat([]byte{9}, 16)
	a, err := parseAnnounce([]byte(testSDP(t, aesKey, aesIV)), airportKey())
	if err != nil {
		t.Fatal(err)
	}
	if a.codec != "alac" || a.alac != raopALAC || a.frameLen != 352 || !bytes.Equal(a.aesKey, aesKey) || !bytes.Equal(a.aesIV, aesIV) {
		t.Fatalf("announce %+v", a)
	}
	if a.format.Rate != 44100 || a.format.Channels != 2 || a.format.Bits != 16 {
		t.Fatalf("format %+v", a.format)
	}

	a, err = parseAnnounce([]byte(testSDP(t, nil, nil)), airportKey())
	if err != nil || a.aesKey != nil {
		t.Fatalf("unencrypted: %+v %v", a, err)
	}

	a, err = parseAnnounce([]byte("v=0\nm=audio 0 RTP/AVP 96\na=rtpmap:96 L16/44100/2\n"), airportKey())
	if err != nil || a.codec != "pcm" || a.frameLen != 352 || a.format.Rate != 44100 {
		t.Fatalf("pcm: %+v %v", a, err)
	}

	for name, sdp := range map[string]string{
		"no audio":          "v=0\r\n",
		"aac":               "m=audio 0 RTP/AVP 96\r\na=rtpmap:96 mpeg4-generic/44100/2\r\n",
		"short fmtp":        "a=rtpmap:96 AppleLossless\r\na=fmtp:96 352 0 16\r\n",
		"fmtp not a number": "a=rtpmap:96 AppleLossless\r\na=fmtp:96 352 0 16 40 10 14 2 255 0 0 x\r\n",
		"32-bit":            "a=rtpmap:96 AppleLossless\r\na=fmtp:96 352 0 32 40 10 14 2 255 0 0 44100\r\n",
		"huge frames":       "a=rtpmap:96 AppleLossless\r\na=fmtp:96 99999 0 16 40 10 14 2 255 0 0 44100\r\n",
		"bad rate":          "a=rtpmap:96 AppleLossless\r\na=fmtp:96 352 0 16 40 10 14 2 255 0 0 1\r\n",
		"key not base64":    "a=rtpmap:96 AppleLossless\r\na=fmtp:96 352 0 16 40 10 14 2 255 0 0 44100\r\na=rsaaeskey:!!\r\na=aesiv:AAAAAAAAAAAAAAAAAAAAAA\r\n",
		"key not ours":      "a=rtpmap:96 AppleLossless\r\na=fmtp:96 352 0 16 40 10 14 2 255 0 0 44100\r\na=rsaaeskey:" + base64.StdEncoding.EncodeToString(make([]byte, 256)) + "\r\na=aesiv:AAAAAAAAAAAAAAAAAAAAAA\r\n",
		"key without iv":    strings.Replace(testSDP(t, aesKey, aesIV), "a=aesiv:", "a=x:", 1),
		"fairplay":          "a=rtpmap:96 AppleLossless\r\na=fmtp:96 352 0 16 40 10 14 2 255 0 0 44100\r\na=fpaeskey:AAAA\r\na=aesiv:AAAAAAAAAAAAAAAAAAAAAA\r\n",
	} {
		if _, err := parseAnnounce([]byte(sdp), airportKey()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
