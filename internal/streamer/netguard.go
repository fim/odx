package streamer

import (
	"fmt"
	"net"
	"syscall"
)

// GuardDial is a net.Dialer Control for fetches whose address a network peer chose (a UPnP control point's track
// URL, a SlimProto server's stream address, a controller's artwork URL, a GENA callback): it refuses loopback,
// unspecified, link-local and multicast addresses and every address of this machine, so a peer on the LAN cannot
// make the gateway talk to itself or to services that only listen locally. It sees the address after resolution
// and on every redirect's connection, which a check of the URL's host would not.
func GuardDial(network, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("streamer: refusing %q: %w", address, err)
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("streamer: refusing %q: not an address", address)
	}
	if !Reachable(ip) {
		return fmt.Errorf("streamer: refusing to connect to %s: it is this machine or not a host on the network", ip)
	}
	return nil
}

// Reachable reports whether ip is a host on the network other than this machine.
func Reachable(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return false
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false // cannot tell what is ours: refuse
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return false
		}
	}
	return true
}
