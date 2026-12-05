package netx

import (
	"context"
	"net"
	"testing"
)

func TestLocalAddrForLoopback(t *testing.T) {
	ip, err := LocalAddrFor(context.Background(), "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if !ip.IsLoopback() {
		t.Fatalf("got %v, want a loopback address", ip)
	}
}

func TestSubnetMatchPicksTheInterfaceOnThePeersNetwork(t *testing.T) {
	cidr := func(s string) net.Addr {
		ip, n, err := net.ParseCIDR(s)
		if err != nil {
			t.Fatal(err)
		}
		n.IP = ip
		return n
	}
	addrs := []net.Addr{cidr("10.8.0.2/24"), cidr("fe80::1/64"), cidr("192.0.2.170/24"), cidr("127.0.0.1/8")}
	got := onSubnet(addrs, net.ParseIP("192.0.2.197"))
	if got == nil || got.String() != "192.0.2.170" {
		t.Fatalf("got %v", got)
	}
	if got := onSubnet(addrs, net.ParseIP("172.16.1.1")); got != nil {
		t.Fatalf("matched %v for a peer on no local network", got)
	}
}

func TestLocalAddrForAnUnresolvableNameFails(t *testing.T) {
	if _, err := LocalAddrFor(context.Background(), "no-such-host.invalid"); err == nil {
		t.Fatal("no error")
	}
}
