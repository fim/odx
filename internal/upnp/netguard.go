package upnp

import (
	"net"
	"net/http"
	"syscall"

	"github.com/fim/odx/internal/streamer"
)

// Every address the renderer connects to is one a network peer chose: a track's URL, a redirect's target, an event
// callback. Such connections are dialled under streamer.GuardDial, which refuses this machine itself and whatever
// is not a host on the network, so that nobody on the LAN can make the gateway talk to its own API or to services
// that listen only locally.
//
// One exception, because control points run on the gateway's Mac too (Roon's Core, a desktop controller serving
// its own files): a request that came from this machine may name this machine. It could have made the connection
// itself.

// ownAddress reports whether ip is this machine: loopback, or an address of one of its interfaces.
func ownAddress(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// remoteIP is the address a request came from; nil when it cannot be read.
func remoteIP(r *http.Request) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return nil
	}
	return net.ParseIP(host)
}

// guardDialLocal is the net.Dialer Control for connections on behalf of a request from this machine: what
// streamer.GuardDial allows, and this machine's own addresses. Nothing else it refuses (the unspecified address,
// link-local, multicast) becomes reachable.
func guardDialLocal(network, address string, c syscall.RawConn) error {
	if host, _, err := net.SplitHostPort(address); err == nil && ownAddress(net.ParseIP(host)) {
		return nil
	}
	return streamer.GuardDial(network, address, c)
}

// dialControl is the Control to dial with for a request that came from this machine (local) or from elsewhere.
func dialControl(local bool) func(network, address string, c syscall.RawConn) error {
	if local {
		return guardDialLocal
	}
	return streamer.GuardDial
}
