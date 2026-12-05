package gateway_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/fim/odx/internal/gateway"
)

// writeFrom posts a source change as a browser page at origin would, to a gateway reached as host.
func writeFrom(t *testing.T, h *harness, host, origin string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.http.URL+"/api/source", strings.NewReader(`{"source":"aes"}`))
	req.Host = host
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", origin)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestAPIWritesRefuseDNSRebinding(t *testing.T) {
	h := startWith(t, newFakeUnit(t), gateway.Config{AllowedHosts: []string{"alexs-mac.local"}})
	for _, c := range []struct {
		host string
		want int
	}{
		{"192.0.2.170:7341", 200},
		{"localhost:7341", 200},
		{"alexs-mac.local:7341", 200},
		{"attacker.example:7341", http.StatusForbidden}, // the rebinding page: Origin and Host agree on its name
		{"other.local:7341", http.StatusForbidden},
	} {
		if got := writeFrom(t, h, c.host, "http://"+c.host); got != c.want {
			t.Errorf("write from http://%s: %d, want %d", c.host, got, c.want)
		}
	}
	if n := len(h.unit.calls("Mixer.setSwitchJSON")); n != 3 {
		t.Fatalf("%d source writes reached the unit, want 3", n)
	}
}

// POST /api/profile/bypass switches the active profile's version without the client naming it: the gateway reads
// the active profile under its profile lock, so no profile operation can slip in between the read and the write.
func TestBypassTogglesTheActiveProfile(t *testing.T) {
	h := start(t)
	// The active profile has no bypass version: refused before the unit.
	if code, out := h.do("POST", "/api/profile/bypass", `{"on":true}`); code != http.StatusNotFound || !strings.Contains(out["error"].(string), "no bypass") {
		t.Fatalf("bypass of a profile without one: %d %v", code, out)
	}
	if code, out := h.do("POST", "/api/profile", `{"name":"listening room"}`); code != 200 {
		t.Fatalf("select: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Profile == "listening room" && !s.Bypassed })
	if code, out := h.do("POST", "/api/profile/bypass", `{"on":true}`); code != 200 || out["profile"] != "listening room" {
		t.Fatalf("bypass on: %d %v", code, out)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Profile == "listening room" && s.Bypassed })
	if code, _ := h.do("POST", "/api/profile/bypass", `{"on":false}`); code != 200 {
		t.Fatalf("bypass off: %d", code)
	}
	h.waitFor(func(s gateway.Snapshot) bool { return s.Profile == "listening room" && !s.Bypassed })
	if code, _ := h.do("POST", "/api/profile/bypass", `{}`); code != http.StatusBadRequest {
		t.Fatalf("no on: %d", code)
	}
}

func TestNilMCPHandlerLeavesTheAPIServing(t *testing.T) {
	h := startWith(t, newFakeUnit(t), gateway.Config{MCP: func(http.Handler) http.Handler { return nil }})
	if code, _ := h.do("GET", "/api/state", ""); code != 200 {
		t.Fatalf("state: %d", code)
	}
	if code, _ := h.do("POST", "/mcp", `{}`); code != http.StatusNotFound {
		t.Fatalf("/mcp with a nil MCP handler: %d", code)
	}
}
