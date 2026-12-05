//go:build unix

package netx_test

import (
	"context"
	"net"
	"testing"

	"github.com/fim/odx/internal/netx"
)

// Two sockets that share their port bind the same one, as the gateway's mDNS and SSDP listeners do beside the
// system's own (loopback only: nothing leaves this machine).
func TestSharedPortBindsTwice(t *testing.T) {
	lc := net.ListenConfig{Control: netx.SharePort}
	a, err := lc.ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := lc.ListenPacket(context.Background(), "udp4", a.LocalAddr().String())
	if err != nil {
		t.Fatalf("the second socket on %v: %v", a.LocalAddr(), err)
	}
	b.Close()
	// Without it the port is taken.
	if c, err := net.ListenPacket("udp4", a.LocalAddr().String()); err == nil {
		c.Close()
		t.Fatal("a socket that does not share bound the port too: the test proves nothing")
	}
}
