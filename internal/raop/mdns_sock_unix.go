//go:build darwin || linux || freebsd || netbsd || openbsd

package raop

import (
	"context"
	"fmt"
	"net"
	"syscall"
)

// openMDNS opens the multicast socket of an mDNS responder on the interface that has address local: bound to port
// (5353) shared with whatever else answers mDNS on this machine (macOS's own responder does), a member of
// 224.0.0.251 on that interface only, and sending there.
func openMDNS(local net.IP, port int) (*net.UDPConn, error) {
	ip4 := local.To4()
	if ip4 == nil {
		return nil, fmt.Errorf("mDNS: %v is not an IPv4 address", local)
	}
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		err := c.Control(func(fd uintptr) {
			if serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); serr == nil {
				serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEPORT, 1)
			}
		})
		if err != nil {
			return err
		}
		return serr
	}}
	pc, err := lc.ListenPacket(context.Background(), "udp4", fmt.Sprintf("0.0.0.0:%d", port))
	if err != nil {
		return nil, fmt.Errorf("mDNS: %w", err)
	}
	conn := pc.(*net.UDPConn)
	raw, err := conn.SyscallConn()
	if err == nil {
		var serr error
		err = raw.Control(func(fd uintptr) {
			mreq := &syscall.IPMreq{}
			copy(mreq.Multiaddr[:], mdnsGroup.To4())
			copy(mreq.Interface[:], ip4)
			serr = syscall.SetsockoptIPMreq(int(fd), syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, mreq)
		})
		if err == nil {
			err = serr
		}
	}
	if err == nil {
		err = setMulticastInterface(conn, ip4)
	}
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("mDNS: joining 224.0.0.251 on %v: %w", local, err)
	}
	return conn, nil
}

// setMulticastInterface makes conn send its multicast packets out of the interface that has address local, with
// the time to live of 255 mDNS requires.
func setMulticastInterface(conn *net.UDPConn, local net.IP) error {
	ip4 := local.To4()
	if ip4 == nil {
		return fmt.Errorf("%v is not an IPv4 address", local)
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	err = raw.Control(func(fd uintptr) {
		var a [4]byte
		copy(a[:], ip4)
		if serr = syscall.SetsockoptInet4Addr(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, a); serr == nil {
			serr = syscall.SetsockoptByte(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_TTL, 255)
		}
	})
	if err != nil {
		return err
	}
	return serr
}
