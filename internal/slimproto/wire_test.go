package slimproto

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

func TestSTATOnTheWire(t *testing.T) {
	got := stat{
		Event: "STMt", StreamBufSize: 0x00200000, StreamBufFull: 0x00012345, BytesReceived: 0x0000000198765432,
		Jiffies: 0x0A0B0C0D, OutBufSize: 0x00800000, OutBufFull: 0x00054321, ElapsedMs: 123456, ServerStamp: 0xCAFEBABE,
	}.encode()
	want := []byte{
		'S', 'T', 'A', 'T', 0, 0, 0, 53, // opcode, length
		'S', 'T', 'M', 't', // event
		0, 0, 0, // crlf count, MAS initialised, MAS mode
		0x00, 0x20, 0x00, 0x00, // stream buffer size
		0x00, 0x01, 0x23, 0x45, // stream buffer fullness
		0x00, 0x00, 0x00, 0x01, 0x98, 0x76, 0x54, 0x32, // bytes received
		0xff, 0xff, // signal strength: wired
		0x0A, 0x0B, 0x0C, 0x0D, // jiffies
		0x00, 0x80, 0x00, 0x00, // output buffer size
		0x00, 0x05, 0x43, 0x21, // output buffer fullness
		0x00, 0x00, 0x00, 123, // elapsed seconds
		0, 0, // voltage
		0x00, 0x01, 0xE2, 0x40, // elapsed milliseconds
		0xCA, 0xFE, 0xBA, 0xBE, // server timestamp
		0, 0, // error code
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("STAT\n got %x\nwant %x", got, want)
	}
}

func TestParseStrm(t *testing.T) {
	p := []byte{'s', '3', 'p', '2', '9', '2', '1', 20, 0, 0, '0', 0x40, 5, 0}
	p = append(p, 0, 1, 0, 0, 0x23, 0x28, 192, 168, 1, 9)
	p = append(p, "GET / HTTP/1.0\r\n\r\n"...)
	s, err := parseStrm(p)
	if err != nil {
		t.Fatal(err)
	}
	if s.Cmd != 's' || s.Autostart != '3' || s.Format != 'p' || s.SampleSize != '2' || s.SampleRate != '9' ||
		s.Channels != '2' || s.Endian != '1' || s.Threshold != 20 || s.Flags != 0x40 || s.ReplayGain != 0x10000 ||
		s.Port != 9000 || s.IP != [4]byte{192, 168, 1, 9} || string(s.Header) != "GET / HTTP/1.0\r\n\r\n" {
		t.Fatalf("%+v", s)
	}
	if f, be, ok := s.pcm(); !ok || be || f.Rate != 96000 || f.Bits != 24 || f.Channels != 2 {
		t.Fatalf("pcm() = %+v big-endian %v ok %v", f, be, ok)
	}
	if _, err := parseStrm(p[:10]); err == nil {
		t.Fatal("a short strm frame parsed")
	}
}

func TestReadServerFrame(t *testing.T) {
	r := bytes.NewReader([]byte{0, 6, 'v', 'e', 'r', 's', '9', '0', 0, 4, 'x', 'x', 'x', 'x', 0, 2, 'a', 'b'})
	op, p, err := readServerFrame(r)
	if err != nil || op != "vers" || string(p) != "90" {
		t.Fatalf("%q %q %v", op, p, err)
	}
	if op, p, err = readServerFrame(r); err != nil || op != "xxxx" || len(p) != 0 {
		t.Fatalf("%q %q %v", op, p, err)
	}
	if _, _, err = readServerFrame(r); err == nil {
		t.Fatal("a frame shorter than its opcode parsed")
	}
}

