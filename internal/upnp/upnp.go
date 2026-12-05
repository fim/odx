// Package upnp is the gateway as a UPnP/DLNA MediaRenderer: control points (BubbleUPnP, mconnect, Lyrion's UPnP
// bridge, JRiver, Audirvana, foobar2000…) find it by SSDP, hand it a track's URL with AVTransport, and the renderer
// fetches the track over HTTP, decodes it and plays it to the hub.
//
// It implements the open standards only: UPnP Device Architecture 1.0 (SSDP discovery, description, SOAP control,
// GENA eventing) and the MediaRenderer:1 device with AVTransport:1, RenderingControl:1 and ConnectionManager:1.
// It is built against internal/streamer's contract and imports nothing else of the gateway.
//
// The files: ssdp.go (discovery), services.go (the descriptions), soap.go (control), gena.go (eventing),
// transport.go (AVTransport's state and the player), source.go (fetching and decoding a track), sniff.go (what a
// track is, from its first bytes), netguard.go (what the renderer will connect to), device.go (the HTTP handler,
// RenderingControl, ConnectionManager).
package upnp

import (
	"context"
	"crypto/sha1"
	"crypto/tls"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fim/odx/internal/streamer"
)

// options are the renderer's timings and ports; tests shorten them.
type options struct {
	ports         []int        // tried in order for the HTTP server; 0 is any free port
	ssdp          bool         // announce and answer searches
	ssdpGroup     *net.UDPAddr // 239.255.255.250:1900
	ssdpDelay     func(mx time.Duration) time.Duration
	announceEvery time.Duration // between ssdp:alive rounds; the advertisements are valid for 1800 s
	reopenAfter   time.Duration // before discovery's sockets are opened again after an announcement that could not be sent
	reopenMax     time.Duration // … at most: the wait doubles with every attempt that is blocked again
	openSSDP      func(host string, group *net.UDPAddr) (listen, send *net.UDPConn, err error)
	eventGap      time.Duration // at most one event per subscriber in this time
	idleClose     time.Duration // an unused session is given back after this
	prefetchLead  time.Duration // the next track is fetched this long before the current one ends
	stopWait      time.Duration // for the player to stop before its writer is closed under it
	drainMax      time.Duration // for the hub to play out a track's end
	drainPoll     time.Duration
	joinPoll      time.Duration // how often the hub is asked whether the output has reached a track joined gaplessly
	retryWait     time.Duration // before asking again for a stream that broke
	tls           *tls.Config   // for fetching tracks over https; nil but in tests, whose servers certify themselves
	// thisMachine reports whether a request's source address is this machine: a control point here (Roon's Core
	// runs on the gateway's Mac) may be answered at, and may name media on, this machine's own addresses. Tests
	// replace it to stand for requests from elsewhere, which theirs, all from loopback, otherwise never are.
	thisMachine func(net.IP) bool
}

// defaultPort is where the description is served when the port is free: control points remember a renderer's
// location, and a stable one survives the gateway restarting.
const defaultPort = 49494

func defaultOptions() options {
	return options{
		ports:     []int{defaultPort, 0},
		ssdp:      true,
		ssdpGroup: &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900},
		// A search is answered at a random moment within its MX, so a network's devices do not all answer at once.
		ssdpDelay:     func(mx time.Duration) time.Duration { return time.Duration(rand.Int64N(int64(mx)*9/10 + 1)) },
		announceEvery: 10 * time.Minute,
		reopenAfter:   2 * time.Second,
		reopenMax:     time.Minute,
		openSSDP:      openSSDP,
		eventGap:      200 * time.Millisecond,
		idleClose:     5 * time.Second,
		prefetchLead:  10 * time.Second,
		stopWait:      2 * time.Second,
		drainMax:      time.Minute,
		drainPoll:     50 * time.Millisecond,
		joinPoll:      50 * time.Millisecond,
		retryWait:     500 * time.Millisecond,
		thisMachine:   ownAddress,
	}
}

// Renderer is the UPnP front end.
type Renderer struct {
	cfg streamer.Config
	opt options

	mu     sync.Mutex
	status streamer.Status
	dev    *device // while running
	loc    string  // the description's URL, while running
}

var _ streamer.Frontend = (*Renderer)(nil)

// New builds the renderer; Run starts it.
func New(cfg streamer.Config) *Renderer {
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.Name == "" {
		cfg.Name = "odx"
	}
	return &Renderer{cfg: cfg, opt: defaultOptions(), status: streamer.Status{State: "starting"}}
}

func (r *Renderer) ID() string   { return "upnp" }
func (r *Renderer) Name() string { return "UPnP / DLNA renderer" }

