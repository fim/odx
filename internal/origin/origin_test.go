package origin_test

import (
	"net/http"
	"slices"
	"testing"

	"github.com/fim/odx/internal/origin"
)

func TestPolicy(t *testing.T) {
	p := origin.New([]string{"alexs-mac.local", "Studio.example"})
	for _, c := range []struct {
		host, origin, site string
		want               bool
	}{
		{"192.0.2.170:7341", "", "", true}, // a non-browser client sends no Origin
		{"192.0.2.170:7341", "http://192.0.2.170:7341", "", true},
		{"localhost:7341", "http://localhost:7341", "same-origin", true},
		{"[::1]:7341", "http://[::1]:7341", "", true},
		{"alexs-mac.local:7341", "http://alexs-mac.local:7341", "", true},    // the machine's mDNS name
		{"ALEXS-MAC.local:7341", "http://alexs-mac.local:7341", "", true},    // names compare without case
		{"studio.example:7341", "http://studio.example:7341", "", true},      // an extra --allowed-host
		{"other-mac.local:7341", "http://other-mac.local:7341", "", false},   // .local alone is not enough
		{"attacker.example:7341", "http://attacker.example:7341", "", false}, // DNS rebinding: Origin and Host agree
		{"192.0.2.170:7341", "https://evil.example", "", false},
		{"192.0.2.170:7341", "http://192.0.2.170:8080", "", false},
		{"192.0.2.170:7341", "null", "", false},
		{"192.0.2.170:7341", "file:///x", "", false},
		{"192.0.2.170:7341", "http://192.0.2.170:7341", "cross-site", false},
		{"192.0.2.170:7341", "", "same-site", false},
		{"192.0.2.170:7341", "", "none", true}, // typed into the address bar
	} {
		r, _ := http.NewRequest(http.MethodPost, "http://"+c.host+"/x", nil)
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.site != "" {
			r.Header.Set("Sec-Fetch-Site", c.site)
		}
		if got := p.Allowed(r); got != c.want {
			t.Errorf("Host %s Origin %q Sec-Fetch-Site %q: %v, want %v", c.host, c.origin, c.site, got, c.want)
		}
	}
}

func TestMDNSName(t *testing.T) {
	for in, want := range map[string]string{
		"Alexs-MacBook-Pro.local": "alexs-macbook-pro.local",
		"alexs-mac":               "alexs-mac.local",
		"alexs-mac.lan":           "alexs-mac.local",
		"":                        "",
	} {
		if got := origin.MDNSName(in); got != want {
			t.Errorf("MDNSName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestHostsAreNormalised(t *testing.T) {
	p := origin.New([]string{" Alexs-Mac.local. ", "", "alexs-mac.local"})
	if got := p.Hosts(); !slices.Equal(got, []string{"alexs-mac.local"}) {
		t.Fatalf("hosts = %v", got)
	}
}
