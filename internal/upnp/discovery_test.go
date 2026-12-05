package upnp

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// logLines collects what a renderer logs.
type logLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *logLines) logf(format string, args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

// about is the lines logged that mention every one of words.
func (l *logLines) about(words ...string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
next:
	for _, line := range l.lines {
		for _, w := range words {
			if !strings.Contains(line, w) {
				continue next
			}
		}
		out = append(out, line)
	}
	return out
}

// The finding: while every announcement failed (on a Mac: Local Network permission not given) the renderer said
// "ready, Visible to UPnP controllers", opened new sockets every two seconds for ever and logged each attempt.
func TestStatusTellsWhenDiscoveryIsBlocked(t *testing.T) {
	r, _ := testRenderer(t, t.TempDir())
	var log logLines
	r.cfg.Logf = log.logf
	group := udp(t) // stands for the multicast group
	r.opt.ssdp, r.opt.ssdpGroup = true, group.LocalAddr().(*net.UDPAddr)
	r.opt.reopenAfter, r.opt.reopenMax = 2*time.Millisecond, 10*time.Millisecond
	var opens atomic.Int32
	var blocked atomic.Bool
	blocked.Store(true)
	r.opt.openSSDP = func(string, *net.UDPAddr) (listen, send *net.UDPConn, err error) {
		opens.Add(1)
		if listen, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}); err != nil {
			return nil, nil, err
		}
		if send, err = net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}); err != nil {
			listen.Close()
			return nil, nil, err
		}
		if blocked.Load() {
			send.Close() // every write fails, as "no route to host" does
		}
		return listen, send, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run returned %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Run did not return")
		}
	}()

	for opens.Load() < 8 {
		if s := r.Status(); s.State == "ready" || s.State == "playing" || strings.Contains(s.Detail, "Visible") {
			t.Fatalf("after %d blocked attempts the status is %+v", opens.Load(), s)
		}
		time.Sleep(time.Millisecond)
	}
	s := r.Status()
	if s.State != "error" || !strings.Contains(s.Detail, "local network") {
		t.Fatalf("status while blocked: %+v", s)
	}
	if said := log.about("announc"); len(said) > 2 {
		t.Fatalf("%d lines logged for %d attempts that failed alike:\n%s", len(said), opens.Load(), strings.Join(said, "\n"))
	}
	if len(log.about("local network")) == 0 {
		t.Fatalf("the log does not say why: %q", log.lines)
	}

	blocked.Store(false)
	eventually(t, "the renderer to be ready once an announcement has left", func() bool { return r.Status().State == "ready" })
	if s := r.Status(); !strings.Contains(s.Detail, "Visible to UPnP controllers") {
		t.Fatalf("status when announced: %+v", s)
	}
	if h := parseNotify(t, readPacket(t, group)); h.Get("NTS") != "ssdp:alive" {
		t.Fatalf("what reached the group: %v", h)
	}
	if said := log.about("announced"); len(said) != 1 {
		t.Fatalf("the recovery was logged %d times: %q", len(said), said)
	}
}

func TestDiscoveryStatusByAnnouncement(t *testing.T) {
	r, _ := testRenderer(t, t.TempDir())
	var log logLines
	r.cfg.Logf = log.logf
	d := newDiscovery(r, "Visible")
	if s := r.Status(); s.State != "starting" {
		t.Fatalf("before any announcement: %+v", s)
	}
	failure := &net.OpError{Op: "write", Net: "udp", Err: os.NewSyscallError("sendto", syscall.EHOSTUNREACH)}
	// A Mac refuses a new process's first datagrams for a moment: that is starting, with the reason, not yet an error.
	d.announced(failure)
	if s := r.Status(); s.State != "starting" || !strings.Contains(s.Detail, "no route to host") {
		t.Fatalf("after one announcement that failed: %+v", s)
	}
	d.announced(failure)
	d.announced(failure)
	if s := r.Status(); s.State != "error" || !strings.Contains(s.Detail, "no route to host") {
		t.Fatalf("after three: %+v", s)
	}
	for i := 0; i < 20; i++ {
		d.announced(failure)
	}
	if n := len(log.lines); n != 2 {
		t.Fatalf("%d lines for 23 failures of one kind, want one when it began and one when it became an error: %q", n, log.lines)
	}
	if d.failures != 23 {
		t.Fatalf("failures counted: %d", d.failures)
	}
	d.announced(nil)
	if s := r.Status(); s.State != "ready" || s.Detail != "Visible" || d.failures != 0 {
		t.Fatalf("after an announcement that left: %+v, %d failures", s, d.failures)
	}
	d.announced(nil)
	if n := len(log.lines); n != 3 {
		t.Fatalf("%d lines after recovering: %q", n, log.lines)
	}
	// A later round that fails (the network went away) is an error at once: it was working.
	d.announced(failure)
	if s := r.Status(); s.State != "error" {
		t.Fatalf("after a failure once ready: %+v", s)
	}

	const hint = "System Settings › Privacy & Security › Local Network"
	if got := blockedDetail("darwin", failure); !strings.Contains(got, "macOS has not allowed this program on the local network") || !strings.Contains(got, hint) {
		t.Errorf("on a Mac: %q", got)
	}
	if got := blockedDetail("linux", failure); strings.Contains(got, "macOS") || !strings.Contains(got, "local network") || !strings.Contains(got, "no route to host") {
		t.Errorf("elsewhere: %q", got)
	}
	if got := blockedDetail("darwin", net.ErrClosed); strings.Contains(got, "macOS") || !strings.Contains(got, "local network") {
		t.Errorf("another failure on a Mac: %q", got)
	}
}

