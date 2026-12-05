package upnp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SSDP (UPnP Device Architecture 1.0, section 1): the device announces itself to 239.255.255.250:1900 when it
// starts (ssdp:alive), periodically after, and when it leaves (ssdp:byebye), and answers control points' M-SEARCH
// requests by unicast.

const (
	ssdpMaxAge    = 1800 // seconds an advertisement is valid
	maxSSDPPacket = 4096
	maxMX         = 5 * time.Second
)

type ssdp struct {
	udn      string // "uuid:…"
	location string
	opt      options
	logf     func(string, ...any)
	// allow reports whether a search from this address is answered; nil answers all (tests of the loop alone).
	allow func(net.IP) bool
	// report is told how each round of ssdp:alive went: nil when all of it left. nil logs the failures.
	report func(err error)
}

// subnetFilter is the allow of a device on network n: searches from n, and from this machine (own: a control point
// here, such as Roon's Core on the gateway's Mac). A search from anywhere else reached the port from beyond the
// LAN, and the answer would tell it where the renderer is.
func subnetFilter(n *net.IPNet, own func(net.IP) bool) func(net.IP) bool {
	return func(ip net.IP) bool {
		return ip != nil && (n.Contains(ip) || own(ip))
	}
}

// subnetOf is the network of this machine's interface address ip.
func subnetOf(ip net.IP) (*net.IPNet, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return &net.IPNet{IP: n.IP.Mask(n.Mask), Mask: n.Mask}, nil
		}
	}
	return nil, fmt.Errorf("no interface has the address %s", ip)
}

func newSSDP(udn, location string, opt options, logf func(string, ...any)) *ssdp {
	return &ssdp{udn: udn, location: location, opt: opt, logf: logf}
}

// target is one thing the device is found as: a notification type and its unique service name.
type target struct{ nt, usn string }

// targets are the three advertisements of a root device (the root, its UUID, its type) and one per service.
func (s *ssdp) targets() []target {
	t := []target{{"upnp:rootdevice", s.udn + "::upnp:rootdevice"}, {s.udn, s.udn}, {deviceType, s.udn + "::" + deviceType}}
	for _, def := range []*serviceDef{&avTransportDef, &renderingControlDef, &connectionManagerDef} {
		t = append(t, target{def.urn(), s.udn + "::" + def.urn()})
	}
	return t
}

// respond is the answers to a datagram received on the SSDP port: one per target an M-SEARCH asks for, none for
// anything else. mx is how long the search allows them to be spread over.
func (s *ssdp) respond(msg []byte) (replies [][]byte, mx time.Duration) {
	if len(msg) > maxSSDPPacket {
		return nil, 0
	}
	tp := textproto.NewReader(bufio.NewReader(bytes.NewReader(msg)))
	line, err := tp.ReadLine()
	if err != nil {
		return nil, 0
	}
	if f := strings.Fields(line); len(f) != 3 || f[0] != "M-SEARCH" || f[1] != "*" || !strings.HasPrefix(f[2], "HTTP/1.") {
		return nil, 0
	}
	h, _ := tp.ReadMIMEHeader() // a header cut short still has what came before
	if strings.Trim(strings.TrimSpace(h.Get("Man")), `"`) != "ssdp:discover" {
		return nil, 0
	}
	st := strings.TrimSpace(h.Get("St"))
	if n, err := strconv.Atoi(strings.TrimSpace(h.Get("Mx"))); err == nil && n > 0 {
		mx = min(time.Duration(n)*time.Second, maxMX)
	}
	date := time.Now().UTC().Format(http.TimeFormat)
	for _, t := range s.targets() {
		if st != "ssdp:all" && st != t.nt {
			continue
		}
		replies = append(replies, []byte("HTTP/1.1 200 OK\r\n"+
			"CACHE-CONTROL: max-age="+strconv.Itoa(ssdpMaxAge)+"\r\n"+
			"DATE: "+date+"\r\n"+
			"EXT:\r\n"+
			"LOCATION: "+s.location+"\r\n"+
			"SERVER: "+serverHeader+"\r\n"+
			"ST: "+t.nt+"\r\n"+
			"USN: "+t.usn+"\r\n"+
			"CONTENT-LENGTH: 0\r\n\r\n"))
	}
	return replies, mx
}

// announce is the NOTIFY datagrams for nts, "ssdp:alive" or "ssdp:byebye".
func (s *ssdp) announce(nts string) [][]byte {
	var out [][]byte
	for _, t := range s.targets() {
		var b strings.Builder
		b.WriteString("NOTIFY * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\n")
		if nts == "ssdp:alive" {
			fmt.Fprintf(&b, "CACHE-CONTROL: max-age=%d\r\nLOCATION: %s\r\nSERVER: %s\r\n", ssdpMaxAge, s.location, serverHeader)
		}
		fmt.Fprintf(&b, "NT: %s\r\nNTS: %s\r\nUSN: %s\r\nCONTENT-LENGTH: 0\r\n\r\n", t.nt, nts, t.usn)
		out = append(out, []byte(b.String()))
	}
	return out
}

