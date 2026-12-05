//go:build !(darwin || linux || freebsd || netbsd || openbsd)

package raop

import (
	"errors"
	"net"
)

var errNoMulticast = errors.New("mDNS: multicast sockets are not implemented on this system")

func openMDNS(net.IP, int) (*net.UDPConn, error) { return nil, errNoMulticast }

func setMulticastInterface(*net.UDPConn, net.IP) error { return errNoMulticast }
