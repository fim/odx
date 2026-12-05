// Package raop is the gateway as an AirPlay 1 (RAOP) audio receiver: iPhones, Macs and Roon's AirPlay zones play
// to it as they would to an AirPort Express. It advertises _raop._tcp over mDNS, speaks the RTSP dialect RAOP uses,
// receives the RTP audio (AES-128-CBC, ALAC, 44.1 kHz 16-bit stereo), and plays it through a streamer.Sink.
//
// The protocol was never published by Apple; this is written from the public descriptions of it (the "Unofficial
// AirPlay Protocol Specification" and the behaviour of shairport and shairport-sync). AirPlay 2 is not spoken.
// docs/STREAMER.md has what is and is not verified against real senders.
package raop

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fim/odx/internal/streamer"
)

// What one receiver on a home network needs, and no more: every connection is a goroutine, buffers and, mid-request,
// up to maxArtBody of memory, and the port is open to the LAN without a login.
const (
	maxConns        = 8 // RTSP connections in all …
	maxConnsPerAddr = 2 // … and from one address: a sender, and the same sender back before its old one was seen dead
	idleTimeout     = 60 * time.Second
	// streamIdleTimeout is shairport-sync's default for a session nothing is heard of: long enough for a sender
	// that pauses without keeping in touch.
	streamIdleTimeout = 120 * time.Second
	requestTimeout    = 10 * time.Second
)

// senderLatency is how far ahead of the moment it is to be heard a RAOP sender sends audio when it has not said
// (its sync packets say): the two seconds every AirPlay 1 receiver buffers.
const senderLatency = 2 * time.Second

// Server is the AirPlay front end: a streamer.Frontend.
type Server struct {
	cfg streamer.Config

	// set before Run; tests change them
	noMDNS          bool
	mdnsPort        int
	fallbackLatency time.Duration
	dacpPort        func(ctx context.Context, local net.IP, id string) (int, error) // finds a sender's remote-control port
	maxConnsPerIP   int
	idle            time.Duration // an RTSP connection with no stream may say nothing this long …
	streamIdle      time.Duration // … and one with a stream, on RTSP and on its sockets, this long
	requestTimeout  time.Duration // for a request once begun, and again for its body

	mu     sync.Mutex
	status streamer.Status
	mac    [6]byte
	addr   *net.TCPAddr
	conns  map[*conn]struct{}
	active *conn // the sender that announced last: the one that may play
	nextID int
}

// New builds the front end; nothing listens until Run.
func New(cfg streamer.Config) *Server {
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	return &Server{
		cfg: cfg, mdnsPort: mdnsPort, fallbackLatency: senderLatency,
		maxConnsPerIP: maxConnsPerAddr, idle: idleTimeout, streamIdle: streamIdleTimeout, requestTimeout: requestTimeout,
		status: streamer.Status{State: "starting"},
		dacpPort: func(ctx context.Context, local net.IP, id string) (int, error) {
			port, err := mdnsLookupSRV(ctx, local, &net.UDPAddr{IP: mdnsGroup, Port: mdnsPort}, dnsName{"iTunes_Ctrl_" + id, "_dacp", "_tcp", "local"})
			return int(port), err
		},
	}
}

func (s *Server) ID() string   { return "airplay" }
func (s *Server) Name() string { return "AirPlay" }

func (s *Server) Status() streamer.Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *Server) setStatus(state, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = streamer.Status{State: state, Detail: detail}
}

func (s *Server) listenAddr() *net.TCPAddr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

func (s *Server) hardwareAddr() [6]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mac
}

// raopTXT describes the receiver to senders: AirPlay 1 audio only. The keys are those of an AirPort Express as
// shairport-sync advertises them; without any AirPlay 2 feature flags a sender falls back to this protocol.
func raopTXT() []string {
	return []string{
		"txtvers=1",
		"ch=2",     // stereo
		"cn=0,1",   // codecs: PCM, ALAC
		"et=0,1",   // encryption: none, RSA (the AirPort key)
		"ek=1",     //
		"sr=44100", //
		"ss=16",    //
		"tp=UDP",   //
		"pw=false", // no password
		"md=0,1,2", // metadata wanted: text, artwork, progress
		"da=true",  //
		"sv=false", //
		"sm=false", //
		"vn=65537", //
		"vs=105.1", // the AirTunes version our Server header also claims
		"am=odx",
	}
}

// loadMAC returns the hardware address the receiver is known by (senders remember a receiver by it): made up once
// and kept in DataDir, or derived from the name and address when there is nowhere to keep it.
func (s *Server) loadMAC() ([6]byte, error) {
	var mac [6]byte
	local := func(b []byte) [6]byte { // a locally administered, unicast address
		copy(mac[:], b)
		mac[0] = mac[0]&^1 | 2
		return mac
	}
	if s.cfg.DataDir == "" {
		sum := sha256.Sum256([]byte("airplay\x00" + s.cfg.Name + "\x00" + s.cfg.Host))
		return local(sum[:6]), nil
	}
	path := filepath.Join(s.cfg.DataDir, "airplay-mac")
	if raw, err := os.ReadFile(path); err == nil {
		if b, err := hex.DecodeString(strings.TrimSpace(string(raw))); err == nil && len(b) == 6 {
			return local(b), nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return mac, err
	}
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return mac, err
	}
	mac = local(b)
	if err := os.MkdirAll(s.cfg.DataDir, 0o755); err != nil {
		return mac, err
	}
	return mac, os.WriteFile(path, []byte(hex.EncodeToString(mac[:])+"\n"), 0o644)
}