func TestBackoff(t *testing.T) {
	want := []time.Duration{2, 4, 8, 16, 32, 60, 60, 60}
	for i, w := range want {
		if got := backoff(i+1, 2*time.Second, time.Minute); got != w*time.Second {
			t.Errorf("backoff(%d) = %v, want %v", i+1, got, w*time.Second)
		}
	}
	if got := backoff(500, 2*time.Second, time.Minute); got != time.Minute {
		t.Errorf("backoff(500) = %v", got)
	}
	if got := backoff(0, 2*time.Second, time.Minute); got != 2*time.Second {
		t.Errorf("backoff(0) = %v", got)
	}
}

// The finding: a search from any address was answered, so a host beyond the LAN that reached the port learned
// where the renderer is.
func TestSearchesFromBeyondTheSubnetGetNoAnswer(t *testing.T) {
	_, lan, _ := net.ParseCIDR("198.51.100.0/24")
	never := func(net.IP) bool { return false }
	allow := subnetFilter(lan, func(ip net.IP) bool { return ip.Equal(net.IPv4(192, 168, 7, 20)) || ip.IsLoopback() })
	for addr, want := range map[string]bool{
		"198.51.100.5":   true,
		"198.51.100.254": true,
		"198.51.100.20":  true, // this machine
		"127.0.0.1":      true, // a control point on this machine
		"203.0.113.5":    false,
		"10.0.0.1":       false,
		"8.8.8.8":        false,
		"169.254.3.4":    false,
		"::1":            true,
		"fe80::1":        false,
	} {
		if got := allow(net.ParseIP(addr)); got != want {
			t.Errorf("a search from %s answered: %v, want %v", addr, got, want)
		}
	}
	if subnetFilter(lan, never)(nil) {
		t.Error("a search from no address was answered")
	}
	if n, err := subnetOf(net.IPv4(127, 0, 0, 1)); err != nil || n.String() != "127.0.0.0/8" {
		t.Errorf("subnetOf(127.0.0.1) = %v, %v", n, err)
	}
	if _, err := subnetOf(net.IPv4(192, 0, 2, 1)); err == nil {
		t.Error("subnetOf found a network for an address this machine does not have")
	}

	// In the server's loop: the control point is at 127.0.0.1, which is not on the device's network.
	answered := func(own func(net.IP) bool) bool {
		listen, send, group, cp := udp(t), udp(t), udp(t), udp(t)
		s := testSSDP()
		s.allow = subnetFilter(lan, own)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- s.serve(ctx, listen, send, group.LocalAddr().(*net.UDPAddr)) }()
		defer func() { cancel(); <-done }()
		if _, err := cp.WriteToUDP(search("upnp:rootdevice"), listen.LocalAddr().(*net.UDPAddr)); err != nil {
			t.Fatal(err)
		}
		cp.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
		_, _, err := cp.ReadFromUDP(make([]byte, 2048))
		return err == nil
	}
	if answered(never) {
		t.Fatal("a search from an address that is neither on the subnet nor this machine was answered")
	}
	if !answered(ownAddress) {
		t.Fatal("a search from this machine was not answered")
	}
}

func TestTheHTTPServerBoundsEveryPhaseOfARequest(t *testing.T) {
	srv := newHTTPServer(nil)
	if srv.ReadHeaderTimeout <= 0 || srv.ReadTimeout <= 0 || srv.IdleTimeout <= 0 || srv.MaxHeaderBytes <= 0 {
		t.Fatalf("reading is unbounded: %+v", srv)
	}
	// A client that asks and never reads its answer would otherwise hold a connection and its handler for ever.
	if srv.WriteTimeout < 10*time.Second || srv.WriteTimeout > time.Minute {
		t.Fatalf("WriteTimeout is %v, want about 30 s", srv.WriteTimeout)
	}
}
