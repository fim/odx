package upnp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

const testUDN = "uuid:00000000-0000-4000-8000-000000000001"

func testSSDP() *ssdp {
	return newSSDP(testUDN, "http://127.0.0.1:49494/upnp/device.xml", testOptions(), func(string, ...any) {})
}

func search(st string, extra ...string) []byte {
	return []byte("M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMAN: \"ssdp:discover\"\r\nMX: 2\r\nST: " + st + "\r\n" + strings.Join(extra, "") + "\r\n")
}

// parseResponse reads an SSDP search response.
func parseResponse(t *testing.T, b []byte) http.Header {
	t.Helper()
	resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(b)), nil)
	if err != nil {
		t.Fatalf("%v: %q", err, b)
	}
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	return resp.Header
}

// parseNotify reads an SSDP NOTIFY.
func parseNotify(t *testing.T, b []byte) http.Header {
	t.Helper()
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(b)))
	if err != nil {
		t.Fatalf("%v: %q", err, b)
	}
	if req.Method != "NOTIFY" || req.RequestURI != "*" || req.Host != "239.255.255.250:1900" {
		t.Fatalf("%s %s Host %s", req.Method, req.RequestURI, req.Host)
	}
	return req.Header
}

func TestSearchResponses(t *testing.T) {
	s := testSSDP()
	const dev = "urn:schemas-upnp-org:device:MediaRenderer:1"
	const avt = "urn:schemas-upnp-org:service:AVTransport:1"
	for st, want := range map[string][]string{
		"ssdp:all":        {"upnp:rootdevice", testUDN, dev, avt, "urn:schemas-upnp-org:service:RenderingControl:1", "urn:schemas-upnp-org:service:ConnectionManager:1"},
		"upnp:rootdevice": {"upnp:rootdevice"},
		testUDN:           {testUDN},
		dev:               {dev},
		avt:               {avt},
		"urn:schemas-upnp-org:device:MediaServer:1":   nil,
		"urn:schemas-upnp-org:device:MediaRenderer:2": nil, // a later version than this device is
		"urn:schemas-upnp-org:service:AVTransport:3":  nil,
		"uuid:someone-else":                           nil,
		"":                                            nil,
	} {
		replies, mx := s.respond(search(st))
		if len(replies) != len(want) {
			t.Errorf("ST %q: %d replies, want %d", st, len(replies), len(want))
			continue
		}
		if len(want) > 0 && mx != 2*time.Second {
			t.Errorf("ST %q: MX %v", st, mx)
		}
		for i, r := range replies {
			h := parseResponse(t, r)
			usn := testUDN
			if want[i] != testUDN {
				usn += "::" + want[i]
			}
			if h.Get("ST") != want[i] || h.Get("USN") != usn {
				t.Errorf("ST %q reply %d: ST %q USN %q", st, i, h.Get("ST"), h.Get("USN"))
			}
			if h.Get("LOCATION") != "http://127.0.0.1:49494/upnp/device.xml" || h.Get("CACHE-CONTROL") != "max-age=1800" ||
				!strings.Contains(h.Get("SERVER"), "UPnP/1.0") || h.Get("DATE") == "" {
				t.Errorf("ST %q: headers %v", st, h)
			}
			if _, ok := h["Ext"]; !ok {
				t.Errorf("ST %q: no EXT header", st)
			}
		}
	}
}

func TestSearchesThatGetNoAnswer(t *testing.T) {
	s := testSSDP()
	for name, msg := range map[string][]byte{
		"no MAN":              []byte("M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nMX: 1\r\nST: ssdp:all\r\n\r\n"),
		"another MAN":         []byte("M-SEARCH * HTTP/1.1\r\nMAN: \"ssdp:other\"\r\nMX: 1\r\nST: ssdp:all\r\n\r\n"),
		"another's NOTIFY":    []byte("NOTIFY * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nNT: upnp:rootdevice\r\nNTS: ssdp:alive\r\n\r\n"),
		"another's response":  []byte("HTTP/1.1 200 OK\r\nST: upnp:rootdevice\r\n\r\n"),
		"a search of a path":  []byte("M-SEARCH /x HTTP/1.1\r\nMAN: \"ssdp:discover\"\r\nMX: 1\r\nST: ssdp:all\r\n\r\n"),
		"noise":               {0, 1, 2, 3, 255},
		"nothing":             nil,
		"a line and no more":  []byte("M-SEARCH * HTTP/1.1"),
		"a very long request": append(search("ssdp:all"), bytes.Repeat([]byte("x"), 70000)...),
	} {
		if replies, _ := s.respond(msg); len(replies) != 0 {
			t.Errorf("%s: %d replies", name, len(replies))
		}
	}
	// Header names in any case, a MAN without quotes, bare LF line ends and no MX (a unicast search) are answered.
	if replies, mx := s.respond([]byte("M-SEARCH * HTTP/1.1\nhost: 239.255.255.250:1900\nman: ssdp:discover\nst: upnp:rootdevice\n\n")); len(replies) != 1 || mx != 0 {
		t.Errorf("a sloppy search: %d replies, MX %v", len(replies), mx)
	}
	if _, mx := s.respond(search("upnp:rootdevice", "MX: 120\r\n")); mx != 2*time.Second {
		t.Errorf("the first MX counts: %v", mx)
	}
	if _, mx := s.respond([]byte("M-SEARCH * HTTP/1.1\r\nMAN: \"ssdp:discover\"\r\nMX: 120\r\nST: upnp:rootdevice\r\n\r\n")); mx != 5*time.Second {
		t.Errorf("a long MX is cut to 5 s: %v", mx)
	}
}

