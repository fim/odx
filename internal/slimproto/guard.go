package slimproto

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"

	"github.com/fim/odx/internal/streamer"
)

// What a server may make the player do is bounded here. A server is whatever answered the discovery broadcast, so
// any host on the LAN can be one. With "strm s" it names an address and a port and supplies the bytes the player
// sends there; with "serv" it names an address for the player to connect and introduce itself to, on the server's
// own port. Unbounded, those are ways to make the gateway write to any service, its own included, and (the
// stream's response head goes back to the server as RESP) to read from it.

// streamGuard is the Control of the dialer that fetches a stream for the server at host (an IP address, the one
// its control connection was made to). A stream comes from that address and from no other: Roon and Lyrion serve
// their streams themselves, and a server that names a third host is asking the player to fetch for it. startTrack
// refuses such a stream before anything is dialled; this is the same rule where the connection is made.
func streamGuard(host string) func(network, address string, c syscall.RawConn) error {
	server := net.ParseIP(host)
	return func(network, address string, c syscall.RawConn) error {
		if h, _, err := net.SplitHostPort(address); err == nil && server != nil {
			if ip := net.ParseIP(h); ip != nil && ip.Equal(server) {
				return nil
			}
		}
		return fmt.Errorf("slimproto: refusing to fetch a stream from %s: streams come from the server, %s", address, host)
	}
}

// redirectGuard is the Control of the dialer that follows a "serv" from a server that was found (by discovery, or
// as configured) at the address found. A redirect leads to another host on the network (streamer.GuardDial: not
// loopback, not link-local, no address of this machine) or back to the very address the server was found at, and
// that is the one way it leads to this machine: a Roon Core on the gateway's own Mac may send the player to
// itself, at the address it was found on. No server, there or elsewhere, sends it to any other address of this
// machine.
func redirectGuard(found string) func(network, address string, c syscall.RawConn) error {
	server := net.ParseIP(found)
	return func(network, address string, c syscall.RawConn) error {
		if h, _, err := net.SplitHostPort(address); err == nil && server != nil {
			if ip := net.ParseIP(h); ip != nil && ip.Equal(server) {
				return nil
			}
		}
		return streamer.GuardDial(network, address, c)
	}
}

const maxRequest = 8 << 10

// validRequest reports why b is not what the player may send to fetch a stream: the head of one HTTP/1.x GET
// request and nothing else. Lines end in CRLF, the head ends with an empty line and nothing follows it (no body, no
// second request), and it holds no NUL or other control character.
func validRequest(b []byte) error {
	switch {
	case len(b) > maxRequest:
		return fmt.Errorf("it is %d bytes long", len(b))
	case !bytes.HasPrefix(b, []byte("GET ")):
		return errors.New("it is not a GET")
	case !bytes.HasSuffix(b, []byte("\r\n\r\n")):
		return errors.New("it does not end with an empty line")
	case bytes.Index(b, []byte("\r\n\r\n")) != len(b)-4:
		return errors.New("something follows its first empty line")
	}
	for _, c := range b {
		if (c < 0x20 && c != '\r' && c != '\n' && c != '\t') || c == 0x7f {
			return fmt.Errorf("it holds the control character %#02x", c)
		}
	}
	lines := strings.Split(string(b[:len(b)-4]), "\r\n")
	for _, l := range lines {
		if strings.ContainsAny(l, "\r\n") {
			return errors.New("a line of it does not end in CRLF")
		}
	}
	first := strings.Split(lines[0], " ")
	if len(first) != 3 || !strings.HasPrefix(first[1], "/") || strings.Contains(first[1], "\t") ||
		(first[2] != "HTTP/1.0" && first[2] != "HTTP/1.1") {
		return fmt.Errorf("its request line is %q", lines[0])
	}
	for _, l := range lines[1:] {
		name, _, ok := strings.Cut(l, ":")
		if !ok || name == "" || strings.Trim(name, tokenChars) != "" {
			return fmt.Errorf("its header line %q is malformed", l)
		}
	}
	return nil
}

// tokenChars are the characters of an HTTP header's name (RFC 9110's token).
const tokenChars = "!#$%&'*+-.^_`|~0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
