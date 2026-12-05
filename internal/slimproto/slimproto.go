// Package slimproto makes the gateway a Squeezebox: a native SlimProto player that Roon ("Enable Squeezebox
// support") and Lyrion Music Server find on the network and stream to. It is written from the protocol's public
// documentation (the Lyrion wiki's "SlimProto TCP protocol") and the observed behaviour of squeezelite, the
// software player both servers are used with; it contains no code from either.
//
// The player finds a server (a discovery broadcast on UDP 3483, or a configured address), holds a control
// connection to it (TCP 3483), fetches each track over HTTP as the server directs, decodes it with the gateway's
// decoder and plays it through the streamer hub. docs/STREAMER.md has what is and is not implemented.
package slimproto

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fim/odx/internal/streamer"
)

// Option adjusts a Player.
type Option func(*options)

// WithServer names the server to connect to ("host" or "host:port") instead of finding one by broadcast: for a
// server on another subnet, or to choose between several. The same can be set as "server" in the player's state
// file, slimproto.json in the data directory.
func WithServer(addr string) Option { return func(o *options) { o.server = addr } }

type options struct {
	server        string
	discover      []string      // where discovery is sent; empty: broadcast
	jsonPort      int           // a Lyrion server's JSON-RPC port when discovery does not tell; 0: none
	tick          time.Duration // how often playback is looked at for events
	heartbeat     time.Duration // STMt while playing
	serverTimeout time.Duration // silence from the server after which the connection is taken for dead
	backoffMin    time.Duration // between attempts to connect
	backoffMax    time.Duration
	discoverWait  time.Duration // one discovery round
	metaRefresh   time.Duration // how often a Lyrion server is asked what is playing
	idleClose     time.Duration // a session with nothing to play is given back after this
	settled       time.Duration // a connection that lasted this long was a real one: what follows it starts afresh
}

// Player is the SlimProto front end.
type Player struct {
	cfg  streamer.Config
	opt  options
	mac  [6]byte
	born time.Time
	http *http.Client

	wmu  sync.Mutex // one frame at a time to the server
	conn net.Conn

	evMu   sync.Mutex     // one event at a time: a server command, a look at playback, a track ending
	tracks sync.WaitGroup // the goroutines of tracks
	bytes  atomic.Uint64  // received of the current stream

	mu        sync.Mutex
	runCtx    context.Context
	running   bool
	connected bool
	linkErr   string
	srv       server
	rpc       rpc
	rpcDone   chan struct{} // closed when the connected server's JSON-RPC has been probed
	redirect  *server       // where "serv" sent us
	syncGroup string        // to pass on in the next HELO
	state     stateFile
	volume    float64
	hasVolume bool

	// Playback. Session methods are never called with mu held.
	sess      streamer.Session
	cur       *track // the track being heard
	dec       *track // the newest track: being fetched and decoded, or done
	paused    bool
	pausedAt  time.Time
	timed     *time.Timer   // a timed pause ("strm p" with an interval) in progress: it resumes when this fires
	timedGen  int           // counts timed pauses ended early, so a timer that already fired knows it is void
	preempted bool          // another source took the hub; the stream is held until the server resumes it
	wake      chan struct{} // closed when preempted or paused changes
	lastMs    uint32        // the elapsed time last known, reported while nothing moves
	lastBeat  time.Time
	idleSince time.Time
	shown     streamer.Meta
	metaAt    time.Time
	metaDue   bool
	metaBusy  bool
}

// stateFile is what the player keeps in DataDir/slimproto.json.
type stateFile struct {
	MAC     string `json:"mac"`               // the player's identity to its servers
	Name    string `json:"name,omitempty"`    // a name a server gave the player …
	NameFor string `json:"nameFor,omitempty"` // … while the gateway's own name was this
	Server  string `json:"server,omitempty"`  // a fixed server address, set by hand
}

// New builds the player. It plays through cfg.Sink, decodes with cfg.Dec, shows itself as cfg.Name, and binds its
// discovery to cfg.Host.
func New(cfg streamer.Config, opts ...Option) *Player {
	o := options{jsonPort: 9000, tick: 50 * time.Millisecond, heartbeat: time.Second, serverTimeout: 35 * time.Second,
		backoffMin: time.Second, backoffMax: 30 * time.Second, discoverWait: 5 * time.Second,
		metaRefresh: 5 * time.Second, idleClose: 10 * time.Second, settled: time.Second}
	for _, f := range opts {
		f(&o)
	}
	p := &Player{cfg: cfg, opt: o, born: time.Now(), http: &http.Client{Timeout: 5 * time.Second},
		wake: make(chan struct{}), volume: 1}
	p.loadState()
	return p
}