func TestAnnouncements(t *testing.T) {
	s := testSSDP()
	alive := s.announce("ssdp:alive")
	if len(alive) != 6 {
		t.Fatalf("%d announcements, want one per root device, UUID, device type and service", len(alive))
	}
	seen := map[string]bool{}
	for _, m := range alive {
		h := parseNotify(t, m)
		seen[h.Get("NT")] = true
		if h.Get("NTS") != "ssdp:alive" || !strings.HasPrefix(h.Get("USN"), testUDN) || h.Get("LOCATION") == "" ||
			h.Get("CACHE-CONTROL") != "max-age=1800" || h.Get("SERVER") == "" {
			t.Errorf("alive: %v", h)
		}
	}
	if !seen["upnp:rootdevice"] || !seen[testUDN] || !seen["urn:schemas-upnp-org:service:AVTransport:1"] {
		t.Fatalf("announced: %v", seen)
	}
	for _, m := range s.announce("ssdp:byebye") {
		h := parseNotify(t, m)
		if h.Get("NTS") != "ssdp:byebye" || h.Get("NT") == "" || h.Get("USN") == "" || h.Get("LOCATION") != "" {
			t.Errorf("byebye: %v", h)
		}
	}
}

// udp is a loopback UDP socket for a test.
func udp(t *testing.T) *net.UDPConn {
	t.Helper()
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Skipf("no loopback UDP here: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func readPacket(t *testing.T, c *net.UDPConn) []byte {
	t.Helper()
	buf := make([]byte, 2048)
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, _, err := c.ReadFromUDP(buf)
	if err != nil {
		t.Fatal(err)
	}
	return buf[:n]
}

// The server's loop over plain loopback sockets: one stands in for the multicast group, so this runs anywhere.
func TestSSDPServesSearchesAnnouncesAndSaysGoodbye(t *testing.T) {
	listen, send, group, cp := udp(t), udp(t), udp(t), udp(t)
	s := testSSDP()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.serve(ctx, listen, send, group.LocalAddr().(*net.UDPAddr)) }()

	for i := 0; i < 6; i++ {
		if h := parseNotify(t, readPacket(t, group)); h.Get("NTS") != "ssdp:alive" {
			t.Fatalf("announcement %d: %v", i, h)
		}
	}
	if _, err := cp.WriteToUDP(search("urn:schemas-upnp-org:device:MediaRenderer:1"), listen.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
	h := parseResponse(t, readPacket(t, cp))
	if h.Get("ST") != "urn:schemas-upnp-org:device:MediaRenderer:1" || h.Get("LOCATION") != "http://127.0.0.1:49494/upnp/device.xml" {
		t.Fatalf("response: %v", h)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serve returned %v", err)
	}
	byes := 0
	for byes < 6 {
		if h := parseNotify(t, readPacket(t, group)); h.Get("NTS") == "ssdp:byebye" {
			byes++
		}
	}
}

// On a Mac a new process's first datagrams to the LAN are refused until the Local Network permission is applied, and
// sockets opened then stay deaf to searches (seen live 2026-11-13). So a first announcement that cannot be sent ends
// serve with errBlocked, for the caller to open new sockets, rather than serving on with these.
func TestAFirstAnnouncementThatCannotBeSentEndsServeAsBlocked(t *testing.T) {
	listen, send, group := udp(t), udp(t), udp(t)
	send.Close() // every write fails, as "no route to host" does
	err := testSSDP().serve(context.Background(), listen, send, group.LocalAddr().(*net.UDPAddr))
	if !errors.Is(err, errBlocked) {
		t.Fatalf("serve returned %v, want errBlocked", err)
	}
}

// The real sockets, on the loopback interface and a port of the test's own so that nothing reaches or answers the
// LAN. Skipped where the sandbox forbids multicast.
func TestSSDPOverMulticastOnLoopback(t *testing.T) {
	probe := udp(t)
	group := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: probe.LocalAddr().(*net.UDPAddr).Port}
	probe.Close()
	listen, send, err := openSSDP("127.0.0.1", group)
	if err != nil {
		t.Skipf("multicast on loopback is not available here: %v", err)
	}
	defer listen.Close()
	defer send.Close()
	s := testSSDP()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.serve(ctx, listen, send, group) }()

	out := udp(t) // a control point
	if err := setMulticastInterface(out, net.IPv4(127, 0, 0, 1)); err != nil {
		t.Skipf("cannot send multicast on loopback: %v", err)
	}
	// Search until answered: the first packets may leave before the membership is in place.
	answered := make(chan http.Header, 1)
	go func() {
		buf := make([]byte, 2048)
		for {
			n, _, err := out.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(buf[:n])), nil); err == nil {
				answered <- resp.Header
				return
			}
		}
	}()
	deadline := time.After(3 * time.Second)
	for {
		if _, err := out.WriteToUDP(search("upnp:rootdevice"), group); err != nil {
			t.Skipf("cannot send multicast on loopback: %v", err)
		}
		select {
		case h := <-answered:
			if h.Get("ST") != "upnp:rootdevice" || h.Get("USN") != testUDN+"::upnp:rootdevice" {
				t.Fatalf("response: %v", h)
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("serve returned %v", err)
			}
			return
		case <-deadline:
			t.Skip("no answer to a multicast search on loopback: multicast does not loop here")
		case <-time.After(100 * time.Millisecond):
		}
	}
}
