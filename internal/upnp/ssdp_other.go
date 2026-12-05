//go:build !unix

package upnp

import "net"

// setMulticastInterface leaves the choice of interface to the routing table where the socket options are not
// available through the standard library (the gateway runs on macOS and Linux; this keeps other builds compiling).
func setMulticastInterface(*net.UDPConn, net.IP) error { return nil }

// rejoin does nothing where the socket option is not available through the standard library.
func rejoin(*net.UDPConn, net.IP, net.IP) error { return nil }

// listenGroup uses the standard library's multicast listener where the socket options are not available.
func listenGroup(group *net.UDPAddr, ip net.IP) (*net.UDPConn, error) {
	ifi, err := interfaceOf(ip)
	if err != nil {
		return nil, err
	}
	return net.ListenMulticastUDP("udp4", ifi, group)
}
