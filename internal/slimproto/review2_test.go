package slimproto

import (
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// The finding: "strm" with a server address of its own made the player send the server's GET to any other host on
// the network and hand the first 64 kB of whatever answered back to the server (RESP). A stream now comes from
// the control server's own address or not at all: the refusal is STMn, and nothing is dialled or sent.
func TestAStreamIsFetchedFromTheControlServerOnly(t *testing.T) {
	e := start(t)
	c, _ := e.connect()
	// 192.0.2.0/24 is no host of any network (RFC 5737): had the player dialled it, the answer would be a DSCO
	// ten seconds on, after STMc.
	c.strm('s', strmOpts{port: 80, ip: [4]byte{192, 0, 2, 55}, header: request})
	c.expect("STMf", "STMn")
	for _, f := range c.quiet(300 * time.Millisecond) {
		if f.op == "RESP" || f.op == "DSCO" || (f.op == "STAT" && string(f.payload[:4]) != "STMt") {
			t.Fatalf("after the refusal the player sent %s %q", f.op, f.payload[:min(len(f.payload), 4)])
		}
	}
	if e.sink.count() != 0 || e.srv.fetches.Load() != 0 {
		t.Fatalf("a refused stream opened the hub (%d) or was fetched (%d)", e.sink.count(), e.srv.fetches.Load())
	}

	// The server's own address, spelled out, is the server.
	c.strm('s', strmOpts{port: e.srv.streamPort(), ip: [4]byte{127, 0, 0, 1}, header: request})
	sc := e.srv.nextStream()
	sc.send([]byte("HTTP/1.1 200 OK\r\n\r\n"))
	sc.send(fakeEncoded(44100, 16, 2, pcm(441, 1)))
	c.expect("STMf", "STMc", "STMh", "STMs")
}

func TestARedirectIsDialledUnderTheGuard(t *testing.T) {
	own := ownAddress(t)
	for name, tc := range map[string]struct {
		found string // where the server was found (discovered or configured)
		to    string
		want  bool
	}{
		"a server elsewhere, to another host":             {"192.0.2.10", "192.0.2.77:3483", true},
		"a server elsewhere, to itself":                   {"192.0.2.10", "192.0.2.10:3483", true},
		"a server elsewhere, to loopback":                 {"192.0.2.10", "127.0.0.1:3483", false},
		"a server elsewhere, to this machine":             {"192.0.2.10", net.JoinHostPort(own.String(), "3483"), false},
		"a server elsewhere, to the unspecified address":  {"192.0.2.10", "0.0.0.0:3483", false},
		"a server elsewhere, to a link-local address":     {"192.0.2.10", "169.254.169.254:3483", false},
		"a server elsewhere, to a multicast address":      {"192.0.2.10", "224.0.0.251:3483", false},
		"a server on this machine, to its own address":    {own.String(), net.JoinHostPort(own.String(), "3483"), true},
		"a server on this machine, to loopback":           {own.String(), "127.0.0.1:3483", false},
		"a server on loopback, to loopback":               {"127.0.0.1", "127.0.0.1:3483", true},
		"a server on loopback, to this machine's address": {"127.0.0.1", net.JoinHostPort(own.String(), "3483"), false},
		"a server on loopback, to another host":           {"127.0.0.1", "192.0.2.77:3483", true},
		"a name, which a dialer's Control never sees":     {"192.0.2.10", "localhost:3483", false},
	} {
		if err := redirectGuard(tc.found)("tcp4", tc.to, nil); (err == nil) != tc.want {
			t.Errorf("%s: %v, want allowed %v", name, err, tc.want)
		}
	}
}

// The finding: "serv" was followed with a plain dialer. A server at one address could send the player to another
// address of this machine (the port is the server's own, so the server chooses it), where the player introduced
// itself, and which the stream guard then took for "the server".
func TestAServerCannotSendThePlayerToAnotherAddressOfThisMachine(t *testing.T) {
	own := ownAddress(t)
	e := start(t)
	l, err := net.Listen("tcp4", net.JoinHostPort(own.String(), strconv.Itoa(e.srv.port())))
	if err != nil {
		t.Skipf("cannot listen on %s: %v", l, err)
	}
	defer l.Close()
	var reached atomic.Bool
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			reached.Store(true)
			conn.Close()
		}
	}()
	c, _ := e.connect()
	c.send("serv", own)
	// The redirect is not followed: the player finds its server again.
	e.connect()
	if reached.Load() {
		t.Fatalf("the player followed a redirect from 127.0.0.1 to %s, an address of this machine that is not the server's", own)
	}
}

func TestAStreamAddressIsTheServersOrRefused(t *testing.T) {
	guard := streamGuard("192.0.2.10")
	for addr, want := range map[string]bool{
		"192.0.2.10:9000": true,
		"192.0.2.10:80":   true, // whatever port it serves streams on
		"192.0.2.11:9000": false,
		"127.0.0.1:9000":  false,
		"localhost:9000":  false,
		"[::1]:9000":      false,
	} {
		if err := guard("tcp4", addr, nil); (err == nil) != want {
			t.Errorf("%s: %v, want allowed %v", addr, err, want)
		}
	}
	if err := streamGuard("not an address")("tcp4", "192.0.2.10:9000", nil); err == nil {
		t.Error("a server that is no address: its streams are allowed")
	}
}
