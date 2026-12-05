// Package netx provides HTTP clients that resolve host names to IPv4 on every connection.
//
// The unit and its streamer are reached by their mDNS names (deqxy3.local, deqx-gen-4.local), because their DHCP
// addresses change across power cycles. On macOS a plain lookup of a .local name waits ~5 s for an IPv6 answer the
// units never give; asking for IPv4 only takes a few milliseconds.
package netx

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"time"
)

// DialContext resolves addr's host to IPv4 and dials the first address that answers.
func DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	d := net.Dialer{Timeout: 10 * time.Second}
	if ip := net.ParseIP(host); ip != nil {
		return d.DialContext(ctx, network, addr)
	}
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", host)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", host, err)
	}
	var last error
	for _, ip := range ips {
		c, err := d.DialContext(ctx, "tcp4", net.JoinHostPort(ip.String(), port))
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, last
}

// transport is shared by every client: Go's default transport (proxy settings, pooling, HTTP/2) with only the dialer
// replaced.
var transport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.DialContext = DialContext
	return t
}()

// Client returns an HTTP client using DialContext; timeout 0 means none (streams).
func Client(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: transport}
}

// insecureTransport is transport without certificate verification, for the one endpoint that needs it.
var insecureTransport = func() *http.Transport {
	t := transport.Clone()
	t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // see InsecureClient
	return t
}()

// InsecureClient is Client without TLS certificate verification. The unit's own services on wss (:9000, :5432) use a
// self-signed certificate (CN buildroot.deqxbox) that no browser or OS trusts; the stock app has the user click
// through the warning. Use it only for the unit's own addresses on the LAN.
func InsecureClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: insecureTransport}
}
