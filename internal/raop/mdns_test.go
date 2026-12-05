package raop

import (
	"bytes"
	"context"
	"math/rand"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

func testService() *mdnsService {
	return &mdnsService{
		instance: "0211223344AB@odx",
		service:  dnsName{"_raop", "_tcp"},
		host:     "odx-3344ab",
		ip:       [4]byte{192, 168, 0, 170},
		port:     5000,
		txt:      []string{"txtvers=1", "ch=2", "cn=0,1"},
	}
}

var raopPTR = dnsName{"_raop", "_tcp", "local"}

func TestDNSQueryWireFormat(t *testing.T) {
	q := &dnsMsg{questions: []dnsQuestion{{name: raopPTR, typ: typePTR}}}
	want := []byte{
		0, 0, 0, 0, // id, flags
		0, 1, 0, 0, 0, 0, 0, 0, // one question
		5, '_', 'r', 'a', 'o', 'p', 4, '_', 't', 'c', 'p', 5, 'l', 'o', 'c', 'a', 'l', 0,
		0, 12, 0, 1, // PTR IN
	}
	if got := q.pack(); !bytes.Equal(got, want) {
		t.Fatalf("packed\n%v\nwant\n%v", got, want)
	}
	back, err := parseDNS(want)
	if err != nil || len(back.questions) != 1 || !back.questions[0].name.equal(raopPTR) || back.questions[0].typ != typePTR || back.response {
		t.Fatalf("parsed %+v %v", back, err)
	}
}

func TestDNSRecordsRoundTripWithCompression(t *testing.T) {
	svc := testService()
	m := svc.announcement(false)
	raw := m.pack()
	if n := bytes.Count(raw, []byte("\x05local")); n != 1 {
		t.Errorf("\"local\" is written %d times: names are not compressed", n)
	}
	if raw[2]&0x84 != 0x84 {
		t.Errorf("flags %#x: not an authoritative response", raw[2])
	}
	back, err := parseDNS(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !back.response || len(back.answers) != len(m.answers) {
		t.Fatalf("parsed %d answers, want %d", len(back.answers), len(m.answers))
	}
	inst := dnsName{"0211223344AB@odx", "_raop", "_tcp", "local"}
	host := dnsName{"odx-3344ab", "local"}
	seen := map[uint16]bool{}
	for _, r := range back.answers {
		switch {
		case r.typ == typePTR && r.name.equal(raopPTR):
			seen[typePTR] = true
			if !r.ptr.equal(inst) || r.flush || r.ttl != 4500 {
				t.Errorf("PTR %+v", r)
			}
		case r.typ == typePTR:
			if !r.name.equal(dnsName{"_services", "_dns-sd", "_udp", "local"}) || !r.ptr.equal(raopPTR) {
				t.Errorf("enumeration PTR %+v", r)
			}
			seen[0] = true
		case r.typ == typeSRV:
			seen[typeSRV] = true
			if !r.name.equal(inst) || !r.srvTarget.equal(host) || r.srvPort != 5000 || !r.flush || r.ttl != 120 {
				t.Errorf("SRV %+v", r)
			}
		case r.typ == typeTXT:
			seen[typeTXT] = true
			if !r.name.equal(inst) || !slices.Equal(r.txt, svc.txt) || !r.flush {
				t.Errorf("TXT %+v", r)
			}
		case r.typ == typeA:
			seen[typeA] = true
			if !r.name.equal(host) || r.a != svc.ip || !r.flush || r.ttl != 120 {
				t.Errorf("A %+v", r)
			}
		}
	}
	for _, typ := range []uint16{0, typePTR, typeSRV, typeTXT, typeA} {
		if !seen[typ] {
			t.Errorf("record type %d missing from the announcement", typ)
		}
	}
	// goodbye: the same records with no time to live
	for _, r := range svc.announcement(true).answers {
		if r.ttl != 0 {
			t.Errorf("goodbye record %v has ttl %d", r.name, r.ttl)
		}
	}
}

func types(rs []dnsRecord) []uint16 {
	var out []uint16
	for _, r := range rs {
		out = append(out, r.typ)
	}
	slices.Sort(out)
	return out
}

func TestMDNSAnswers(t *testing.T) {
	svc := testService()
	inst := dnsName{"0211223344ab@ODX", "_RAOP", "_tcp", "LOCAL"} // names compare without case
	ask := func(name dnsName, typ uint16) *dnsMsg {
		return svc.answer(&dnsMsg{questions: []dnsQuestion{{name: name, typ: typ}}}, false)
	}

	r := ask(raopPTR, typePTR)
	if r == nil || !r.response || r.id != 0 || len(r.questions) != 0 {
		t.Fatalf("browse: %+v", r)
	}
	if !slices.Equal(types(r.answers), []uint16{typePTR}) || !slices.Equal(types(r.extra), []uint16{typeA, typeTXT, typeSRV}) {
		t.Fatalf("browse: answers %v extra %v", types(r.answers), types(r.extra))
	}
	if r := ask(dnsName{"_services", "_dns-sd", "_udp", "local"}, typePTR); r == nil || len(r.answers) != 1 || !r.answers[0].ptr.equal(raopPTR) {
		t.Fatalf("enumeration: %+v", r)
	}
	if r := ask(inst, typeSRV); r == nil || !slices.Equal(types(r.answers), []uint16{typeSRV}) || !slices.Equal(types(r.extra), []uint16{typeA}) {
		t.Fatalf("SRV: %+v", r)
	}
	if r := ask(inst, typeTXT); r == nil || !slices.Equal(types(r.answers), []uint16{typeTXT}) {
		t.Fatalf("TXT: %+v", r)
	}
	if r := ask(inst, typeANY); r == nil || !slices.Equal(types(r.answers), []uint16{typeTXT, typeSRV}) {
		t.Fatalf("ANY: %+v", r)
	}
	if r := ask(dnsName{"odx-3344ab", "local"}, typeA); r == nil || !slices.Equal(types(r.answers), []uint16{typeA}) {
		t.Fatalf("A: %+v", r)
	}
	for _, q := range []dnsQuestion{
		{name: dnsName{"_airplay", "_tcp", "local"}, typ: typePTR},
		{name: dnsName{"other", "_raop", "_tcp", "local"}, typ: typeSRV},
		{name: dnsName{"odx-3344ab", "local"}, typ: 28}, // AAAA: we have none
		{name: raopPTR, typ: typeA},
	} {
		if r := ask(q.name, q.typ); r != nil {
			t.Errorf("%v type %d was answered: %+v", q.name, q.typ, r)
		}
	}
	// a response is never answered
	if r := svc.answer(&dnsMsg{response: true, questions: []dnsQuestion{{name: raopPTR, typ: typePTR}}}, false); r != nil {
		t.Error("answered a response")
	}
	// the asker already knows us: say nothing
	known := &dnsMsg{questions: []dnsQuestion{{name: raopPTR, typ: typePTR}}, answers: []dnsRecord{{name: raopPTR, typ: typePTR, ttl: 4000, ptr: svc.instanceName()}}}
	if r := svc.answer(known, false); r != nil {
		t.Errorf("answered a known answer: %+v", r)
	}
	known.answers[0].ttl = 100 // … but it is about to forget
	if r := svc.answer(known, false); r == nil {
		t.Error("did not refresh an expiring known answer")
	}
}

func TestMDNSLegacyUnicastAnswerEchoesTheQuestion(t *testing.T) {
	svc := testService()
	q := &dnsMsg{id: 0x1234, questions: []dnsQuestion{{name: raopPTR, typ: typePTR}}}
	r := svc.answer(q, true)
	if r == nil || r.id != 0x1234 || len(r.questions) != 1 {
		t.Fatalf("legacy answer %+v", r)
	}
	for _, rec := range append(r.answers, r.extra...) {
		if rec.flush || rec.ttl > 10 {
			t.Errorf("legacy record %v: flush %v ttl %d", rec.name, rec.flush, rec.ttl)
		}
	}
}

func TestParseDNSSurvivesDamage(t *testing.T) {
	good := testService().announcement(false).pack()
	for i := 0; i < len(good); i++ {
		parseDNS(good[:i])
	}
	rng := rand.New(rand.NewSource(3))
	for i := 0; i < 20000; i++ {
		b := append([]byte{}, good...)
		for k := 0; k < 1+rng.Intn(4); k++ {
			b[rng.Intn(len(b))] = byte(rng.Intn(256))
		}
		parseDNS(b)
	}
	// a name that points at itself
	loop := []byte{0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0xc0, 12, 0, 12, 0, 1}
	if _, err := parseDNS(loop); err == nil {
		t.Error("a looping name parsed")
	}
}

func TestInstanceAndHostNames(t *testing.T) {
	mac := [6]byte{0x02, 0x11, 0x22, 0x33, 0x44, 0xab}
	if got := instanceLabel(mac, "odx"); got != "0211223344AB@odx" {
		t.Errorf("instance %q", got)
	}
	long := instanceLabel(mac, strings.Repeat("é", 60))
	if len(long) > 63 || !strings.HasSuffix(long, "é") {
		t.Errorf("long instance %q (%d bytes)", long, len(long))
	}
	if got := hostLabel(mac, "odx (Alex's)"); got != "odx-alex-s-3344ab" {
		t.Errorf("host %q", got)
	}
	if got := hostLabel(mac, "音楽"); got != "airplay-3344ab" {
		t.Errorf("host %q", got)
	}
}

// TestMDNSResponderOverLoopback runs the responder on a plain loopback socket: it announces to where it is told
// (here: this test, standing in for the multicast group), answers a query sent to it, and says goodbye.
func TestMDNSResponderOverLoopback(t *testing.T) {
	group, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer group.Close()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	r := &mdnsResponder{conn: conn, group: group.LocalAddr().(*net.UDPAddr), svc: testService(), announceGap: 10 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.run(ctx) }()

	read := func(c *net.UDPConn) *dnsMsg {
		t.Helper()
		buf := make([]byte, 9000)
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, _, err := c.ReadFromUDP(buf)
		if err != nil {
			t.Fatal(err)
		}
		m, err := parseDNS(buf[:n])
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	for i := 0; i < announceCount; i++ {
		if m := read(group); !m.response || len(m.answers) != 5 || m.answers[0].ttl == 0 {
			t.Fatalf("announcement %d: %+v", i, m)
		}
	}

	client, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.Write([]byte{1, 2, 3}) // noise is ignored
	client.Write((&dnsMsg{id: 77, questions: []dnsQuestion{{name: raopPTR, typ: typePTR}}}).pack())
	if m := read(client); m.id != 77 || len(m.answers) != 1 || !m.answers[0].ptr.equal(testService().instanceName()) {
		t.Fatalf("answer %+v", m)
	}

	cancel()
	if m := read(group); len(m.answers) != 5 || m.answers[0].ttl != 0 {
		t.Fatalf("goodbye: %+v", m)
	}
	if err := <-done; err != nil {
		t.Fatalf("run returned %v", err)
	}
}

// TestMDNSMulticastOnLoopback exercises the real multicast socket on the loopback interface and a port of its own,
// so nothing on the LAN (and no system responder) hears it. Skipped where multicast is not allowed.
func TestMDNSMulticastOnLoopback(t *testing.T) {
	lo := net.IPv4(127, 0, 0, 1)
	probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: lo})
	if err != nil {
		t.Skip("no loopback UDP:", err)
	}
	port := probe.LocalAddr().(*net.UDPAddr).Port
	probe.Close()
	listener, err := openMDNS(lo, port)
	if err != nil {
		t.Skip("multicast is not available here:", err)
	}
	defer listener.Close()
	conn, err := openMDNS(lo, port)
	if err != nil {
		t.Skip("multicast is not available here:", err)
	}
	group := &net.UDPAddr{IP: mdnsGroup, Port: port}
	if _, err := conn.WriteToUDP(testService().announcement(false).pack(), group); err != nil {
		conn.Close()
		t.Skip("multicast send is not allowed here:", err)
	}
	r := &mdnsResponder{conn: conn, group: group, svc: testService(), announceGap: 10 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.run(ctx) }()

	buf := make([]byte, 9000)
	listener.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, _, err := listener.ReadFromUDP(buf)
	if err != nil {
		t.Skip("multicast does not loop back here:", err)
	}
	if m, err := parseDNS(buf[:n]); err != nil || !m.response || len(m.answers) != 5 {
		t.Fatalf("heard %+v %v", m, err)
	}
	// a query to the group from the mDNS port itself is answered to the group
	listener.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	for { // drain the remaining announcements
		if _, _, err := listener.ReadFromUDP(buf); err != nil {
			break
		}
	}
	if _, err := listener.WriteToUDP((&dnsMsg{questions: []dnsQuestion{{name: raopPTR, typ: typePTR}}}).pack(), group); err != nil {
		t.Fatal(err)
	}
	listener.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		n, _, err := listener.ReadFromUDP(buf)
		if err != nil {
			t.Fatal("no answer on the group:", err)
		}
		if m, err := parseDNS(buf[:n]); err == nil && m.response {
			if len(m.answers) != 1 || m.answers[0].typ != typePTR || m.id != 0 {
				t.Fatalf("answer %+v", m)
			}
			break
		}
	}
	cancel()
	<-done
}

