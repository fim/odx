//go:build unix

package upnp

import (
	"context"
	"fmt"
	"net"
	"syscall"
)

// setMulticastInterface makes c send its multicast datagrams out of the interface that has address ip (binding to
// the address does not choose it: the routing table would), with the hop limit UDA 1.0 asks of SSDP, and has the
// host's own listeners hear them (a control point on this machine).
func setMulticastInterface(c *net.UDPConn, ip net.IP) error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	var a [4]byte
	copy(a[:], ip.To4())
	var serr error
	err = raw.Control(func(fd uintptr) {
		if serr = syscall.SetsockoptInet4Addr(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_IF, a); serr != nil {
			return
		}
		if serr = syscall.SetsockoptByte(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_TTL, 4); serr != nil {
			return
		}
		serr = syscall.SetsockoptByte(int(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_LOOP, 1)
	})
	if err != nil {
		return err
	}
	return serr
}

// rejoin leaves and joins group again on the interface that has address ip. On a Mac a membership taken in a new
// process's first moments, before the Local Network permission has been applied to it, is never delivered to (seen
// 2026-11-13: announcements left from the fourth second on, and no search ever arrived); joining again once sending
// works takes effect.
func rejoin(c *net.UDPConn, group, ip net.IP) error {
	raw, err := c.SyscallConn()
	if err != nil {
		return err
	}
	mreq := &syscall.IPMreq{}
	copy(mreq.Multiaddr[:], group.To4())
	copy(mreq.Interface[:], ip.To4())
	var serr error
	err = raw.Control(func(fd uintptr) {
		_ = syscall.SetsockoptIPMreq(int(fd), syscall.IPPROTO_IP, syscall.IP_DROP_MEMBERSHIP, mreq) // not a member: fine
		serr = syscall.SetsockoptIPMreq(int(fd), syscall.IPPROTO_IP, syscall.IP_ADD_MEMBERSHIP, mreq)
	})
	if err != nil {
		return err
	}
	return serr
}

// listenGroup opens the socket that hears searches: bound to the group's port on every address, shared with the
// other SSDP listeners on this machine (Roon binds 1900 too), and joined to the group on the interface that has
// address ip. Built by hand rather than with net.ListenMulticastUDP, which on a Mac heard no search at all here
// (2026-11-13) while a socket made this way, as the AirPlay responder's is, does; it also leaves loopback on, so a
// control point on this machine (Roon's Core runs on the gateway's Mac) is heard.
func listenGroup(group *net.UDPAddr, ip net.IP) (*net.UDPConn, error) {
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
	pc, err := lc.ListenPacket(context.Background(), "udp4", fmt.Sprintf(":%d", group.Port))
	if err != nil {
		return nil, err
	}
	c := pc.(*net.UDPConn)
	if err := rejoin(c, group.IP, ip); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}