func (p *Player) ID() string   { return "slimproto" }
func (p *Player) Name() string { return "Roon and Lyrion (Squeezebox)" }

func (p *Player) logf(format string, args ...any) {
	if p.cfg.Logf != nil {
		p.cfg.Logf("slimproto: "+format, args...)
	}
}

// ---- identity ----

func (p *Player) statePath() string {
	if p.cfg.DataDir == "" {
		return ""
	}
	return filepath.Join(p.cfg.DataDir, "slimproto.json")
}

// loadState reads the stored identity, deriving and storing the MAC the first time.
func (p *Player) loadState() {
	path := p.statePath()
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(b, &p.state); err != nil {
				p.logf("%s: %v", path, err)
			}
		}
	}
	if hw, err := net.ParseMAC(p.state.MAC); err == nil && len(hw) == 6 {
		copy(p.mac[:], hw)
		return
	}
	p.mac = deriveMAC(p.cfg.Host)
	p.state.MAC = macString(p.mac)
	p.saveState()
}

func (p *Player) saveState() {
	path := p.statePath()
	if path == "" {
		return
	}
	b, _ := json.MarshalIndent(p.state, "", "  ")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
		err = os.WriteFile(path, append(b, '\n'), 0o600)
		if err != nil {
			p.logf("storing %s: %v", path, err)
		}
	}
}

// deriveMAC makes the player's address from this machine (the hardware address of the interface that holds host,
// else the host name), so a lost data directory gives the same player again. It is a locally administered address:
// it is an identity for servers, never used on the wire.
func deriveMAC(host string) [6]byte {
	seed := host
	if name, err := os.Hostname(); err == nil {
		seed = name
	}
	if ip := net.ParseIP(host); ip != nil {
		ifs, _ := net.Interfaces()
		for _, ifc := range ifs {
			addrs, _ := ifc.Addrs()
			for _, a := range addrs {
				if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) && len(ifc.HardwareAddr) > 0 {
					seed = ifc.HardwareAddr.String()
				}
			}
		}
	}
	sum := sha256.Sum256([]byte("odx-slimproto:" + seed))
	var mac [6]byte
	copy(mac[:], sum[:6])
	mac[0] = mac[0]&^0x01 | 0x02
	return mac
}

func macString(m [6]byte) string { return net.HardwareAddr(m[:]).String() }

// playerName is the name servers show: the gateway's, unless a server renamed the player since that was set.
func (p *Player) playerName() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.playerNameLocked()
}

// playerNameLocked is playerName with p.mu held.
func (p *Player) playerNameLocked() string {
	if p.state.Name != "" && p.state.NameFor == p.cfg.Name {
		return p.state.Name
	}
	return p.cfg.Name
}

func (p *Player) jiffies() uint32 { return uint32(time.Since(p.born).Milliseconds()) + 1 }

// ---- status ----

func (p *Player) Status() streamer.Status {
	name := p.playerName()
	p.mu.Lock()
	defer p.mu.Unlock()
	who := "Roon or Lyrion"
	select {
	case <-p.rpcDone:
		who = controllerName(p.rpc)
	default:
	}
	switch {
	case !p.running:
		return streamer.Status{State: "starting"}
	case !p.connected && p.linkErr != "":
		return streamer.Status{State: "error", Detail: p.linkErr}
	case !p.connected:
		return streamer.Status{State: "starting", Detail: "Looking for a Roon Core with Squeezebox support on, or a Lyrion server"}
	case p.sess != nil && p.cur != nil && !p.paused:
		return streamer.Status{State: "playing", Detail: "Playing from " + who}
	case p.preempted:
		return streamer.Status{State: "ready", Detail: "Another source is playing; " + who + " can take over again"}
	}
	return streamer.Status{State: "ready", Detail: fmt.Sprintf("Visible to %s as “%s”", who, name)}
}

func controllerName(r rpc) string {
	if r.ok || r.locked {
		return "Lyrion"
	}
	return "Roon"
}

func (p *Player) rpcNow() rpc {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rpc
}

// ---- the connection ----

