package slimproto

import (
	"context"
	"errors"
	"net"
	"strconv"
	"time"
)

const slimPort = 3483

// server is a SlimProto server (a Roon Core with Squeezebox support on, or Lyrion Music Server).
type server struct {
	host     string // an IP address
	port     int    // SlimProto's TCP port
	jsonPort int    // the JSON-RPC (web) port a Lyrion server gave, 0 when unknown
	name     string
}

func (s server) addr() string { return net.JoinHostPort(s.host, strconv.Itoa(s.port)) }

// The discovery request: 'e' and the tags wanted (each with a zero length). A server that knows the tags answers
// with their values; one that only knows a player is asking answers with a bare 'E'. Both forms are sent, the bare
// one because it is what squeezelite, the player Roon is known to work with, sends.
var discoveryRequests = [][]byte{[]byte("e"), []byte("eIPAD\x00NAME\x00JSON\x00VERS\x00")}

// discover broadcasts until a server answers or ctx ends.
func (p *Player) discover(ctx context.Context) (server, error) {
	for {
		if s, ok := p.probe(ctx, p.discoveryTargets(), p.opt.discoverWait); ok {
			return s, nil
		}
		if err := ctx.Err(); err != nil {
			return server{}, err
		}
	}
}

// fixed resolves a configured server ("host" or "host:port") and asks it, as discovery would, for its JSON port.
func (p *Player) fixed(ctx context.Context, addr string) (server, error) {
	host, port := addr, strconv.Itoa(slimPort)
	if h, pt, err := net.SplitHostPort(addr); err == nil {
		host, port = h, pt
	}
	ua, err := net.ResolveUDPAddr("udp4", net.JoinHostPort(host, port))
	if err != nil {
		return server{}, err
	}
	if s, ok := p.probe(ctx, []*net.UDPAddr{ua}, min(p.opt.discoverWait, 500*time.Millisecond)); ok {
		return s, nil
	}
	if err := ctx.Err(); err != nil {
		return server{}, err
	}
	return server{host: ua.IP.String(), port: ua.Port}, nil // it need not answer discovery to be connected to
}

// discoveryTargets are the configured addresses, or the limited broadcast and the directed broadcast of the
// network the gateway serves (macOS sends the limited one out of the default route's interface only).
func (p *Player) discoveryTargets() []*net.UDPAddr {
	var out []*net.UDPAddr
	for _, a := range p.opt.discover {
		if ua, err := net.ResolveUDPAddr("udp4", a); err == nil {
			out = append(out, ua)
		}
	}
	if len(p.opt.discover) > 0 {
		return out
	}
	out = append(out, &net.UDPAddr{IP: net.IPv4bcast, Port: slimPort})
	if bc := directedBroadcast(net.ParseIP(p.cfg.Host)); bc != nil {
		out = append(out, &net.UDPAddr{IP: bc, Port: slimPort})
	}
	return out
}

// directedBroadcast is the broadcast address of the interface that holds host, nil when there is none.
func directedBroadcast(host net.IP) net.IP {
	h := host.To4()
	if h == nil || h.IsLoopback() {
		return nil
	}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || !n.IP.Equal(h) || len(n.Mask) != net.IPv4len {
			continue
		}
		bc := make(net.IP, net.IPv4len)
		for i := range bc {
			bc[i] = h[i] | ^n.Mask[i]
		}
		return bc
	}
	return nil
}

// probe sends the discovery requests to targets and waits up to wait for a server's answer. The server is at the
// answer's source address and port (it answers from its SlimProto port).
func (p *Player) probe(ctx context.Context, targets []*net.UDPAddr, wait time.Duration) (server, bool) {
	local := &net.UDPAddr{}
	if ip := net.ParseIP(p.cfg.Host).To4(); ip != nil && !ip.IsUnspecified() {
		local.IP = ip
	}
	c, err := net.ListenUDP("udp4", local)
	if err != nil {
		if c, err = net.ListenUDP("udp4", nil); err != nil {
			p.logf("discovery: %v", err)
			sleep(ctx, wait)
			return server{}, false
		}
	}
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	sent := false
	for _, t := range targets {
		for _, req := range discoveryRequests {
			if _, err := c.WriteToUDP(req, t); err == nil {
				sent = true
			}
		}
	}
	if !sent {
		sleep(ctx, wait)
		return server{}, false
	}
	var found server
	have := false
	c.SetReadDeadline(time.Now().Add(wait))
	buf := make([]byte, 1500)
	for {
		n, from, err := c.ReadFromUDP(buf)
		if err != nil {
			var ne net.Error
			if !have && ctx.Err() == nil && !(errors.As(err, &ne) && ne.Timeout()) {
				sleep(ctx, wait) // a socket error, not silence: do not spin
			}
			return found, have
		}
		tlv, ok := parseDiscovery(buf[:n])
		if !ok || (have && from.IP.String() != found.host) {
			continue
		}
		if !have { // the first server to answer is the one; its fuller answer may be a moment behind
			found = server{host: from.IP.String(), port: from.Port}
			have = true
			c.SetReadDeadline(time.Now().Add(min(wait, 150*time.Millisecond)))
		}
		if v := tlv["NAME"]; v != "" {
			found.name = v
		}
		if port, err := strconv.Atoi(tlv["JSON"]); err == nil && port > 0 && port < 65536 {
			found.jsonPort = port
			return found, true
		}
	}
}

// sleep waits for d or until ctx ends.
func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