// Status is "playing" while a control point plays to the renderer, else how it stands.
func (r *Renderer) Status() streamer.Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dev != nil && r.status.State == "ready" && r.dev.playing() {
		return streamer.Status{State: "playing", Detail: r.status.Detail}
	}
	return r.status
}

func (r *Renderer) setStatus(state, detail string) {
	r.mu.Lock()
	r.status = streamer.Status{State: state, Detail: detail}
	r.mu.Unlock()
}

// location is the description's URL while the renderer runs.
func (r *Renderer) location() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.loc
}

// Run serves until ctx is cancelled.
func (r *Renderer) Run(ctx context.Context) error {
	r.setStatus("starting", "")
	err := r.run(ctx)
	if err != nil {
		r.setStatus("error", err.Error())
		return err
	}
	r.setStatus("starting", "")
	return nil
}

func (r *Renderer) run(ctx context.Context) error {
	ip := net.ParseIP(r.cfg.Host).To4()
	switch {
	case ip == nil:
		return fmt.Errorf("upnp: %q is no IPv4 address to serve on", r.cfg.Host)
	case r.cfg.Sink == nil || r.cfg.Dec == nil:
		return errors.New("upnp: no hub or decoder to play with")
	}
	uuid, err := deviceUUID(r.cfg.DataDir, r.cfg.Name, r.cfg.Host)
	if err != nil {
		r.cfg.Logf("upnp: %v; using a UUID that is not kept", err)
	}
	ln, err := listen(ip, r.opt.ports)
	if err != nil {
		return fmt.Errorf("upnp: %w", err)
	}
	defer ln.Close()
	loc := "http://" + ln.Addr().String() + pathDevice

	dev := newDevice(r.cfg, r.opt, "uuid:"+uuid)
	defer dev.close()
	srv := newHTTPServer(dev.handler())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	defer func() {
		shut, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if srv.Shutdown(shut) != nil {
			srv.Close()
		}
	}()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	discovery := make(chan error, 1)
	detail := "Visible to UPnP controllers as “" + r.cfg.Name + "”"
	if r.opt.ssdp {
		in, out, err := r.opt.openSSDP(r.cfg.Host, r.opt.ssdpGroup)
		if err != nil {
			return fmt.Errorf("upnp: discovery: %w", err)
		}
		network, err := subnetOf(ip)
		if err != nil {
			in.Close()
			out.Close()
			return fmt.Errorf("upnp: discovery: %w", err)
		}
		s := newSSDP("uuid:"+uuid, loc, r.opt, r.cfg.Logf)
		s.allow = subnetFilter(network, ownAddress)
		// The status is "starting" until an announcement has left, and says why while none does.
		d := newDiscovery(r, detail)
		defer d.stop()
		s.report = d.announced
		go func() {
			for {
				err := s.serve(ctx, in, out, r.opt.ssdpGroup)
				in.Close()
				out.Close()
				if !errors.Is(err, errBlocked) || ctx.Err() != nil {
					discovery <- err
					return
				}
				// Blocked sockets are not reused (errBlocked): new ones, once the block has had time to lift. It
				// lifts within seconds for a program that has the permission and never for one that has not, so
				// the wait doubles up to a minute: the listener may grant it at any time.
				select {
				case <-ctx.Done():
					discovery <- nil
					return
				case <-time.After(backoff(d.failed(), r.opt.reopenAfter, r.opt.reopenMax)):
				}
				if in, out, err = r.opt.openSSDP(r.cfg.Host, r.opt.ssdpGroup); err != nil {
					discovery <- fmt.Errorf("upnp: discovery: %w", err)
					return
				}
			}
		}()
	} else {
		detail = "“" + r.cfg.Name + "” at " + loc + " (discovery is off)"
	}

	r.mu.Lock()
	r.dev, r.loc = dev, loc
	if !r.opt.ssdp {
		r.status = streamer.Status{State: "ready", Detail: detail}
	}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.dev, r.loc = nil, ""
		r.mu.Unlock()
	}()
	r.cfg.Logf("upnp: renderer “%s” at %s", r.cfg.Name, loc)

	select {
	case <-ctx.Done():
		if r.opt.ssdp {
			<-discovery // its goodbye is sent
		}
		return nil
	case err := <-served:
		return fmt.Errorf("upnp: the HTTP server stopped: %w", err)
	case err := <-discovery:
		return fmt.Errorf("upnp: discovery stopped: %w", err)
	}
}

// newHTTPServer is the server for the description, control and eventing, with every phase of a request bounded.
func newHTTPServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second, // a client that never reads its answer does not hold a handler
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
}

