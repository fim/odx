package upnp

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
)

// lanAddress is an address of this machine that is not loopback; "" when it has none.
func lanAddress() string {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() && !n.IP.IsLinkLocalUnicast() {
			return n.IP.String()
		}
	}
	return ""
}

func (h *harness) refused(name string) {
	h.t.Helper()
	eventually(h.t, name+" to be refused", func() bool {
		ti := h.avt("GetTransportInfo")
		return ti["CurrentTransportState"] == "STOPPED" && ti["CurrentTransportStatus"] == "ERROR_OCCURRED"
	})
	if w := h.sink.tracks(); len(w) != 0 {
		h.t.Fatalf("%s: %d tracks begun", name, len(w))
	}
}

// The finding: a peer on the LAN could have the renderer GET any URL, this machine's own services included (the
// gateway's API listens here).
func TestAPeerCannotPointTheRendererAtThisMachine(t *testing.T) {
	h := newHarnessWith(t, elsewhere(testOptions()))
	url := h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 400))
	port := h.media.Listener.Addr().(*net.TCPAddr).Port
	targets := map[string]string{
		"loopback":                url,
		"loopback, IPv6":          fmt.Sprintf("http://[::1]:%d/a.flac", port),
		"the unspecified address": fmt.Sprintf("http://0.0.0.0:%d/a.flac", port),
		"a link-local address":    "http://169.254.169.254/latest/meta-data",
		"a multicast address":     "http://239.255.255.250:1900/",
	}
	if own := lanAddress(); own != "" {
		targets["this machine's LAN address"] = fmt.Sprintf("http://%s:%d/a.flac", own, port)
	}
	for name, uri := range targets {
		_, err := h.call("AVTransport", "SetAVTransportURI", "InstanceID", "0", "CurrentURI", uri, "CurrentURIMetaData", "")
		wantFault(t, err, 716)
		_, err = h.call("AVTransport", "SetNextAVTransportURI", "InstanceID", "0", "NextURI", uri, "NextURIMetaData", "")
		wantFault(t, err, 716)
		// … nor by way of the metadata's res element, which a relative URI is resolved from.
		_, err = h.call("AVTransport", "SetAVTransportURI", "InstanceID", "0", "CurrentURI", "/a.flac", "CurrentURIMetaData", didlFor(uri, "audio/flac", name, ""))
		wantFault(t, err, 716)
	}
	// A name says nothing until it is resolved: the connection is what is refused.
	h.avt("SetAVTransportURI", "CurrentURI", fmt.Sprintf("http://localhost:%d/a.flac", port), "CurrentURIMetaData", "")
	h.play()
	h.refused("a name that resolves to this machine")
	if reqs := h.media.requests("/a.flac"); len(reqs) != 0 {
		t.Fatalf("the renderer fetched from this machine for a peer: %+v", reqs)
	}
}

// A control point on this machine may serve its own files (the tests' media servers, and a desktop controller, do);
// what it names is still dialled under a guard, and so is every redirect.
func TestRedirectsAreGuardedAndLimited(t *testing.T) {
	h := newHarness(t)
	h.media.file("/a.flac", "audio/flac", fakeTrack(8000, 400))
	port := h.media.Listener.Addr().(*net.TCPAddr).Port
	h.media.mux.HandleFunc("/away", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, fmt.Sprintf("http://0.0.0.0:%d/a.flac", port), http.StatusFound) // connects to this machine, where allowed
	})
	h.media.mux.HandleFunc("/hop/", func(w http.ResponseWriter, r *http.Request) {
		var n int
		fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/hop/"), "%d", &n)
		if n <= 1 {
			http.Redirect(w, r, "/a.flac", http.StatusFound)
			return
		}
		http.Redirect(w, r, fmt.Sprintf("/hop/%d", n-1), http.StatusFound)
	})

	h.avt("SetAVTransportURI", "CurrentURI", h.media.URL+"/away", "CurrentURIMetaData", "")
	h.play()
	h.refused("a redirect to an address that is no host")
	if reqs := h.media.requests("/a.flac"); len(reqs) != 0 {
		t.Fatalf("a redirect was followed past the guard: %+v", reqs)
	}

	h.avt("SetAVTransportURI", "CurrentURI", h.media.URL+"/hop/6", "CurrentURIMetaData", "")
	h.play()
	h.refused("six redirects")
	if reqs := h.media.requests("/a.flac"); len(reqs) != 0 {
		t.Fatalf("six redirects were followed: %+v", reqs)
	}

	h.avt("SetAVTransportURI", "CurrentURI", h.media.URL+"/hop/5", "CurrentURIMetaData", "")
	h.play()
	eventually(t, "a track behind five redirects to play", func() bool {
		w := h.sink.tracks()
		return len(w) == 1 && h.state() == "STOPPED" && bytes.Equal(w[0].data, pcm(0, 400))
	})
}
