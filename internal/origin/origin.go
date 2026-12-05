// Package origin decides which browser requests may drive the gateway. The gateway has no login, so this is what
// stops another web page, including one using DNS rebinding, from writing to the unit. Both the HTTP API's write
// guard and the MCP endpoint use it.
//
// A request without Origin is not from a browser page (curl, the CLI, an MCP client) and is allowed: only browsers
// can be made to send requests on a stranger's behalf, and browsers always send Origin on the requests that matter.
// A browser request is allowed only when
//   - Sec-Fetch-Site, if sent, is same-origin or none, and
//   - Origin is http(s) and names exactly the request's own host and port (Host), and
//   - that host cannot be rebound: an IP literal, localhost, or a name on the allowed list.
//
// The last rule is what defeats DNS rebinding. There the attacker's own domain is made to resolve to the gateway, so
// the page's Origin and the request's Host are both that domain and a same-host test passes. The attacker cannot
// make a page's origin an IP of this LAN or a name the owner listed. .local names are not trusted wholesale: a
// rebinding attack cannot forge one through public DNS, but a device on the LAN can answer mDNS for any name, so
// only the names listed (by default the machine's own) are allowed.
package origin

import (
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// Policy is an allow-list of host names; IP literals and localhost are always allowed.
type Policy struct {
	hosts []string // lower case, no trailing dot, sorted, unique
}

// New returns a policy allowing the given host names (without port) besides IPs and localhost.
func New(hosts []string) *Policy {
	p := &Policy{}
	for _, h := range hosts {
		if h = normalise(h); h != "" && !slices.Contains(p.hosts, h) {
			p.hosts = append(p.hosts, h)
		}
	}
	slices.Sort(p.hosts)
	return p
}

// Hosts lists the allowed names.
func (p *Policy) Hosts() []string { return slices.Clone(p.hosts) }

func normalise(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// MDNSName turns a machine host name into its mDNS (.local) name: the first label, lower-cased, plus ".local".
func MDNSName(hostname string) string {
	label, _, _ := strings.Cut(normalise(hostname), ".")
	if label == "" {
		return ""
	}
	return label + ".local"
}

// Allowed reports whether r may proceed (see the package comment).
func (p *Policy) Allowed(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || !strings.EqualFold(u.Host, r.Host) {
		return false
	}
	host := normalise(u.Hostname())
	return net.ParseIP(host) != nil || host == "localhost" || slices.Contains(p.hosts, host)
}
