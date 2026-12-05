package raop

import (
	"context"
	"net"
	"testing"
	"time"
)

// loopbackResponder runs a responder on 127.0.0.1 and returns a client socket connected to it. Multicast answers go
// to a socket nobody reads.
func loopbackResponder(t *testing.T, change func(*mdnsResponder)) *net.UDPConn {
	t.Helper()
	lo := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}
	group, err := net.ListenUDP("udp4", lo)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.ListenUDP("udp4", lo)
	if err != nil {
		t.Fatal(err)
	}
	r := &mdnsResponder{conn: conn, group: group.LocalAddr().(*net.UDPAddr), svc: testService(), announceGap: time.Millisecond}
	if change != nil {
		change(r)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.run(ctx) }()
	client, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		<-done
		client.Close()
		group.Close()
	})
	return client
}

// answers counts the datagrams that reach c within d.
func answers(c *net.UDPConn, d time.Duration) int {
	buf := make([]byte, 9000)
	c.SetReadDeadline(time.Now().Add(d))
	n := 0
	for {
		if _, err := c.Read(buf); err != nil {
			return n
		}
		n++
	}
}

var ptrQuery = (&dnsMsg{id: 9, questions: []dnsQuestion{{name: raopPTR, typ: typePTR}}}).pack()

// The socket is bound to every address of the machine (port 5353 has to be shared), so a question can come from
// anywhere that can route to it. mDNS is a link's own business: a source that is not on the advertised interface's
// subnet, nor this machine, gets nothing, by unicast or otherwise.
func TestMDNSAnswersOnlyTheLink(t *testing.T) {
	client := loopbackResponder(t, func(r *mdnsResponder) { r.onLink = func(net.IP) bool { return false } })
	client.Write(ptrQuery)
	if n := answers(client, 300*time.Millisecond); n != 0 {
		t.Fatalf("a source off the link got %d answers", n)
	}
	// And the default, on the loopback interface: this machine asks and is answered.
	client = loopbackResponder(t, nil)
	client.Write(ptrQuery)
	if n := answers(client, 300*time.Millisecond); n != 1 {
		t.Fatalf("this machine got %d answers, want 1", n)
	}
}

func TestMDNSLinkIsTheInterfacesSubnetAndThisMachine(t *testing.T) {
	onLink := linkOf(net.IPv4(127, 0, 0, 1))
	for ip, want := range map[string]bool{
		"127.0.0.1":   true,
		"127.44.5.6":  true,  // the loopback interface's /8
		"8.8.8.8":     false, // routed
		"203.0.113.9": false,
		"224.0.0.251": false,
		"0.0.0.0":     false,
	} {
		if got := onLink(net.ParseIP(ip)); got != want {
			t.Errorf("onLink(%s) = %v, want %v", ip, got, want)
		}
	}
	// Every address of this machine, whatever interface it is on: a program here asks from any of them.
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !onLink(n.IP) {
			t.Errorf("this machine's own %v is not on the link", n.IP)
		}
	}
	// An address no interface has: nobody but this machine is on its link.
	orphan := linkOf(net.IPv4(203, 0, 113, 77))
	if orphan(net.IPv4(203, 0, 113, 78)) || !orphan(net.IPv4(127, 0, 0, 1)) {
		t.Error("the link of an address no interface has is not just this machine")
	}
}

// A unicast answer is 300 bytes for a 40-byte question, sent wherever the question says it came from: one source
// gets a few at once and then one a second.
func TestMDNSUnicastAnswersAreRateLimited(t *testing.T) {
	client := loopbackResponder(t, nil)
	for range 200 {
		client.Write(ptrQuery)
	}
	if n := answers(client, 400*time.Millisecond); n < 1 || n > unicastBurst {
		t.Fatalf("200 questions at once got %d answers, want 1 … %d", n, unicastBurst)
	}
	time.Sleep(700 * time.Millisecond) // 1.1 s since the burst
	client.Write(ptrQuery)
	if n := answers(client, 300*time.Millisecond); n != 1 {
		t.Fatalf("a question a second later got %d answers, want 1", n)
	}
}

func TestMDNSUnicastLimiter(t *testing.T) {
	var l unicastLimiter
	a, b := net.IPv4(192, 168, 0, 5), net.IPv4(192, 168, 0, 6)
	for i := range unicastBurst {
		if !l.allow(a, t0) {
			t.Fatalf("answer %d of the burst refused", i+1)
		}
	}
	if l.allow(a, t0) || l.allow(a, t0.Add(900*time.Millisecond)) {
		t.Fatal("answered beyond the burst within a second")
	}
	if !l.allow(b, t0) {
		t.Fatal("one source's questions used up another's answers")
	}
	if !l.allow(a, t0.Add(1900*time.Millisecond)) || l.allow(a, t0.Add(1950*time.Millisecond)) {
		t.Fatal("not one answer a second after the burst")
	}
	if !l.allow(a, t0.Add(time.Hour)) {
		t.Fatal("refused after an hour's silence")
	}
	// Sources come and go (and can be made up): what is remembered of them is bounded.
	for i := range 100000 {
		l.allow(net.IPv4(10, byte(i>>16), byte(i>>8), byte(i)), t0.Add(2*time.Hour))
	}
	if len(l.sources) > unicastSources {
		t.Fatalf("the limiter remembers %d sources", len(l.sources))
	}
	if l.allow(net.IPv4(10, 200, 0, 1), t0.Add(2*time.Hour)) {
		t.Fatal("with its memory full of sources that all just asked, it answered one more")
	}
}
