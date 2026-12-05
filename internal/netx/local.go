package netx

import (
	"context"
	"fmt"
	"net"
)

// LocalAddrFor is this machine's IPv4 address that host (a name or an address) can reach us on: the address of the
// interface whose subnet holds host's address, or else the source address the routing table picks for it. The
// streamer fetches the files the gateway serves, so the URLs handed to it must name an address on its side of the
// network, not loopback or a VPN's.
func LocalAddrFor(ctx context.Context, host string) (net.IP, error) {
	peer := net.ParseIP(host)
	if peer == nil {
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
		if err != nil {
			return nil, fmt.Errorf("resolve %s: %w", host, err)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("resolve %s: no IPv4 address", host)
		}
		peer = ips[0]
	}
	if peer.IsLoopback() {
		return peer, nil
	}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		if ip := onSubnet(addrs, peer); ip != nil {
			return ip, nil
		}
	}
	// A UDP "connection" sends nothing: it only asks the kernel which source address it would route from.
	c, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: peer, Port: 9})
	if err != nil {
		return nil, fmt.Errorf("no route to %s: %w", peer, err)
	}
	defer c.Close()
	return c.LocalAddr().(*net.UDPAddr).IP, nil
}

// onSubnet is the IPv4 address among addrs whose network holds peer, or nil.
func onSubnet(addrs []net.Addr, peer net.IP) net.IP {
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.To4() == nil || n.IP.IsLoopback() {
			continue
		}
		if n.Contains(peer) {
			return n.IP.To4()
		}
	}
	return nil
}