// errBlocked is serve's error when an announcement could not be sent. For the first, on a Mac, that is a process in
// its first moments, before the Local Network permission has been applied to it ("no route to host"), and sockets
// opened then stay deaf to the group even once sending works (seen 2026-11-13: announcements left from the fourth
// second on, no search ever arrived, and joining the group again did not help; sockets opened later heard the first
// search within seconds). So the caller closes them and opens new ones. A later round that fails (the network went
// away, the permission was taken back) ends serve the same way: carried on, it was tried again only a whole round
// later, ten minutes during which no control point's cached advertisement was refreshed and nothing said whether
// the sockets still heard; the caller's backoff tries again within seconds, on new sockets.
var errBlocked = errors.New("upnp: an announcement could not be sent")

// serve answers searches arriving on listen and announces the device to group through send, until ctx is cancelled;
// it then says goodbye and returns nil. It returns an error when the listening socket fails.
func (s *ssdp) serve(ctx context.Context, listen, send *net.UDPConn, group *net.UDPAddr) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	defer wg.Wait()

	// The sender: announcements, and the answers to searches after their delay.
	var sendMu sync.Mutex
	write := func(msg []byte, to *net.UDPAddr) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		_, err := send.WriteToUDP(msg, to)
		return err
	}
	// Whether announcements leave, and the first search that arrives, are evidence: on a Mac the Local Network
	// permission decides both, silently, and without them "nothing finds it" has none. How each round of
	// ssdp:alive went is reported (the renderer's status and its log follow it, a line per change and not per
	// attempt); the first search heard is logged once.
	var heard sync.Once
	report := s.report
	if report == nil {
		report = func(err error) {
			if err != nil {
				s.logf("upnp: announcing: %v", err)
			}
		}
	}
	announce := func(nts string) error {
		var failed error
		for _, m := range s.announce(nts) {
			if err := write(m, group); err != nil {
				failed = err
			}
		}
		if nts == "ssdp:alive" {
			report(failed)
		} else if failed != nil {
			s.logf("upnp: announcing (%s): %v", nts, failed)
		}
		return failed
	}

	readErr := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, maxSSDPPacket+1)
		pending := make(chan struct{}, 64) // answers waiting out their delay: a flood of searches is dropped, not queued
		for {
			n, from, err := listen.ReadFromUDP(buf)
			if err != nil {
				if ctx.Err() == nil {
					readErr <- err
				}
				return
			}
			if s.allow != nil && !s.allow(from.IP) {
				continue
			}
			replies, mx := s.respond(buf[:n])
			if len(replies) == 0 {
				continue
			}
			heard.Do(func() { s.logf("upnp: first search heard, from %s", from) })
			select {
			case pending <- struct{}{}:
			default:
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-pending }()
				timer := time.NewTimer(s.opt.ssdpDelay(mx))
				defer timer.Stop()
				select {
				case <-ctx.Done():
					return
				case <-timer.C:
				}
				for _, r := range replies {
					if err := write(r, from); err != nil {
						s.logf("upnp: answering %s: %v", from, err)
						return
					}
				}
			}()
		}
	}()
	// Unblock the reader when it is time to stop.
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-ctx.Done()
		listen.SetReadDeadline(time.Now())
	}()

	// The first announcement is also the test of the sockets: see errBlocked.
	if err := announce("ssdp:alive"); err != nil {
		cancel() // the reader is waiting on the socket: wg.Wait (deferred) would never end otherwise
		return fmt.Errorf("%w: %v", errBlocked, err)
	}
	// UDP is unreliable: the first announcement is repeated shortly after.
	repeat := time.NewTimer(min(s.opt.announceEvery, 3*time.Second))
	defer repeat.Stop()
	for {
		select {
		case <-ctx.Done():
			announce("ssdp:byebye")
			return nil
		case err := <-readErr:
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		case <-repeat.C:
			if err := announce("ssdp:alive"); err != nil {
				cancel()
				return fmt.Errorf("%w: %v", errBlocked, err)
			}
			repeat.Reset(s.opt.announceEvery)
		}
	}
}

// openSSDP opens the two sockets discovery uses on the interface that has host's address: one joined to the
// multicast group to hear searches, one bound to host to answer and announce from.
func openSSDP(host string, group *net.UDPAddr) (listen, send *net.UDPConn, err error) {
	ip := net.ParseIP(host).To4()
	if ip == nil {
		return nil, nil, fmt.Errorf("%q is no IPv4 address", host)
	}
	ifi, err := interfaceOf(ip)
	if err != nil {
		return nil, nil, err
	}
	listen, err = listenGroup(group, ip)
	if err != nil {
		return nil, nil, fmt.Errorf("joining %s on %s: %w", group, ifi.Name, err)
	}
	send, err = net.ListenUDP("udp4", &net.UDPAddr{IP: ip})
	if err == nil {
		err = setMulticastInterface(send, ip)
	}
	if err != nil {
		listen.Close()
		if send != nil {
			send.Close()
		}
		return nil, nil, fmt.Errorf("the sending socket on %s: %w", ip, err)
	}
	return listen, send, nil
}

// interfaceOf is the network interface that has address ip.
func interfaceOf(ip net.IP) (*net.Interface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	for i := range ifaces {
		addrs, err := ifaces[i].Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
				return &ifaces[i], nil
			}
		}
	}
	return nil, fmt.Errorf("no interface has the address %s", ip)
}