// Run advertises and serves until ctx is cancelled. It may be run again after it returned.
func (s *Server) Run(ctx context.Context) error {
	s.setStatus("starting", "")
	err := s.run(ctx)
	if err != nil {
		s.setStatus("error", err.Error())
		return err
	}
	s.setStatus("starting", "")
	return nil
}

func (s *Server) run(ctx context.Context) error {
	ip := net.ParseIP(s.cfg.Host).To4()
	if ip == nil {
		return fmt.Errorf("AirPlay needs the gateway's IPv4 address on the LAN to listen on, got %q", s.cfg.Host)
	}
	mac, err := s.loadMAC()
	if err != nil {
		return fmt.Errorf("AirPlay: keeping its hardware address: %w", err)
	}
	// Any free port: senders learn it from the SRV record (and macOS's own AirPlay receiver holds 5000 and 7000).
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: ip})
	if err != nil {
		return fmt.Errorf("AirPlay: %w", err)
	}
	defer ln.Close()
	addr := ln.Addr().(*net.TCPAddr)

	var wg sync.WaitGroup
	defer wg.Wait()
	mctx, stopMDNS := context.WithCancel(context.Background())
	defer stopMDNS()
	failed := make(chan error, 1)
	if !s.noMDNS {
		mconn, err := openMDNS(ip, s.mdnsPort)
		if err != nil {
			return fmt.Errorf("AirPlay cannot advertise itself: %w", err)
		}
		r := &mdnsResponder{conn: mconn, group: &net.UDPAddr{IP: mdnsGroup, Port: s.mdnsPort}, logf: s.cfg.Logf, svc: &mdnsService{
			instance: instanceLabel(mac, s.cfg.Name), service: dnsName{"_raop", "_tcp"}, host: hostLabel(mac, s.cfg.Name),
			ip: [4]byte(ip), port: uint16(addr.Port), txt: raopTXT(),
		}}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := r.run(mctx); err != nil {
				failed <- err
			}
		}()
	}

	s.mu.Lock()
	s.mac, s.addr, s.conns, s.active = mac, addr, map[*conn]struct{}{}, nil
	s.mu.Unlock()
	s.setStatus("ready", s.readyDetail())
	s.cfg.Logf("airplay: “%s” listening on %v", s.cfg.Name, addr)

	var conns sync.WaitGroup
	accepted := make(chan error, 1)
	go func() {
		for {
			nc, err := ln.AcceptTCP()
			if err != nil {
				accepted <- err
				return
			}
			c := s.newConn(nc)
			if c == nil {
				nc.Close()
				continue
			}
			conns.Add(1)
			go func() {
				defer conns.Done()
				c.serve()
			}()
		}
	}()

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-failed:
		runErr = fmt.Errorf("AirPlay: %w", err)
	case err := <-accepted:
		runErr = fmt.Errorf("AirPlay: %w", err)
		accepted <- err
	}
	ln.Close()
	<-accepted
	s.mu.Lock()
	open := s.conns
	s.conns, s.addr = nil, nil
	s.mu.Unlock()
	for c := range open {
		c.shutdown("the gateway's AirPlay receiver is stopping")
	}
	conns.Wait()
	stopMDNS() // says goodbye, so senders drop us from their lists at once
	return runErr
}

func (s *Server) readyDetail() string {
	return fmt.Sprintf("Visible to iPhones, Macs and Roon as “%s”", s.cfg.Name)
}

// newConn takes a connection in, or returns nil when there is no room for it. Over the cap for its address, or for
// all of them, the oldest connection that is not the sender allowed to play is closed in its favour: a sender is
// never shut out by its own dead connections or by others that only connected, and the one playing is never the one
// to go.
func (s *Server) newConn(nc *net.TCPConn) *conn {
	s.mu.Lock()
	if s.conns == nil {
		s.mu.Unlock()
		return nil
	}
	s.nextID++
	c := newConn(s, nc, s.nextID)
	var all, same int
	var oldest, oldestSame *conn // that may be closed
	for o := range s.conns {
		if o.evicted {
			continue
		}
		all++
		isSame := o.remote.Equal(c.remote)
		if isSame {
			same++
		}
		if o == s.active {
			continue
		}
		if oldest == nil || o.id < oldest.id {
			oldest = o
		}
		if isSame && (oldestSame == nil || o.id < oldestSame.id) {
			oldestSame = o
		}
	}
	var evict *conn
	switch {
	case same >= s.maxConnsPerIP:
		evict = oldestSame
	case all >= maxConns:
		evict = oldest
	}
	if evict == nil && (same >= s.maxConnsPerIP || all >= maxConns) {
		s.mu.Unlock()
		return nil
	}
	if evict != nil {
		evict.evicted = true
	}
	s.conns[c] = struct{}{}
	s.mu.Unlock()
	if evict != nil {
		evict.shutdown("too many connections; this is the oldest not playing")
	}
	return c
}

// takeOver makes c the sender that may play; the one before it is told by closing its connection, which is all
// RTSP lets a receiver say.
func (s *Server) takeOver(c *conn) {
	s.mu.Lock()
	prev := s.active
	s.active = c
	s.mu.Unlock()
	if prev != nil && prev != c {
		prev.shutdown("another sender took over")
	}
}

func (s *Server) forget(c *conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, c)
	if s.active == c {
		s.active = nil
	}
}

// playing sets the status when c starts or stops playing.
func (s *Server) playing(c *conn, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.status.State != "ready" && s.status.State != "playing" {
		return
	}
	switch {
	case on:
		s.status = streamer.Status{State: "playing", Detail: c.controller}
	case s.active == c || s.active == nil:
		s.status = streamer.Status{State: "ready", Detail: s.readyDetail()}
	}
}