func TestMDNSLookupSRV(t *testing.T) {
	// a stand-in for the sender's responder: answers one SRV question
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	name := dnsName{"iTunes_Ctrl_1A2B3C4D5E6F7788", "_dacp", "_tcp", "local"}
	go func() {
		buf := make([]byte, 9000)
		for {
			n, from, err := peer.ReadFromUDP(buf)
			if err != nil {
				return
			}
			q, err := parseDNS(buf[:n])
			if err != nil || len(q.questions) != 1 || !q.questions[0].name.equal(name) || q.questions[0].typ != typeSRV || !q.questions[0].unicast {
				continue
			}
			other := dnsRecord{name: dnsName{"iTunes_Ctrl_FFFF", "_dacp", "_tcp", "local"}, typ: typeSRV, ttl: 120, srvTarget: dnsName{"x", "local"}, srvPort: 1}
			ans := dnsRecord{name: name, typ: typeSRV, ttl: 120, srvTarget: dnsName{"iphone", "local"}, srvPort: 3689}
			peer.WriteToUDP((&dnsMsg{id: q.id, response: true, answers: []dnsRecord{other, ans}}).pack(), from)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	port, err := mdnsLookupSRV(ctx, net.IPv4(127, 0, 0, 1), peer.LocalAddr().(*net.UDPAddr), name)
	if err != nil || port != 3689 {
		t.Fatalf("lookup: %d %v", port, err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel2()
	if _, err := mdnsLookupSRV(ctx2, net.IPv4(127, 0, 0, 1), peer.LocalAddr().(*net.UDPAddr), dnsName{"nobody", "_dacp", "_tcp", "local"}); err == nil {
		t.Fatal("a lookup nobody answers succeeded")
	}
}