// Run finds a server, serves its connection and starts over when it is lost, until ctx is cancelled.
func (p *Player) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	p.mu.Lock()
	p.runCtx, p.running = ctx, true
	p.mu.Unlock()
	watch := make(chan struct{})
	go func() {
		defer close(watch)
		p.monitor(ctx)
	}()
	defer func() {
		cancel()
		<-watch
		p.evMu.Lock()
		p.stop()
		p.evMu.Unlock()
		p.tracks.Wait()
		p.mu.Lock()
		p.running, p.connected = false, false
		p.mu.Unlock()
	}()

	reconnect := false
	delay := p.opt.backoffMin
	// Redirects ("serv") in a row, and the wait before following the next: the first is followed at once, as a
	// server handing the player over expects; servers that keep passing it on (to each other, or one to itself)
	// are followed ever more slowly instead of in a hot loop.
	hops, hopDelay := 0, p.opt.backoffMin
	found := "" // the address of the server last found (not one a server sent the player on to)
	retry := func(why string) {
		p.mu.Lock()
		p.linkErr = why
		p.mu.Unlock()
		sleep(ctx, delay)
		delay = min(2*delay, p.opt.backoffMax)
	}
	for ctx.Err() == nil {
		p.mu.Lock()
		redirect := p.redirect
		p.redirect = nil
		p.mu.Unlock()
		var srv server
		d := net.Dialer{Timeout: 5 * time.Second}
		if redirect != nil {
			// Where a server sends the player is that server's choice, and a server is anything that answered
			// discovery: the redirect is dialled under the guard (guard.go).
			srv = *redirect
			d.Control = redirectGuard(found)
		} else {
			var err error
			if srv, err = p.locate(ctx); err != nil {
				if ctx.Err() == nil {
					retry("Cannot find the server: " + err.Error())
				}
				continue
			}
			found = srv.host
		}
		c, err := d.DialContext(ctx, "tcp", srv.addr())
		if err != nil {
			if ctx.Err() == nil && redirect == nil {
				p.logf("connecting to %s: %v", srv.addr(), err)
				retry("Cannot reach the server at " + srv.addr())
			}
			if ctx.Err() == nil && redirect != nil {
				p.logf("the redirect to %s is not followed: %v", srv.addr(), err)
				// It falls back to finding a server; one that keeps sending the player where it cannot go is
				// followed no faster than one that keeps sending it on.
				if hops++; hops > 1 {
					sleep(ctx, hopDelay)
					hopDelay = min(2*hopDelay, p.opt.backoffMax)
				}
			}
			continue
		}
		delay = p.opt.backoffMin
		began := time.Now()
		err = p.serve(ctx, c, srv, reconnect)
		reconnect = true
		if ctx.Err() != nil {
			break
		}
		lasted := time.Since(began) >= p.opt.settled
		p.mu.Lock()
		redirected := p.redirect != nil
		p.mu.Unlock()
		if !redirected {
			hops, hopDelay = 0, p.opt.backoffMin
			p.logf("connection to %s lost: %v", srv.addr(), err)
			sleep(ctx, delay)
			continue
		}
		if lasted {
			hopDelay = p.opt.backoffMin
		}
		if hops++; hops > 1 && (!lasted || hops > maxFreeHops) {
			if hopDelay >= p.opt.backoffMax {
				p.logf("sent on to another server %d times in a row, now by %s: following slowly", hops, srv.addr())
			}
			sleep(ctx, hopDelay)
			hopDelay = min(2*hopDelay, p.opt.backoffMax)
		}
	}
	return nil
}

// locate gives the server to connect to: the configured one, or whichever answers discovery.
func (p *Player) locate(ctx context.Context) (server, error) {
	p.mu.Lock()
	addr := p.opt.server
	if addr == "" {
		addr = p.state.Server
	}
	p.mu.Unlock()
	if addr != "" {
		return p.fixed(ctx, addr)
	}
	return p.discover(ctx)
}

var errRedirected = errors.New("slimproto: sent to another server")

// maxFreeHops is how many redirects in a row are followed without a wait when each server kept the player a while.
const maxFreeHops = 3

// serve introduces the player and acts on the server's frames until the connection ends.
func (p *Player) serve(ctx context.Context, c net.Conn, srv server, reconnect bool) error {
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()

	probed := make(chan struct{})
	p.mu.Lock()
	p.srv, p.rpc, p.rpcDone = srv, rpc{}, probed
	p.connected, p.linkErr = true, ""
	caps := capabilitiesFor(p.playerNameLocked())
	if p.syncGroup != "" {
		caps += ",SyncgroupID=" + p.syncGroup
		p.syncGroup = ""
	}
	p.mu.Unlock()
	// The probe belongs to this connection and ends with it: a server that drops or redirects the player at once
	// must not leave one behind per attempt.
	pctx, endProbe := context.WithCancel(ctx)
	go func() {
		r := p.probeRPC(pctx, srv)
		p.mu.Lock()
		if p.rpcDone == probed {
			p.rpc = r
		}
		p.mu.Unlock()
		close(probed)
	}()
	defer func() {
		endProbe()
		<-probed
	}()

	p.wmu.Lock()
	p.conn = c
	p.wmu.Unlock()
	defer func() {
		p.wmu.Lock()
		if p.conn == c {
			p.conn = nil
		}
		p.wmu.Unlock()
		p.mu.Lock()
		p.connected = false
		p.mu.Unlock()
	}()
	if err := p.send(helo{MAC: p.mac, Reconnect: reconnect, BytesReceived: p.bytes.Load(), Caps: caps}.encode()); err != nil {
		return err
	}
	// The name, unasked: squeezelite says it when it has one, and a server that never asks still shows it.
	if err := p.send(clientFrame("SETD", append(append([]byte{0}, p.playerName()...), 0))); err != nil {
		return err
	}
	p.logf("connected to %s", srv.addr())
	br := bufio.NewReader(c)
	for {
		c.SetReadDeadline(time.Now().Add(p.opt.serverTimeout))
		op, payload, err := readServerFrame(br)
		if err != nil {
			return err
		}
		p.evMu.Lock()
		err = p.dispatch(op, payload, srv)
		p.evMu.Unlock()
		if err != nil {
			return err
		}
	}
}

