//go:build unix

package netx

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// SharePort is a net.ListenConfig Control that lets a UDP socket bind a port other listeners on this machine hold
// too (mDNS's 5353 beside the system's responder, SSDP's 1900 beside another control point): SO_REUSEADDR and
// SO_REUSEPORT, both, since which of the two another listener set is not ours to know. The constants are
// golang.org/x/sys/unix's: package syscall has no SO_REUSEPORT on Linux, and its value differs between Linux
// architectures.
func SharePort(_, _ string, c syscall.RawConn) error {
	var serr error
	err := c.Control(func(fd uintptr) {
		if serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); serr == nil {
			serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
		}
	})
	if err != nil {
		return err
	}
	return serr
}
