package raop

import (
	"net"
	"time"
)

// Whom the mDNS responder answers. Its socket is bound to every address of the machine (port 5353 has to be shared
// with the system's responder), so a question can arrive from anywhere that routes here, and a legacy question (from
// a port other than 5353) is answered by unicast to wherever it says it came from: 300 bytes for 40. mDNS is one
// link's business, so only the link is answered, and one source only so often.

const (
	unicastBurst   = 3    // unicast answers one source gets at once …
	unicastPerSec  = 1.0  // … and per second after that
	unicastSources = 1024 // sources remembered; more than a /24 has
	linkRefresh    = 30 * time.Second
)

// linkOf returns the test for a question's source being on the link of the interface that has address ip: in one of
// that interface's IPv4 subnets, or an address of this machine (a program here asks from whichever it likes). The
// interfaces are read again every linkRefresh, so an address that changes is followed. Not safe for concurrent use.
func linkOf(ip net.IP) func(src net.IP) bool {
	var nets []*net.IPNet
	var own []net.IP
	var read time.Time
	return func(src net.IP) bool {
		src = src.To4()
		if src == nil || src.IsUnspecified() || src.IsMulticast() {
			return false
		}
		if now := time.Now(); read.IsZero() || now.Sub(read) > linkRefresh {
			nets, own, read = readLink(ip), ownAddrs(), now
		}
		for _, o := range own {
			if o.Equal(src) {
				return true
			}
		}
		for _, n := range nets {
			if n.Contains(src) {
				return true
			}
		}
		return false
	}
}

// readLink is the IPv4 subnets of the interface that has address ip; none when no interface has it.
func readLink(ip net.IP) (nets []*net.IPNet) {
	ifaces, _ := net.Interfaces()
	for _, in := range ifaces {
		addrs, _ := in.Addrs()
		var v4 []*net.IPNet
		has := false
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
				v4 = append(v4, &net.IPNet{IP: n.IP.Mask(n.Mask), Mask: n.Mask})
				has = has || n.IP.Equal(ip)
			}
		}
		if has {
			nets = append(nets, v4...)
		}
	}
	return nets
}

func ownAddrs() (own []net.IP) {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
			own = append(own, n.IP)
		}
	}
	return own
}

// unicastLimiter is a token bucket per source address. Not safe for concurrent use.
type unicastLimiter struct {
	sources map[[4]byte]*unicastBucket
	swept   time.Time // when the sources were last gone through for ones to forget
}

type unicastBucket struct {
	tokens float64
	at     time.Time
}

// allow reports whether src may be sent one more unicast answer now, and counts it.
func (l *unicastLimiter) allow(src net.IP, now time.Time) bool {
	ip4 := src.To4()
	if ip4 == nil {
		return false
	}
	key := [4]byte(ip4)
	b := l.sources[key]
	if b == nil {
		if len(l.sources) >= unicastSources {
			if !l.swept.IsZero() && now.Sub(l.swept) < time.Second {
				return false // full a moment ago: not gone through again for every packet of a flood
			}
			l.swept = now
			for k, o := range l.sources { // those whose bucket has filled again are as good as new
				if now.Sub(o.at).Seconds()*unicastPerSec >= unicastBurst {
					delete(l.sources, k)
				}
			}
			if len(l.sources) >= unicastSources {
				return false // every one of them asked within the last seconds: that is a flood, not a link
			}
		}
		if l.sources == nil {
			l.sources = map[[4]byte]*unicastBucket{}
		}
		b = &unicastBucket{tokens: unicastBurst, at: now}
		l.sources[key] = b
	}
	if el := now.Sub(b.at).Seconds(); el > 0 {
		b.tokens, b.at = min(unicastBurst, b.tokens+el*unicastPerSec), now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}