// send writes one frame to the server.
func (p *Player) send(frame []byte) error {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	if p.conn == nil {
		return errors.New("slimproto: not connected to a server")
	}
	p.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := p.conn.Write(frame); err != nil {
		p.conn.Close()
		return err
	}
	return nil
}

// sendStat reports the player's state with the event that prompted it.
func (p *Player) sendStat(event string, stamp uint32) {
	ms := p.elapsed()
	p.mu.Lock()
	sess, dec, cur := p.sess, p.dec, p.cur
	s := stat{Event: event, Jiffies: p.jiffies(), ElapsedMs: ms, ServerStamp: stamp, BytesReceived: p.bytes.Load(),
		StreamBufSize: streamBufSize, OutBufSize: outBufSize}
	if dec != nil {
		s.StreamBufFull = uint32(dec.buf.Len())
	}
	rate := 0
	if cur != nil {
		rate = cur.rate
	}
	p.mu.Unlock()
	if sess != nil && rate > 0 {
		s.OutBufFull = uint32(sess.Buffered().Seconds() * float64(rate) * 8)
		s.OutBufSize = max(s.OutBufSize, s.OutBufFull)
	}
	p.send(s.encode())
}

// dispatch acts on one frame from the server.
func (p *Player) dispatch(op string, b []byte, srv server) error {
	switch op {
	case "strm":
		s, err := parseStrm(b)
		if err != nil {
			p.logf("%v", err)
			return nil
		}
		p.strm(s, srv)
	case "audg": // volume: old-style gains (8 bytes), digital volume on/off, preamp, then 16.16 fixed-point gains
		if len(b) < 18 {
			return nil
		}
		level := 1.0 // digital volume control off at the server: fixed
		if b[8] != 0 {
			gain := max(binary.BigEndian.Uint32(b[10:]), binary.BigEndian.Uint32(b[14:]))
			level = min(1, float64(gain)/65536) // a gain above unity is never passed on
		}
		p.mu.Lock()
		p.volume, p.hasVolume = level, true
		sess := p.sess
		p.mu.Unlock()
		if sess != nil {
			sess.Volume(level)
		}
	case "aude": // outputs on/off: the server's power button
		if len(b) >= 1 && b[0] == 0 {
			p.stop()
		}
	case "setd": // settings; id 0 is the player's name: alone a query, with a value a rename
		if len(b) == 0 || b[0] != 0 {
			return nil
		}
		if len(b) > 1 {
			name, _, _ := strings.Cut(string(b[1:]), "\x00")
			if name = strings.TrimSpace(name); name != "" {
				p.mu.Lock()
				p.state.Name, p.state.NameFor = name, p.cfg.Name
				p.saveState()
				p.mu.Unlock()
			}
		}
		p.send(clientFrame("SETD", append(append([]byte{0}, p.playerName()...), 0)))
	case "serv": // go to another server: its address, and optionally a sync group to pass on
		if len(b) < 4 || (b[0] == 0 && b[1] == 0 && b[2] == 0) {
			return nil // 0.0.0.1 meant mysqueezebox.com, which no longer exists
		}
		p.stop()
		p.mu.Lock()
		p.redirect = &server{host: net.IP(b[:4]).String(), port: srv.port}
		if len(b) == 14 {
			p.syncGroup = string(b[4:])
		}
		p.mu.Unlock()
		return errRedirected
	case "vers":
		p.logf("server version %s", b)
	case "cont": // the server has read a direct stream's headers: go on, with this Shoutcast metadata interval
		if t := p.newest(); t != nil && len(b) >= 4 {
			t.metaint.Store(int64(binary.BigEndian.Uint32(b)))
			t.contOnce.Do(func() { close(t.cont) })
		}
	case "codc": // the codec of a stream that was started without one
		if t := p.newest(); t != nil && len(b) >= 5 {
			select {
			case t.codc <- [5]byte(b[:5]):
			default:
			}
		}
	}
	return nil
}

func (p *Player) newest() *track {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dec
}
