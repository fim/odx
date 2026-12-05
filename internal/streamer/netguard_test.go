package streamer

import (
	"net"
	"testing"
)

func TestGuardDialRefusesThisMachineAndWhatIsNotAHost(t *testing.T) {
	for _, a := range []string{"127.0.0.1:7341", "[::1]:80", "0.0.0.0:80", "169.254.10.1:80", "239.255.255.250:1900", "[fe80::1]:80", "nonsense", "example.com:80"} {
		if err := GuardDial("tcp", a, nil); err == nil {
			t.Errorf("%s was allowed", a)
		}
	}
	// This machine's own LAN addresses too: the gateway's API listens on them.
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			if err := GuardDial("tcp", net.JoinHostPort(n.IP.String(), "7341"), nil); err == nil {
				t.Errorf("own address %s was allowed", n.IP)
			}
		}
	}
	if err := GuardDial("tcp", "192.0.2.10:80", nil); err != nil { // TEST-NET-1: some other host
		t.Errorf("another host was refused: %v", err)
	}
}