func TestParseDiscovery(t *testing.T) {
	tlv, ok := parseDiscovery([]byte("ENAME\x03LMSJSON\x049000VERS\x059.0.0"))
	if !ok || tlv["NAME"] != "LMS" || tlv["JSON"] != "9000" || tlv["VERS"] != "9.0.0" {
		t.Fatalf("%v %v", tlv, ok)
	}
	if tlv, ok = parseDiscovery([]byte("E")); !ok || len(tlv) != 0 {
		t.Fatal("a bare E is a server answering")
	}
	if tlv, ok = parseDiscovery([]byte("ENAME\x09LM")); !ok || len(tlv) != 0 {
		t.Fatalf("a truncated TLV: %v %v, want the answer accepted and the TLV dropped", tlv, ok)
	}
	if _, ok = parseDiscovery([]byte("eIPAD\x00")); ok {
		t.Fatal("another player's request taken for a server")
	}
	if _, ok = parseDiscovery(nil); ok {
		t.Fatal("an empty packet taken for a server")
	}
}

func TestICYReader(t *testing.T) {
	meta := "StreamTitle='A - B';" + strings.Repeat("\x00", 12) // 32 bytes: length byte 2
	in := "abcd" + "\x02" + meta + "efgh" + "\x00" + "ij"
	var got []string
	r := &icyReader{r: strings.NewReader(in), interval: 4, left: 4, onMeta: func(b []byte) { got = append(got, string(b)) }}
	out, err := io.ReadAll(r)
	if err != nil || string(out) != "abcdefghij" {
		t.Fatalf("%q %v", out, err)
	}
	if len(got) != 1 || got[0] != meta {
		t.Fatalf("metadata blocks %q", got)
	}
}

func TestStreamBuf(t *testing.T) {
	b := newStreamBuf(8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.Write([]byte("0123456789abcdef")) // twice the capacity: blocks until read
		b.CloseWrite(nil)
	}()
	got, err := io.ReadAll(b)
	<-done
	if err != nil || string(got) != "0123456789abcdef" {
		t.Fatalf("%q %v", got, err)
	}
	b = newStreamBuf(8)
	go b.Abort()
	if _, err := b.Read(make([]byte, 4)); err == nil {
		t.Fatal("a read from an aborted buffer returned no error")
	}
	if _, err := b.Write([]byte("x")); err == nil {
		t.Fatal("a write to an aborted buffer returned no error")
	}
}

func TestPCMConversion(t *testing.T) {
	for _, tc := range []struct {
		name     string
		size, ch int
		be       bool
		in, want []byte
	}{
		{"24-bit little-endian stereo", 3, 2, false, []byte{1, 2, 3, 4, 5, 6}, []byte{0, 1, 2, 3, 0, 4, 5, 6}},
		{"24-bit big-endian stereo", 3, 2, true, []byte{3, 2, 1, 6, 5, 4}, []byte{0, 1, 2, 3, 0, 4, 5, 6}},
		{"32-bit big-endian mono", 4, 1, true, []byte{4, 3, 2, 1}, []byte{1, 2, 3, 4, 1, 2, 3, 4}},
		{"a trailing partial frame is dropped", 2, 2, false, []byte{1, 2, 3, 4, 5}, []byte{0, 0, 1, 2, 0, 0, 3, 4}},
	} {
		// One byte at a time: frames must survive any split of the stream.
		got, err := io.ReadAll(newRawPCM(iotestOneByte{bytes.NewReader(tc.in)}, tc.size, tc.ch, tc.be))
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Errorf("%s: %x %v, want %x", tc.name, got, err, tc.want)
		}
	}
	got, _ := io.ReadAll(newMonoDup(bytes.NewReader([]byte{1, 2, 3, 4, 5, 6, 7, 8})))
	if !bytes.Equal(got, []byte{1, 2, 3, 4, 1, 2, 3, 4, 5, 6, 7, 8, 5, 6, 7, 8}) {
		t.Errorf("mono duplicated as %x", got)
	}
}

type iotestOneByte struct{ r io.Reader }

func (o iotestOneByte) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return o.r.Read(p[:1])
}