// backoff is the wait before attempt n+1 (n from 1) of something that keeps failing: base, doubling, limit at most.
func backoff(n int, base, limit time.Duration) time.Duration {
	d := base
	for i := 1; i < n && d < limit; i++ {
		d *= 2
	}
	return min(d, limit)
}

// blockedDetail says, for the Play page, why discovery cannot announce. On a Mac a program without the Local
// Network permission has its datagrams to the LAN refused with "no route to host" (seen 2026-11-13); nothing else
// tells it, and the listener is the only one who can give it.
func blockedDetail(goos string, err error) string {
	// What went wrong, without the socket's addresses: its port is another at every attempt, and the same failure
	// is to read the same.
	cause := err.Error()
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		cause = op.Err.Error()
	}
	if goos == "darwin" && errors.Is(err, syscall.EHOSTUNREACH) {
		return "macOS has not allowed this program on the local network: System Settings › Privacy & Security › Local Network (" + cause + ")"
	}
	return "Discovery cannot announce on the local network: " + cause
}

// blockedIsError is how many announcements in a row may fail before a renderer that was never visible says "error"
// rather than "starting": a Mac refuses a new process's first datagrams for some seconds even with the permission.
const blockedIsError = 3

// discovery keeps the renderer's status true to whether its announcements leave: "ready" only once one has, and
// the reason while none does. It logs when that changes, not each attempt.
type discovery struct {
	r       *Renderer
	visible string // the status's detail when announcements leave
	goos    string

	// guarded by r.mu
	failures int  // announcements failed in a row
	up       bool // one has left, at some time
	over     bool // Run is returning: the status is its to set
}

func newDiscovery(r *Renderer, visible string) *discovery {
	return &discovery{r: r, visible: visible, goos: runtime.GOOS}
}

// announced takes the outcome of one round of ssdp:alive.
func (d *discovery) announced(err error) {
	r := d.r
	r.mu.Lock()
	if d.over {
		r.mu.Unlock()
		return
	}
	was := r.status
	switch {
	case err == nil:
		d.failures, d.up = 0, true
		r.status = streamer.Status{State: "ready", Detail: d.visible}
	default:
		d.failures++
		state := "error"
		if !d.up && d.failures < blockedIsError {
			state = "starting"
		}
		r.status = streamer.Status{State: state, Detail: blockedDetail(d.goos, err)}
	}
	now := r.status
	r.mu.Unlock()
	switch {
	case now == was:
	case err == nil:
		r.cfg.Logf("upnp: announced to %s: %s", r.opt.ssdpGroup, now.Detail)
	case now.State == "error":
		r.cfg.Logf("upnp: no control point can find the renderer: %s", now.Detail)
	default:
		r.cfg.Logf("upnp: cannot announce yet: %s", now.Detail)
	}
}

// failed is how many announcements have failed in a row.
func (d *discovery) failed() int {
	d.r.mu.Lock()
	defer d.r.mu.Unlock()
	return d.failures
}

// stop ends the discovery's say over the status.
func (d *discovery) stop() {
	d.r.mu.Lock()
	d.over = true
	d.r.mu.Unlock()
}

// listen binds the first of ports that is free on ip.
func listen(ip net.IP, ports []int) (net.Listener, error) {
	var last error
	for _, p := range ports {
		ln, err := net.Listen("tcp4", net.JoinHostPort(ip.String(), strconv.Itoa(p)))
		if err == nil {
			return ln, nil
		}
		last = err
	}
	if last == nil {
		last = errors.New("no port to listen on")
	}
	return nil, last
}

var uuidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// deviceUUID is the device's identity, the same on every run: control points key a renderer by it. It is kept in
// dataDir; without one (or when it cannot be written) it is derived from the name and address, which is stable as
// long as they are, and returned with the error.
func deviceUUID(dataDir, name, host string) (string, error) {
	h := sha1.Sum([]byte("odx upnp renderer\x00" + name + "\x00" + host))
	h[6] = h[6]&0x0f | 0x50
	h[8] = h[8]&0x3f | 0x80
	derived := fmt.Sprintf("%x-%x-%x-%x-%x", h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
	if dataDir == "" {
		return derived, nil
	}
	path := filepath.Join(dataDir, "upnp-uuid")
	if b, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(b)); uuidRE.MatchString(id) {
			return id, nil
		}
	}
	id := randomUUID()
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return derived, fmt.Errorf("keeping the device's UUID: %w", err)
	}
	if err := os.WriteFile(path, []byte(id+"\n"), 0o600); err != nil {
		return derived, fmt.Errorf("keeping the device's UUID: %w", err)
	}
	return id, nil
}
